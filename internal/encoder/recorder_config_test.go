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

func newRecorderConfigTest(t *testing.T, name string) (*Encoder, *types.Recorder, string) {
	t.Helper()
	e := newSourceLifecycleTestEncoder(t)
	t.Cleanup(e.alertOrchestrator.Close)
	path := filepath.Join(t.TempDir(), "config.json")
	e.config = config.New(path)
	if err := e.config.Load(); err != nil {
		t.Fatal(err)
	}
	return e, &types.Recorder{Name: name, Codec: types.CodecMP3, RecordingMode: types.RecordingOnDemand,
		StorageMode: types.StorageLocal, LocalPath: t.TempDir()}, path
}

func TestRecorderRuntimeFailureReportsPersistedChange(t *testing.T) {
	// A fresh add cannot fail at runtime: the config generates a new ID.
	for _, operation := range []string{"update", "remove"} {
		t.Run(operation, func(t *testing.T) {
			e, recorder, path := newRecorderConfigTest(t, "Before")
			e.recordingManager.SetMaxDurationMinutes(0)
			var err error
			// Config exists, but runtime has lost the recorder.
			if err := e.config.AddRecorder(recorder); err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "update":
				recorder.Name = "After"
				err = e.UpdateRecorder(recorder, false)
			case "remove":
				err = e.RemoveRecorder(recorder.ID)
			}
			switch {
			case operation == "remove" && err != nil:
				// A recorder the runtime never had is already in the wanted state.
				t.Fatalf("removing a recorder missing from the runtime = %v, want success", err)
			case operation != "remove" && !errors.Is(err, config.ErrSaveCommitted):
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

func TestRecorderSaveFailureDoesNotRemoveRuntimeRecorder(t *testing.T) {
	e, recorder, path := newRecorderConfigTest(t, "Keep")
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
			e, recorder, path := newRecorderConfigTest(t, "Before")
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
	e, busy, _ := newRecorderConfigTest(t, "Busy")
	other := &types.Recorder{Name: "Other", Codec: types.CodecMP3, RecordingMode: types.RecordingOnDemand,
		StorageMode: types.StorageLocal, LocalPath: t.TempDir()}
	for _, recorder := range []*types.Recorder{busy, other} {
		if err := e.AddRecorder(recorder); err != nil {
			t.Fatal(err)
		}
	}
	// Stands in for an edit waiting on the recorder's finalization.
	unlock := sync.OnceFunc(e.lockRecorder(busy.ID))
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

	busyDone := make(chan error, 1)
	go func() {
		busy.Name = "Busy renamed"
		busyDone <- e.UpdateRecorder(busy, false)
	}()
	select {
	case err := <-busyDone:
		t.Fatalf("an edit of the busy recorder did not wait for it: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	if err := <-busyDone; err != nil {
		t.Fatal(err)
	}
}
