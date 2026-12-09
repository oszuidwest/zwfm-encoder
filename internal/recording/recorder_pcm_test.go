package recording

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func inProcessRecorder(t *testing.T, id string, codec types.Codec, mode types.RecordingMode) *GenericRecorder {
	t.Helper()
	cfg := localOnDemandRecorder(t, id)
	cfg.Codec, cfg.RecordingMode = codec, mode
	return newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
}

func testPCM(frames int, seed uint32) []byte {
	pcm := make([]byte, frames*frameBytes)
	for i := range pcm {
		seed = seed*1664525 + 1013904223
		pcm[i] = byte(seed >> 24)
	}
	return pcm
}

func muxed(pcm []byte) []byte {
	return pcmts.NewMuxer().AppendBlock(nil, pcm)
}

func writeChunks(r *GenericRecorder, pcm []byte) {
	const chunk = 10 * pcmts.BlockBytes
	for len(pcm) > 0 {
		n := min(len(pcm), chunk)
		r.WriteAudio(pcm[:n])
		pcm = pcm[n:]
	}
}

func replaceSink(t *testing.T, wrap func(*os.File) io.Writer) {
	t.Helper()
	previous := inProcessRecordingSink
	inProcessRecordingSink = wrap
	t.Cleanup(func() { inProcessRecordingSink = previous })
}

func TestPCMRecordingMuxesEachSegment(t *testing.T) {
	neverRotate(t)
	r := inProcessRecorder(t, "pcm-rotate", types.CodecPCM, types.RecordingHourly)
	first := startCaptureTestRecorder(t, r)
	before, after := testPCM(12*pcmts.BlockFrames, 1), testPCM(8*pcmts.BlockFrames+7, 2) // and a tail at stop
	writeChunks(r, before)
	rotateTestRecorder(r)
	second := r.currentFile()
	writeChunks(r, after)
	r.Stop()
	assertRecordedCapture(t, first, muxed(before))
	assertRecordedCapture(t, second, muxed(after))
}

func TestPCMRecordingWritesEachBlockBeforeTheNext(t *testing.T) {
	r := inProcessRecorder(t, "pcm-sync", types.CodecPCM, types.RecordingOnDemand)
	file := startCaptureTestRecorder(t, r)
	block := testPCM(pcmts.BlockFrames, 1)
	want := muxed(block)
	r.WriteAudio(block)
	if !WaitFor(3*time.Second, func() bool {
		info, err := os.Stat(file)
		return err == nil && info.Size() == int64(len(want))
	}) {
		t.Fatal("a whole block did not reach the file while the recording ran")
	}
	var synced int64
	err := errRecorderClosed
	r.do(func() {
		err = r.run.seg.output.sync()
		synced = r.run.seg.output.ticket.SyncedBytes
	})
	if err != nil || synced != int64(len(want)) {
		t.Fatalf("sync() = %v with %d bytes synced, want %d", err, synced, len(want))
	}
	r.Stop()
	assertRecordedCapture(t, file, want)
}

func TestInProcessRecordingWithoutInputAudioIsDiscarded(t *testing.T) {
	for _, tc := range []struct {
		codec         types.Codec
		silenceFilled bool
	}{{types.CodecPCM, false}, {types.CodecPCM, true}, {types.CodecOpus, false}, {types.CodecOpus, true}} {
		t.Run(string(tc.codec)+"/silenceFilled="+strconv.FormatBool(tc.silenceFilled), func(t *testing.T) {
			r := inProcessRecorder(t, "empty", tc.codec, types.RecordingOnDemand)
			file := startCaptureTestRecorder(t, r)
			if tc.silenceFilled && !WaitFor(5*time.Second, func() bool {
				info, err := os.Stat(file)
				return err == nil && info.Size() > 0
			}) {
				t.Fatal("the recorder did not fill the outage with silence")
			}
			r.Stop()
			assertNoRecording(t, file)
			if _, ok := ticketFor(r.outbox, file); ok {
				t.Fatal("ticket left for a discarded recording")
			}
		})
	}
}

type failingWriter struct {
	w    io.Writer
	left int
}

var errDiskFull = errors.New("no space left on device")

func (f *failingWriter) Write(p []byte) (int, error) {
	if len(p) <= f.left {
		f.left -= len(p)
		return f.w.Write(p)
	}
	n, err := f.w.Write(p[:f.left])
	f.left = 0
	if err != nil {
		return n, err
	}
	return n, errDiskFull
}

