package encoder

import (
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func testRecorder(t *testing.T, name string) *types.Recorder {
	t.Helper()
	return &types.Recorder{Name: name, Codec: types.CodecMP3, RecordingMode: types.RecordingOnDemand,
		StorageMode: types.StorageLocal, LocalPath: t.TempDir()}
}

func newRecorderConfigTest(t *testing.T, name string) (*Encoder, *types.Recorder, string) {
	t.Helper()
	e := newSourceLifecycleTestEncoder(t)
	t.Cleanup(e.alertOrchestrator.Close)
	path := filepath.Join(t.TempDir(), "config.json")
	e.config = config.New(path)
	if err := e.config.Load(); err != nil {
		t.Fatal(err)
	}
	return e, testRecorder(t, name), path
}

// holdRecorderSync takes the lock that syncRecorder takes for id.
func holdRecorderSync(e *Encoder, id string) (unlock func()) {
	v, _ := e.recorderSyncs.LoadOrStore(id, new(sync.Mutex))
	v.(*sync.Mutex).Lock()
	return sync.OnceFunc(v.(*sync.Mutex).Unlock)
}

func TestRecorderRuntimeFailureReportsPersistedChange(t *testing.T) {
	e, recorder, path := newRecorderConfigTest(t, "Before")
	spool := t.TempDir()
	e.recordingManager.Close()
	manager, err := recording.NewManager(spool, config.DefaultRecordingMaxDurationMinutes, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.recordingManager = manager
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

func TestRecorderSaveBringsBackTheRuntimeInLine(t *testing.T) {
	for _, operation := range []string{"update", "remove"} {
		t.Run(operation, func(t *testing.T) {
			e, recorder, path := newRecorderConfigTest(t, "Before")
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
			if err != nil {
				t.Fatalf("%s of a recorder missing from the runtime = %v, want success", operation, err)
			}
			if _, inRuntime := e.recordingManager.Statuses()[recorder.ID]; inRuntime != (operation == "update") {
				t.Fatalf("recorder in runtime = %v after %s", inRuntime, operation)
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
	e, recorder, _ := newRecorderConfigTest(t, "Gone")
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveRecorder(recorder.ID); err != nil {
		t.Fatal(err)
	}
	if _, exists := e.RecorderStatuses()[recorder.ID]; exists {
		t.Fatal("a removed recorder is still in the runtime")
	}
	if _, locked := e.recorderSyncs.Load(recorder.ID); locked {
		t.Fatal("a removed recorder kept its sync lock")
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
				// Only the update can bring it back.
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
			if _, running := e.recordingManager.Statuses()[recorder.ID]; !running {
				t.Fatal("committed recorder did not reach the runtime")
			}
		})
	}
}

func TestRecorderEditWaitsOnlyForItsOwnRecorder(t *testing.T) {
	e, busy, _ := newRecorderConfigTest(t, "Busy")
	other := testRecorder(t, "Other")
	for _, recorder := range []*types.Recorder{busy, other} {
		if err := e.AddRecorder(recorder); err != nil {
			t.Fatal(err)
		}
	}
	// Stands in for a sync waiting on the recorder's finalization.
	unlock := holdRecorderSync(e, busy.ID)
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
	renamed := *busy
	renamed.Name = "Busy renamed"
	go func() { busyDone <- e.UpdateRecorder(&renamed, false) }()
	waitForCondition(t, 5*time.Second, "the busy recorder's save", func() bool {
		return e.config.Recorder(busy.ID).Name == "Busy renamed"
	})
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

func TestRecorderSyncAppliesTheLatestSave(t *testing.T) {
	e, recorder, _ := newRecorderConfigTest(t, "Rec")
	if err := e.AddRecorder(recorder); err != nil {
		t.Fatal(err)
	}
	unlock := holdRecorderSync(e, recorder.ID)
	defer unlock()

	renamed := *recorder
	renamed.Name = "Renamed"
	done := make(chan error, 1)
	go func() { done <- e.UpdateRecorder(&renamed, false) }()
	waitForCondition(t, 5*time.Second, "the rename", func() bool {
		return e.config.Recorder(recorder.ID).Name == "Renamed"
	})
	// A newer save whose own sync has not run yet.
	disabled := *e.config.Recorder(recorder.ID)
	disabled.Enabled = false
	if err := e.config.UpdateRecorder(&disabled, false); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("the sync did not wait for its lock: %v", err)
	default:
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if state := e.recordingManager.Statuses()[recorder.ID].State; state != types.ProcessDisabled {
		t.Fatalf("recorder state = %v after the sync, want %v from the latest save", state, types.ProcessDisabled)
	}
}

func TestRecorderSyncHoldsItsLockThroughTheManagerCall(t *testing.T) {
	// Keep this test serial: it swaps the package-wide default logger.
	e, recorder, _ := newRecorderConfigTest(t, "Rec")
	previous := slog.Default()
	previousOutput, previousFlags := log.Writer(), log.Flags()
	entered, blocked := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	slog.SetDefault(slog.New(&delayedStartLog{Handler: slog.NewTextHandler(io.Discard, nil), message: "recorder added", entered: entered, blocked: blocked}))
	var addErr error
	added := make(chan struct{})
	go func() {
		defer close(added)
		addErr = e.AddRecorder(recorder)
	}()
	t.Cleanup(func() {
		release()
		<-added
		slog.SetDefault(previous)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})

	select {
	case <-entered:
	case <-added:
		t.Fatalf("AddRecorder() = %v without reaching the manager", addErr)
	}
	// Paused inside the manager's AddRecorder.
	v, ok := e.recorderSyncs.Load(recorder.ID)
	if !ok {
		t.Fatal("the manager call ran without the recorder's lock")
	}
	if mu := v.(*sync.Mutex); mu.TryLock() {
		mu.Unlock()
		t.Fatal("the recorder's lock was free during the manager call")
	}
	release()
	<-added
	if addErr != nil {
		t.Fatal(addErr)
	}
}
