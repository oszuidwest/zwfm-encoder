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
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// pcmRecorder returns a local on-demand PCM recorder whose FFmpeg path does
// not exist, so only the in-process encoder can write its files.
func pcmRecorder(t *testing.T, id string, mode types.RecordingMode) *GenericRecorder {
	t.Helper()
	cfg := localOnDemandRecorder(t, id)
	cfg.Codec, cfg.RecordingMode = types.CodecPCM, mode
	return newTestRecorder(t, GenericRecorderConfig{Recorder: cfg, FFmpegPath: filepath.Join(t.TempDir(), "no-ffmpeg")})
}

// testPCM returns frames of stereo s16le noise that differs per seed.
func testPCM(frames int, seed uint32) []byte {
	pcm := make([]byte, frames*frameBytes)
	for i := range pcm {
		seed = seed*1664525 + 1013904223
		pcm[i] = byte(seed >> 24)
	}
	return pcm
}

// muxed is pcm as one transport stream, as a file of a single segment holds it.
func muxed(pcm []byte) []byte {
	return pcmts.NewMuxer().AppendBlock(nil, pcm)
}

// writeChunks feeds pcm to r in 100 ms capture chunks.
func writeChunks(r *GenericRecorder, pcm []byte) {
	const chunk = 10 * pcmts.BlockBytes
	for len(pcm) > 0 {
		n := min(len(pcm), chunk)
		r.WriteAudio(pcm[:n])
		pcm = pcm[n:]
	}
}

// replaceSink makes PCM segments write through wrap until t ends.
func replaceSink(t *testing.T, wrap func(*os.File) io.Writer) {
	t.Helper()
	previous := pcmRecordingSink
	pcmRecordingSink = wrap
	t.Cleanup(func() { pcmRecordingSink = previous })
}

func TestPCMRecordingIsMuxedInProcess(t *testing.T) {
	r := pcmRecorder(t, "pcm", types.RecordingOnDemand)
	file := startCaptureTestRecorder(t, r)
	pcm := testPCM(25*pcmts.BlockFrames+7, 1) // The tail becomes a short block.
	writeChunks(r, pcm)
	r.Stop()
	assertRecordedCapture(t, file, muxed(pcm))
}

func TestPCMRecordingRotationStartsANewTransportStream(t *testing.T) {
	neverRotate(t)
	r := pcmRecorder(t, "pcm-rotate", types.RecordingHourly)
	first := startCaptureTestRecorder(t, r)
	before, after := testPCM(12*pcmts.BlockFrames, 1), testPCM(8*pcmts.BlockFrames, 2)
	writeChunks(r, before)
	rotateTestRecorder(r)
	second := r.currentFile()
	writeChunks(r, after)
	r.Stop()
	assertRecordedCapture(t, first, muxed(before))
	assertRecordedCapture(t, second, muxed(after))
}

