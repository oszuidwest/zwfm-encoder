package recording

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// opusRecorder has no FFmpeg, so only the in-process encoder can write.
func opusRecorder(t *testing.T, id string, mode types.RecordingMode) *GenericRecorder {
	t.Helper()
	cfg := localOnDemandRecorder(t, id)
	cfg.Codec, cfg.RecordingMode = types.CodecOpus, mode
	return newTestRecorder(t, GenericRecorderConfig{Recorder: cfg, FFmpegPath: filepath.Join(t.TempDir(), "no-ffmpeg")})
}

func opusEncodedAt(t *testing.T, kbit int, pcm []byte) []byte {
	t.Helper()
	m, err := pcmts.NewOpusMuxer(kbit)
	if err != nil {
		t.Fatal(err)
	}
	whole := len(pcm) - len(pcm)%pcmts.BlockBytes
	ts, err := m.AppendBlocks(nil, pcm[:whole])
	if err == nil {
		ts, err = m.AppendEnd(ts, pcm[whole:])
	}
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func opusEncoded(t *testing.T, pcm []byte) []byte {
	t.Helper()
	return opusEncodedAt(t, types.CodecOpus.DefaultBitrate(), pcm)
}

// Each segment is a stream of its own, with its own encoder state and trims.
func TestOpusRecordingEncodesEachSegment(t *testing.T) {
	neverRotate(t)
	cfg := localOnDemandRecorder(t, "opus-rotate")
	cfg.Codec, cfg.RecordingMode, cfg.Bitrate = types.CodecOpus, types.RecordingHourly, 64
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg, FFmpegPath: filepath.Join(t.TempDir(), "no-ffmpeg")})
	first := startCaptureTestRecorder(t, r)
	before, after := testPCM(32*pcmts.BlockFrames, 1), testPCM(18*pcmts.BlockFrames+7, 2) // and a tail at stop
	writeChunks(r, before)
	rotateTestRecorder(r)
	second := r.currentFile()
	writeChunks(r, after)
	r.Stop()
	assertRecordedCapture(t, first, opusEncodedAt(t, 64, before))
	assertRecordedCapture(t, second, opusEncodedAt(t, 64, after))
}

func TestOpusRecordingEndWriteFailureQuarantinesTheFile(t *testing.T) {
	blocks := testPCM(30*pcmts.BlockFrames, 1)
	full := opusEncoded(t, blocks)
	// Only the write at stop fails: the last PES and the flushed lookahead.
	replaceSink(t, func(f *os.File) io.Writer { return &failingWriter{w: f, left: len(full) - 1} })
	cfg := localOnDemandRecorder(t, "opus-fail")
	cfg.Codec = types.CodecOpus
	r, events := errorTestRecorder(t, cfg)
	file := startCaptureTestRecorder(t, r)
	r.WriteAudio(blocks)
	r.Stop()
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, full[:len(full)-1]) { //nolint:gosec // Test temp recording.
		t.Fatalf("failed recording = %d bytes, %v; want the %d bytes written before the failure", len(data), err, len(full)-1)
	}
	assertRecordingQuarantined(t, r, file)
	assertSingleRecorderError(t, r, events, file, errDiskFull.Error())
}

func TestOpusRecordingDecodesWithFFmpeg(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil && os.Getenv("REQUIRE_FFMPEG") == "" { // Required in CI: run and fail.
		t.Skip("ffmpeg not available")
	}
	pcm := testPCM(150*pcmts.BlockFrames+100, 7)
	m, err := pcmts.NewOpusMuxer(types.CodecOpus.DefaultBitrate())
	if err != nil {
		t.Fatal(err)
	}
	// A crash leaves every PES written so far.
	written, err := m.AppendBlocks(nil, pcm[:100*pcmts.BlockBytes])
	if err != nil {
		t.Fatal(err)
	}
	r := opusRecorder(t, "opus-golden", types.RecordingOnDemand)
	file := startCaptureTestRecorder(t, r)
	writeChunks(r, pcm[:100*pcmts.BlockBytes])
	var interrupted []byte
	if !WaitFor(3*time.Second, func() bool {
		data, err := os.ReadFile(file) //nolint:gosec // Test temp recording.
		interrupted = data
		return err == nil && bytes.Equal(data, written)
	}) {
		t.Fatalf("the running recording holds %d bytes, want the %d bytes of its PES packets so far", len(interrupted), len(written))
	}
	writeChunks(r, pcm[100*pcmts.BlockBytes:])
	r.Stop()
	if status := r.Status(); status.AudioDrops != 0 {
		t.Fatalf("recorder dropped %d chunks", status.AudioDrops)
	}
	assertRecordedCapture(t, file, opusEncoded(t, pcm))
	snapshot := filepath.Join(t.TempDir(), "interrupted.ts")
	if err := os.WriteFile(snapshot, interrupted, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		frames     int // FFmpeg's TS parser skips the trims
	}{
		{"finished", file, (len(pcm)/4 + 312 + pcmts.BlockFrames - 1) / pcmts.BlockFrames * pcmts.BlockFrames},
		{"interrupted", snapshot, 99 * pcmts.BlockFrames}, // 9 PES of 11 frames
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
		if len(decoded) != tc.frames*4 {
			t.Fatalf("%s recording decoded to %d bytes, want %d", tc.name, len(decoded), tc.frames*4)
		}
	}
}
