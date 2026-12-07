// Package lametest gates tests that need libmp3lame and parses its output.
package lametest

import (
	"os"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/lame"
)

// Require skips t without libmp3lame, or fails it when REQUIRE_LAME is set.
func Require(t testing.TB) {
	t.Helper()
	if _, err := lame.Version(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
}

// MP3Frames returns the bitrate of each 48 kHz MPEG-1 Layer III frame in data.
// Each frame spans 1152 samples.
func MP3Frames(t testing.TB, data []byte) []int {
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
		if off += 144*kbits[index]*1000/48000 + padding; off > len(data) {
			t.Fatalf("frame %d is cut off at byte %d", len(got), len(data))
		}
		got = append(got, kbits[index])
	}
	return got
}
