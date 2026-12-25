package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func requestStatic(path string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	req.Header = header
	rec := httptest.NewRecorder()
	(&Server{}).handlePublicStatic(rec, req)
	return rec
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

// setVersion changes a process-wide value, so its callers cannot be parallel.
func setVersion(t *testing.T, version string) {
	t.Helper()
	previous := Version
	Version = version
	t.Cleanup(func() { Version = previous })
}

func TestAcceptsGzip(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]bool{
		"gzip, deflate, br, zstd": true,
		"br, GZIP; q=0.1":         true,
		"br\ngzip":                true, // Two header lines.
		"":                        false,
		"identity;q=1, *;q=0":     false,
		"gzip;q=0":                false,
		"br, gzip ; Q=0.000":      false,
	} {
		if got := acceptsGzip(http.Header{"Accept-Encoding": strings.Split(value, "\n")}); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestStaticFileVersions(t *testing.T) {
	setVersion(t, "9.9.9")

	for path, file := range staticFiles {
		for _, version := range []struct{ accept, encoding, tag string }{
			{accept: "gzip;q=0", encoding: "", tag: `"9.9.9"`},
			{accept: "gzip", encoding: "gzip", tag: `"9.9.9-gz"`},
		} {
			t.Run(path+" "+version.accept, func(t *testing.T) {
				header := http.Header{"Accept-Encoding": {version.accept}}
				rec := requestStatic(path, header)

				assertStatus(t, rec, http.StatusOK)
				assertHeader(t, rec.Result().Header, "Content-Type", file.contentType)
				assertHeader(t, rec.Result().Header, "Content-Encoding", version.encoding)
				assertHeader(t, rec.Result().Header, "Vary", "Accept-Encoding")
				assertHeader(t, rec.Result().Header, "Cache-Control", "no-cache")
				assertHeader(t, rec.Result().Header, "ETag", version.tag)
				body := rec.Body.Bytes()
				if version.encoding == "gzip" {
					if len(body) >= len(file.content) {
						t.Errorf("sent %d bytes for a file of %d", len(body), len(file.content))
					}
					body = gunzip(t, body)
				}
				if !bytes.Equal(body, file.content) {
					t.Error("body differs from the file")
				}

				header.Set("Range", "bytes=0-9")
				assertStatus(t, requestStatic(path, header), http.StatusOK)

				header.Set("If-None-Match", version.tag)
				rec = requestStatic(path, header)

				if rec.Code != http.StatusNotModified {
					t.Errorf("status with a matching ETag = %d, want 304", rec.Code)
				}
				assertHeader(t, rec.Result().Header, "Vary", "Accept-Encoding")
				assertHeader(t, rec.Result().Header, "ETag", version.tag)
			})
		}
	}
}

func TestDevBuildStaticFilesAreNotCached(t *testing.T) {
	setVersion(t, "dev")

	rec := requestStatic("/style.css", http.Header{"Accept-Encoding": {"gzip"}})

	assertStatus(t, rec, http.StatusOK)
	assertHeader(t, rec.Result().Header, "ETag", "")
	assertHeader(t, rec.Result().Header, "Cache-Control", "")
}
