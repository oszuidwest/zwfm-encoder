package recording

import (
	"bytes"
	"os"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/lame/lametest"
)

func TestRealLAMEWritesReservedMP3Output(t *testing.T) {
	lametest.Require(t)
	useRealEncoder(t)
	cfg := localOnDemandRecorder(t, "real-lame")
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	path := startCaptureTestRecorder(t, r)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("output was not reserved before audio: %v", err)
	}
	r.WriteAudio(bytes.Repeat([]byte{0, 1, 0, 2}, 48000))
	r.Stop()
	final, err := os.Stat(path)
	if err != nil || final.Size() == 0 || !os.SameFile(info, final) {
		t.Fatalf("the encoder did not write its reserved inode: %v, %v", final, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // Test temp recording.
	if err != nil {
		t.Fatal(err)
	}
	if frames := len(lametest.MP3Frames(t, data)); frames*1152 < 48000 {
		t.Fatalf("recording holds %d MP3 frames, want at least 1 s of audio", frames)
	}
}
