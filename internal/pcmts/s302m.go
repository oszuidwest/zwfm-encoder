// Package pcmts packs 16-bit stereo PCM into SMPTE 302M and muxes it into MPEG-TS.
//
// The bit layout and transport metadata match FFmpeg for receiver compatibility.
package pcmts

import (
	"encoding/binary"
	"math/bits"
	"time"
)

const (
	// SampleRate is the only sample rate SMPTE 302M allows.
	SampleRate = 48000
	// BlockDuration is the audio duration of one s302m frame and PES packet.
	BlockDuration = 10 * time.Millisecond
	// BlockFrames is the number of stereo sample frames per block.
	BlockFrames = SampleRate / 100
	// BlockBytes is the s16le input size of one full block.
	BlockBytes = BlockFrames * inputFrameBytes

	inputFrameBytes = 4 // 2 channels x 16 bits
	aes3HeaderLen   = 4 // AES3_HEADER_LEN in s302menc.c
	s302mFrameBytes = 5 // 2 x (16 sample + 4 VUCF) bits
)

// AES3 blocks span packets: BlockFrames is not a multiple of 192.
type s302mEncoder struct {
	framingIndex int
}

// The caller limits pcm to BlockBytes, keeping audio_packet_size within 16 bits.
func (e *s302mEncoder) appendFrame(dst, pcm []byte) []byte {
	frames := len(pcm) / inputFrameBytes
	payload := frames * s302mFrameBytes

	// The remaining header bits encode stereo, channel ID 0 and 16-bit samples.
	dst = binary.BigEndian.AppendUint16(dst, uint16(payload&0xFFFF))
	dst = append(dst, 0, 0)

	// Sample bits are least significant first; the left F bit marks each AES3 block start.
	for i := range frames {
		l := binary.LittleEndian.Uint16(pcm[i*inputFrameBytes:])
		r := binary.LittleEndian.Uint16(pcm[i*inputFrameBytes+2:])
		var vucf byte
		if e.framingIndex == 0 {
			vucf = 0x10
		}
		dst = append(dst,
			bits.Reverse8(byte(l&0xFF)),
			bits.Reverse8(byte(l>>8)),
			bits.Reverse8(byte(r&0x0F)<<4)|vucf,
			bits.Reverse8(byte((r&0x0FF0)>>4)),
			bits.Reverse8(byte(r>>12)),
		)
		e.framingIndex = (e.framingIndex + 1) % 192
	}
	return dst
}
