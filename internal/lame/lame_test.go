package lame_test

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/lame"
	"github.com/oszuidwest/zwfm-encoder/internal/lame/lametest"
)

const sampleRate = 48000

func sine(frames int) []byte {
	pcm := make([]byte, 0, frames*4)
	for i := range frames {
		s := uint16(int16(16000 * math.Sin(2*math.Pi*440*float64(i)/sampleRate))) //nolint:gosec // G115: preserve signed PCM bits.
		pcm = binary.LittleEndian.AppendUint16(pcm, s)
		pcm = binary.LittleEndian.AppendUint16(pcm, s)
	}
	return pcm
}

func TestEncoderWritesConstantBitrateFrames(t *testing.T) {
	lametest.Require(t)
	for _, kbit := range []int{64, 320} {
		enc, err := lame.NewEncoder(kbit)
		if err != nil {
			t.Fatalf("NewEncoder(%d) error = %v", kbit, err)
		}
		out, err := enc.AppendPCM(nil, sine(sampleRate), false)
		if err != nil {
			t.Fatalf("AppendPCM() error = %v", err)
		}
		if out, err = enc.AppendPCM(out, nil, true); err != nil {
			t.Fatalf("AppendPCM(end) error = %v", err)
		}
		if err := enc.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		frames := lametest.MP3Frames(t, out)
		for i, got := range frames {
			if got != kbit {
				t.Fatalf("%d kbit/s: frame %d is %d kbit/s", kbit, i, got)
			}
		}
		// Count 1152 samples per frame and allow for encoder delay and padding.
		if len(frames) < 42 || len(frames) > 45 {
			t.Fatalf("%d kbit/s: %d frames for 1 s", kbit, len(frames))
		}
	}
}

func TestEncoderAfterCloseFails(t *testing.T) {
	lametest.Require(t)
	enc, err := lame.NewEncoder(128)
	if err != nil {
		t.Fatalf("NewEncoder() error = %v", err)
	}
	_ = enc.Close()
	if err := enc.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if _, err := enc.AppendPCM(nil, sine(1152), true); err == nil {
		t.Fatal("AppendPCM after Close succeeded")
	}
}

func TestEncodersRunConcurrently(t *testing.T) {
	lametest.Require(t)
	pcm := sine(sampleRate / 10)
	done := make(chan error)
	for range 8 {
		go func() {
			enc, err := lame.NewEncoder(192)
			if err == nil {
				_, err = enc.AppendPCM(nil, pcm, true)
				_ = enc.Close()
			}
			done <- err
		}()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
