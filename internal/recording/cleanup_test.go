package recording

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestRecordingFileTime(t *testing.T) {
	t.Parallel()

	// Every matching row names the same minute.
	wantTime := time.Date(2026, time.September, 28, 14, 37, 0, 0, time.Local)
	tests := []struct {
		name, safeName, filename string
		// wantOK: the file belongs to the recorder; such rows also check wantTime.
		wantOK bool
	}{
		{"own file", "Studio", "Studio-2026-09-28-14-37.mp3", true},
		{"other recorder with shared prefix", "Studio", "Studio-B-2026-09-28-14-37.mp3", false},
		{"numeric collision suffix", "Studio", "Studio-2026-09-28-14-37-2.mp3", true},
		{"extension of a removed codec", "Studio", "Studio-2026-09-28-14-37.ogg", true},
		{"file of another tool", "Studio", "Studio-2026-09-28-14-37.json", false},
		{"double extension", "Studio", "Studio-2026-09-28-14-37.mp3.bak", false},
		{"recorder name containing a timestamp", "Studio-2024-01-01-00-00", "Studio-2024-01-01-00-00-2026-09-28-14-37.ts", true},
		{"file of a recorder whose name extends ours with a timestamp", "Studio", "Studio-2024-01-01-00-00-2026-09-28-14-37.ts", false},
		{"unrelated file", "Studio", "notes.txt", false},
		{"underscore timestamp layout", "Studio", "Studio-2026-09-28_14-37-00-2.mp3", false},
		{"non-numeric collision suffix", "Studio", "Studio-2026-09-28-14-37-copy.mp3", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotTime, gotOK := recordingFileTime(tt.safeName, tt.filename)
			if gotOK != tt.wantOK {
				t.Fatalf("recordingFileTime(%q, %q) ok = %t, want %t", tt.safeName, tt.filename, gotOK, tt.wantOK)
			}
			if tt.wantOK && !gotTime.Equal(wantTime) {
				t.Errorf("recordingFileTime(%q, %q) = %v, want %v", tt.safeName, tt.filename, gotTime, wantTime)
			}
		})
	}
}

// TestRecordingFileTimeMatchesGeneratedNames ties the matcher to the writer, so
// a naming change cannot silently stop retention.
func TestRecordingFileTimeMatchesGeneratedNames(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, time.September, 28, 14, 37, 0, 0, time.Local)
	for _, codec := range []types.Codec{types.CodecMP3, types.CodecOpus, types.CodecPCM} {
		cfg := types.Recorder{ID: "stable", Name: "Studio B!", FilePrefix: "Studio-B", Codec: codec}
		name := recordingFilename(&cfg, start)
		if got, ok := recordingFileTime(cfg.FilePrefix, name); !ok || !got.Equal(start) {
			t.Errorf("recordingFileTime(%q) = %v, %t; want %v, true", name, got, ok, start)
		}
	}
}

