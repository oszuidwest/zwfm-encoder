package pcmts

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// referenceFrame packs one stereo sample frame the way SMPTE 302M describes
// it, independently of the byte arithmetic in appendFrame: each channel is
// 16 sample bits, least significant bit first, then the four V, U, C and F
// bits; the 40 bits are packed most significant bit first. F marks the first
// frame of an AES3 block and is only set on the first channel, as FFmpeg does.
func referenceFrame(l, r uint16, blockStart bool) []byte {
	var stream []bool
	for i := range 16 {
		stream = append(stream, l>>i&1 == 1)
	}
	stream = append(stream, false, false, false, blockStart) // V U C F
	for i := range 16 {
		stream = append(stream, r>>i&1 == 1)
	}
	stream = append(stream, false, false, false, false)

	out := make([]byte, len(stream)/8)
	for i, bit := range stream {
		if bit {
			out[i/8] |= 0x80 >> (i % 8)
		}
	}
	return out
}

func stereoPCM(frames [][2]uint16) []byte {
	pcm := make([]byte, 0, len(frames)*inputFrameBytes)
	for _, f := range frames {
		pcm = binary.LittleEndian.AppendUint16(pcm, f[0])
		pcm = binary.LittleEndian.AppendUint16(pcm, f[1])
	}
	return pcm
}

func TestS302MFrameLayout(t *testing.T) {
	t.Parallel()
	frames := [][2]uint16{
		{0x0000, 0x0000},
		{0x0001, 0x8000}, // lowest and sign bit
		{0xFFFF, 0x0001},
		{0x8000, 0x7FFF}, // full scale negative and positive
		{0x1234, 0xABCD},
		{0x0F0F, 0xF0F0}, // nibble edges of the right channel split
	}
	var enc s302mEncoder
	got := enc.appendFrame(nil, stereoPCM(frames))

	payload := len(frames) * s302mFrameBytes
	wantHeader := []byte{0x00, 0x1E, 0x00, 0x00} // 6 frames x 5 bytes = 30
	if !bytes.Equal(got[:aes3HeaderLen], wantHeader) {
		t.Fatalf("header = % x, want % x (size, then 2+8+2+4 zero bits for 2 ch, id 0, 16 bit)", got[:aes3HeaderLen], wantHeader)
	}
	if len(got) != aes3HeaderLen+payload {
		t.Fatalf("frame is %d bytes, want %d", len(got), aes3HeaderLen+payload)
	}
	for i, f := range frames {
		start := aes3HeaderLen + i*s302mFrameBytes
		want := referenceFrame(f[0], f[1], i == 0)
		if gotFrame := got[start : start+s302mFrameBytes]; !bytes.Equal(gotFrame, want) {
			t.Errorf("frame %d (L=%#04x R=%#04x) = % x, want % x", i, f[0], f[1], gotFrame, want)
		}
	}
}

func TestS302MBlockStartFlagContinuesAcrossFrames(t *testing.T) {
	t.Parallel()
	// 480 frames per 10 ms block is not a multiple of 192, so the start flag
	// lands at a different offset in each block.
	var enc s302mEncoder
	pcm := make([]byte, BlockBytes)
	for block := range 3 {
		frame := enc.appendFrame(nil, pcm)
		for i := range BlockFrames {
			global := block*BlockFrames + i
			want := referenceFrame(0, 0, global%framesPerAES3Block == 0)
			start := aes3HeaderLen + i*s302mFrameBytes
			if got := frame[start : start+s302mFrameBytes]; !bytes.Equal(got, want) {
				t.Fatalf("block %d frame %d = % x, want % x", block, i, got, want)
			}
		}
	}
}

func TestS302MIgnoresPartialSampleFrame(t *testing.T) {
	t.Parallel()
	var enc s302mEncoder
	got := enc.appendFrame(nil, []byte{1, 0, 2, 0, 3, 0})
	want := append([]byte{0x00, 0x05, 0x00, 0x00}, referenceFrame(1, 2, true)...)
	if !bytes.Equal(got, want) {
		t.Fatalf("frame = % x, want % x", got, want)
	}
}
