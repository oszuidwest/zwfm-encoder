// Package pcmts packs 16-bit stereo PCM into SMPTE 302M and muxes it into MPEG-TS.
//
// The bit layout matches FFmpeg's s302m encoder (libavcodec/s302menc.c) for
// 16-bit samples, and the transport stream carries the same tables, stream
// type, registration descriptor and PES stream ID that FFmpeg's mpegts muxer
// writes for s302m, so FFmpeg-based receivers such as Liquidsoap decode it.
package pcmts

import (
	"encoding/binary"
	"math/bits"
	"time"
)

const (
	// SampleRate is the only sample rate SMPTE 302M allows.
	SampleRate = 48000
	// Channels is the channel count this package encodes.
	Channels = 2
	// BlockDuration is the audio duration of one s302m frame and PES packet.
	BlockDuration = 10 * time.Millisecond
	// BlockFrames is the number of sample frames per block.
	BlockFrames = SampleRate / 100
	// BlockBytes is the s16le input size of one full block.
	BlockBytes = BlockFrames * inputFrameBytes

	inputFrameBytes = Channels * 2
	// aes3HeaderLen is AES3_HEADER_LEN in s302menc.c.
	aes3HeaderLen = 4
	// s302mFrameBytes is the size of one 16-bit stereo sample frame: 2 x (16 + 4) bits.
	s302mFrameBytes = 5
	// framesPerAES3Block is where s302menc.c wraps framing_index.
	framesPerAES3Block = 192
)

// s302mEncoder holds the state s302menc.c keeps between packets.
type s302mEncoder struct {
	// framingIndex counts sample frames modulo 192. The first frame of each
	// AES3 block carries the start flag, so the count must continue across
	// packets.
	framingIndex int
}

// appendFrame appends one s302m frame for the whole s16le sample frames in
// pcm. A trailing partial sample frame is ignored. The caller keeps pcm at or
// below BlockBytes, well inside the 16-bit audio_packet_size field.
func (e *s302mEncoder) appendFrame(dst, pcm []byte) []byte {
	frames := len(pcm) / inputFrameBytes
	payload := frames * s302mFrameBytes

	// put_bits order in s302menc.c: 16 bits audio_packet_size, 2 bits number
	// of channels ((2-2)>>1 = 0), 8 bits channel ID (0), 2 bits sample size
	// ((16-16)/4 = 0) and 4 bits alignment (0).
	dst = binary.BigEndian.AppendUint16(dst, uint16(payload&0xFFFF))
	dst = append(dst, 0, 0)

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
		e.framingIndex++
		if e.framingIndex >= framesPerAES3Block {
			e.framingIndex = 0
		}
	}
	return dst
}
