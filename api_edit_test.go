package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// newTestEncoder returns an encoder for cfg with an input that opens and stays silent.
func newTestEncoder(t *testing.T, cfg *config.Config) *encoder.Encoder {
	t.Helper()
	enc, err := encoder.New(cfg, false, filepath.Join(t.TempDir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = enc.Stop(); _ = enc.Close() })
	enc.OpenNativeCapture = func(ctx context.Context, _ string) (audio.Source, error) {
		q := capture.NewQueue()
		context.AfterFunc(ctx, func() { q.End(nil) })
		return q, nil
	}
	return enc
}

func TestStreamEditsReachARunningEncoder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		cfg := config.New(path)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		settings := validBaselineSettings(cfg)
		settings.AudioInput = "studio"
		if _, err := cfg.ApplySettings(settings); err != nil {
			t.Fatal(err)
		}
		s := &Server{config: cfg, encoder: newTestEncoder(t, cfg)}
		if err := s.encoder.Start(); err != nil {
			t.Fatal(err)
		}
		// Past the start of the saved streams, which would hide a missing restart.
		time.Sleep(types.StreamRestartDelay)
		synctest.Wait()

		// The host is not an IP address, so a started stream stays in error.
		const body = `{"enabled": true, "mode": "listener", "host": "not-an-ip", "port": 9000}`
		assertStatus(t, runJSONHandler(t, s.handleCreateStream, http.MethodPost, "/api/streams", body), http.StatusCreated)
		streams := s.config.ConfiguredStreams()
		id := streams[0].ID
		assertState := func(after string, want types.ProcessState) {
			t.Helper()
			if got := s.encoder.StreamStatuses(streams)[id].State; got != want {
				t.Fatalf("stream is %q after %s, want %q", got, after, want)
			}
		}
		assertState("a create", types.ProcessError)

		assertStatus(t, sendByID(s.handleUpdateStream, http.MethodPut, id, strings.NewReader(body)), http.StatusOK)
		assertState("an update", types.ProcessStopped)
		time.Sleep(types.StreamRestartDelay)
		synctest.Wait()
		assertState("the restart delay", types.ProcessError)

		// A directory in place of the file makes the save fail.
		if err := errors.Join(os.Remove(path), os.Mkdir(path, 0o700)); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, sendByID(s.handleDeleteStream, http.MethodDelete, id, http.NoBody), http.StatusInternalServerError)
		assertState("a delete that was not saved", types.ProcessError)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, sendByID(s.handleDeleteStream, http.MethodDelete, id, http.NoBody), http.StatusNoContent)
		assertState("a delete", types.ProcessStopped)
		events, _, err := eventlog.ReadLast(s.encoder.EventLogPath(), 1, 0, eventlog.FilterStream)
		if last := mustJSON(t, events); err != nil || !strings.Contains(last, `"stream_stopped"`) || !strings.Contains(last, "not-an-ip:9000") {
			t.Fatalf("delete logged %s, %v, want stream_stopped with the stream's name", last, err)
		}
	})
}

