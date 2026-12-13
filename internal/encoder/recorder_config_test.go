package encoder

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func testRecorder(t *testing.T, name string) *types.Recorder {
	t.Helper()
	return &types.Recorder{Name: name, Codec: types.CodecMP3, RecordingMode: types.RecordingOnDemand,
		StorageMode: types.StorageLocal, LocalPath: t.TempDir()}
}

// newRecorderConfigTest returns an encoder with its config file at path and
// its recording spool directory at spool.
func newRecorderConfigTest(t *testing.T, name string) (e *Encoder, recorder *types.Recorder, path, spool string) {
	t.Helper()
	path, spool = filepath.Join(t.TempDir(), "config.json"), t.TempDir()
	e = newTestEncoderAt(t, path, spool)
	t.Cleanup(e.alertOrchestrator.Close)
	if err := e.config.Load(); err != nil {
		t.Fatal(err)
	}
	return e, testRecorder(t, name), path, spool
}

// holdRecorderLock takes the lock that edits of recorder id take.
func holdRecorderLock(e *Encoder, id string) (unlock func()) {
	v, _ := e.recorderEdits.LoadOrStore(id, new(sync.Mutex))
	v.(*sync.Mutex).Lock()
	return sync.OnceFunc(v.(*sync.Mutex).Unlock)
}

// overlapEdits starts first and then second while the recorder's lock is held,
// so both wait for it, and checks that neither saved before it was released.
// The pauses only let each edit reach the lock; the results do not depend on
// them.
func overlapEdits(t *testing.T, e *Encoder, id string, unsaved func() bool, first, second func() error) (firstErr, secondErr error) {
	t.Helper()
	unlock := holdRecorderLock(e, id)
	defer unlock()
	results := [2]chan error{make(chan error, 1), make(chan error, 1)}
	go func() { results[0] <- first() }()
	time.Sleep(50 * time.Millisecond)
	go func() { results[1] <- second() }()
	time.Sleep(50 * time.Millisecond)
	if !unsaved() {
		t.Error("an edit saved while another edit of the recorder held its lock")
	}
	unlock()
	return <-results[0], <-results[1]
}

func TestRecorderRuntimeFailureReportsPersistedChange(t *testing.T) {
	e, recorder, path, spool := newRecorderConfigTest(t, "Before")
	recorder.StorageMode = types.StorageS3
	recorder.S3Bucket, recorder.S3AccessKeyID, recorder.S3SecretAccessKey = "bucket", "key", "secret"
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	// The manager fails an update whose upload credentials it cannot store.
	destinations := filepath.Join(spool, "outbox", "destinations")
	if err := os.RemoveAll(destinations); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destinations, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	recorder.Name = "After"
	if err := e.UpdateRecorder(recorder, false); !errors.Is(err, config.ErrSaveCommitted) {
		t.Fatalf("runtime failure = %v, want it reported as a saved change", err)
	}
	reloaded := config.New(path)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*config.Config{e.config, reloaded} {
		if got := cfg.Recorder(recorder.ID); got == nil || got.Name != recorder.Name {
			t.Fatalf("reported saved state differs from config: %+v", got)
		}
	}
}

func TestRecorderEditOfAMissingRuntimeRecorder(t *testing.T) {
	for _, operation := range []string{"update", "remove"} {
		t.Run(operation, func(t *testing.T) {
			e, recorder, path, _ := newRecorderConfigTest(t, "Before")
			// Config has the recorder, the runtime does not.
			if err := e.config.AddRecorder(recorder); err != nil {
				t.Fatal(err)
			}
			var err error
			if operation == "update" {
				recorder.Name = "After"
				err = e.UpdateRecorder(recorder, false)
			} else {
				err = e.RemoveRecorder(recorder.ID)
			}
			switch {
			case operation == "remove" && err != nil:
				// A recorder the runtime never had is already in the wanted state.
				t.Fatalf("removing a recorder missing from the runtime = %v, want success", err)
			case operation == "update" && !errors.Is(err, config.ErrSaveCommitted):
				t.Fatalf("runtime failure = %v, want it reported as a saved change", err)
			}
			reloaded := config.New(path)
			if err := reloaded.Load(); err != nil {
				t.Fatal(err)
			}
			for _, cfg := range []*config.Config{e.config, reloaded} {
				got := cfg.Recorder(recorder.ID)
				if operation == "remove" {
					if got != nil {
						t.Fatal("removal was not persisted")
					}
				} else if got == nil || got.Name != recorder.Name {
					t.Fatalf("reported saved state differs from config: %+v", got)
				}
			}
		})
	}
}

