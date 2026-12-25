package recording

import (
	"bytes"
	"os"
	"testing"
	"testing/synctest"

	"github.com/oszuidwest/zwfm-encoder/internal/lame"
)

func TestRealLAMEWritesReservedMP3Output(t *testing.T) {
	synctest.Test(t, testRealLAMEWritesReservedMP3Output) // A stalled runner adds no silence.
}

func testRealLAMEWritesReservedMP3Output(t *testing.T) {
	useRealEncoder(t)
	cfg := localOnDemandRecorder(t, "real-lame")
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	path := startCaptureTestRecorder(t, r)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("output was not reserved before audio: %v", err)
	}
	pcm := bytes.Repeat([]byte{0, 1, 0, 2}, 48000)
	r.WriteAudio(pcm)
	r.Stop()
	final, err := os.Stat(path)
	if err != nil || final.Size() == 0 || !os.SameFile(info, final) {
		t.Fatalf("the encoder did not write its reserved inode: %v, %v", final, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // Test temp recording.
	if err != nil {
		t.Fatal(err)
	}
	enc, err := lame.NewEncoder(cfg.Codec.DefaultBitrate())
	if err != nil {
		t.Fatal(err)
	}
	if want, err := enc.AppendPCM(nil, pcm, true); err != nil || !bytes.Equal(data, want) {
		t.Fatalf("recording holds %d bytes, want the %d bytes of the whole MP3: %v", len(data), len(want), err)
	}
}
