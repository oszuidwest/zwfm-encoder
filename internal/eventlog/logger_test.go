package eventlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

func TestDefaultLogPathIsInsideDefaultLogDir(t *testing.T) {
	t.Parallel()

	// The tray's "Show Logs Folder" opens DefaultLogDir; the event log file
	// must live directly inside it.
	if got, want := DefaultLogPath(8080), filepath.Join(DefaultLogDir(8080), "encoder.jsonl"); got != want {
		t.Errorf("DefaultLogPath() = %q, want %q", got, want)
	}
}

func TestLoggerSeparatesExistingTailOnReopen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tail string
		want       []string
	}{
		{name: "empty", want: []string{"new"}},
		{name: "terminated", tail: "\n", want: []string{"new"}},
		{name: "valid unterminated", tail: `{"type":"stream_started","msg":"old"}`, want: []string{"new", "old"}},
		{name: "fragment", tail: `{"type":`, want: []string{"new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "encoder.jsonl")
			if err := os.WriteFile(path, []byte(tc.tail), 0o600); err != nil {
				t.Fatal(err)
			}
			logger, err := NewLogger(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = logger.Close() }()
			if err := logger.Log(&Event{Type: InputRestored, Message: "new"}); err != nil {
				t.Fatal(err)
			}
			events, _, err := ReadLast(path, 10, 0, FilterAll)
			if err != nil {
				t.Fatal(err)
			}
			assertMessages(t, events, tc.want)
			data, err := os.ReadFile(path) //nolint:gosec // Test-controlled temporary log path.
			if err != nil {
				t.Fatal(err)
			}
			sep := "\n"
			if tc.tail == "" || strings.HasSuffix(tc.tail, "\n") {
				sep = ""
			}
			if !strings.HasPrefix(string(data), tc.tail+sep+"{") {
				t.Fatalf("existing tail changed or got an extra separator: %q", data)
			}
		})
	}
}

// The tail newline must bypass the RollingWriter: written through it, the
// newline would rotate the only previous event out of the retained logs.
func TestLoggerTailBoundaryDoesNotRotateAwayPreviousEvent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"input_lost","msg":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logger, err := newLogger(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	if err := logger.Log(&Event{Type: InputRestored, Message: "new"}); err != nil {
		t.Fatal(err)
	}
	events, _, err := ReadLast(path, 10, 0, FilterAll)
	if err != nil {
		t.Fatal(err)
	}
	assertMessages(t, events, []string{"new", "old"})
}

func TestLoggerStartsWhenTailCannotBeRepaired(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("write-only file modes are POSIX-specific")
	}
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":`), 0o200); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil { //nolint:gosec // Test-controlled temporary log path.
		_ = f.Close()
		t.Skip("file modes do not restrict reads for this user")
	}
	logger, err := NewLogger(path)
	if err != nil {
		t.Fatalf("NewLogger() with an unreadable tail = %v, want a working logger", err)
	}
	defer func() { _ = logger.Close() }()
	if err := logger.Log(&Event{Type: InputRestored, Message: "new"}); err != nil {
		t.Fatal(err)
	}
}

