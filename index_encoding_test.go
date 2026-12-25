package main

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func requestRoute(s *Server, method, target string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, http.NoBody)
	req.Header = header
	rec := httptest.NewRecorder()
	s.SetupRoutes().ServeHTTP(rec, req)
	return rec
}

func sessionHeader(s *Server) http.Header {
	return http.Header{"Cookie": {"encoder_session=" + s.sessions.Create()}}
}

func TestIndexPageEncoding(t *testing.T) {
	t.Parallel()

	s := newRouteTestServer(t)
	header := sessionHeader(s)
	page := requestRoute(s, http.MethodGet, "/", header).Body.Bytes()
	csrf := s.sessions.CSRFToken(&http.Request{Header: header})
	if !bytes.Contains(page, []byte(csrf)) || !bytes.HasSuffix(bytes.TrimSpace(page), []byte("</html>")) {
		t.Fatal("the page without compression is not complete")
	}

	for _, tt := range []struct{ method, accept, encoding string }{
		{method: http.MethodGet, accept: "gzip, deflate, br, zstd", encoding: "gzip"},
		{method: http.MethodHead, accept: "gzip", encoding: "gzip"},
		{method: http.MethodGet, accept: "gzip;q=0", encoding: ""},
	} {
		t.Run(tt.method+" "+tt.accept, func(t *testing.T) {
			header := header.Clone()
			header.Set("Accept-Encoding", tt.accept)

			rec := requestRoute(s, tt.method, "/", header)

			assertStatus(t, rec, http.StatusOK)
			assertHeader(t, rec.Result().Header, "Content-Encoding", tt.encoding)
			assertHeader(t, rec.Result().Header, "Content-Type", "text/html")
			assertHeader(t, rec.Result().Header, "Vary", "Accept-Encoding")
			assertHeader(t, rec.Result().Header, "Cache-Control", "no-store")
			body := rec.Body.Bytes()
			if tt.encoding == "gzip" {
				if len(body) > len(page)/3 {
					t.Errorf("sent %d bytes for a page of %d", len(body), len(page))
				}
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, page) {
				t.Error("body differs from the page without compression")
			}
		})
	}
}

func TestIndexPageHasNoTextFromTheRequest(t *testing.T) {
	t.Parallel()

	s := newRouteTestServer(t)
	header := sessionHeader(s)
	page := requestRoute(s, http.MethodGet, "/", header).Body.Bytes()

	for _, text := range []string{"first", "second"} {
		// A page that reads a single parameter is caught only if its name is here.
		query := url.Values{}
		for _, name := range []string{"q", "error", "expired", "id", "lang", "message", "name", "next", "redirect", "search", "tab", "theme"} {
			query.Set(name, text)
		}
		header := header.Clone()
		header.Set("Referer", "https://attacker.example/"+text)
		header.Set("User-Agent", text)
		for _, path := range []string{"/", "/index.html"} {
			target := path + "?" + query.Encode()
			if got := requestRoute(s, http.MethodGet, target, header).Body.Bytes(); !bytes.Equal(got, page) {
				t.Errorf("the page for %s differs from the page for /", target)
			}
		}
	}
}

// TestIndexTemplateErrorSendsNoPartialPage replaces the process-wide index
// template, so it cannot be parallel.
func TestIndexTemplateErrorSendsNoPartialPage(t *testing.T) {
	previous := indexTmpl
	t.Cleanup(func() { indexTmpl = previous })
	indexTmpl = template.Must(template.New("index").Parse("<html>{{.NoSuchField}}</html>"))

	s := newRouteTestServer(t)
	header := sessionHeader(s)
	header.Set("Accept-Encoding", "gzip")

	rec := requestRoute(s, http.MethodGet, "/", header)

	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "<html>") {
		t.Errorf("status = %d, body = %q, want 500 without a part of the page", rec.Code, rec.Body)
	}
	assertHeader(t, rec.Result().Header, "Content-Encoding", "")
	assertHeader(t, rec.Result().Header, "Cache-Control", "no-store")
}

func TestLoginPageAndJSONAreNotCompressed(t *testing.T) {
	t.Parallel()

	s := newRouteTestServer(t)
	for path, header := range map[string]http.Header{"/login": {}, "/api/config": sessionHeader(s)} {
		header.Set("Accept-Encoding", "gzip")

		rec := requestRoute(s, http.MethodGet, path, header)

		assertStatus(t, rec, http.StatusOK)
		assertHeader(t, rec.Result().Header, "Content-Encoding", "")
	}
}
