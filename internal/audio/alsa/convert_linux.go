//go:build linux

package alsa

import "fmt"

// sampleFormat is a capture format and how to reduce it to s16le.
type sampleFormat struct {
	alsa  int
	name  string
	bytes int // container bytes per sample
	high  int // offset of the two most significant bytes in the container
}

// captureFormats are tried in order: s16 needs no conversion; the rest are
// truncated to their top 16 bits, as alsa-lib's plug layer does without dither.
var captureFormats = []sampleFormat{
	{alsa: pcmFormatS16LE, name: "S16_LE", bytes: 2, high: 0},
	{alsa: pcmFormatS32LE, name: "S32_LE", bytes: 4, high: 2},
	{alsa: pcmFormatS24LE, name: "S24_LE", bytes: 4, high: 1},
	{alsa: pcmFormatS24_3LE, name: "S24_3LE", bytes: 3, high: 1},
}

// converter turns interleaved frames of a captured format into s16le stereo.
type converter struct {
	format   sampleFormat
	channels int
}

// frameBytes is the size of one captured frame.
func (c converter) frameBytes() int {
	return c.format.bytes * c.channels
}

// convert appends the s16le stereo form of the whole frames in src to dst.
// Mono is duplicated to both channels; beyond two channels the first two are kept.
func (c converter) convert(dst, src []byte) []byte {
	fb := c.frameBytes()
	if c.format.alsa == pcmFormatS16LE && c.channels == 2 {
		return append(dst, src[:len(src)/fb*fb]...)
	}
	right := c.format.bytes // offset of the second channel
	if c.channels == 1 {
		right = 0
	}
	h := c.format.high
	for off := 0; off+fb <= len(src); off += fb {
		dst = append(dst, src[off+h], src[off+h+1], src[off+right+h], src[off+right+h+1])
	}
	return dst
}

func (c converter) String() string {
	return fmt.Sprintf("%s, %d channels", c.format.name, c.channels)
}
