package recording

import (
	"bytes"
	"os"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/lame"
)

func requireLAME(t *testing.T) {
	t.Helper()
	if err := lame.Available(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
}

func TestRealLAMEWritesReservedMP3Output(t *testing.T) {
	requireLAME(t)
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
	if frames := mp3Frames(t, data); frames*1152 < 48000 {
		t.Fatalf("recording holds %d MP3 frames, want at least 1 s of audio", frames)
	}
}

// mp3Frames counts 48 kHz MPEG-1 Layer III frame headers. Each frame spans 1152 samples.
func mp3Frames(t *testing.T, data []byte) int {
	t.Helper()
	kbits := [...]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	frames := 0
	for off := 0; off < len(data); frames++ {
		if len(data)-off < 4 || data[off] != 0xFF || data[off+1]&0xFE != 0xFA {
			t.Fatalf("no MPEG-1 Layer III sync at byte %d of %d", off, len(data))
		}
		index, rate, padding := data[off+2]>>4, data[off+2]>>2&3, int(data[off+2]>>1&1)
		if rate != 1 || index == 0 || int(index) >= len(kbits) {
			t.Fatalf("frame at byte %d: bitrate index %d, sample rate index %d", off, index, rate)
		}
		off += 144*kbits[index]*1000/48000 + padding
	}
	return frames
}
