package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestWriteConfigErrorRecorderNameConflict(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	err := fmt.Errorf("%w: name: conflicts with recorder Studio", config.ErrInvalidRecorderConfig)
	(&Server{}).writeConfigError(rec, err)
	assertStatus(t, rec, http.StatusBadRequest)
	assertErrorEqual(t, rec, err.Error())
}

func TestCommittedSaveReportsSavedState(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX directory permissions as a regular user")
	}
	for _, tt := range []struct {
		name, field string
		status      int
	}{
		{"settings", "error", http.StatusInternalServerError},
		// The new key is live and /api/config never returns it.
		{"regenerate-key", "warning", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.New(filepath.Join(dir, "config.json"))
			if err := cfg.Load(); err != nil {
				t.Fatal(err)
			}
			update := validBaselineSettings(cfg)
			update.AudioInput = "test-input"
			listAudioDevice(t, update.AudioInput)
			body, err := json.Marshal(update)
			if err != nil {
				t.Fatal(err)
			}
			updates := make(chan []byte, 1)
			enc, err := encoder.New(cfg, false, filepath.Join(t.TempDir(), "encoder.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = enc.Close() })
			s := &Server{config: cfg, encoder: enc, wsClients: map[chan []byte]struct{}{updates: {}}}
			handler := s.handleAPISettings
			if tt.name == "regenerate-key" {
				handler = s.handleAPIRegenerateKey
			}
			// The rename into dir works; opening dir to sync it does not.
			if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // An unreadable test directory is the point.
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // Restore for cleanup.
			rec := runJSONHandler(t, handler, http.MethodPost, "/api/"+tt.name, string(body))
			// The committed input change restarts the stopped encoder in the background.
			for deadline := time.Now().Add(5 * time.Second); tt.name == "settings" && enc.State() == types.StateStopped; {
				if time.Now().After(deadline) {
					t.Fatal("committed input change did not restart the encoder")
				}
				time.Sleep(10 * time.Millisecond)
			}
			assertStatus(t, rec, tt.status)
			if got := rec.Result().Header.Get("X-Config-Committed"); (got == "true") != (tt.field == "error") {
				t.Fatalf("X-Config-Committed = %q, want it on the committed-save error", got)
			}
			response := decodeJSON[map[string]string](t, rec.Body.Bytes())
			if got := response["api_key"]; tt.name == "regenerate-key" && (got == "" || got != cfg.RecordingAPIKey()) {
				t.Fatalf("api_key = %q, want the live key %q", got, cfg.RecordingAPIKey())
			}
			if !strings.Contains(response[tt.field], "was saved") || !strings.Contains(response[tt.field], "restart") {
				t.Fatalf("committed save response = %s, want saved state and recovery guidance", rec.Body.String())
			}
			select {
			case msg := <-updates:
				if string(msg) != `{"type":"config_changed"}` {
					t.Fatalf("dashboard message = %s, want config_changed", msg)
				}
			default:
				t.Fatal("committed configuration did not notify dashboard clients to reload")
			}
		})
	}
}

func TestRegenerateKeyFailedSaveKeepsOldKey(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := config.New(path)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	oldKey := cfg.RecordingAPIKey()
	// A directory in place of the file makes the rename fail, so nothing commits.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Server{config: cfg}
	rec := runJSONHandler(t, s.handleAPIRegenerateKey, http.MethodPost, "/api/regenerate-key", "")
	assertStatus(t, rec, http.StatusInternalServerError)
	if got := decodeJSON[map[string]string](t, rec.Body.Bytes())["api_key"]; got != "" || cfg.RecordingAPIKey() != oldKey {
		t.Fatalf("api_key = %q, live key %q; want no key and the old key %q kept", got, cfg.RecordingAPIKey(), oldKey)
	}
}

func TestValidateRecorderLocalPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		mode    types.StorageMode
		sub     string // Path below a fresh temp dir.
		wantErr bool
	}{
		{name: "leaves the folder to the recorder", mode: types.StorageLocal, sub: "archive"},
		{name: "rejects traversal", mode: types.StorageBoth, sub: "../archive", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := t.TempDir() + "/" + tt.sub
			err := validateRecorderLocalPath(&types.Recorder{StorageMode: tt.mode, LocalPath: path})
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateRecorderLocalPath() error = %v, want error %t", err, tt.wantErr)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("validation touched the folder: %v", statErr)
			}
		})
	}
}
func TestBuildReadyResponseFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, component string
		mutate          func(*readyInputs)
	}{
		{
			name: "overdue uploads", component: "uploads",
			mutate: func(in *readyInputs) { in.uploads.Overdue = 1 },
		},
		{
			name: "failed recording", component: "uploads",
			mutate: func(in *readyInputs) { in.uploads.Failed = 1 },
		},
		{
			name: "lost recording", component: "uploads",
			mutate: func(in *readyInputs) { in.uploads.Lost = 1 },
		},
		{
			name: "low recording disk", component: "recording_storage",
			mutate: func(in *readyInputs) { in.recordingStorage[0].Low = true },
		},
		{
			name: "unavailable recording disk", component: "recording_storage",
			mutate: func(in *readyInputs) { in.recordingStorage[0].Error = "offline" },
		},
		{
			name: "stale recording disk check", component: "recording_storage",
			mutate: func(in *readyInputs) { in.recordingStorage[0].CheckedAt = time.Now().Add(-4 * time.Minute) },
		},
		{
			name: "recording disk check has not completed", component: "recording_storage",
			mutate: func(in *readyInputs) { in.recordingStorage = nil },
		},
		{
			name: "encoder stopped", component: "process",
			mutate: func(in *readyInputs) { in.encoderStatus.State = types.StateStopped },
		},
		{
			name: "input without recent confirmed audio", component: "input",
			mutate: func(in *readyInputs) { in.encoderStatus.Input = types.InputLost },
		},
		{
			name: "stream not stable", component: "streams",
			mutate: func(in *readyInputs) {
				in.streamStatuses["stream-1"] = types.ProcessStatus{State: types.ProcessRunning}
			},
		},
		{
			name: "active silence", component: "silence",
			mutate: func(in *readyInputs) { in.audioLevels.SilenceLevel = audio.SilenceLevelActive },
		},
		{
			name: "active channel imbalance", component: "channel_imbalance",
			mutate: func(in *readyInputs) { in.audioLevels.ChannelImbalanceLevel = audio.ImbalanceLevelActive },
		},
		{
			name: "recording unavailable without recorders", component: "recorders",
			mutate: func(in *readyInputs) { in.recordingAvailable, in.recorders = false, nil },
		},
		{
			name: "hourly recorder stopped", component: "recorders",
			mutate: func(in *readyInputs) {
				in.recorderStatuses["recorder-1"] = types.ProcessStatus{State: types.ProcessStopped}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			input := readyFixture()
			tt.mutate(&input)
			resp, status := buildReadyResponse(&input)
			if c := readyComponent(t, &resp, tt.component); status != http.StatusServiceUnavailable || c.Severity == types.SeverityOK {
				t.Fatalf("status=%d component=%+v, want 503 and not ok; response=%+v", status, c, resp)
			}
		})
	}
}

