package recording

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func opusEncoded(t *testing.T, kbit int, pcm []byte, end bool) []byte {
	t.Helper()
	m, err := pcmts.NewOpusMuxer(kbit)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := m.AppendPCM(nil, pcm, end)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// Each segment is a stream of its own, written per PES as it completes.
func TestOpusRecordingEncodesEachSegment(t *testing.T) {
	neverRotate(t)
	cfg := localOnDemandRecorder(t, "opus-rotate")
	cfg.Codec, cfg.RecordingMode, cfg.Bitrate = types.CodecOpus, types.RecordingHourly, 64
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg, FFmpegPath: filepath.Join(t.TempDir(), "no-ffmpeg")})
	first := startCaptureTestRecorder(t, r)
	before, after := testPCM(30*pcmts.BlockFrames, 1), testPCM(18*pcmts.BlockFrames+7, 2) // and a tail at stop
	writeChunks(r, before)
	if running := opusEncoded(t, 64, before, false); !WaitFor(3*time.Second, func() bool {
		data, err := os.ReadFile(first) //nolint:gosec // Test temp recording.
		return err == nil && bytes.Equal(data, running)
	}) {
		t.Fatal("the running recording does not hold its finished PES packets")
	}
	rotateTestRecorder(r)
	second := r.currentFile()
	writeChunks(r, after)
	r.Stop()
	assertRecordedCapture(t, first, opusEncoded(t, 64, before, true))
	assertRecordedCapture(t, second, opusEncoded(t, 64, after, true))
}

func TestOpusRecordingEndWriteFailureQuarantinesTheFile(t *testing.T) {
	blocks := testPCM(30*pcmts.BlockFrames, 1)
	full := opusEncoded(t, types.CodecOpus.DefaultBitrate(), blocks, true)
	// Only the write at stop fails: the flushed lookahead.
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
