package recording

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// I3: a discard marks the ticket before the file goes, so a crash in between
// leaves no upload. The mark keeps a state older versions know: they delete a
// ticket with an unknown state, also when its file is still there.
func TestDiscardMarksTicketBeforeRemovingFile(t *testing.T) {
	spool := t.TempDir()
	ob, err := openRecovered(spool, func(*ticket) {})
	if err != nil {
		t.Fatal(err)
	}
	tk := ticket{Path: filepath.Join(spool, "rec.mp3"), Dest: "d"}
	if err := errors.Join(os.WriteFile(tk.Path, nil, 0o600), ob.newTicket(&tk)); err != nil {
		t.Fatal(err)
	}
	var atRemoval []ticket
	original := removeEmptyRecording
	t.Cleanup(func() { removeEmptyRecording = original })
	removeEmptyRecording = func(path string) error {
		atRemoval, _ = ob.load()
		return original(path)
	}
	reloaded, err := openRecovered(spool, func(*ticket) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(atRemoval) != 1 || !atRemoval[0].Discarded || atRemoval[0].State != ticketRecording {
		t.Fatalf("tickets when the file is removed = %+v, want one discarded in state recording", atRemoval)
	}
	assertTicketState(t, reloaded, tk.Path, "")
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
	restarted, err := openRecovered(r.spoolDir, func(*ticket) {})
	if err != nil {
		t.Fatal(err)
	}
	assertTicketState(t, restarted, path, "")
}