func TestBuildReadyResponseRequiresEveryLocalStoragePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode types.StorageMode
		add  bool
	}{
		{name: "added local recorder", mode: types.StorageLocal, add: true},
		{name: "added local and S3 recorder", mode: types.StorageBoth, add: true},
		{name: "changed local path", mode: types.StorageLocal},
		{name: "changed local and S3 path", mode: types.StorageBoth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := readyFixture()
			if _, status := buildReadyResponse(&in); status != http.StatusOK {
				t.Fatalf("initial status = %d, want 200", status)
			}
			// Keep the healthy observations from before the configuration change.
			if tt.add {
				in.recorders = append(in.recorders, types.Recorder{
					ID: "recorder-2", Enabled: true, RecordingMode: types.RecordingOnDemand,
					StorageMode: tt.mode, LocalPath: "/new-recordings",
				})
				in.recorderStatuses["recorder-2"] = types.ProcessStatus{State: types.ProcessStopped}
			} else {
				in.recorders[0].StorageMode = tt.mode
				in.recorders[0].LocalPath = "/new-recordings"
			}
			resp, status := buildReadyResponse(&in)
			if c := readyComponent(t, &resp, "recording_storage"); status != http.StatusServiceUnavailable || c.Severity == types.SeverityOK {
				t.Fatalf("unchecked path: status=%d storage=%+v, want 503 and not ready", status, c)
			}
			in.recordingStorage = append(in.recordingStorage, types.RecordingStorageStatus{
				Path: "/new-recordings", CheckedAt: time.Now(),
			})
			resp, status = buildReadyResponse(&in)
			if status != http.StatusOK {
				t.Fatalf("checked path: status=%d response=%+v, want 200", status, resp)
			}
		})
	}
}

func TestBuildReadyResponseStaysReady(t *testing.T) {
	t.Parallel()
	// addRecorder adds a second on-demand recorder.
	addRecorder := func(enabled bool, mode types.StorageMode, path string) func(*readyInputs) {
		return func(in *readyInputs) {
			in.recorders = append(in.recorders, types.Recorder{ID: "recorder-2", Enabled: enabled, RecordingMode: types.RecordingOnDemand, StorageMode: mode, LocalPath: path})
			in.recorderStatuses["recorder-2"] = types.ProcessStatus{State: types.ProcessStopped}
		}
	}
	tests := []struct {
		name   string
		mutate func(*readyInputs)
	}{
		{
			name: "stopped on-demand recorder",
			mutate: func(in *readyInputs) {
				in.recorders[0].RecordingMode = types.RecordingOnDemand
				in.recorderStatuses["recorder-1"] = types.ProcessStatus{State: types.ProcessStopped}
			},
		},
		// Storage path coverage exceptions: a second recorder that needs no new storage check.
		{name: "disabled local recorder", mutate: addRecorder(false, types.StorageLocal, "/unchecked")},
		{name: "S3 ignores local path", mutate: addRecorder(true, types.StorageS3, "/unused")},
		{name: "shared local path", mutate: addRecorder(true, types.StorageLocal, "/recordings")},
		{name: "equivalent local path", mutate: addRecorder(true, types.StorageBoth, "/recordings/./")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := readyFixture()
			tt.mutate(&in)
			resp, status := buildReadyResponse(&in)
			if status != http.StatusOK || resp.Level != types.SeverityOK {
				t.Fatalf("status = %d, want 200; response = %+v", status, resp)
			}
		})
	}
}

func TestReadinessLabelsTheStation(t *testing.T) {
	t.Parallel()
	push := func(st types.ProcessStatus) func(*readyInputs) {
		return func(in *readyInputs) {
			in.streams = append(in.streams, types.Stream{ID: "stream-2", Enabled: true})
			in.streamStatuses["stream-2"] = st
		}
	}
	listener := func(st types.ProcessStatus) func(*readyInputs) {
		return func(in *readyInputs) {
			in.streams = []types.Stream{{ID: "listener", Enabled: true, Mode: types.StreamModeListener}}
			in.streamStatuses = map[string]types.ProcessStatus{"listener": st}
		}
	}
	down := types.ProcessStatus{State: types.ProcessError}
	tests := []struct {
		name   string
		mutate func(*readyInputs)
		level  types.Severity
		label  string
	}{
		{"healthy", func(*readyInputs) {}, types.SeverityOK, "On air"},
		{"no streams", func(in *readyInputs) { in.streams = nil }, types.SeverityOK, "Running"},
		{"one of two pushes down", push(down), types.SeverityWarning, "1 of 2 streams down"},
		{"every push down", func(in *readyInputs) {
			in.streamStatuses["stream-1"] = down
			in.streams = append(in.streams, types.Stream{ID: "listener", Enabled: true, Mode: types.StreamModeListener})
			in.streamStatuses["listener"] = types.ProcessStatus{State: types.ProcessRunning, EncoderRunning: true}
		}, types.SeverityCritical, "Off air"},
		{"push recovering with a retry count", push(types.ProcessStatus{State: types.ProcessRunning, RetryCount: 1}), types.SeverityPending, "Connecting 1 of 2 streams"},
		{"recovered listener keeps its retry count", listener(types.ProcessStatus{State: types.ProcessRunning, EncoderRunning: true, RetryCount: 1}), types.SeverityOK, "On air"},
		{"listener encoder failing", listener(types.ProcessStatus{State: types.ProcessRunning, Error: "encoder exited"}), types.SeverityCritical, "Off air"},
		{"on-demand recorder without a status", func(in *readyInputs) {
			in.recorders[0].RecordingMode = types.RecordingOnDemand
			delete(in.recorderStatuses, "recorder-1")
		}, types.SeverityPending, "1 of 1 recorders not running"},
		{"recorder running with an error", func(in *readyInputs) {
			in.recorderStatuses["recorder-1"] = types.ProcessStatus{State: types.ProcessRunning, Error: "cannot sync recording to disk"}
		}, types.SeverityWarning, "1 of 1 recorders failing"},
		{"waiting for audio with a lost upload", func(in *readyInputs) {
			in.encoderStatus.Input = types.InputWaiting
			in.uploads.Lost = 1
		}, types.SeverityWarning, "Waiting for steady audio"},
		{"input lost while starting", func(in *readyInputs) {
			in.audioInput = "default"
			in.encoderStatus = types.EncoderStatus{State: types.StateStarting, Input: types.InputLost}
		}, types.SeverityCritical, "Off air"},
		{"clean stop", func(in *readyInputs) {
			in.audioInput = "default"
			in.encoderStatus = types.EncoderStatus{State: types.StateStopped, Input: types.InputOff}
		}, types.SeverityPending, "Encoder stopped"},
		{"no input selected", func(in *readyInputs) {
			in.encoderStatus = types.EncoderStatus{State: types.StateStopped, Input: types.InputOff}
		}, types.SeverityPending, "No input selected"},
		{"silence", func(in *readyInputs) { in.audioLevels.SilenceLevel = audio.SilenceLevelActive }, types.SeverityCritical, "Silence on input"},
		{"silence while a push connects", func(in *readyInputs) {
			in.audioLevels.SilenceLevel = audio.SilenceLevelActive
			in.streamStatuses["stream-1"] = types.ProcessStatus{State: types.ProcessRunning}
		}, types.SeverityCritical, "2 problems"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := readyFixture()
			tt.mutate(&in)
			resp, status := buildReadyResponse(&in)
			wantStatus := http.StatusServiceUnavailable
			if tt.level == types.SeverityOK {
				wantStatus = http.StatusOK
			}
			if status != wantStatus || resp.Level != tt.level || resp.Label != tt.label {
				t.Fatalf("got %d %s %q, want %d %s %q; response = %+v", status, resp.Level, resp.Label, wantStatus, tt.level, tt.label, resp)
			}
		})
	}
}