func TestOverlappingEditKeepsNewerSecret(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	s := fixture.server
	s.encoder = newTestEncoder(t, s.config)
	if err := s.encoder.InitRecording(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Run("stream", func(t *testing.T) {
		checkOverlappingEdit(t, s.handleUpdateStream, fixture.streamID, streamUpdateBody,
			func() (string, types.ProcessState) {
				stream := s.config.Stream(fixture.streamID)
				return stream.Password, s.encoder.StreamStatuses([]types.Stream{*stream})[stream.ID].State
			})
	})
	t.Run("recorder", func(t *testing.T) {
		checkOverlappingEdit(t, s.handleUpdateRecorder, fixture.recorderID, recorderUpdateBody,
			func() (string, types.ProcessState) {
				return s.config.Recorder(fixture.recorderID).S3SecretAccessKey, s.encoder.RecorderStatuses()[fixture.recorderID].State
			})
	})
}

func checkOverlappingEdit(
	t *testing.T, handler http.HandlerFunc, id string,
	makeBody func(t *testing.T, secret string, clearSecret bool) string, saved func() (secret string, state types.ProcessState),
) {
	t.Helper()
	// The older edit also disables the stream or recorder, to show that it is applied.
	olderBody := strings.Replace(makeBody(t, "", false), `"enabled":true`, `"enabled":false`, 1)
	newerBody := makeBody(t, "rotated-secret", false)

	// The rest of the body is withheld, so the secret rotates before this
	// edit resolves its empty secret.
	body, sendBody := io.Pipe()
	t.Cleanup(func() { _ = sendBody.Close() })
	older := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		// Fails the writes below if the handler returns without reading.
		defer func() { _ = body.Close() }()
		older <- sendByID(handler, http.MethodPut, id, body)
	}()
	if _, err := sendBody.Write([]byte(olderBody[:1])); err != nil {
		t.Fatal(err)
	}

	newer := make(chan *httptest.ResponseRecorder, 1)
	go func() { newer <- sendByID(handler, http.MethodPut, id, strings.NewReader(newerBody)) }()
	select {
	case rec := <-newer:
		assertStatus(t, rec, http.StatusOK)
	case <-time.After(5 * time.Second):
		t.Fatal("an edit waited for another request's body")
	}

	if _, err := sendBody.Write([]byte(olderBody[1:])); err != nil {
		t.Fatal(err)
	}
	_ = sendBody.Close()
	assertStatus(t, <-older, http.StatusOK)
	if secret, state := saved(); secret != "rotated-secret" || state != types.ProcessDisabled {
		t.Fatalf("secret %q and state %q, want the rotated secret and %q", secret, state, types.ProcessDisabled)
	}
}

func TestOverlappingSettingsSaveKeepsNewerSecrets(t *testing.T) {
	// Keep this test serial: the injected device list is package-wide.
	s := seededServer(t, &config.SettingsUpdate{WebhookURL: "https://hooks.example.com/old-token", GraphClientSecret: "old-secret"})
	// The older save changes the input, so it waits on the device list, and
	// leaves the secrets empty to keep them. The newer save keeps the input and
	// changes only the secrets.
	older := validBaselineSettings(s.config)
	older.AudioInput = "default:CARD=listed"
	older.WebhookURL, older.GraphClientSecret = "", ""
	newer := validBaselineSettings(s.config)
	newer.WebhookURL, newer.GraphClientSecret = "https://hooks.example.com/new-token", "new-secret"
	olderBody, newerBody := mustJSON(t, older), mustJSON(t, newer)

	listing, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	listAudioDevices = func() ([]audio.Device, error) {
		close(listing)
		<-held
		return []audio.Device{{ID: older.AudioInput}}, nil
	}
	t.Cleanup(func() { listAudioDevices = audio.RefreshDevices })

	olderDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { olderDone <- postSettingsBody(t, s, olderBody) }()
	select {
	case <-listing:
	case rec := <-olderDone:
		t.Fatalf("older save answered %d without listing devices", rec.Code)
	}

	newerDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { newerDone <- postSettingsBody(t, s, newerBody) }()
	select {
	case rec := <-newerDone:
		assertStatus(t, rec, http.StatusNoContent)
	case <-time.After(5 * time.Second):
		t.Fatal("a settings save waited for another save's device list")
	}
	release()
	assertStatus(t, <-olderDone, http.StatusNoContent)
	if got := s.config.Snapshot(); got.WebhookURL != newer.WebhookURL || got.GraphClientSecret != newer.GraphClientSecret {
		t.Fatalf("webhook URL %q, Graph secret %q, want %q, %q from the newer save", got.WebhookURL, got.GraphClientSecret, newer.WebhookURL, newer.GraphClientSecret)
	}
}
