package recording

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// I3: failed syncs neither advance the watermark nor hand the recording on.
func TestFailedSyncKeepsAudioUndurable(t *testing.T) {
	cfg := testS3Recorder()
	cfg.RecordingMode, cfg.StorageMode, cfg.LocalPath = types.RecordingOnDemand, types.StorageBoth, t.TempDir()
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	file := startCaptureTestRecorder(t, r)
	seg := r.currentSegment()
	seg.stopSync()
	seg.stopSync = func() {}
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := fsync
	t.Cleanup(func() { fsync = original })
	fsync = func(f *os.File) error {
		if f.Name() != file { // Tickets still persist.
			return original(f)
		}
		if tk, ok := ticketFor(r.outbox, file); !ok || tk.State != ticketRecording {
			t.Errorf("ticket before sync = %+v, %t; want recording", tk, ok)
		}
		return errors.New("sync failed")
	}
	output := r.currentSegment().output
	if err := output.sync(); err == nil {
		t.Fatal("a failed sync was reported as done")
	}
	if tk, ok := ticketFor(r.outbox, file); !ok || tk.State != ticketRecording || tk.SyncedBytes != 0 {
		t.Fatalf("ticket after a failed sync = %+v, %t; want recording with watermark 0", tk, ok)
	}
	failedSync := fsync
	fsync = original
	if err := output.sync(); err != nil {
		t.Fatal(err)
	}
	if tk, _ := ticketFor(r.outbox, file); tk.SyncedBytes != int64(len("audio")) {
		t.Fatalf("watermark = %d after a sync, want %d", tk.SyncedBytes, len("audio"))
	}
	fsync = failedSync
	r.WriteAudio([]byte{1, 2, 3, 4})
	r.Stop()
	assertRecordingQuarantined(t, r, file)
}

// D4: a running recording is synced on its own, so its watermark advances.
func TestRunningRecordingIsSyncedPeriodically(t *testing.T) {
	previous := syncInterval
	syncInterval = 10 * time.Millisecond
	t.Cleanup(func() { syncInterval = previous })
	cfg := localOnDemandRecorder(t, "Studio")
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	file := startCaptureTestRecorder(t, r)
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !WaitFor(5*time.Second, func() bool { tk, _ := ticketFor(r.outbox, file); return tk.SyncedBytes == int64(len("audio")) }) {
		t.Fatal("a running recording was never synced")
	}
}

// I3: a directory whose new entry could not be synced is synced again when
// it is used next, although it exists by then.
func TestDirectoryBarrierIsRetried(t *testing.T) {
	for name, prepare := range map[string]func(string) error{
		"spool parent": func(dir string) error {
			m, err := NewManager(dir, 0, nil)
			if err == nil {
				m.Close()
			}
			return err
		},
		"recording parent":      func(dir string) error { return prepareRecordingDir(types.StorageS3, dir) },
		"recording grandparent": func(dir string) error { return prepareRecordingDir(types.StorageS3, dir) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "recordings", "new")
			barrier := filepath.Dir(dir)
			if name == "recording grandparent" {
				barrier = filepath.Dir(barrier)
			}
			var synced []string
			failing := true
			original := syncDir
			syncDir = func(d string) error {
				synced = append(synced, d)
				if failing && d == barrier {
					return errors.New("sync failed")
				}
				return original(d)
			}
			t.Cleanup(func() { syncDir = original })
			if err := prepare(dir); err == nil {
				t.Fatal("a failed directory sync was ignored")
			}
			if err := prepare(dir); err == nil {
				t.Error("a failed barrier on an existing directory was ignored")
			}
			failing, synced = false, nil
			if err := prepare(dir); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(synced, barrier) {
				t.Fatalf("retry synced %v, want %s again", synced, barrier)
			}
		})
	}
}