func TestReadLastReturnsNewestWithLimitOffsetAndHasMore(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	events := make([]Event, 0, 10)
	for i := range 10 {
		events = append(events, Event{
			Timestamp: time.Date(2026, 6, 12, 12, i, 0, 0, time.UTC),
			Type:      StreamStarted,
			Message:   string(rune('a' + i)),
		})
	}
	writeEvents(t, path, events)
	got, hasMore, err := ReadLast(path, 3, 2, FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if !hasMore {
		t.Fatal("ReadLast() hasMore = false, want true")
	}
	wantMessages := []string{"h", "g", "f"}
	assertMessages(t, got, wantMessages)
}
func TestReadLastFiltersAndSkipsMalformedLines(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	lines := []string{
		mustMarshal(t, &Event{Type: StreamStarted, Message: "stream-old"}),
		"not-json",
		mustMarshal(t, &Event{Type: RecorderStarted, Message: "recorder-old"}),
		mustMarshal(t, &Event{Type: SilenceStart, Message: "audio"}),
		mustMarshal(t, &Event{Type: RecorderStopped, Message: "recorder-new"}),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	got, hasMore, err := ReadLast(path, 2, 0, FilterRecorder)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if hasMore {
		t.Fatal("ReadLast() hasMore = true, want false")
	}
	wantMessages := []string{"recorder-new", "recorder-old"}
	assertMessages(t, got, wantMessages)
}
func TestReadLastIncludesRotatedLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	writeEvents(t, util.RotatedPath(path), []Event{
		{Type: StreamStarted, Message: "oldest"},
		{Type: StreamRetry, Message: "older"},
	})
	writeEvents(t, path, []Event{
		{Type: StreamStable, Message: "newer"},
		{Type: StreamStopped, Message: "newest"},
	})
	got, hasMore, err := ReadLast(path, 4, 0, FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if hasMore {
		t.Fatal("ReadLast() hasMore = true, want false")
	}
	wantMessages := []string{"newest", "newer", "older", "oldest"}
	assertMessages(t, got, wantMessages)
}

// A restart restores the upload overdue state from the newest overdue or
// cleared event, in the current log or else in the rotated one.
func TestUploadOverdueOpenReadsNewestOverdueEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		rotated, current []EventType // Oldest first.
		want             bool
	}{
		{name: "no events"},
		{name: "open", current: []EventType{UploadOverdue, StreamStarted}, want: true},
		{name: "cleared", current: []EventType{UploadOverdue, UploadOverdueCleared}},
		{name: "open in the rotated log", rotated: []EventType{UploadOverdue}, current: []EventType{StreamStarted}, want: true},
		{name: "cleared after a rotation", rotated: []EventType{UploadOverdue}, current: []EventType{UploadOverdueCleared}},
		{name: "open after a rotation", rotated: []EventType{UploadOverdueCleared}, current: []EventType{UploadOverdue}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "encoder.jsonl")
			for file, kinds := range map[string][]EventType{util.RotatedPath(path): tc.rotated, path: tc.current} {
				var events []Event
				for _, kind := range kinds {
					events = append(events, Event{Type: kind})
				}
				writeEvents(t, file, events)
			}
			logger, err := NewLogger(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = logger.Close() })
			if open, err := logger.UploadOverdueOpen(); err != nil || open != tc.want {
				t.Fatalf("UploadOverdueOpen() = %t, %v; want %t", open, err, tc.want)
			}
		})
	}
}

func TestReadLastHandlesLineLongerThanChunk(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	longMessage := strings.Repeat("x", int(tailReadChunkSize)+1024)
	writeEvents(t, path, []Event{
		{Type: StreamStarted, Message: longMessage},
		{Type: StreamStable, Message: "short"},
	})
	got, hasMore, err := ReadLast(path, 2, 0, FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if hasMore {
		t.Fatal("ReadLast() hasMore = true, want false")
	}
	assertMessages(t, got, []string{"short", longMessage})
}

func TestReadLastReadsVeryLongLineInLinearMemory(t *testing.T) {
	// Keep this test serial: it measures process-wide allocation.
	const lineSize = 4 << 20
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	// Unique content per position, so chunks joined out of order do not match.
	var long strings.Builder
	for i := 0; long.Len() < lineSize; i++ {
		fmt.Fprintf(&long, "%07d ", i)
	}
	writeEvents(t, path, []Event{
		{Type: StreamStarted, Message: "first"},
		{Type: UploadFailed, Message: long.String()},
		{Type: StreamStable, Message: "last"},
	})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, _, err := ReadLast(path, 3, 0, FilterAll)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	assertMessages(t, got, []string{"last", long.String(), "first"})
	// Rejoining the line for every chunk allocates about 64 times its size.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 8*lineSize {
		t.Errorf("ReadLast() allocated %d bytes for a %d-byte line", alloc, lineSize)
	}
}

