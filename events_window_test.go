package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
)

// The page asks for 500 events, so that a problem from before a long stream
// outage is still listed.
func TestEventsWindowAndEncoding(t *testing.T) {
	t.Parallel()

	s := freshServer(t)
	events := slices.Repeat([]eventlog.Event{{Type: eventlog.StreamRetry}}, 500)
	events[0].Type = eventlog.InputLost
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	writeAPIEvents(t, path, events)

	for query, want := range map[string]int{"": 50, "?limit=500": 500} {
		req := httptest.NewRequest(http.MethodGet, "/api/events"+query, http.NoBody)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		s.handleAPIEventsFromPath(rec, req, path)

		assertStatus(t, rec, http.StatusOK)
		assertHeader(t, rec.Result().Header, "Content-Encoding", "gzip")
		assertHeader(t, rec.Result().Header, "Content-Type", "application/json")
		answer := decodeJSON[eventsResponseForTest](t, gunzip(t, rec.Body.Bytes()))
		if got := len(answer.Events); got != want {
			t.Errorf("%q gives %d events, want %d", query, got, want)
		}
		inputLost := slices.ContainsFunc(answer.Groups.Attention, func(item eventlog.EventGroupItem) bool {
			return item.Events[0].Type == eventlog.InputLost
		})
		if inputLost != (want == 500) {
			t.Errorf("%q lists the lost input: %v", query, inputLost)
		}
	}
}