func readyComponent(t *testing.T, resp *types.Readiness, name string) types.ReadyComponent {
	t.Helper()
	for _, c := range resp.Components {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no component %q in %+v", name, resp)
	return types.ReadyComponent{}
}

func TestHandleAPIEventsDecoratesClassificationAndKeepsPagination(t *testing.T) {
	t.Parallel()

	logPath := filepath.Join(t.TempDir(), "encoder.jsonl")
	writeAPIEvents(t, logPath, []eventlog.Event{
		{
			Timestamp: time.Date(2026, 6, 21, 10, 0, 0, 0, time.UTC),
			Type:      eventlog.StreamStarted,
			Message:   "Connecting to srt://example",
		},
		{
			Timestamp: time.Date(2026, 6, 21, 10, 1, 0, 0, time.UTC),
			Type:      eventlog.UploadFailed,
			Details: map[string]any{
				"error": "s3 unavailable",
			},
		},
		{
			Timestamp: time.Date(2026, 6, 21, 10, 2, 0, 0, time.UTC),
			Type:      eventlog.UploadCompleted,
			Details: map[string]any{
				"filename": "hourly.mp3",
				"codec":    "mp3",
			},
		},
	})

	server := freshServer(t)
	rec := runJSONHandler(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			server.handleAPIEventsFromPath(w, r, logPath)
		},
		http.MethodGet,
		"/api/events?limit=1&type=recorder",
		"",
	)
	assertStatus(t, rec, http.StatusOK)
	firstPage := decodeJSON[eventsResponseForTest](t, rec.Body.Bytes())
	if !firstPage.HasMore {
		t.Fatal("has_more = false, want true")
	}
	if len(firstPage.Events) != 1 {
		t.Fatalf("len(events) = %d, want 1", len(firstPage.Events))
	}
	assertEventView(
		t,
		&firstPage.Events[0],
		eventlog.UploadCompleted,
		eventlog.SeveritySuccess,
		eventlog.CategoryRecorder,
		eventlog.ReasonRoutine,
		"Uploaded",
		"hourly.mp3 - MP3",
	)
	if firstPage.Groups.RoutineCount != 1 {
		t.Fatalf("routine count = %d, want 1", firstPage.Groups.RoutineCount)
	}

	// Grouping uses only the returned window; offset pagination can split incidents.
	rec = runJSONHandler(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			server.handleAPIEventsFromPath(w, r, logPath)
		},
		http.MethodGet,
		"/api/events?limit=1&offset=1&type=recorder",
		"",
	)
	assertStatus(t, rec, http.StatusOK)
	secondPage := decodeJSON[eventsResponseForTest](t, rec.Body.Bytes())
	if secondPage.HasMore {
		t.Fatal("has_more = true, want false")
	}
	if len(secondPage.Events) != 1 {
		t.Fatalf("len(events) = %d, want 1", len(secondPage.Events))
	}
	assertEventView(
		t,
		&secondPage.Events[0],
		eventlog.UploadFailed,
		eventlog.SeverityError,
		eventlog.CategoryRecorder,
		eventlog.ReasonProblem,
		"Upload Failed",
		"s3 unavailable",
	)
	if len(secondPage.Groups.Attention) != 1 {
		t.Fatalf("attention groups = %d, want 1", len(secondPage.Groups.Attention))
	}
}

func TestHandleAPIEventsStopsIncidentsForRemovedStreams(t *testing.T) {
	t.Parallel()

	server := freshServer(t)
	kept := &types.Stream{Host: "kept.example", Port: 9000, Codec: types.CodecMP3}
	if err := server.config.AddStream(kept); err != nil {
		t.Fatalf("AddStream() error = %v", err)
	}

	logPath := filepath.Join(t.TempDir(), "encoder.jsonl")
	base := time.Date(2026, 6, 21, 10, 0, 0, 0, time.UTC)
	writeAPIEvents(t, logPath, []eventlog.Event{
		{
			Timestamp: base,
			Type:      eventlog.StreamError,
			StreamID:  "stream-deleted",
			Details:   map[string]any{"stream_name": "deleted.example:9000", "error": "Connection refused"},
		},
		{
			Timestamp: base.Add(time.Second),
			Type:      eventlog.StreamError,
			StreamID:  kept.ID,
			Details:   map[string]any{"stream_name": "kept.example:9000", "error": "Connection refused"},
		},
	})

	rec := runJSONHandler(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			server.handleAPIEventsFromPath(w, r, logPath)
		},
		http.MethodGet,
		"/api/events",
		"",
	)
	assertStatus(t, rec, http.StatusOK)
	groups := decodeJSON[eventsResponseForTest](t, rec.Body.Bytes()).Groups

	if len(groups.Attention) != 1 || groups.Attention[0].Events[0].StreamID != kept.ID {
		t.Fatalf("attention = %+v, want only the configured stream", groups.Attention)
	}
	if len(groups.Resolved) != 1 || groups.Resolved[0].Events[0].StreamID != "stream-deleted" {
		t.Fatalf("resolved = %+v, want the deleted stream", groups.Resolved)
	}
	if got := groups.Resolved[0].StatusText; got != "Stopped" {
		t.Fatalf("deleted stream status = %q, want Stopped", got)
	}
}

func TestHandleAPIEventsReadFailureReturnsError(t *testing.T) {
	t.Parallel()

	logPath := t.TempDir()
	server := freshServer(t)
	rec := runJSONHandler(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			server.handleAPIEventsFromPath(w, r, logPath)
		},
		http.MethodGet,
		"/api/events",
		"",
	)

	assertStatus(t, rec, http.StatusInternalServerError)
	assertErrorEqual(t, rec, "Could not read event history")
}

func readyFixture() readyInputs {
	return readyInputs{
		recordingAvailable: true,
		encoderStatus: types.EncoderStatus{
			State: types.StateRunning,
			Input: types.InputReady,
		},
		streams: []types.Stream{
			{
				ID:      "stream-1",
				Enabled: true,
			},
		},
		streamStatuses: map[string]types.ProcessStatus{
			"stream-1": {
				State:  types.ProcessRunning,
				Stable: true,
			},
		},
		recorders: []types.Recorder{
			{
				ID:            "recorder-1",
				Enabled:       true,
				RecordingMode: types.RecordingHourly,
				StorageMode:   types.StorageLocal,
				LocalPath:     "/recordings",
			},
		},
		recorderStatuses: map[string]types.ProcessStatus{
			"recorder-1": {
				State: types.ProcessRunning,
			},
		},
		audioLevels:      audio.AudioLevels{},
		uploads:          recording.UploadBacklog{Pending: 2}, // Waiting for an upload is healthy.
		recordingStorage: []types.RecordingStorageStatus{{Path: "/recordings", CheckedAt: time.Now()}},
	}
}

type eventViewForTest struct {
	Type     eventlog.EventType `json:"type"`
	Severity eventlog.Severity  `json:"severity"`
	Category eventlog.Category  `json:"category"`
	Reason   eventlog.Reason    `json:"reason"`
	Label    string             `json:"label"`
	Detail   string             `json:"detail"`
}

type eventsResponseForTest struct {
	Events  []eventViewForTest   `json:"events"`
	Groups  eventlog.EventGroups `json:"groups"`
	HasMore bool                 `json:"has_more"`
}

