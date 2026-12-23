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

// I3: after a crash between removing an unused file and its ticket, the next
// start drops the ticket instead of waiting for the file. The copied spool is
// what the crash leaves.
func TestCrashWhileDiscardingLeavesNoUpload(t *testing.T) {
	reserve := func(t *testing.T, r *GenericRecorder) *recordingOutput {
		output, err := r.reserveRecordingOutput(filepath.Join(t.TempDir(), "rec.mp3"), new(r.Config()))
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	for name, discard := range map[string]func(*testing.T, *GenericRecorder){
		"unused reservation":    func(t *testing.T, r *GenericRecorder) { reserve(t, r).discard() },
		"segment without audio": func(t *testing.T, r *GenericRecorder) { startCaptureTestRecorder(t, r); r.Stop() },
		"empty file after a crash": func(t *testing.T, r *GenericRecorder) {
			closeErr := reserve(t, r).file.Close()
			if _, err := openRecovered(r.spoolDir, func(*ticket) {}); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, crashed := testS3Recorder(), t.TempDir()
			cfg.RecordingMode = types.RecordingOnDemand
			r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
			original := removeEmptyRecording
			t.Cleanup(func() { removeEmptyRecording = original })
			removeEmptyRecording = func(path string) error {
				return errors.Join(original(path), os.CopyFS(crashed, os.DirFS(r.spoolDir)))
			}
			discard(t, r)
			removeEmptyRecording = original
			left, _ := filepath.Glob(filepath.Join(crashed, "outbox", "*"+ticketSuffix))
			if len(left) != 1 {
				t.Fatalf("tickets at the crash = %v, want one", left)
			}
			// A state older versions know, so they keep the ticket too.
			if data, err := os.ReadFile(left[0]); err != nil || !strings.Contains(string(data), `"state": "recording"`) {
				t.Fatalf("ticket at the crash = %s, %v; want state recording", data, err)
			}
			restarted, err := openRecovered(crashed, func(*ticket) {})
			if err != nil {
				t.Fatal(err)
			}
			if left := restarted.snapshot(); len(left) != 0 {
				t.Fatalf("tickets after a restart = %+v, want none", left)
			}
		})
	}
}

// A full spool cannot store that a file is discarded; the file goes anyway.
func TestFullSpoolDoesNotKeepUnusedFile(t *testing.T) {
	cfg, path := testS3Recorder(), filepath.Join(t.TempDir(), "rec.mp3")
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	output, err := r.reserveRecordingOutput(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	original := fsync
	t.Cleanup(func() { fsync = original })
	fsync = func(*os.File) error { return errDiskFull }
	output.discard()
	assertTicketState(t, r.outbox, path, "")
	assertNoRecording(t, path)
}
