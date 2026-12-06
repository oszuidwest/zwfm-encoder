//go:build linux

package alsa

import "fmt"

type sampleFormat struct {
	alsa  int
	name  string
	bytes int // container bytes per sample
	high  int // offset of the two most significant bytes in the container
}

// captureFormats prefers S16_LE, which needs no conversion; wider samples are
// truncated to their top 16 bits.
var captureFormats = []sampleFormat{
	{alsa: pcmFormatS16LE, name: "S16_LE", bytes: 2, high: 0},
	{alsa: pcmFormatS32LE, name: "S32_LE", bytes: 4, high: 2},
	{alsa: pcmFormatS24LE, name: "S24_LE", bytes: 4, high: 1},
	{alsa: pcmFormatS24_3LE, name: "S24_3LE", bytes: 3, high: 1},
}

type converter struct {
	format   sampleFormat
	channels int
}

func (c converter) frameBytes() int {
	return c.format.bytes * c.channels
}

// convert duplicates mono and keeps the first two channels of more.
func (c converter) convert(dst, src []byte) []byte {
	fb := c.frameBytes()
	if c.format.alsa == pcmFormatS16LE && c.channels == 2 {
		return append(dst, src[:len(src)/fb*fb]...)
	}
	right := c.format.bytes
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