func writeAPIEvents(t *testing.T, path string, events []eventlog.Event) {
	t.Helper()
	//nolint:gosec // Test path is under t.TempDir.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	enc := json.NewEncoder(file)
	for i := range events {
		if err := enc.Encode(&events[i]); err != nil {
			_ = file.Close()
			t.Fatalf("encode event: %v", err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close log: %v", err)
	}
}

func assertEventView(
	t *testing.T,
	got *eventViewForTest,
	wantType eventlog.EventType,
	wantSeverity eventlog.Severity,
	wantCategory eventlog.Category,
	wantReason eventlog.Reason,
	wantLabel string,
	wantDetail string,
) {
	t.Helper()
	if got.Type != wantType {
		t.Fatalf("type = %q, want %q", got.Type, wantType)
	}
	if got.Severity != wantSeverity {
		t.Fatalf("severity = %q, want %q", got.Severity, wantSeverity)
	}
	if got.Category != wantCategory {
		t.Fatalf("category = %q, want %q", got.Category, wantCategory)
	}
	if got.Reason != wantReason {
		t.Fatalf("reason = %q, want %q", got.Reason, wantReason)
	}
	if got.Label != wantLabel {
		t.Fatalf("label = %q, want %q", got.Label, wantLabel)
	}
	if got.Detail != wantDetail {
		t.Fatalf("detail = %q, want %q", got.Detail, wantDetail)
	}
}

func healthFixture() healthInputs {
	return healthInputs{encoderStatus: types.EncoderStatus{State: types.StateRunning}}
}

func TestBuildHealthResponse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mutate     func(*healthInputs)
		wantStatus int
		wantText   string
		wantAudio  bool // SilenceDetected and ChannelImbalanceDetected
	}{
		{
			name: "audio conditions stay informational",
			mutate: func(in *healthInputs) {
				in.audioLevels.SilenceLevel = audio.SilenceLevelActive
				in.audioLevels.ChannelImbalanceLevel = audio.ImbalanceLevelActive
			},
			wantStatus: http.StatusOK, wantText: "healthy", wantAudio: true,
		},
		{name: "encoder not running", mutate: func(in *healthInputs) { in.encoderStatus.State = types.StateStopped }, wantStatus: http.StatusServiceUnavailable, wantText: "unhealthy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := healthFixture()
			tt.mutate(&in)
			resp, status := buildHealthResponse(&in)
			if status != tt.wantStatus || resp.Status != tt.wantText || resp.SilenceDetected != tt.wantAudio || resp.ChannelImbalanceDetected != tt.wantAudio {
				t.Fatalf("buildHealthResponse() = (%+v, %d), want %d/%q, audio flags %t", resp, status, tt.wantStatus, tt.wantText, tt.wantAudio)
			}
		})
	}
}

func freshServer(t *testing.T) *Server {
	t.Helper()
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	if err := cfg.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return &Server{config: cfg}
}
func decodeError(t *testing.T, body []byte) string {
	t.Helper()
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("response JSON = %q, error = %v", string(body), err)
	}
	return payload["error"]
}
func assertNotContains(t *testing.T, body []byte, forbidden ...string) {
	t.Helper()
	text := string(body)
	for _, s := range forbidden {
		if strings.Contains(text, s) {
			t.Fatalf("response body leaks %q: %s", s, text)
		}
	}
}
func assertContains(t *testing.T, body []byte, want ...string) {
	t.Helper()
	text := string(body)
	for _, s := range want {
		if !strings.Contains(text, s) {
			t.Fatalf("response body = %s, want to contain %q", text, s)
		}
	}
}
func runJSONHandler(
	t *testing.T,
	handler func(http.ResponseWriter, *http.Request),
	method, path, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}
func assertStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, want, rec.Body.String())
	}
}
func assertErrorEqual(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := decodeError(t, rec.Body.Bytes()); got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}
func assertErrorContains(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := decodeError(t, rec.Body.Bytes()); !strings.Contains(got, want) {
		t.Fatalf("error = %q, want substring %q", got, want)
	}
}
func decodeJSON[T any](t *testing.T, body []byte) T {
	t.Helper()
	var got T
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("response JSON = %q, error = %v", string(body), err)
	}
	return got
}
func TestNotificationTestEndpointPreflights(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		path      string
		body      string
		wantError string
		call      func(*Server, http.ResponseWriter, *http.Request)
	}{
		{
			name:      "webhook empty url",
			path:      "/api/notifications/test/webhook",
			body:      `{}`,
			wantError: "No webhook URL configured",
			call:      (*Server).handleAPITestWebhook,
		},
		{
			name:      "webhook url without host",
			path:      "/api/notifications/test/webhook",
			body:      `{"webhook_url":"http://:8080/silence"}`,
			wantError: "Webhook URL is invalid",
			call:      (*Server).handleAPITestWebhook,
		},
		{
			name:      "email missing secret",
			path:      "/api/notifications/test/email",
			body:      `{"graph_tenant_id":"tenant","graph_client_id":"client"}`,
			wantError: "Email not fully configured",
			call:      (*Server).handleAPITestEmail,
		},
		{
			name:      "zabbix out-of-range port",
			path:      "/api/notifications/test/zabbix",
			body:      `{"zabbix_server":"zabbix.example.com","zabbix_port":70000,"zabbix_host":"encoder-01","zabbix_silence_key":"silence"}`,
			wantError: "Zabbix port must be between 1 and 65535",
			call:      (*Server).handleAPITestZabbix,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := freshServer(t)
			rec := runJSONHandler(t, func(w http.ResponseWriter, r *http.Request) {
				tt.call(s, w, r)
			}, http.MethodPost, tt.path, tt.body)
			assertStatus(t, rec, http.StatusBadRequest)
			assertErrorEqual(t, rec, tt.wantError)
		})
	}
}

func TestHandleTestS3Preflight(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantErr    string
	}{
		{
			name:       "missing bucket reported first",
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "s3_bucket is required",
		},
		{
			name:       "bucket set, access key missing",
			body:       `{"s3_bucket": "b"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "s3_access_key_id is required",
		},
		{
			name:       "bucket+access set, secret missing",
			body:       `{"s3_bucket": "b", "s3_access_key_id": "k"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "s3_secret_access_key is required",
		},
		{
			name:       "missing fallback recorder",
			body:       `{"recorder_id":"recorder-missing","s3_bucket":"b","s3_access_key_id":"k"}`,
			wantStatus: http.StatusNotFound,
			wantErr:    "Recorder not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := freshServer(t)
			rec := runJSONHandler(t, s.handleTestS3, http.MethodPost, "/api/recorders/test-s3", tt.body)
			assertStatus(t, rec, tt.wantStatus)
			assertErrorEqual(t, rec, tt.wantErr)
		})
	}
}
func TestResolveS3TestSecret(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	tests := []struct {
		name      string
		req       S3TestRequest
		want      string
		wantFound bool
	}{
		{
			name: "request secret wins",
			req: S3TestRequest{
				RecorderID: fixture.recorderID,
				SecretKey:  "typed-secret",
			},
			want:      "typed-secret",
			wantFound: true,
		},
		{
			name: "empty secret falls back to saved recorder secret",
			req: S3TestRequest{
				RecorderID: fixture.recorderID,
			},
			want:      fixture.s3Secret,
			wantFound: true,
		},
		{
			name:      "empty secret without recorder remains empty",
			req:       S3TestRequest{},
			want:      "",
			wantFound: true,
		},
		{
			name: "missing fallback recorder reports not found",
			req: S3TestRequest{
				RecorderID: "recorder-missing",
			},
			want:      "",
			wantFound: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := fixture.server.resolveS3TestSecret(&tt.req)
			if found != tt.wantFound {
				t.Fatalf("found = %v, want %v", found, tt.wantFound)
			}
			if got != tt.want {
				t.Fatalf("secret = %q, want %q", got, tt.want)
			}
		})
	}
}