func TestReadLinesReverseSplitsChunkThatStartsWithNewline(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	// The last chunk starts with the newline that ends the first line.
	long := strings.Repeat("x", int(tailReadChunkSize)-1)
	if err := os.WriteFile(path, []byte("first\n"+long), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	var got []string
	err := readLinesReverse(path, func(line []byte) (bool, error) {
		got = append(got, string(line))
		return true, nil
	})
	if err != nil {
		t.Fatalf("readLinesReverse() error = %v", err)
	}
	if len(got) != 2 || got[0] != long || got[1] != "first" {
		t.Fatalf("readLinesReverse() returned %d lines, want the long line and then %q", len(got), "first")
	}
}

func TestLoggerRotatesWhenSizeLimitIsReached(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	logger, err := newLogger(path, 1)
	if err != nil {
		t.Fatalf("newLogger() error = %v", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}()
	// The first event always lands (an empty log is never rotated); the
	// second event pushes past the 1-byte cap and rotates the first one out.
	if err := logger.Log(&Event{Type: StreamStarted, Message: "rotated"}); err != nil {
		t.Fatalf("Log() error = %v", err)
	}
	if err := logger.Log(&Event{Type: StreamStopped, Message: "active"}); err != nil {
		t.Fatalf("Log() error = %v", err)
	}
	rotatedInfo, err := os.Stat(util.RotatedPath(path))
	if err != nil {
		t.Fatalf("stat rotated log: %v", err)
	}
	if rotatedInfo.Size() == 0 {
		t.Fatal("rotated log is empty")
	}
	got, hasMore, err := ReadLast(path, 2, 0, FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if hasMore {
		t.Fatal("ReadLast() hasMore = true, want false")
	}
	assertMessages(t, got, []string{"active", "rotated"})
}

func TestLoggerToleratesRotationFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")

	// A non-empty directory at the rollover path makes the rotation rename
	// fail on every platform. Logging must carry on in the active file.
	rotated := util.RotatedPath(path)
	if err := os.Mkdir(rotated, 0o750); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(rotated, "block"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	logger, err := newLogger(path, 1)
	if err != nil {
		t.Fatalf("newLogger() error = %v", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}()
	if err := logger.Log(&Event{Type: StreamStarted, Message: "first"}); err != nil {
		t.Fatalf("Log() error = %v", err)
	}
	// This write triggers a rotation attempt that cannot rename; it must
	// neither fail nor lose the event.
	if err := logger.Log(&Event{Type: StreamStopped, Message: "second"}); err != nil {
		t.Fatalf("Log() after blocked rotation error = %v", err)
	}

	//nolint:gosec // Test reads a controlled temp path.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read active log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("active log has %d lines, want 2:\n%s", len(lines), data)
	}
}

// A rotation between reading the active and the rotated file must not repeat
// one generation and skip the one before it.
func TestReadLastRereadsWhenTheLogRotatesBetweenReads(t *testing.T) {
	// Keep this test serial: the injected readEventLogReverse is package-wide.
	if runtime.GOOS == "windows" {
		t.Skip("an open log cannot be renamed on Windows, so the rotation fails")
	}
	original := readEventLogReverse
	t.Cleanup(func() { readEventLogReverse = original })
	for _, tc := range []struct {
		name      string
		rotations int
		want      []string
		wantErr   error
	}{
		{name: "once", rotations: 1, want: []string{"after 1", "before"}},
		{name: "every read", rotations: maxReadAttempts, wantErr: errLogRotating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "encoder.jsonl")
			logger, err := newLogger(path, 1)
			if err != nil {
				t.Fatalf("newLogger() error = %v", err)
			}
			defer func() { _ = logger.Close() }()
			if err := logger.Log(&Event{Type: StreamStarted, Message: "before"}); err != nil {
				t.Fatal(err)
			}
			rotations := 0
			readEventLogReverse = func(filePath string, handle func([]byte) (bool, error)) error {
				err := original(filePath, handle)
				if filePath == path && rotations < tc.rotations {
					// With a 1-byte cap, every event rotates the previous one out.
					rotations++
					if err := logger.Log(&Event{Type: StreamStarted, Message: "after " + strconv.Itoa(rotations)}); err != nil {
						t.Fatal(err)
					}
				}
				return err
			}
			events, _, err := ReadLast(path, 2, 0, FilterAll)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ReadLast() error = %v, want %v", err, tc.wantErr)
			}
			assertMessages(t, events, tc.want)
		})
	}
}