func TestCleanupLocalFilesDeletesOnlyExpiredOwnedFiles(t *testing.T) {
	t.Parallel()

	cfg := localOnDemandRecorder(t, "Studio")
	cfg.RetentionDays = 1
	directory := cfg.LocalPath
	recentFile := "Studio-" + time.Now().Format(recordingTimestampLayout) + ".mp3"
	files := []struct {
		name       string
		wantExists bool
	}{
		{name: "Studio-2000-01-01-00-01-2.mp3"},
		{name: "Studio-2000-01-01-00-03.ogg"},
		{name: "Studio-2000-01-01-00-04.json", wantExists: true},
		{name: "Studio-2000-01-01-00-05.mp3", wantExists: true}, // Old name, written just now.
		{name: "Studio-2000-01-01-00-06.mp3", wantExists: true}, // Not delivered yet: it has a ticket.
		{name: "Studio-2000-01-01-00-07.mp3"},                   // Cleanup must continue past the protected file.
		{name: recentFile, wantExists: true},
		{name: "Studio-B-2000-01-01-00-00.mp3", wantExists: true}, // Its recorder keeps files forever.
	}
	old := time.Now().AddDate(0, 0, -2)
	for _, file := range files {
		writeCleanupFile(t, directory, file.name)
		if file.name != "Studio-2000-01-01-00-05.mp3" {
			if err := os.Chtimes(filepath.Join(directory, file.name), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}

	recorder := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	// A rename keeps the file prefix, so the old files stay owned.
	updated := *cfg
	updated.Name = "After"
	if err := recorder.UpdateConfig(&updated); err != nil {
		t.Fatal(err)
	}
	// The ticket still uses the old mount path and spelling.
	tk := ticket{Path: filepath.Join(t.TempDir(), "studio-2000-01-01-00-06.mp3"), Dest: "s3"}
	if err := recorder.outbox.newTicket(&tk); err != nil {
		t.Fatal(err)
	}
	tk.State = ticketReady
	if err := recorder.outbox.update(&tk); err != nil {
		t.Fatal(err)
	}
	restarted, err := openRecovered(recorder.spoolDir, func(*ticket) {})
	if err != nil {
		t.Fatal(err)
	}

	keeper := *cfg
	keeper.ID, keeper.FilePrefix, keeper.RetentionDays = "Studio-B", "Studio-B", 0
	recorders := map[string]*GenericRecorder{cfg.ID: recorder, keeper.ID: newTestRecorder(t, GenericRecorderConfig{Recorder: &keeper})}
	(&Manager{outbox: restarted, recorders: recorders}).runCleanup()

	for _, file := range files {
		path := filepath.Join(directory, file.name)
		_, err := os.Stat(path)
		switch {
		case file.wantExists && err != nil:
			t.Errorf("expected %q to survive cleanup: %v", file.name, err)
		case !file.wantExists && !os.IsNotExist(err):
			t.Errorf("expected %q to be deleted, stat error = %v", file.name, err)
		}
	}
}

func writeCleanupFile(t *testing.T, directory, name string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(directory, name), []byte("audio"), 0o600); err != nil {
		t.Fatalf("write cleanup file %q: %v", name, err)
	}
}

func TestCleanupS3FilesDeletesOnlyObjectsExpiredByNameAndUploadTime(t *testing.T) {
	t.Parallel()

	old := time.Now().AddDate(0, 0, -2).UTC().Format(time.RFC3339)
	recent := time.Now().UTC().Format(time.RFC3339)
	var (
		mu              sync.Mutex
		listed, deleted []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			listed = append(listed, r.URL.Query().Get("prefix"))
			w.Header().Set("Content-Type", "application/xml")
			// The second object has an old name but was uploaded just now, the third
			// has no upload time. The last three are outside the exact namespace or
			// file prefix.
			_, _ = fmt.Fprintf(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated>
<Contents><Key>recordings/Test/Test-2000-01-01-00-00.mp3</Key><LastModified>%s</LastModified></Contents>
<Contents><Key>recordings/Test/Test-2000-01-01-01-00.mp3</Key><LastModified>%s</LastModified></Contents>
<Contents><Key>recordings/Test/Test-2000-01-01-02-00.mp3</Key></Contents>
<Contents><Key>recordings/Test-B/Test-B-2000-01-01-00-00.mp3</Key></Contents>
<Contents><Key>recordings/Test/nested/Test-2000-01-01-00-00.mp3</Key></Contents>
<Contents><Key>recordings/Test/Other-2000-01-01-00-00.mp3</Key></Contents>
</ListBucketResult>`, old, recent)
		case http.MethodDelete:
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/bucket/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	cfg := testS3Recorder()
	cfg.S3Endpoint = server.URL
	cfg.RetentionDays = 1
	recorder := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	// A rename keeps the file prefix, so the old objects stay owned.
	updated := *cfg
	updated.Name = "After"
	if err := recorder.UpdateConfig(&updated); err != nil {
		t.Fatal(err)
	}
	snapshot := recorder.Config()
	(&Manager{}).cleanupS3Files(&snapshot)

	mu.Lock()
	defer mu.Unlock()
	want := []string{"recordings/Test/Test-2000-01-01-00-00.mp3", "recordings/Test/Test-2000-01-01-02-00.mp3"}
	if !slices.Equal(listed, []string{"recordings/Test/"}) || !slices.Equal(deleted, want) {
		t.Fatalf("listed = %v, deleted = %v; want [recordings/Test/], %v", listed, deleted, want)
	}
}

// onLog runs fn when a record with message is logged.
type onLog struct {
	slog.Handler
	message string
	fn      func()
}

func (h onLog) Handle(_ context.Context, r slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if r.Message == h.message {
		h.fn()
	}
	return nil
}

// A retention saved as 0 (keep forever) between the cleanup's check and its S3
// step must not turn into a cutoff of now. Not parallel: it swaps the default logger.
func TestCleanupKeepsTheRetentionItChecked(t *testing.T) {
	hourAgo := time.Now().Add(-time.Hour)
	var lists, deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			return
		}
		lists.Add(1)
		_, _ = fmt.Fprintf(w, `<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated><Contents><Key>recordings/Test/Test-%s.mp3</Key><LastModified>%s</LastModified></Contents></ListBucketResult>`,
			hourAgo.Format(recordingTimestampLayout), hourAgo.UTC().Format(time.RFC3339))
	}))
	t.Cleanup(server.Close)

	cfg := testS3Recorder()
	cfg.S3Endpoint, cfg.StorageMode, cfg.RetentionDays = server.URL, types.StorageBoth, 1
	cfg.LocalPath = filepath.Join(t.TempDir(), "missing")
	recorder := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	keepForever := func() {
		updated := recorder.Config()
		updated.RetentionDays = 0
		if err := recorder.UpdateConfig(&updated); err != nil {
			t.Error(err)
		}
	}
	previous, previousOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
	defer func() { slog.SetDefault(previous); log.SetOutput(previousOutput); log.SetFlags(previousFlags) }()
	slog.SetDefault(slog.New(onLog{slog.Default().Handler(), "cleanup: failed to read local directory", keepForever}))
	(&Manager{outbox: recorder.outbox, recorders: map[string]*GenericRecorder{cfg.ID: recorder}}).runCleanup()

	if recorder.Config().RetentionDays != 0 || lists.Load() != 1 || deletes.Load() != 0 {
		t.Fatalf("retention = %d, S3 lists = %d, deletes = %d; want 0, 1, 0", recorder.Config().RetentionDays, lists.Load(), deletes.Load())
	}
}