// seededServer applies an update with valid defaults for unrelated required settings.
func seededServer(t *testing.T, upd *config.SettingsUpdate) *Server {
	t.Helper()
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	if err := cfg.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if upd.SilenceThreshold == 0 {
		upd.SilenceThreshold = -40
	}
	if upd.SilenceDurationMs == 0 {
		upd.SilenceDurationMs = 15000
	}
	if upd.SilenceRecoveryMs == 0 {
		upd.SilenceRecoveryMs = 5000
	}
	if upd.PeakHoldMs == 0 {
		upd.PeakHoldMs = 1500
	}
	if upd.ChannelImbalanceThreshold == 0 {
		upd.ChannelImbalanceThreshold = 12
	}
	if upd.ChannelImbalanceDurationMs == 0 {
		upd.ChannelImbalanceDurationMs = 15000
	}
	if upd.ChannelImbalanceRecoveryMs == 0 {
		upd.ChannelImbalanceRecoveryMs = 5000
	}
	if _, err := cfg.ApplySettings(upd, true); err != nil {
		t.Fatalf("ApplySettings() error = %v", err)
	}
	return &Server{config: cfg, encoder: &encoder.Encoder{}}
}

// seededGraphSettings returns a saved Graph config that reaches runtime validation.
func seededGraphSettings() *config.SettingsUpdate {
	return &config.SettingsUpdate{
		GraphTenantID:     "tenant-not-a-guid",
		GraphClientID:     "client-not-a-guid",
		GraphClientSecret: "saved-secret",
		GraphFromAddress:  "from@example.com",
		GraphRecipients:   "to@example.com",
	}
}

// seededZabbixSettings returns a complete saved Zabbix config for preservation tests.
func seededZabbixSettings() *config.SettingsUpdate {
	return &config.SettingsUpdate{
		ZabbixServer:     "zabbix.example.com",
		ZabbixPort:       10051,
		ZabbixHost:       "encoder-01",
		ZabbixSilenceKey: "silence",
	}
}

// seededZabbixImbalanceSettings returns a complete saved Zabbix config with only the imbalance key.
func seededZabbixImbalanceSettings() *config.SettingsUpdate {
	return &config.SettingsUpdate{
		ZabbixServer:       "zabbix.example.com",
		ZabbixPort:         10051,
		ZabbixHost:         "encoder-01",
		ZabbixImbalanceKey: "imbalance",
	}
}

type sensitiveFixture struct {
	server          *Server
	streamID        string
	recorderID      string
	streamPassword  string
	s3Secret        string
	webhookURL      string
	recordingAPIKey string
}

func seededSensitiveServer(t *testing.T) sensitiveFixture {
	t.Helper()
	s := freshServer(t)
	fixture := sensitiveFixture{ //nolint:gosec // G101: Intentional secret-shaped test fixture values verify redaction.
		server:          s,
		streamPassword:  "srt-secret-269",
		s3Secret:        "s3-secret-269",
		webhookURL:      "https://hooks.example.com/services/token-269",
		recordingAPIKey: "recording-key-269",
	}
	upd := validBaselineSettings(s.config)
	upd.WebhookURL = fixture.webhookURL
	if _, err := s.config.ApplySettings(upd, true); err != nil {
		t.Fatalf("ApplySettings() error = %v", err)
	}
	if err := s.config.SetRecordingAPIKey(fixture.recordingAPIKey); err != nil {
		t.Fatalf("SetRecordingAPIKey() error = %v", err)
	}
	stream := &types.Stream{
		Host:     "stream.example.com",
		Port:     9000,
		Password: fixture.streamPassword,
		StreamID: "studio",
		Codec:    types.CodecMP3,
		Bitrate:  128,
	}
	if err := s.config.AddStream(stream); err != nil {
		t.Fatalf("AddStream() error = %v", err)
	}
	fixture.streamID = stream.ID
	recorder := &types.Recorder{
		Name:              "S3 Recorder",
		Codec:             types.CodecMP3,
		Bitrate:           128,
		RecordingMode:     types.RecordingHourly,
		StorageMode:       types.StorageS3,
		S3Bucket:          "recordings",
		S3AccessKeyID:     "access-key-269",
		S3SecretAccessKey: fixture.s3Secret,
	}
	if err := s.config.AddRecorder(recorder); err != nil {
		t.Fatalf("AddRecorder() error = %v", err)
	}
	fixture.recorderID = recorder.ID
	return fixture
}