func TestRemovedRecorderLeavesTheRuntime(t *testing.T) {
	e, recorder, _, _ := newRecorderConfigTest(t, "Gone")
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveRecorder(recorder.ID); err != nil {
		t.Fatal(err)
	}
	if _, exists := e.RecorderStatuses()[recorder.ID]; exists {
		t.Fatal("a removed recorder is still in the runtime")
	}
}

func TestNoLockStaysForAMissingRecorder(t *testing.T) {
	e, recorder, _, _ := newRecorderConfigTest(t, "Rec")
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	unknown := testRecorder(t, "Unknown")
	unknown.ID = "recorder-unknown"
	duplicate := testRecorder(t, "Rec") // The name is taken.
	for _, tc := range []struct {
		name string
		id   func() string
		edit func() error
	}{
		{"failed add", func() string { return duplicate.ID }, func() error { return e.AddRecorder(duplicate) }},
		{"update of an unknown ID", func() string { return unknown.ID }, func() error { return e.UpdateRecorder(unknown, false) }},
		{"remove of an unknown ID", func() string { return unknown.ID }, func() error { return e.RemoveRecorder(unknown.ID) }},
		{"remove", func() string { return recorder.ID }, func() error { return e.RemoveRecorder(recorder.ID) }},
	} {
		if err := tc.edit(); (err == nil) != (tc.name == "remove") {
			t.Fatalf("%s = %v", tc.name, err)
		}
		if _, locked := e.recorderEdits.Load(tc.id()); locked {
			t.Fatalf("%s left a lock behind", tc.name)
		}
	}
}

func TestRecorderSaveFailureDoesNotRemoveRuntimeRecorder(t *testing.T) {
	e, recorder, path, _ := newRecorderConfigTest(t, "Keep")
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "block-rename"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveRecorder(recorder.ID); err == nil {
		t.Fatal("removal succeeded despite failed save")
	}
	if _, exists := e.RecorderStatuses()[recorder.ID]; !exists || e.config.Recorder(recorder.ID) == nil {
		t.Fatal("failed save removed the recorder from runtime or config")
	}
}

func TestCommittedRecorderChangeReachesRuntimeWhenSyncFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX directory permissions as a regular user")
	}
	for _, operation := range []string{"add", "update"} {
		t.Run(operation, func(t *testing.T) {
			e, recorder, path, _ := newRecorderConfigTest(t, "Before")
			dir := filepath.Dir(path)
			e.recordingManager.SetMaxDurationMinutes(0)
			var err error
			if operation == "update" {
				if err := e.AddRecorder(recorder); err != nil {
					t.Fatal(err)
				}
				recorder.Name = "After"
				// Without it in the runtime, the attempt shows up in the error.
				if err := e.recordingManager.RemoveRecorder(recorder.ID); err != nil {
					t.Fatal(err)
				}
			}
			// The rename into dir still works; opening dir to sync it does not.
			if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // An unreadable test directory is the point.
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // Restore for cleanup.
			if operation == "add" {
				err = e.AddRecorder(recorder)
			} else {
				err = e.UpdateRecorder(recorder, false)
			}
			if !errors.Is(err, config.ErrSaveCommitted) {
				t.Fatalf("sync failure = %v, want a committed change", err)
			}
			if _, running := e.recordingManager.Statuses()[recorder.ID]; operation == "add" && !running {
				t.Fatal("committed recorder was not added to the runtime")
			}
			if operation == "update" && !strings.Contains(err.Error(), "update recorder") {
				t.Fatalf("committed update never reached the runtime: %v", err)
			}
		})
	}
}

func TestRecorderEditWaitsOnlyForItsOwnRecorder(t *testing.T) {
	e, busy, _, _ := newRecorderConfigTest(t, "Busy")
	other := testRecorder(t, "Other")
	for _, recorder := range []*types.Recorder{busy, other} {
		if err := e.AddRecorder(recorder); err != nil {
			t.Fatal(err)
		}
	}
	// Stands in for an edit waiting on the recorder's finalization.
	unlock := holdRecorderLock(e, busy.ID)
	defer unlock()

	done := make(chan error, 1)
	go func() {
		other.Name = "Other renamed"
		err := e.UpdateRecorder(other, false)
		e.ApplySettingsEffects()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an edit of another recorder or a settings save waited for a busy recorder")
	}
}

