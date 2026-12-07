package lame

import (
	"encoding/binary"
	"math"
	"os"
	"testing"
)

func requireLAME(t *testing.T) {
	t.Helper()
	if err := Available(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
}

func sine(frames int) []byte {
	pcm := make([]byte, 0, frames*frameBytes)
	for i := range frames {
		s := uint16(int16(16000 * math.Sin(2*math.Pi*440*float64(i)/sampleRate))) //nolint:gosec // G115: preserve signed PCM bits.
		pcm = binary.LittleEndian.AppendUint16(pcm, s)
		pcm = binary.LittleEndian.AppendUint16(pcm, s)
	}
	return pcm
}

func mp3Frames(t *testing.T, data []byte) []int {
	t.Helper()
	kbits := [...]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	var got []int
	for off := 0; off < len(data); {
		if len(data)-off < 4 || data[off] != 0xFF || data[off+1]&0xFE != 0xFA {
			t.Fatalf("no MPEG-1 Layer III sync at byte %d of %d", off, len(data))
		}
		index, rate, padding := data[off+2]>>4, data[off+2]>>2&3, int(data[off+2]>>1&1)
		if rate != 1 || index == 0 || int(index) >= len(kbits) {
			t.Fatalf("frame at byte %d: bitrate index %d, sample rate index %d", off, index, rate)
		}
		got = append(got, kbits[index])
		off += 144*kbits[index]*1000/sampleRate + padding
	}
	return got
}

func TestEncoderWritesConstantBitrateFrames(t *testing.T) {
	requireLAME(t)
	for _, kbit := range []int{64, 320} {
		enc, err := NewEncoder(kbit)
		if err != nil {
			t.Fatalf("NewEncoder(%d) error = %v", kbit, err)
		}
		pcm := sine(sampleRate)
		var out []byte
		// Odd chunk sizes split sample frames between calls.
		for chunk := pcm; len(chunk) > 0; {
			n := min(1001, len(chunk))
			if out, err = enc.AppendPCM(out, chunk[:n], false); err != nil {
				t.Fatalf("AppendPCM() error = %v", err)
			}
			chunk = chunk[n:]
		}
		if out, err = enc.AppendPCM(out, nil, true); err != nil {
			t.Fatalf("AppendPCM(end) error = %v", err)
		}
		if err := enc.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		frames := mp3Frames(t, out)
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
	requireLAME(t)
	enc, err := NewEncoder(128)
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
	requireLAME(t)
	pcm := sine(sampleRate / 10)
	done := make(chan error)
	for range 8 {
		go func() {
			enc, err := NewEncoder(192)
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