// A rotated file that cannot be opened is not a rotation: ReadLast must still
// return the newest events, which the active file holds.
func TestReadLastReadsAroundUnreadableRotatedLog(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not block reads on Windows")
	}
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	// Two active events answer a read of one, plus the one that sets hasMore.
	writeEvents(t, path, []Event{{Type: StreamStarted, Message: "older"}, {Type: StreamStarted, Message: "newer"}})
	rotated := util.RotatedPath(path)
	writeEvents(t, rotated, []Event{{Type: StreamStarted, Message: "rotated"}})
	if err := os.Chmod(rotated, 0o200); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(rotated); err == nil { //nolint:gosec // Test-controlled temporary log path.
		_ = f.Close()
		t.Skip("file modes do not restrict reads for this user")
	}
	events, _, err := ReadLast(path, 1, 0, FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	assertMessages(t, events, []string{"newer"})
}

func TestLoggerSeqDoesNotIncrementOnFailedWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	logger, err := NewLogger(path)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	// Close is terminal: a later Log must fail and leave the change signal
	// untouched. (Writer recovery is covered by the util.RollingWriter
	// tests.)
	if err := logger.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := logger.Log(&Event{Type: StreamStarted, Message: "doomed"}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Log() after Close error = %v, want os.ErrClosed", err)
	}
	if got := logger.Seq(); got != 0 {
		t.Fatalf("Seq() after failed write = %d, want 0", got)
	}
}

func TestLoggerLogIsSafeForConcurrentUseWithSharedEvent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	logger, err := NewLogger(path)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}()

	// All goroutines share one zero-timestamp event: the timestamp fill in
	// Log races unless the logger serializes the whole operation, and the
	// race detector flags any regression.
	const writers = 8
	event := &Event{Type: StreamStarted, Message: "shared"}
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			if err := logger.Log(event); err != nil {
				t.Errorf("Log() error = %v", err)
			}
		})
	}
	wg.Wait()
	if got := logger.Seq(); got != writers {
		t.Fatalf("Seq() = %d, want %d", got, writers)
	}
}

func TestFilterAudioMatchesSilenceAndChannelImbalance(t *testing.T) {
	t.Parallel()
	audio := []EventType{
		ChannelImbalanceStart, ChannelImbalanceEnd, SilenceStart, SilenceEnd, AudioDumpReady, InputLost, InputRestored,
	}
	for _, ty := range audio {
		if !matchesFilter(ty, FilterAudio) {
			t.Errorf("matchesFilter(%s, FilterAudio) = false, want true", ty)
		}
		if matchesFilter(ty, FilterStream) || matchesFilter(ty, FilterRecorder) {
			t.Errorf("matchesFilter(%s) matched a non-audio filter", ty)
		}
	}
}
func TestReadLastIncludesChannelImbalanceUnderAudioFilter(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	writeEvents(t, path, []Event{
		{Type: StreamStarted, Message: "stream"},
		{Type: ChannelImbalanceStart, Message: "imbalance-start"},
		{Type: ChannelImbalanceEnd, Message: "imbalance-end"},
	})
	got, _, err := ReadLast(path, 10, 0, FilterAudio)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	assertMessages(t, got, []string{"imbalance-end", "imbalance-start"})
}

func TestLogStreamPersistsModeInDetails(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "encoder.jsonl")
	logger, err := NewLogger(path)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	if err := logger.LogStream(
		StreamStarted,
		"stream-1",
		"Main Stream",
		"listener",
		"Listening on 0.0.0.0:9000",
		"",
		0,
	); err != nil {
		t.Fatalf("LogStream() error = %v", err)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	//nolint:gosec // Test reads a controlled temp path.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	var event struct {
		Details StreamDetails `json:"details"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}
	if got := event.Details.Mode; got != "listener" {
		t.Fatalf("details.mode = %q, want listener", got)
	}
}

func writeEvents(t testing.TB, path string, events []Event) {
	t.Helper()
	//nolint:gosec // Test path is under t.TempDir.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	encoder := json.NewEncoder(file)
	for i := range events {
		if err := encoder.Encode(&events[i]); err != nil {
			_ = file.Close()
			t.Fatalf("encode event: %v", err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close log: %v", err)
	}
}

func mustMarshal(t *testing.T, event *Event) string {
	t.Helper()
	data, err := json.Marshal(&event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	return string(data)
}
func assertMessages(t *testing.T, got []Event, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len(events) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Message != want[i] {
			t.Fatalf("events[%d].Message = %q, want %q", i, got[i].Message, want[i])
		}
	}
}