func TestPCMRecordingWriteFailureQuarantinesTheFile(t *testing.T) {
	blocks := testPCM(10*pcmts.BlockFrames, 1)
	for _, tc := range []struct {
		name string
		kept int
		run  func(t *testing.T, r *GenericRecorder)
	}{
		{"while recording", 3 * pcmts.PacketSize, func(t *testing.T, r *GenericRecorder) {
			writeUntilRecorderLeavesRunning(t, r)
			if state := r.Status().State; state != types.ProcessError {
				t.Fatalf("recorder state = %q, want %q", state, types.ProcessError)
			}
		}},
		// Only the tail block, written when stdin closes, fails.
		{"at stop", len(muxed(blocks)), func(_ *testing.T, r *GenericRecorder) {
			r.WriteAudio(append(slices.Clone(blocks), testPCM(7, 2)...))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replaceSink(t, func(f *os.File) io.Writer { return &failingWriter{w: f, left: tc.kept} })
			cfg := localOnDemandRecorder(t, "pcm-fail")
			cfg.Codec = types.CodecPCM
			r, events := errorTestRecorder(t, cfg)
			file := startCaptureTestRecorder(t, r)
			tc.run(t, r)
			r.Stop()
			if data, err := os.ReadFile(file); err != nil || len(data) != tc.kept || data[0] != 0x47 { //nolint:gosec // Test temp recording.
				t.Fatalf("failed recording = %d bytes, %v; want the %d bytes written before the failure", len(data), err, tc.kept)
			}
			assertRecordingQuarantined(t, r, file)
			assertSingleRecorderError(t, r, events, file, errDiskFull.Error())
		})
	}
}

// heldWriter holds its first write like an unresponsive network share.
type heldWriter struct {
	w                io.Writer
	entered, release chan struct{}
	held             bool
}

func (h *heldWriter) Write(p []byte) (int, error) {
	if !h.held {
		h.held = true
		close(h.entered)
		<-h.release
	}
	return h.w.Write(p)
}

// A held write keeps the file open until it returns, and the run fails: the
// drain timeout cancels a stuck writer, and the stop escalation kills the encoder.
func TestPCMRecordingHeldWriteIsWaitedForAndQuarantined(t *testing.T) {
	previousDrain, previousStop, previousKill := writerDrainTimeout, processStopTimeout, processKillTimeout
	writerDrainTimeout, processStopTimeout, processKillTimeout = 50*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		writerDrainTimeout, processStopTimeout, processKillTimeout = previousDrain, previousStop, previousKill
	})
	for _, tc := range []struct {
		name    string
		frames  int
		stuck   bool // a second chunk blocks the writer in WriteStdin
		wantErr string
	}{
		{"stuck writer", 10 * pcmts.BlockFrames, true, "timed out"},
		{"block write past the escalation", 10 * pcmts.BlockFrames, false, pcmts.ErrKilled.Error()},
		{"tail write past the escalation", 7, false, pcmts.ErrKilled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			replaceSink(t, func(f *os.File) io.Writer { return &heldWriter{w: f, entered: entered, release: release} })
			cfg := localOnDemandRecorder(t, "pcm-held")
			cfg.Codec = types.CodecPCM
			r, events := errorTestRecorder(t, cfg)
			file := startCaptureTestRecorder(t, r)
			r.WriteAudio(testPCM(tc.frames, 1))
			if tc.frames >= pcmts.BlockFrames {
				<-entered // A block write is held before the stop starts.
			}
			if tc.stuck {
				r.WriteAudio(testPCM(10*pcmts.BlockFrames, 2))
			}
			stopped := make(chan struct{})
			go func() { r.Stop(); close(stopped) }()
			select {
			case <-stopped:
				t.Fatal("stop finalized the recording during a held write")
			case <-time.After(time.Second):
			}
			close(release)
			<-stopped
			assertRecordingQuarantined(t, r, file)
			assertRecorderErrorEvent(t, events, filepath.Base(file), tc.wantErr)
		})
	}
}