// GET /api/config reports whether stored secrets exist, never their values (#282).
func TestHandleAPIConfigReportsRecordingAPIKeyPresence(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	unconfigured := freshServer(t)
	for _, tt := range []struct {
		name string
		s    *Server
		want bool
	}{
		{name: "configured", s: fixture.server, want: true},
		{name: "unconfigured", s: unconfigured, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.s.encoder = &encoder.Encoder{}
			rec := runJSONHandler(t, tt.s.handleAPIConfig, http.MethodGet, "/api/config", "")
			assertStatus(t, rec, http.StatusOK)
			assertNotContains(t, rec.Body.Bytes(), fixture.recordingAPIKey, fixture.webhookURL)
			if got := decodeJSON[types.APIConfigResponse](t, rec.Body.Bytes()).RecordingHasAPIKey; got != tt.want {
				t.Fatalf("recording_has_api_key = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestSettingsRoundTripThroughAPIEveryField(t *testing.T) {
	// Keep this test serial: the injected device list is package-wide.
	listAudioDevice(t, validAPISettingsString("AudioInput"))
	configPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.New(configPath)
	if err := cfg.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	s := &Server{config: cfg, encoder: &encoder.Encoder{}}
	var update *config.SettingsUpdate
	for pass := range 3 {
		update = populatedAPISettingsUpdate(t, pass)
		body, err := json.Marshal(update)
		if err != nil {
			t.Fatalf("marshal SettingsUpdate: %v", err)
		}
		postRec := postSettingsBody(t, s, string(body))
		assertStatus(t, postRec, http.StatusNoContent)
		reloaded := config.New(configPath)
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reload config: %v", err)
		}
		snapshot := reloaded.Snapshot()
		assertSettingsPersisted(t, reflect.ValueOf(update).Elem(), reflect.ValueOf(snapshot), "SettingsUpdate")
		detector := reflect.ValueOf(reloaded.DetectorSettings())
		for i := range detector.NumField() {
			name := detector.Type().Field(i).Name
			if got, want := detector.Field(i).Interface(), reflect.ValueOf(update).Elem().FieldByName(name).Interface(); got != want {
				t.Fatalf("DetectorSettings().%s = %v, want %v", name, got, want)
			}
		}

		getRec := runJSONHandler(t, s.handleAPIConfig, http.MethodGet, "/api/config", "")
		assertStatus(t, getRec, http.StatusOK)
		assertNotContains(t, getRec.Body.Bytes(),
			update.WebhookURL,
			update.GraphClientSecret,
			`"webhook_url"`,
			`"graph_client_secret"`,
		)
		assertContains(t, getRec.Body.Bytes(),
			`"webhook_has_url":true`,
			`"graph_has_secret":true`,
		)
		response := decodeJSON[types.APIConfigResponse](t, getRec.Body.Bytes())
		assertAPISettingsReturned(t, reflect.ValueOf(update).Elem(), reflect.ValueOf(response), "SettingsUpdate")
	}

	savedWebhookURL, savedGraphSecret := update.WebhookURL, update.GraphClientSecret
	update.WebhookURL, update.GraphClientSecret = "", ""
	for clear := range 2 {
		update.ClearWebhookURL, update.ClearGraphClientSecret = clear == 1, clear == 1
		body, err := json.Marshal(update)
		if err != nil {
			t.Fatalf("marshal hidden settings update: %v", err)
		}
		assertStatus(t, postSettingsBody(t, s, string(body)), http.StatusNoContent)
		wantWebhookURL, wantGraphSecret := savedWebhookURL, savedGraphSecret
		if clear == 1 {
			wantWebhookURL, wantGraphSecret = "", ""
		}
		reloaded := config.New(configPath)
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reload hidden settings: %v", err)
		}
		snapshot := reloaded.Snapshot()
		if snapshot.WebhookURL != wantWebhookURL || snapshot.GraphClientSecret != wantGraphSecret {
			t.Fatalf("hidden settings after clear=%t = (%q, %q), want (%q, %q)", clear == 1, snapshot.WebhookURL, snapshot.GraphClientSecret, wantWebhookURL, wantGraphSecret)
		}
		response := decodeJSON[types.APIConfigResponse](t, runJSONHandler(t, s.handleAPIConfig, http.MethodGet, "/api/config", "").Body.Bytes())
		if response.WebhookHasURL != (clear == 0) || response.GraphHasSecret != (clear == 0) {
			t.Fatalf("hidden-setting indicators after clear=%t = (%t, %t)", clear == 1, response.WebhookHasURL, response.GraphHasSecret)
		}
	}
}

func populatedAPISettingsUpdate(t *testing.T, pass int) *config.SettingsUpdate {
	t.Helper()
	value := reflect.New(reflect.TypeFor[config.SettingsUpdate]()).Elem()
	populateAPISettingsValue(t, value, "SettingsUpdate", pass, new(int))
	return value.Addr().Interface().(*config.SettingsUpdate)
}

func populateAPISettingsValue(t *testing.T, value reflect.Value, path string, pass int, flags *int) {
	t.Helper()
	valueType := value.Type()
	for i := range value.NumField() {
		field := value.Field(i)
		fieldInfo := valueType.Field(i)
		fieldPath := path + "." + fieldInfo.Name
		// Clear flags are control inputs and must not alter a fully populated fixture.
		if strings.HasPrefix(fieldInfo.Name, "Clear") {
			if field.Kind() != reflect.Bool {
				t.Fatalf("%s has kind %s, want bool for a clear flag", fieldPath, field.Kind())
			}
			field.SetBool(false)
			continue
		}

		switch field.Kind() {
		case reflect.Struct:
			populateAPISettingsValue(t, field, fieldPath, pass, flags)
		case reflect.Bool:
			*flags++
			field.SetBool(validAPISettingsBool(fieldPath, *flags, pass))
		case reflect.String:
			field.SetString(validAPISettingsString(fieldInfo.Name))
		case reflect.Int, reflect.Int64:
			field.SetInt(validAPISettingsInt(fieldInfo.Name))
		case reflect.Float64:
			field.SetFloat(validAPISettingsFloat(t, fieldInfo.Name, fieldPath))
		default:
			t.Fatalf("%s has unhandled kind %s; add a valid value generator", fieldPath, field.Kind())
		}
	}
}

// validAPISettingsBool gives every flag both values in passes 0 and 1 and
// alternates neighbouring flags in pass 2, so swapping any two Zabbix flags fails.
func validAPISettingsBool(fieldPath string, n, pass int) bool {
	if pass == 2 {
		return n%2 == 1
	}
	return (len(fieldPath)%2 == 1) != (pass == 1)
}

func validAPISettingsString(fieldName string) string {
	switch fieldName {
	case "WebhookURL":
		return "https://hooks.example.com/api-settings-token"
	case "GraphFromAddress":
		return "sender@example.com"
	case "GraphRecipients":
		return "first@example.com,second@example.com"
	case "GraphTenantID":
		return "11111111-1111-1111-1111-111111111111"
	case "GraphClientID":
		return "22222222-2222-2222-2222-222222222222"
	default:
		return "value-" + strings.ToLower(fieldName)
	}
}

func validAPISettingsInt(fieldName string) int64 {
	switch fieldName {
	case "SilenceDurationMs":
		return 11001
	case "SilenceRecoveryMs":
		return 12002
	case "PeakHoldMs":
		return 1303
	case "ChannelImbalanceDurationMs":
		return 14004
	case "ChannelImbalanceRecoveryMs":
		return 15005
	case "ZabbixPort":
		return 10051
	case "RecordingMaxDurationMinutes":
		return 121
	case "SilenceDumpRetentionDays":
		return 8
	default:
		panic("missing integer fixture for " + fieldName)
	}
}

func validAPISettingsFloat(t *testing.T, fieldName, fieldPath string) float64 {
	t.Helper()
	switch fieldName {
	case "SilenceThreshold":
		return -42
	case "ChannelImbalanceThreshold":
		return 17
	default:
		t.Fatalf("%s needs a valid float64 generator", fieldPath)
		return 0
	}
}

func assertSettingsPersisted(t *testing.T, update, snapshot reflect.Value, path string) {
	t.Helper()
	for i := range update.NumField() {
		fieldInfo := update.Type().Field(i)
		fieldPath := path + "." + fieldInfo.Name
		want := update.Field(i)
		if strings.HasPrefix(fieldInfo.Name, "Clear") {
			continue
		}
		got := snapshot.FieldByName(fieldInfo.Name)
		if !got.IsValid() {
			t.Fatalf("%s has no matching Snapshot field", fieldPath)
		}
		if fieldInfo.Name == "ZabbixEvents" {
			// Zabbix has no AudioDump event; every other flag keeps its field name.
			expected := reflect.New(got.Type()).Elem()
			for j := range want.NumField() {
				expected.FieldByName(want.Type().Field(j).Name).Set(want.Field(j))
			}
			want = expected
		}
		if want.Kind() == reflect.Struct && want.Type() == got.Type() {
			assertSettingsPersisted(t, want, got, fieldPath)
			continue
		}
		if !reflect.DeepEqual(want.Interface(), got.Interface()) {
			t.Errorf("%s after reload = %v, want %v", fieldPath, got.Interface(), want.Interface())
		}
	}
}

func assertAPISettingsReturned(t *testing.T, update, response reflect.Value, path string) {
	t.Helper()
	updateType := update.Type()
	for i := range update.NumField() {
		fieldInfo := updateType.Field(i)
		fieldPath := path + "." + fieldInfo.Name
		want := update.Field(i)
		if strings.HasPrefix(fieldInfo.Name, "Clear") {
			if want.Bool() {
				t.Fatalf("%s = true, clear flags must remain false in the round-trip fixture", fieldPath)
			}
			continue
		}

		var got reflect.Value
		switch fieldInfo.Name {
		case "WebhookURL":
			got = response.FieldByName("WebhookHasURL")
			want = reflect.ValueOf(want.String() != "")
		case "GraphClientSecret":
			got = response.FieldByName("GraphHasSecret")
			want = reflect.ValueOf(want.String() != "")
		case "SilenceDumpEnabled":
			got = response.FieldByName("SilenceDump").FieldByName("Enabled")
		case "SilenceDumpRetentionDays":
			got = response.FieldByName("SilenceDump").FieldByName("RetentionDays")
		default:
			got = response.FieldByName(fieldInfo.Name)
		}
		if !got.IsValid() {
			t.Fatalf("%s has no matching API config field; expose it or update this test", fieldPath)
		}
		if want.Kind() == reflect.Struct {
			assertAPISettingsReturned(t, want, got, fieldPath)
			continue
		}
		if !reflect.DeepEqual(want.Interface(), got.Interface()) {
			t.Errorf("%s from GET /api/config = %v, want %v", fieldPath, got.Interface(), want.Interface())
		}
	}
}

func TestHandleStreamEndpointsRedactPassword(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	for _, tt := range []struct {
		name string
		run  func(http.ResponseWriter, *http.Request)
		req  *http.Request
	}{
		{
			name: "list",
			run:  fixture.server.handleListStreams,
			req:  httptest.NewRequest(http.MethodGet, "/api/streams", http.NoBody),
		},
		{
			name: "get",
			run:  fixture.server.handleGetStream,
			req: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/streams/"+fixture.streamID, http.NoBody)
				req.SetPathValue("id", fixture.streamID)
				return req
			}(),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tt.run(rec, tt.req)
			assertStatus(t, rec, http.StatusOK)
			assertNotContains(t, rec.Body.Bytes(), fixture.streamPassword, `"password":"`)
			assertContains(t, rec.Body.Bytes(), `"has_password":true`)
		})
	}
}
func TestHandleCreateStreamListenerDefaults(t *testing.T) {
	// Keep this test serial: it swaps the process-wide log output.
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	s := freshServer(t)
	s.encoder = &encoder.Encoder{}
	rec := runJSONHandler(t, s.handleCreateStream, http.MethodPost, "/api/streams", `{
		"mode": "listener",
		"host": "",
		"port": 9000
	}`)
	log.SetOutput(previous)
	assertStatus(t, rec, http.StatusCreated)
	// An encoder that is not running starts the stream on its next run, not now.
	if strings.Contains(logs.String(), "failed to start new stream") {
		t.Fatalf("adding a stream to an encoder that is not running tried to start it: %s", logs.String())
	}
	resp := decodeJSON[types.StreamResponse](t, rec.Body.Bytes())
	if resp.Mode != types.StreamModeListener {
		t.Fatalf("mode = %q, want listener", resp.Mode)
	}
	if resp.Host != types.DefaultListenerBindHost {
		t.Fatalf("host = %q, want %q", resp.Host, types.DefaultListenerBindHost)
	}
	if resp.Codec != types.CodecOpus {
		t.Fatalf("codec = %q, want opus", resp.Codec)
	}
	if resp.StreamID != "" {
		t.Fatalf("stream_id = %q, want empty for listener", resp.StreamID)
	}
}
func TestHandleRecorderEndpointsRedactS3Secret(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	for _, tt := range []struct {
		name string
		run  func(http.ResponseWriter, *http.Request)
		req  *http.Request
	}{
		{
			name: "list",
			run:  fixture.server.handleListRecorders,
			req:  httptest.NewRequest(http.MethodGet, "/api/recorders", http.NoBody),
		},
		{
			name: "get",
			run:  fixture.server.handleGetRecorder,
			req: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/api/recorders/"+fixture.recorderID, http.NoBody)
				req.SetPathValue("id", fixture.recorderID)
				return req
			}(),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tt.run(rec, tt.req)
			assertStatus(t, rec, http.StatusOK)
			assertNotContains(t, rec.Body.Bytes(), fixture.s3Secret, `"s3_secret_access_key":"`)
			assertContains(t, rec.Body.Bytes(), `"has_s3_secret":true`)
		})
	}
}
func streamUpdateBody(t *testing.T, password string, clearPassword bool) string {
	t.Helper()
	req := StreamRequest{
		Enabled:       true,
		Host:          "stream.example.com",
		Port:          9000,
		Password:      password,
		ClearPassword: clearPassword,
		StreamID:      "studio",
		Codec:         types.CodecMP3,
		Bitrate:       128,
	}
	body, err := json.Marshal(req) //nolint:gosec // G117: Test marshals the SRT password field.
	if err != nil {
		t.Fatalf("marshal StreamRequest: %v", err)
	}
	return string(body)
}
func putStream(t *testing.T, s *Server, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/streams/"+id, bytes.NewBufferString(body))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.handleUpdateStream(rec, req)
	return rec
}
func putRecorder(t *testing.T, s *Server, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/recorders/"+id, bytes.NewBufferString(body))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.handleUpdateRecorder(rec, req)
	return rec
}
func TestHandleUpdateStreamPasswordKeepReplaceClear(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		password    string
		clear       bool
		wantSecret  string
		wantHasFlag string
	}{
		{ //nolint:gosec // G101: Test fixture, not a real credential.
			name:        "keep when empty",
			wantSecret:  "srt-secret-269",
			wantHasFlag: `"has_password":true`,
		},
		{ //nolint:gosec // G101: Test fixture, not a real credential.
			name:        "replace when set",
			password:    "new-srt-secret",
			wantSecret:  "new-srt-secret",
			wantHasFlag: `"has_password":true`,
		},
		{
			name:        "clear when flagged",
			clear:       true,
			wantHasFlag: `"has_password":false`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture := seededSensitiveServer(t)
			fixture.server.encoder = &encoder.Encoder{}
			rec := putStream(t, fixture.server, fixture.streamID, streamUpdateBody(t, tt.password, tt.clear))
			assertStatus(t, rec, http.StatusOK)
			stream := fixture.server.config.Stream(fixture.streamID)
			if stream == nil {
				t.Fatal("updated stream not found")
				return
			}
			if stream.Password != tt.wantSecret {
				t.Fatalf("stream password = %q, want %q", stream.Password, tt.wantSecret)
			}
			forbidden := []string{fixture.streamPassword, `"password":"`}
			if tt.password != "" {
				forbidden = append(forbidden, tt.password)
			}
			assertNotContains(t, rec.Body.Bytes(), forbidden...)
			assertContains(t, rec.Body.Bytes(), tt.wantHasFlag)
		})
	}
}
func TestHandleUpdateStreamClearPasswordConflictsWithNewValue(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	fixture.server.encoder = &encoder.Encoder{}
	rec := putStream(t, fixture.server, fixture.streamID, streamUpdateBody(t, "new-srt-secret", true))
	assertStatus(t, rec, http.StatusBadRequest)
	assertErrorEqual(t, rec, "clear_password: conflicts with non-empty password")
	stream := fixture.server.config.Stream(fixture.streamID)
	if stream == nil {
		t.Fatal("stream not found")
		return
	}
	if stream.Password != fixture.streamPassword {
		t.Fatalf("stream password = %q, want unchanged %q", stream.Password, fixture.streamPassword)
	}
}
func recorderUpdateBody(t *testing.T, secret string, clearS3Secret bool) string {
	t.Helper()
	req := RecorderRequest{
		Name:              "S3 Recorder",
		Enabled:           true,
		Codec:             types.CodecMP3,
		Bitrate:           128,
		RecordingMode:     types.RecordingHourly,
		StorageMode:       types.StorageS3,
		S3Bucket:          "recordings",
		S3AccessKeyID:     "access-key-269",
		S3SecretAccessKey: secret,
		ClearS3Secret:     clearS3Secret,
		RetentionDays:     90,
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal RecorderRequest: %v", err)
	}
	return string(body)
}
func TestHandleUpdateRecorderClearS3SecretConflictsWithNewValue(t *testing.T) {
	t.Parallel()
	fixture := seededSensitiveServer(t)
	rec := putRecorder(t, fixture.server, fixture.recorderID, recorderUpdateBody(t, "new-s3-secret", true))
	assertStatus(t, rec, http.StatusBadRequest)
	assertErrorEqual(t, rec, "clear_s3_secret: conflicts with non-empty s3_secret_access_key")
	recorder := fixture.server.config.Recorder(fixture.recorderID)
	if recorder == nil {
		t.Fatal("recorder not found")
		return
	}
	if recorder.S3SecretAccessKey != fixture.s3Secret {
		t.Fatalf("recorder S3 secret = %q, want unchanged %q", recorder.S3SecretAccessKey, fixture.s3Secret)
	}
}
func TestNotificationTestEndpointSavedFallbacks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		seed       func() *config.SettingsUpdate
		path       string
		body       string
		wantStatus int
		wantError  string
		contains   bool
		call       func(*Server, http.ResponseWriter, *http.Request)
	}{
		{
			name:       "email omitted secret falls back",
			seed:       seededGraphSettings,
			path:       "/api/notifications/test/email",
			body:       `{}`,
			wantStatus: http.StatusBadGateway,
			wantError:  "tenant ID must be a valid GUID",
			contains:   true,
			call:       (*Server).handleAPITestEmail,
		},
		{
			name:       "email explicit empty secret overrides",
			seed:       seededGraphSettings,
			path:       "/api/notifications/test/email",
			body:       `{"graph_client_secret":""}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Email not fully configured",
			call:       (*Server).handleAPITestEmail,
		},
		{
			name:       "zabbix omitted server falls back",
			seed:       seededZabbixSettings,
			path:       "/api/notifications/test/zabbix",
			body:       `{"zabbix_port":0}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Zabbix port must be between 1 and 65535",
			call:       (*Server).handleAPITestZabbix,
		},
		{
			name:       "zabbix explicit empty server overrides",
			seed:       seededZabbixSettings,
			path:       "/api/notifications/test/zabbix",
			body:       `{"zabbix_server":""}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Zabbix not fully configured",
			call:       (*Server).handleAPITestZabbix,
		},
		{
			name:       "zabbix omitted imbalance key falls back",
			seed:       seededZabbixImbalanceSettings,
			path:       "/api/notifications/test/zabbix",
			body:       `{"zabbix_port":70000}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Zabbix port must be between 1 and 65535",
			call:       (*Server).handleAPITestZabbix,
		},
		{
			name:       "zabbix explicit empty imbalance key overrides",
			seed:       seededZabbixImbalanceSettings,
			path:       "/api/notifications/test/zabbix",
			body:       `{"zabbix_imbalance_key":""}`,
			wantStatus: http.StatusBadRequest,
			wantError:  "Zabbix not fully configured",
			call:       (*Server).handleAPITestZabbix,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := seededServer(t, tt.seed())
			rec := runJSONHandler(t, func(w http.ResponseWriter, r *http.Request) {
				tt.call(s, w, r)
			}, http.MethodPost, tt.path, tt.body)
			assertStatus(t, rec, tt.wantStatus)
			if tt.contains {
				assertErrorContains(t, rec, tt.wantError)
			} else {
				assertErrorEqual(t, rec, tt.wantError)
			}
		})
	}
}

