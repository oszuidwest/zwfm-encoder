package main

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func requestRoute(s *Server, target string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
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
	header.Set("Accept-Encoding", "gzip;q=0")
	plain := requestRoute(s, "/", header)
	header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	packed := requestRoute(s, "/", header)

	for rec, encoding := range map[*httptest.ResponseRecorder]string{plain: "", packed: "gzip"} {
		assertStatus(t, rec, http.StatusOK)
		assertHeader(t, rec.Result().Header, "Content-Encoding", encoding)
		assertHeader(t, rec.Result().Header, "Content-Type", "text/html")
		assertHeader(t, rec.Result().Header, "Vary", "Accept-Encoding")
		assertHeader(t, rec.Result().Header, "Cache-Control", "no-store")
	}
	if packed.Body.Len() > plain.Body.Len()/3 {
		t.Errorf("sent %d bytes for a page of %d", packed.Body.Len(), plain.Body.Len())
	}
	if !bytes.Equal(gunzip(t, packed.Body.Bytes()), plain.Body.Bytes()) {
		t.Error("the unpacked page differs from the plain one")
	}
}

func TestIndexPageHasNoTextFromTheRequest(t *testing.T) {
	t.Parallel()

	s := newRouteTestServer(t)
	header := sessionHeader(s)
	page := requestRoute(s, "/index.html", header).Body.String()

	query := url.Values{}
	// A page that reads a single parameter is caught only if its name is here.
	for _, name := range []string{"q", "error", "expired", "id", "lang", "message", "name", "next", "redirect", "search", "tab", "theme"} {
		query.Set(name, "text")
	}
	header.Set("Referer", "https://attacker.example/text")
	header.Set("User-Agent", "text")
	if got := requestRoute(s, "/?"+query.Encode(), header).Body.String(); got != page {
		t.Error("the page changes with the path, query string, Referer or User-Agent")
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
	rec := requestRoute(s, "/", header)

	// Sending any part of the page first would have made the status 200.
	assertStatus(t, rec, http.StatusInternalServerError)
	assertHeader(t, rec.Result().Header, "Content-Encoding", "")
}
