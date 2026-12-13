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

// startRecordingWithoutClock starts an on-demand recording that stays
// starting: it waits for a clock sync that does not come. A disable then stops
// it within the manager call, which logs "recorder stopped" synchronously.
func startRecordingWithoutClock(t *testing.T, e *Encoder, recorder *types.Recorder) {
	t.Helper()
	clockSynced.Store(false)
	t.Cleanup(func() { clockSynced.Store(true) })
	if err := e.recordingManager.Start(); err != nil {
		t.Fatal(err)
	}
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	if err := e.StartRecorder(recorder.ID); err != nil {
		t.Fatal(err)
	}
}

// editDuringManagerCall pauses first in its manager call, at the log message,
// so it has committed and holds the recorder's lock, then starts second and
// checks that second has not saved before first's manager call ends.
func editDuringManagerCall(t *testing.T, message string, unsaved func() bool, first, second func() error) (firstErr, secondErr error) {
	t.Helper()
	entered, release := holdLog(t, message)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		release()
		wg.Wait()
	})
	firstDone := make(chan struct{})
	wg.Go(func() {
		defer close(firstDone)
		firstErr = first()
	})
	select {
	case <-entered:
	case <-firstDone:
		t.Fatalf("first edit = %v without reaching the manager", firstErr)
	}
	wg.Go(func() { secondErr = second() })
	time.Sleep(50 * time.Millisecond) // Lets second reach the lock.
	if !unsaved() {
		t.Error("an edit saved while another edit of the recorder was in its manager call")
	}
	release()
	wg.Wait()
	return firstErr, secondErr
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
	defer e.lockRecorder(busy.ID)()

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

// A re-enable must keep the stop of the disable before it.
func TestRecorderEditsReachTheManagerInOrder(t *testing.T) {
	e, recorder, _, _ := newRecorderConfigTest(t, "Rec")
	recorder.Codec = types.CodecPCM
	startRecordingWithoutClock(t, e, recorder)
	edit := func(name string, enabled bool) func() error {
		return func() error {
			edited := *recorder
			edited.Name, edited.Enabled = name, enabled
			return e.UpdateRecorder(&edited, false)
		}
	}
	disableErr, enableErr := editDuringManagerCall(t, "recorder stopped", func() bool {
		return e.config.Recorder(recorder.ID).Name == "Off"
	}, edit("Off", false), edit("On", true))
	if disableErr != nil || enableErr != nil {
		t.Fatalf("disable = %v, enable = %v", disableErr, enableErr)
	}
	if state := e.recordingManager.Statuses()[recorder.ID].State; state != types.ProcessStopped {
		t.Fatalf("recorder state = %v, want %v: the disable stops, the enable starts nothing", state, types.ProcessStopped)
	}
	if err := e.StartRecorder(recorder.ID); err != nil {
		t.Fatalf("StartRecorder() after the re-enable = %v", err)
	}
}

// Rotated S3 credentials reach the outbox even when a removal follows.
func TestRotatedCredentialsReachTheOutboxBeforeARemoval(t *testing.T) {
	e, recorder, _, spool := newRecorderConfigTest(t, "Rec")
	recorder.StorageMode = types.StorageS3
	recorder.S3Bucket, recorder.S3AccessKeyID, recorder.S3SecretAccessKey = "bucket", "key", "old-secret"
	startRecordingWithoutClock(t, e, recorder)
	rotateErr, removeErr := editDuringManagerCall(t, "recorder stopped", func() bool {
		return e.config.Recorder(recorder.ID) != nil
	}, func() error {
		// Disabling as well makes the rotation's manager call log.
		rotated := *recorder
		rotated.S3SecretAccessKey, rotated.Enabled = "new-secret", false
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
			switch tc.name {
			case "update":
				startRecordingWithoutClock(t, e, recorder)
			case "remove":
				if err := e.AddRecorder(recorder); err != nil {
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