// validBaselineSettings builds an update that preserves all currently valid settings.
func validBaselineSettings(cfg *config.Config) *config.SettingsUpdate {
	snap := cfg.Snapshot()
	return &config.SettingsUpdate{
		AudioInput:                  snap.AudioInput,
		SilenceThreshold:            snap.SilenceThreshold,
		SilenceDurationMs:           snap.SilenceDurationMs,
		SilenceRecoveryMs:           snap.SilenceRecoveryMs,
		PeakHoldMs:                  snap.PeakHoldMs,
		ChannelImbalanceThreshold:   snap.ChannelImbalanceThreshold,
		ChannelImbalanceDurationMs:  snap.ChannelImbalanceDurationMs,
		ChannelImbalanceRecoveryMs:  snap.ChannelImbalanceRecoveryMs,
		SilenceDumpEnabled:          snap.SilenceDumpEnabled,
		SilenceDumpRetentionDays:    snap.SilenceDumpRetentionDays,
		WebhookURL:                  snap.WebhookURL,
		WebhookEvents:               snap.WebhookEvents,
		EmailEvents:                 snap.EmailEvents,
		GraphTenantID:               snap.GraphTenantID,
		GraphClientID:               snap.GraphClientID,
		GraphClientSecret:           snap.GraphClientSecret,
		GraphFromAddress:            snap.GraphFromAddress,
		GraphRecipients:             snap.GraphRecipients,
		ZabbixEvents:                snap.ZabbixEvents.ToZabbixEventSubscriptions(),
		ZabbixServer:                snap.ZabbixServer,
		ZabbixPort:                  snap.ZabbixPort,
		ZabbixHost:                  snap.ZabbixHost,
		ZabbixSilenceKey:            snap.ZabbixSilenceKey,
		ZabbixImbalanceKey:          snap.ZabbixImbalanceKey,
		ZabbixUploadKey:             snap.ZabbixUploadKey,
		RecordingMaxDurationMinutes: snap.RecordingMaxDurationMinutes,
	}
}