// I3: a discard that stops with its ticket still on disk is finished after a
// restart, also for a long name, and touches no other recording.
func TestInterruptedDiscardIsFinishedAfterRestart(t *testing.T) {
	spool, dir := t.TempDir(), t.TempDir()
	ob := openRecovered(t, spool)
	tk := ticket{Path: filepath.Join(dir, strings.Repeat("r", 240)+".mp3"), Dest: "d"}
	other := ticket{Path: filepath.Join(dir, "other.mp3"), Dest: "d"}
	// The second generation makes the failing sync come before the ticket goes.
	if err := errors.Join(
		os.WriteFile(tk.Path, nil, 0o600), ob.newTicket(&tk), ob.update(&tk),
		os.WriteFile(other.Path, []byte("audio"), 0o600), ob.newTicket(&other),
	); err != nil {
		t.Fatal(err)
	}
	original := syncDir
	t.Cleanup(func() { syncDir = original })
	syncDir = func(string) error { return errDiskFull }
	if !ob.recover(&tk, nil) {
		t.Fatal("recovery dropped a ticket that is still on disk")
	}
	if _, err := os.Stat(filepath.Join(ob.dir, tk.ID+".2.json")); err != nil {
		t.Fatalf("newest generation removed before its barrier: %v", err)
	}
	if !tk.isDiscarded() || other.isDiscarded() {
		t.Fatalf("discarded = %t, other recording %t; want only the first", tk.isDiscarded(), other.isDiscarded())
	}
	syncDir = original
	restarted := openRecovered(t, spool)
	assertTicketState(t, restarted, tk.Path, "")
	assertTicketState(t, restarted, other.Path, ticketReady)
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 {
		t.Fatalf("files after a restart = %v, %v; want only the other recording", left, err)
	}
}

// I3: removing a ticket whose first write was not durable does not make it so,
// and a retry syncs a removal that was not durable yet.
func TestTicketRemovalSyncsOnlyTheRemoval(t *testing.T) {
	ob := openRecovered(t, t.TempDir())
	tk := ticket{Path: "rec.mp3"}
	original := syncDir
	t.Cleanup(func() { syncDir = original })
	syncDir = func(string) error { return errDiskFull }
	if err := ob.newTicket(&tk); !errors.Is(err, errDiskFull) {
		t.Fatalf("new ticket = %v, want %v", err, errDiskFull)
	}
	if err := ob.remove(&tk); !errors.Is(err, errDiskFull) {
		t.Fatalf("remove = %v, want %v", err, errDiskFull)
	}
	synced := false
	syncDir = func(dir string) error {
		synced = true
		if stored, _ := filepath.Glob(filepath.Join(ob.dir, "*"+ticketSuffix)); len(stored) > 0 {
			t.Error("the outbox was synced with the ticket still in it")
		}
		return original(dir)
	}
	if err := ob.remove(&tk); err != nil || !synced {
		t.Fatalf("retried remove = %v, synced %t; want a synced removal", err, synced)
	}
}

// I3: a reservation whose ticket could not be made durable leaves no file and
// no upload after a restart.
func TestFailedReservationLeavesNoUpload(t *testing.T) {
	cfg, path := testS3Recorder(), filepath.Join(t.TempDir(), "rec.mp3")
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	original := syncDir
	t.Cleanup(func() { syncDir = original })
	syncDir = func(dir string) error {
		if dir == r.outbox.dir {
			return errDiskFull
		}
		return original(dir)
	}
	if _, err := r.reserveRecordingOutput(path, cfg); !errors.Is(err, errDiskFull) {
		t.Fatalf("reservation = %v, want %v", err, errDiskFull)
	}
	syncDir = original
	assertNoRecording(t, path)
	if !r.outbox.hasPath(path) {
		t.Fatal("a retry can reuse the name of a ticket whose removal is not durable")
	}
	if tk, ok := ticketFor(r.outbox, path); !ok || !tk.isDiscarded() {
		t.Fatal("the failed reservation was not set aside before ticket removal")
	}
	restarted := openRecovered(t, r.spoolDir)
	assertTicketState(t, restarted, path, "")
}
