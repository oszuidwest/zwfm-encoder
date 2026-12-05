package pcmts

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// referenceFrame packs one stereo sample frame the way SMPTE 302M describes
// it, independently of the byte arithmetic in appendFrame: per channel 16
// sample bits, least significant first, then the V, U, C and F bits, packed
// most significant bit first. F marks the first frame of an AES3 block and
// is only set on the first channel, as FFmpeg does.
func referenceFrame(l, r uint16, blockStart bool) []byte {
	var bits []bool
	for ch, sample := range []uint16{l, r} {
		for i := range 16 {
			bits = append(bits, sample>>i&1 == 1)
		}
		bits = append(bits, false, false, false, blockStart && ch == 0)
	}
	out := make([]byte, 5)
	for i, bit := range bits {
		if bit {
			out[i/8] |= 0x80 >> (i % 8)
		}
	}
	return out
}

func TestS302MFrames(t *testing.T) {
	t.Parallel()
	// Three blocks: 480 frames is not a multiple of 192, so the start flag
	// lands at a different offset in each and must carry across frames.
	edges := [][2]uint16{{0, 0}, {0x0001, 0x8000}, {0xFFFF, 0x0001}, {0x8000, 0x7FFF}, {0x1234, 0xABCD}, {0x0F0F, 0xF0F0}}
	var enc s302mEncoder
	for block := range 3 {
		var pcm []byte
		var samples [][2]uint16
		for i := range BlockFrames {
			s := [2]uint16{uint16(i * 131), uint16(i*257 + block)} //nolint:gosec // G115: test pattern
			if block == 0 && i < len(edges) {
				s = edges[i]
			}
			samples = append(samples, s)
			pcm = binary.LittleEndian.AppendUint16(pcm, s[0])
			pcm = binary.LittleEndian.AppendUint16(pcm, s[1])
		}
		pcm = append(pcm, 1, 2, 3) // a partial sample frame is ignored

		got := enc.appendFrame(nil, pcm)
		// Size 2400, then 2+8+2+4 zero bits: 2 channels, ID 0, 16 bits.
		if !bytes.Equal(got[:4], []byte{0x09, 0x60, 0x00, 0x00}) || len(got) != 4+BlockFrames*5 {
			t.Fatalf("block %d: header % x, %d bytes", block, got[:4], len(got))
		}
		for i, s := range samples {
			want := referenceFrame(s[0], s[1], (block*BlockFrames+i)%192 == 0)
			if frame := got[4+i*5 : 9+i*5]; !bytes.Equal(frame, want) {
				t.Fatalf("block %d frame %d (L=%#04x R=%#04x) = % x, want % x", block, i, s[0], s[1], frame, want)
			}
		}
	}
}