func postSettingsBody(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	s.handleAPISettings(rec, req)
	return rec
}
func TestHandleAPISettingsClearHiddenValueConflictsWithNewValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		seed   func() *config.SettingsUpdate
		mutate func(*config.SettingsUpdate)
		want   string
	}{
		{
			name: "graph secret",
			seed: seededGraphSettings,
			mutate: func(upd *config.SettingsUpdate) {
				upd.GraphClientSecret = "new-secret"
				upd.ClearGraphClientSecret = true
			},
			want: "clear_graph_client_secret: conflicts with non-empty graph_client_secret",
		},
		{
			name: "webhook url",
			seed: func() *config.SettingsUpdate {
				return &config.SettingsUpdate{WebhookURL: "https://hooks.example.com/saved-token"}
			},
			mutate: func(upd *config.SettingsUpdate) {
				upd.WebhookURL = "https://hooks.example.com/new-token"
				upd.ClearWebhookURL = true
			},
			want: "clear_webhook_url: conflicts with non-empty webhook_url",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := seededServer(t, tt.seed())
			upd := validBaselineSettings(s.config)
			tt.mutate(upd)
			body, err := json.Marshal(upd)
			if err != nil {
				t.Fatalf("marshal SettingsUpdate: %v", err)
			}
			rec := postSettingsBody(t, s, string(body))
			assertStatus(t, rec, http.StatusBadRequest)
			if !strings.Contains(rec.Body.String(), tt.want) {
				t.Fatalf("body = %s, want to contain %q", rec.Body.String(), tt.want)
			}
		})
	}
}

// listAudioDevice makes id the only device a settings save may choose.
func listAudioDevice(t *testing.T, id string) {
	t.Helper()
	listAudioDevices = func() ([]audio.Device, error) { return []audio.Device{{ID: id}}, nil }
	t.Cleanup(func() { listAudioDevices = audio.RefreshDevices })
}

func TestHandleAPISettingsOnlyAcceptsListedNewAudioInput(t *testing.T) {
	// Keep this test serial: the injected device list is package-wide.
	var listErr error
	listAudioDevices = func() ([]audio.Device, error) { return []audio.Device{{ID: "default:CARD=listed"}}, listErr }
	t.Cleanup(func() { listAudioDevices = audio.RefreshDevices })
	tests := []struct {
		name, saved, posted string
		listErr             error
		wantStatus          int
	}{
		{name: "new unlisted input", saved: "default:CARD=listed", posted: `file:"|id"`, wantStatus: http.StatusBadRequest},
		{name: "new listed input", saved: "dante://tx/L/R", posted: "default:CARD=listed", wantStatus: http.StatusNoContent},
		{name: "unchanged unlisted input", saved: "dante://tx/L/R", posted: "dante://tx/L/R", wantStatus: http.StatusNoContent},
		{name: "no current list", saved: "dante://tx/L/R", posted: "default:CARD=listed", listErr: audio.ErrDeviceListTimeout, wantStatus: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listErr = tt.listErr
			s := seededServer(t, &config.SettingsUpdate{AudioInput: tt.saved})
			update := validBaselineSettings(s.config)
			update.AudioInput = tt.posted
			body, err := json.Marshal(update)
			if err != nil {
				t.Fatalf("marshal settings update: %v", err)
			}
			assertStatus(t, postSettingsBody(t, s, string(body)), tt.wantStatus)
			want := tt.posted
			if tt.wantStatus != http.StatusNoContent {
				want = tt.saved
			}
			if got := s.config.AudioInput(); got != want {
				t.Fatalf("AudioInput() = %q, want %q", got, want)
			}
		})
	}
}
