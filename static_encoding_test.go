package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type staticResponse struct {
	status int
	header http.Header
	body   []byte
}

// requestStatic sends a request to the static file handler over a real
// connection, because a recorder keeps the body that a HEAD response drops.
func requestStatic(t *testing.T, method, path string, header http.Header) staticResponse {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc((&Server{}).handlePublicStatic))
	defer srv.Close()

	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	// By default the transport asks for gzip itself and unpacks the answer.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return staticResponse{status: resp.StatusCode, header: resp.Header, body: body}
}

func assertHeader(t *testing.T, h http.Header, name, want string) {
	t.Helper()
	if got := h.Get(name); got != want {
		t.Errorf("header %s = %q, want %q", name, got, want)
	}
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("open gzip body: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("unpack gzip body: %v", err)
	}
	return plain
}

// setStaticETag changes a process-wide value, so its callers cannot be parallel.
func setStaticETag(t *testing.T, tag string) {
	t.Helper()
	previous := staticETag
	staticETag = tag
	t.Cleanup(func() { staticETag = previous })
}

func TestStaticFileEncodingAndRevalidation(t *testing.T) {
	const (
		plainTag = `"9.9.9"`
		gzipTag  = `"9.9.9-gz"`
	)
	setStaticETag(t, plainTag)
	staticFiles["/tiny.txt"] = &staticFile{contentType: "text/plain", content: []byte("ok")}
	t.Cleanup(func() { delete(staticFiles, "/tiny.txt") })

	tests := []struct {
		name           string
		method         string
		path           string
		acceptEncoding []string
		ifNoneMatch    string
		wantStatus     int
		wantGzip       bool
	}{
		{name: "gzip", acceptEncoding: []string{"gzip"}, wantStatus: 200, wantGzip: true},
		{name: "browser header", acceptEncoding: []string{"gzip, deflate, br, zstd"}, wantStatus: 200, wantGzip: true},
		{name: "second header line", acceptEncoding: []string{"br", "gzip"}, wantStatus: 200, wantGzip: true},
		{name: "upper case", acceptEncoding: []string{"GZIP"}, wantStatus: 200, wantGzip: true},
		{name: "low weight", acceptEncoding: []string{"br, gzip; q=0.1"}, wantStatus: 200, wantGzip: true},
		{name: "wildcard", acceptEncoding: []string{"*"}, wantStatus: 200, wantGzip: true},
		{name: "gzip overrules forbidden wildcard", acceptEncoding: []string{"gzip, *;q=0"}, wantStatus: 200, wantGzip: true},

		{name: "no header", wantStatus: 200},
		{name: "other codings", acceptEncoding: []string{"br, identity"}, wantStatus: 200},
		{name: "similar name", acceptEncoding: []string{"notgzip"}, wantStatus: 200},
		{name: "q=0", acceptEncoding: []string{"gzip;q=0"}, wantStatus: 200},
		{name: "q=0 with spaces and decimals", acceptEncoding: []string{"br, gzip ; Q=0.000"}, wantStatus: 200},
		{name: "q=0 overrules wildcard", acceptEncoding: []string{"*, gzip;q=0"}, wantStatus: 200},
		{name: "forbidden wildcard", acceptEncoding: []string{"*;q=0"}, wantStatus: 200},
		{name: "malformed weight", acceptEncoding: []string{"gzip;q=high"}, wantStatus: 200},
		{name: "file that gzip makes larger", path: "/tiny.txt", acceptEncoding: []string{"gzip"}, wantStatus: 200},

		{name: "HEAD gzip", method: http.MethodHead, acceptEncoding: []string{"gzip"}, wantStatus: 200, wantGzip: true},
		{name: "HEAD plain", method: http.MethodHead, wantStatus: 200},

		{name: "gzip tag matches", acceptEncoding: []string{"gzip"}, ifNoneMatch: gzipTag, wantStatus: 304, wantGzip: true},
		{name: "plain tag matches", ifNoneMatch: plainTag, wantStatus: 304},
		{name: "plain tag for gzip", acceptEncoding: []string{"gzip"}, ifNoneMatch: plainTag, wantStatus: 200, wantGzip: true},
		{name: "gzip tag for plain", ifNoneMatch: gzipTag, wantStatus: 200},
		{name: "old gzip tag", acceptEncoding: []string{"gzip"}, ifNoneMatch: `"9.9.8-gz"`, wantStatus: 200, wantGzip: true},
		{name: "old plain tag", ifNoneMatch: `"9.9.8"`, wantStatus: 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method, path := tt.method, tt.path
			if method == "" {
				method = http.MethodGet
			}
			if path == "" {
				path = "/app.js"
			}
			header := http.Header{}
			if tt.acceptEncoding != nil {
				header["Accept-Encoding"] = tt.acceptEncoding
			}
			if tt.ifNoneMatch != "" {
				header.Set("If-None-Match", tt.ifNoneMatch)
			}

			resp := requestStatic(t, method, path, header)

			if resp.status != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.status, tt.wantStatus)
			}
			wantTag, wantEncoding := plainTag, ""
			if tt.wantGzip {
				wantTag = gzipTag
				if tt.wantStatus == http.StatusOK {
					wantEncoding = "gzip"
				}
			}
			assertHeader(t, resp.header, "ETag", wantTag)
			assertHeader(t, resp.header, "Content-Encoding", wantEncoding)
			assertHeader(t, resp.header, "Vary", "Accept-Encoding")
			assertHeader(t, resp.header, "Cache-Control", "no-cache")

			if method == http.MethodHead || tt.wantStatus == http.StatusNotModified {
				if len(resp.body) != 0 {
					t.Errorf("body has %d bytes, want none", len(resp.body))
				}
				return
			}
			body := resp.body
			if resp.header.Get("Content-Encoding") == "gzip" {
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, staticFiles[path].content) {
				t.Errorf("body differs from %s", path)
			}
		})
	}
}

func TestStaticFilesUnpackToTheOriginal(t *testing.T) {
	t.Parallel()

	for path, file := range staticFiles {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			resp := requestStatic(t, http.MethodGet, path, http.Header{"Accept-Encoding": {"gzip"}})

			assertHeader(t, resp.header, "Content-Encoding", "gzip")
			assertHeader(t, resp.header, "Content-Type", file.contentType)
			if len(resp.body) >= len(file.content) {
				t.Errorf("sent %d bytes for a file of %d", len(resp.body), len(file.content))
			}
			if !bytes.Equal(gunzip(t, resp.body), file.content) {
				t.Error("unpacked body differs from the file")
			}
		})
	}
}

func TestDevBuildStaticFilesAreNotCached(t *testing.T) {
	setStaticETag(t, "")

	for _, tag := range []string{`""`, `-gz"`, `"dev"`, `"dev-gz"`} {
		resp := requestStatic(t, http.MethodGet, "/app.js", http.Header{
			"Accept-Encoding": {"gzip"},
			"If-None-Match":   {tag},
		})
		if resp.status != http.StatusOK {
			t.Errorf("status with If-None-Match %s = %d, want 200", tag, resp.status)
		}
		assertHeader(t, resp.header, "ETag", "")
		assertHeader(t, resp.header, "Cache-Control", "")
		assertHeader(t, resp.header, "Content-Encoding", "gzip")
		assertHeader(t, resp.header, "Vary", "Accept-Encoding")
	}
}