// A Start after a Stop restarts the healthy recorders while another still
// waits for a held write; the held file stays open until the write returns,
// then its recorder restarts too.
func TestManagerStartDoesNotWaitForHeldFinalization(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	replaceSink(t, func(f *os.File) io.Writer {
		w := io.Writer(f)
		if strings.HasPrefix(filepath.Base(f.Name()), "held-") {
			once.Do(func() { w = &heldWriter{w: f, entered: entered, release: release} })
		}
		return w
	})
	cfgs := []*types.Recorder{localOnDemandRecorder(t, "held"), localOnDemandRecorder(t, "healthy")}
	for _, cfg := range cfgs {
		cfg.Codec, cfg.RecordingMode = types.CodecPCM, types.RecordingHourly
	}
	m, held := newTestManager(t, cfgs[0])
	if err := m.AddRecorder(cfgs[1]); err != nil {
		t.Fatal(err)
	}
	healthy := m.recorders["healthy"]
	unhold := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unhold)
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	waitForRecorderState(t, held, types.ProcessRunning)
	seg := held.currentSegment()
	held.WriteAudio(testPCM(10*pcmts.BlockFrames, 1))
	<-entered

	stopped := make(chan error, 1)
	go func() { stopped <- m.Stop() }()
	waitForRecorderState(t, healthy, types.ProcessStopped)
	started := make(chan error, 1)
	go func() { started <- m.Start() }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start waited for the held finalization")
	}
	waitForRecorderState(t, healthy, types.ProcessRunning)
	if got := held.Status().State; got != types.ProcessStopping {
		t.Fatalf("held recorder state = %s, want %s", got, types.ProcessStopping)
	}
	owned, err := seg.output.file.Stat()
	named, pathErr := os.Stat(seg.file)
	if err != nil || pathErr != nil || !os.SameFile(owned, named) {
		t.Fatalf("the held file was closed or removed under its write: %v, %v", err, pathErr)
	}
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned during a held write: %v", err)
	default:
	}

	unhold()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	waitForRecorderState(t, held, types.ProcessRunning)
}

func TestPCMRecordingReplacedDuringRecordingIsLeftAlone(t *testing.T) {
	endpoint, uploads := conditionalPutServer(t, "", func(http.ResponseWriter, string) bool { return false })
	cfg := testS3Recorder()
	cfg.Codec, cfg.RecordingMode, cfg.StorageMode = types.CodecPCM, types.RecordingOnDemand, types.StorageBoth
	cfg.LocalPath, cfg.S3Endpoint = t.TempDir(), endpoint
	r, events := errorTestRecorder(t, cfg)
	file := startCaptureTestRecorder(t, r)
	writeChunks(r, testPCM(10*pcmts.BlockFrames, 1))
	if !WaitFor(3*time.Second, func() bool { info, err := os.Stat(file); return err == nil && info.Size() > 0 }) {
		t.Fatal("no audio reached the recording")
	}
	other := filepath.Join(t.TempDir(), "foreign")
	if err := os.WriteFile(other, []byte("pre-existing recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows protects the open reservation from replacement: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Rename(other, file); err != nil {
		t.Fatal(err)
	}
	writeChunks(r, testPCM(10*pcmts.BlockFrames, 2))
	r.Stop()
	deliverDue(t, r)
	if got := len(uploads()); got != 0 {
		t.Errorf("uploaded unrelated replacement %d times", got)
	}
	assertRecordedCapture(t, file, []byte("pre-existing recording"))
	assertRecorderErrorEvent(t, events, filepath.Base(file), "replaced")
}

func TestPCMRecordingDecodesBitExactWithFFmpeg(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil && os.Getenv("REQUIRE_FFMPEG") == "" { // Required in CI: run and fail.
		t.Skip("ffmpeg not available")
	}
	r := inProcessRecorder(t, "pcm-golden", types.CodecPCM, types.RecordingOnDemand)
	file := startCaptureTestRecorder(t, r)
	pcm := testPCM(150*pcmts.BlockFrames+100, 7)
	blocks := pcm[:150*pcmts.BlockBytes]
	writeChunks(r, blocks)
	// A crash leaves every block written so far.
	var interrupted []byte
	if !WaitFor(3*time.Second, func() bool {
		data, err := os.ReadFile(file) //nolint:gosec // Test temp recording.
		interrupted = data
		return err == nil && len(data) == len(muxed(blocks))
	}) {
		t.Fatalf("the running recording holds %d bytes, want %d", len(interrupted), len(muxed(blocks)))
	}
	writeChunks(r, pcm[len(blocks):])
	r.Stop()
	if status := r.Status(); status.AudioDrops != 0 {
		t.Fatalf("recorder dropped %d chunks", status.AudioDrops)
	}
	snapshot := filepath.Join(t.TempDir(), "interrupted.ts")
	if err := os.WriteFile(snapshot, interrupted, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		want       []byte
	}{
		{"finished", file, pcm},
		{"interrupted", snapshot, blocks},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, ffmpegPath, "-nostdin", "-v", "error", "-i", tc.path, //nolint:gosec // G204: FFmpeg from PATH, test arguments.
			"-map", "0:a", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		decoded, err := cmd.Output()
		cancel()
		if err != nil || stderr.Len() > 0 {
			t.Fatalf("ffmpeg cannot decode the %s recording: %v\n%s", tc.name, err, stderr.String())
		}
		if !bytes.Equal(decoded, tc.want) {
			t.Fatalf("%s recording decoded to %d bytes, first difference at %d; want the %d recorded bytes",
				tc.name, len(decoded), firstDifference(decoded, tc.want), len(tc.want))
		}
	}
}

// A stop that a stuck write keeps from finishing returns after
// recorderCloseTimeout; the recording is quarantined once the write returns.
func TestStopWaitIsBoundedByHeldWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		stop    func(*Manager, types.Recorder) error
		wantErr error // An update is applied, so it reports no error.
	}{
		"StopRecorder":   {func(m *Manager, cfg types.Recorder) error { return m.StopRecorder(cfg.ID) }, errStillFinalizing},
		"Manager.Stop":   {func(m *Manager, _ types.Recorder) error { return m.Stop() }, errStillFinalizing},
		"UpdateRecorder": {func(m *Manager, cfg types.Recorder) error { cfg.Enabled = false; return m.UpdateRecorder(&cfg) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				replaceSink(t, func(f *os.File) io.Writer { return &heldWriter{w: f, entered: entered, release: release} })
				cfg := localOnDemandRecorder(t, "held")
				cfg.Codec = types.CodecPCM
				m, r := startedTestManager(t, cfg)
				unhold := sync.OnceFunc(func() { close(release) })
				t.Cleanup(unhold)
				if err := m.StartRecorder(cfg.ID); err != nil {
					t.Fatal(err)
				}
				waitForRecorderState(t, r, types.ProcessRunning)
				file := r.currentFile()
				r.WriteAudio(testPCM(pcmts.BlockFrames, 1))
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("write did not start")
				}
				r.WriteAudio(testPCM(10*pcmts.BlockFrames, 2)) // Keeps the writer stuck.
				start := time.Now()
				defer time.AfterFunc(recorderCloseTimeout+time.Second, unhold).Stop()
				if err := tc.stop(m, *cfg); !errors.Is(err, tc.wantErr) || time.Since(start) != recorderCloseTimeout {
					t.Fatalf("stop returned %v at %v", err, time.Since(start))
				}
				unhold()
				waitForRecorderState(t, r, types.ProcessStopped)
				assertRecordingQuarantined(t, r, file)
			})
		})
	}
}