// A disable stops the running recording even when a re-enable follows it.
func TestRecorderEditsReachTheManagerInOrder(t *testing.T) {
	e, recorder, _, _ := newRecorderConfigTest(t, "Rec")
	recorder.Codec = types.CodecPCM
	if err := e.recordingManager.Start(); err != nil {
		t.Fatal(err)
	}
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	if err := e.StartRecorder(recorder.ID); err != nil {
		t.Fatal(err)
	}
	if state := e.recordingManager.Statuses()[recorder.ID].State; state != types.ProcessStarting && state != types.ProcessRunning {
		t.Fatalf("recorder state = %v before the edits, want a recording", state)
	}
	edit := func(name string, enabled bool) func() error {
		return func() error {
			edited := *recorder
			edited.Name, edited.Enabled = name, enabled
			return e.UpdateRecorder(&edited, false)
		}
	}
	disableErr, enableErr := overlapEdits(t, e, recorder.ID, func() bool {
		return e.config.Recorder(recorder.ID).Name == "Rec"
	}, edit("Off", false), edit("On", true))
	if disableErr != nil || enableErr != nil {
		t.Fatalf("disable = %v, enable = %v", disableErr, enableErr)
	}
	if state := e.recordingManager.Statuses()[recorder.ID].State; state == types.ProcessStarting || state == types.ProcessRunning {
		t.Fatalf("recorder state = %v; the disable did not stop the recording", state)
	}
}

// Rotated S3 credentials reach the outbox even when a removal follows.
func TestRotatedCredentialsReachTheOutboxBeforeARemoval(t *testing.T) {
	e, recorder, _, spool := newRecorderConfigTest(t, "Rec")
	recorder.StorageMode = types.StorageS3
	recorder.S3Bucket, recorder.S3AccessKeyID, recorder.S3SecretAccessKey = "bucket", "key", "old-secret"
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	rotateErr, removeErr := overlapEdits(t, e, recorder.ID, func() bool {
		saved := e.config.Recorder(recorder.ID)
		return saved != nil && saved.S3SecretAccessKey == "old-secret"
	}, func() error {
		rotated := *recorder
		rotated.S3SecretAccessKey = "new-secret"
		return e.UpdateRecorder(&rotated, false)
	}, func() error { return e.RemoveRecorder(recorder.ID) })
	if rotateErr != nil || removeErr != nil {
		t.Fatalf("rotate = %v, remove = %v", rotateErr, removeErr)
	}
	destinations, err := filepath.Glob(filepath.Join(spool, "outbox", "destinations", "*.json"))
	if err != nil || len(destinations) != 1 {
		t.Fatalf("destinations = %v, %v; want one", destinations, err)
	}
	data, err := os.ReadFile(destinations[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "new-secret") {
		t.Fatalf("stored destination %s lacks the rotated secret", data)
	}
}

func TestRecorderEditHoldsItsLockThroughTheManagerCall(t *testing.T) {
	for _, tc := range []struct {
		name, log string
		edit      func(e *Encoder, recorder *types.Recorder) error
	}{
		{"add", "recorder added", func(e *Encoder, recorder *types.Recorder) error { return e.AddRecorder(recorder) }},
		{"update", "recorder stopped", func(e *Encoder, recorder *types.Recorder) error {
			disabled := *recorder
			disabled.Enabled = false
			return e.UpdateRecorder(&disabled, false)
		}},
		{"remove", "recorder removed", func(e *Encoder, recorder *types.Recorder) error { return e.RemoveRecorder(recorder.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, recorder, _, _ := newRecorderConfigTest(t, "Rec")
			if tc.name != "add" {
				if err := e.recordingManager.Start(); err != nil {
					t.Fatal(err)
				}
				if err := e.AddRecorder(recorder); err != nil {
					t.Fatal(err)
				}
				// A disable then stops the recording, which it logs.
				if err := e.StartRecorder(recorder.ID); err != nil {
					t.Fatal(err)
				}
			}
			entered, release := holdLog(t, tc.log)
			var editErr error
			edited := make(chan struct{})
			go func() {
				defer close(edited)
				editErr = tc.edit(e, recorder)
			}()
			t.Cleanup(func() {
				release()
				<-edited
			})

			select {
			case <-entered:
			case <-edited:
				t.Fatalf("%s = %v without reaching the manager", tc.name, editErr)
			}
			// Paused inside the manager call.
			v, ok := e.recorderEdits.Load(recorder.ID)
			if !ok {
				t.Fatal("the manager call ran without the recorder's lock")
			}
			if mu := v.(*sync.Mutex); mu.TryLock() {
				mu.Unlock()
				t.Fatal("the recorder's lock was free during the manager call")
			}
			release()
			<-edited
			if editErr != nil {
				t.Fatal(editErr)
			}
		})
	}
}