func TestPCMRecordingWritesEachBlockBeforeTheNext(t *testing.T) {
	r := pcmRecorder(t, "pcm-sync", types.RecordingOnDemand)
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

func TestPCMRecordingWithoutInputAudioIsDiscarded(t *testing.T) {
	for _, silenceFilled := range []bool{false, true} {
		name := "nothing written"
		if silenceFilled {
			name = "silence filled"
		}
		t.Run(name, func(t *testing.T) {
			r := pcmRecorder(t, "pcm-empty", types.RecordingOnDemand)
			file := startCaptureTestRecorder(t, r)
			if silenceFilled && !WaitFor(5*time.Second, func() bool {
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

// failingWriter writes its first left bytes, then fails like a full disk.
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
		kept int // Bytes written before the disk is full.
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

// heldWriter holds its first write, as an unresponsive network share does,
// until release closes.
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

func TestPCMRecordingHeldWriteIsCancelledAndWaitedFor(t *testing.T) {
	originalTimeout := writerDrainTimeout
	writerDrainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { writerDrainTimeout = originalTimeout })
	entered, release := make(chan struct{}), make(chan struct{})
	replaceSink(t, func(f *os.File) io.Writer { return &heldWriter{w: f, entered: entered, release: release} })
	cfg := localOnDemandRecorder(t, "pcm-held")
	cfg.Codec = types.CodecPCM
	r, events := errorTestRecorder(t, cfg)
	file := startCaptureTestRecorder(t, r)
	r.WriteAudio(testPCM(10*pcmts.BlockFrames, 1))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the encoder never wrote")
	}
	r.WriteAudio(testPCM(10*pcmts.BlockFrames, 2)) // Blocks the writer in WriteStdin.

	stopped := make(chan struct{})
	go func() { r.Stop(); close(stopped) }()
	// Cancelling frees the writer, but the file stays the encoder's until
	// its write returns: releasing it then would close it under the write.
	select {
	case <-stopped:
		t.Fatal("stop finalized the recording during a held write")
	case <-time.After(20 * writerDrainTimeout):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not finish after the write returned")
	}
	assertRecordingQuarantined(t, r, file)
	assertRecorderErrorEvent(t, events, filepath.Base(file), "timed out")
}

// A write still held when the escalation ends the encoder fails the
// recording, as a killed FFmpeg does, even if the write later completes.
func TestPCMRecordingHeldPastEscalationIsQuarantined(t *testing.T) {
	previousStop, previousKill := processStopTimeout, processKillTimeout
	processStopTimeout, processKillTimeout = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { processStopTimeout, processKillTimeout = previousStop, previousKill })
	for _, tc := range []struct {
		name   string
		frames int
	}{
		{"block write", 10 * pcmts.BlockFrames},
		{"tail write at stop", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			replaceSink(t, func(f *os.File) io.Writer { return &heldWriter{w: f, entered: entered, release: release} })
			cfg := localOnDemandRecorder(t, "pcm-killed")
			cfg.Codec = types.CodecPCM
			r, events := errorTestRecorder(t, cfg)
			file := startCaptureTestRecorder(t, r)
			r.WriteAudio(testPCM(tc.frames, 1))
			go func() {
				<-entered
				time.Sleep(10 * (processStopTimeout + processKillTimeout)) // Past the kill.
				close(release)
			}()
			r.Stop()
			assertRecordingQuarantined(t, r, file)
			assertRecorderErrorEvent(t, events, filepath.Base(file), errPCMEncoderKilled.Error())
		})
	}
}

// PCM writes through the reservation, so a path replaced meanwhile gets no
// audio and is neither uploaded nor removed.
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

func TestPCMEncoderCancelUnblocksWriteStdinAndEndsWithTheCause(t *testing.T) {
	release := make(chan struct{})
	e := startPCMEncoder(&heldWriter{w: io.Discard, entered: make(chan struct{}), release: release})
	block := testPCM(pcmts.BlockFrames, 1)
	if _, err := e.WriteStdin(block); err != nil { // Taken; its write is held.
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() { _, err := e.WriteStdin(block); written <- err }()
	e.Cancel(errRecorderStopped)
	select {
	case err := <-written:
		if !errors.Is(err, errRecorderStopped) || !errors.Is(context.Cause(e.Context()), errRecorderStopped) {
			t.Fatalf("WriteStdin() = %v, cause %v; want %v", err, context.Cause(e.Context()), errRecorderStopped)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Cancel did not unblock WriteStdin")
	}
	close(release)
	if err := e.Wait(); !errors.Is(err, errRecorderStopped) {
		t.Fatalf("Wait() = %v, want %v", err, errRecorderStopped)
	}
}

func TestPCMEncoderWritesAfterCloseFailAsClosed(t *testing.T) {
	var out bytes.Buffer
	e := startPCMEncoder(&out)
	e.CloseStdin()
	if err := e.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WriteStdin([]byte{0, 0, 0, 0}); !errors.Is(err, ffmpeg.ErrStdinClosed) {
		t.Fatalf("WriteStdin() after CloseStdin = %v, want %v", err, ffmpeg.ErrStdinClosed)
	}
	if out.Len() != 0 {
		t.Fatalf("an encoder without input wrote %d bytes", out.Len())
	}
}

// TestPCMRecordingDecodesBitExactWithFFmpeg runs in the CI jobs that install
// FFmpeg (their -run filter matches FFmpeg) and set REQUIRE_FFMPEG.
func TestPCMRecordingDecodesBitExactWithFFmpeg(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil && os.Getenv("REQUIRE_FFMPEG") == "" { // Required in CI: run and fail.
		t.Skip("ffmpeg not available")
	}
	r := pcmRecorder(t, "pcm-golden", types.RecordingOnDemand)
	file := startCaptureTestRecorder(t, r)
	pcm := testPCM(150*pcmts.BlockFrames+100, 7) // 1.5 s and a short tail block
	blocks := pcm[:150*pcmts.BlockBytes]
	writeChunks(r, blocks)
	// What a crash leaves: every block written so far, without a tail.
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
		cmd := util.CommandContext(ctx, ffmpegPath, "-nostdin", "-v", "error", "-i", tc.path,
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
