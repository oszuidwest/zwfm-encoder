package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
)

func writeOutageLog(t *testing.T, streamEvents int) string {
	t.Helper()
	start := time.Date(2026, 6, 21, 10, 0, 0, 0, time.UTC)
	events := []eventlog.Event{{
		Timestamp: start,
		Type:      eventlog.InputLost,
		Details:   &eventlog.InputDetails{Input: "hw:0", Error: "no audio"},
	}}
	types := []eventlog.EventType{eventlog.StreamStarted, eventlog.StreamError, eventlog.StreamRetry}
	for i := range streamEvents {
		events = append(events, eventlog.Event{
			Timestamp: start.Add(time.Duration(i+1) * time.Second),
			Type:      types[i%len(types)],
			Details:   &eventlog.StreamDetails{StreamName: "stream.example:9000", Mode: "caller"},
		})
	}
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	writeAPIEvents(t, path, events)
	return path
}

func requestEvents(s *Server, logPath, query, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/events"+query, http.NoBody)
	req.Header.Set("Accept-Encoding", accept)
	rec := httptest.NewRecorder()
	s.handleAPIEventsFromPath(rec, req, logPath)
	return rec
}

func TestOpenIncidentNeedsAttentionWhileItsStartIsInTheWindow(t *testing.T) {
	t.Parallel()

	s := freshServer(t)
	path := writeOutageLog(t, 499)
	inputLost := func(query string) bool {
		rec := requestEvents(s, path, query, "")
		assertStatus(t, rec, http.StatusOK)
		for _, item := range decodeJSON[eventsResponseForTest](t, rec.Body.Bytes()).Groups.Attention {
			if item.Title == "Audio input lost" {
				return true
			}
		}
		return false
	}

	if !inputLost("?limit=500&offset=0") {
		t.Error("the lost input is not under attention in a window of 500")
	}
	if inputLost("") {
		t.Error("the default window goes back further than 50 events")
	}
}

func TestEventsEncoding(t *testing.T) {
	t.Parallel()

	s := newRouteTestServer(t)
	path := writeOutageLog(t, 499)
	plain := requestEvents(s, path, "?limit=500", "gzip;q=0")
	packed := requestEvents(s, path, "?limit=500", "gzip, deflate, br, zstd")

	for rec, encoding := range map[*httptest.ResponseRecorder]string{plain: "", packed: "gzip"} {
		assertStatus(t, rec, http.StatusOK)
		assertHeader(t, rec.Result().Header, "Content-Encoding", encoding)
		assertHeader(t, rec.Result().Header, "Content-Type", "application/json")
		assertHeader(t, rec.Result().Header, "Vary", "Accept-Encoding")
	}
	if got := len(decodeJSON[eventsResponseForTest](t, plain.Body.Bytes()).Events); got != 500 {
		t.Fatalf("the plain answer has %d events, want 500", got)
	}
	if packed.Body.Len() > plain.Body.Len()/5 {
		t.Errorf("sent %d bytes for an answer of %d", packed.Body.Len(), plain.Body.Len())
	}
	if got := gunzip(t, packed.Body.Bytes()); string(got) != plain.Body.String() {
		t.Error("the unpacked answer differs from the plain one")
	}

	failed := requestEvents(s, t.TempDir(), "", "gzip")
	assertStatus(t, failed, http.StatusInternalServerError)
	assertHeader(t, failed.Result().Header, "Content-Encoding", "")

	header := sessionHeader(s)
	header.Set("Accept-Encoding", "gzip")
	routed := requestRoute(s, "/api/events", header)
	assertStatus(t, routed, http.StatusOK)
	assertHeader(t, routed.Result().Header, "Content-Encoding", "gzip")
	assertHeader(t, routed.Result().Header, "Cache-Control", "no-store")
}