// A stop that starts waiting after a removal keeps its own deadline: the
// removal giving up on a held write does not report that stop as done.
func TestStopAfterRemovalKeepsItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		replaceSink(t, func(f *os.File) io.Writer { return &heldWriter{w: f, entered: entered, release: release} })
		cfg := localOnDemandRecorder(t, "removed")
		cfg.Codec = types.CodecPCM
		m, r := startedTestManager(t, cfg)
		unhold := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unhold)
		if err := m.StartRecorder(cfg.ID); err != nil {
			t.Fatal(err)
		}
		waitForRecorderState(t, r, types.ProcessRunning)
		r.WriteAudio(testPCM(pcmts.BlockFrames, 1))
		<-entered
		r.WriteAudio(testPCM(10*pcmts.BlockFrames, 2)) // Keeps the writer stuck.
		wait := m.BeginStop()
		go func() { _ = m.RemoveRecorder(cfg.ID) }()
		time.Sleep(time.Second)
		start := time.Now()
		if err := wait(); !errors.Is(err, errStillFinalizing) || time.Since(start) != recorderCloseTimeout {
			t.Fatalf("stop returned %v at %v", err, time.Since(start))
		}
		unhold()
		synctest.Wait() // The helper finishes the file before the test dirs go.
	})
}

// One deadline covers all channels: a later one does not get a fresh budget.
func TestAwaitStoppedSharesOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, never := make(chan struct{}), make(chan struct{})
		time.AfterFunc(recorderCloseTimeout/2, func() { close(first) })
		start := time.Now()
		if err := awaitStopped(first, never); !errors.Is(err, errStillFinalizing) || time.Since(start) != recorderCloseTimeout {
			t.Fatalf("awaitStopped returned %v at %v", err, time.Since(start))
		}
	})
}
