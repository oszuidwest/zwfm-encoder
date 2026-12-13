package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestOverlappingStreamEditKeepsNewerPassword(t *testing.T) {
	t.Parallel()
	s := freshServer(t)
	s.encoder = &encoder.Encoder{}
	stream := &types.Stream{Host: "stream.example.com", Port: 9000, Password: "saved-password", Codec: types.CodecMP3}
	if err := s.config.AddStream(stream); err != nil {
		t.Fatal(err)
	}
	id := stream.ID

	// The rest of the body is withheld, so the password rotates before this
	// edit resolves its empty password.
	body, sendBody := io.Pipe()
	t.Cleanup(func() { _ = sendBody.Close() })
	older := httptest.NewRequest(http.MethodPut, "/api/streams/"+id, body)
	older.SetPathValue("id", id)
	olderRec := httptest.NewRecorder()
	olderDone := make(chan struct{})
	go func() {
		defer close(olderDone)
		// Fails the writes below if the handler returns without reading.
		defer func() { _ = body.Close() }()
		s.handleUpdateStream(olderRec, older)
	}()
	olderBody := streamUpdateBody(t, "", false)
	if _, err := sendBody.Write([]byte(olderBody[:1])); err != nil {
		t.Fatal(err)
	}

	newer := make(chan *httptest.ResponseRecorder, 1)
	go func() { newer <- putStream(t, s, id, streamUpdateBody(t, "rotated-password", false)) }()
	select {
	case rec := <-newer:
		assertStatus(t, rec, http.StatusOK)
	case <-time.After(5 * time.Second):
		t.Fatal("an edit waited for another request's body")
	}
	if got := s.config.Stream(id).Password; got != "rotated-password" {
		t.Fatalf("password = %q after the newer edit, want %q", got, "rotated-password")
	}

	if _, err := sendBody.Write([]byte(olderBody[1:])); err != nil {
		t.Fatal(err)
	}
	_ = sendBody.Close()
	<-olderDone
	assertStatus(t, olderRec, http.StatusOK)
	if got := s.config.Stream(id).Password; got != "rotated-password" {
		t.Fatalf("password = %q, want the rotated password an overlapping edit kept", got)
	}
}

func TestOverlappingSettingsSaveKeepsNewerWebhook(t *testing.T) {
	// Keep this test serial: the injected device list is package-wide.
	s := seededServer(t, &config.SettingsUpdate{WebhookURL: "https://hooks.example.com/old-token"})
	listing, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	var calls atomic.Int32
	listAudioDevices = func() ([]audio.Device, error) {
		if calls.Add(1) == 1 {
			close(listing)
			<-held
		}
		return []audio.Device{{ID: "default:CARD=listed"}}, nil
	}
	t.Cleanup(func() { listAudioDevices = audio.RefreshDevices })

	// The older save changes the input, so it waits on the device list, and
	// leaves the webhook empty to keep it.
	older := validBaselineSettings(s.config)
	older.AudioInput = "default:CARD=listed"
	older.WebhookURL = ""
	olderDone := make(chan *httptest.ResponseRecorder, 1)
	olderBody := mustJSON(t, older)
	go func() { olderDone <- postSettingsBody(t, s, olderBody) }()
	select {
	case <-listing:
	case rec := <-olderDone:
		t.Fatalf("older save answered %d without listing devices", rec.Code)
	}

	// The device list holds no lock, so the newer save completes meanwhile.
	newer := validBaselineSettings(s.config)
	newer.AudioInput = older.AudioInput
	newer.WebhookURL = "https://hooks.example.com/new-token"
	newerDone := make(chan *httptest.ResponseRecorder, 1)
	newerBody := mustJSON(t, newer)
	go func() { newerDone <- postSettingsBody(t, s, newerBody) }()
	select {
	case rec := <-newerDone:
		assertStatus(t, rec, http.StatusNoContent)
	case <-time.After(5 * time.Second):
		t.Fatal("a settings save waited for another save's device list")
	}
	release()
	assertStatus(t, <-olderDone, http.StatusNoContent)
	if got := s.config.Snapshot().WebhookURL; got != newer.WebhookURL {
		t.Fatalf("webhook URL = %q, want %q from the newer save", got, newer.WebhookURL)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
