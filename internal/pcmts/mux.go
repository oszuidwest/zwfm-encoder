package pcmts

import "encoding/binary"

const (
	// PacketSize is the size of one MPEG-TS packet.
	PacketSize = 188

	audioPID         = 0x0100 // FFmpeg's default -mpegts_start_pid
	streamIDPrivate1 = 0xBD   // the PES stream ID FFmpeg writes for s302m

	ptsPerBlock = 90000 / 100 // BlockDuration in 90 kHz ticks
	firstPTS    = 126000      // FFmpeg's first PTS for this pipeline (1.4 s)
	pcrDelay    = 63000       // PCR 0.7 s before the PTS, FFmpeg's muxdelay

	// tablePeriodBlocks repeats PAT and PMT every 100 ms, like -pat_period 0.1,
	// so a receiver that joins mid-stream finds them quickly.
	tablePeriodBlocks = 10
)

// tables holds the PAT and PMT packets FFmpeg writes for this stream, copied
// from its output: program 1 with its PMT on PID 0x1000, PCR and audio on PID
// 0x100, stream_type 0x06 with the 'BSSD' registration descriptor that FFmpeg's
// demuxer maps to s302m. Only the continuity counters change.
var tables = func() (b [2 * PacketSize]byte) {
	for i := range b {
		b[i] = 0xFF
	}
	copy(b[:], []byte{0x47, 0x40, 0x00, 0x10, 0x00,
		0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00, 0x00, 0x01, 0xF0, 0x00, 0x2A, 0xB1, 0x04, 0xB2})
	copy(b[PacketSize:], []byte{0x47, 0x50, 0x00, 0x10, 0x00,
		0x02, 0xB0, 0x18, 0x00, 0x01, 0xC1, 0x00, 0x00, 0xE1, 0x00, 0xF0, 0x00,
		0x06, 0xE1, 0x00, 0xF0, 0x06, 0x05, 0x04, 'B', 'S', 'S', 'D', 0xA8, 0x1B, 0xAA, 0xF5})
	return b
}()

var ffPad = func() (b [PacketSize]byte) {
	for i := range b {
		b[i] = 0xFF
	}
	return b
}()

// Muxer turns s16le PCM blocks into MPEG-TS packets carrying SMPTE 302M audio.
// It is not safe for concurrent use.
type Muxer struct {
	enc              s302mEncoder
	blocks, frames   uint64 // timestamps derive from frames, so short blocks do not drift
	tableCC, audioCC uint8
	pes              []byte
}

// NewMuxer returns a Muxer whose first block starts a new transport stream.
func NewMuxer() *Muxer {
	return &Muxer{}
}

// AppendBlock appends the transport stream packets for s16le stereo PCM to
// dst. Each BlockBytes of pcm becomes one s302m frame in one PES packet, the
// only packetization FFmpeg's s302m decoder accepts; a shorter remainder
// becomes a shorter frame, and a trailing partial sample frame is dropped.
// Every PES packet starts with a PCR, and the PAT and PMT precede the first
// block and every tenth after it.
func (m *Muxer) AppendBlock(dst, pcm []byte) []byte {
	for len(pcm) >= inputFrameBytes {
		n := min(len(pcm), BlockBytes)
		dst = m.appendOneBlock(dst, pcm[:n])
		pcm = pcm[n:]
	}
	return dst
}

func (m *Muxer) appendOneBlock(dst, pcm []byte) []byte {
	if m.blocks%tablePeriodBlocks == 0 {
		start := len(dst)
		dst = append(dst, tables[:]...)
		dst[start+3] |= m.tableCC
		dst[start+PacketSize+3] |= m.tableCC
		m.tableCC = (m.tableCC + 1) & 0x0F
	}

	frames := len(pcm) / inputFrameBytes
	ticks := firstPTS + m.frames*ptsPerBlock/BlockFrames
	pts := ticks & (1<<33 - 1)
	// PES header: private_stream_1, length, marker bits, PTS only.
	m.pes = append(m.pes[:0], 0x00, 0x00, 0x01, streamIDPrivate1)
	m.pes = binary.BigEndian.AppendUint16(m.pes, uint16((8+aes3HeaderLen+frames*s302mFrameBytes)&0xFFFF))
	m.pes = append(m.pes, 0x80, 0x80, 0x05,
		0x20|byte(pts>>29&0x0E)|0x01, byte(pts>>22&0xFF), byte(pts>>14&0xFE)|0x01, byte(pts>>7&0xFF), byte(pts<<1&0xFF)|0x01)
	m.pes = m.enc.appendFrame(m.pes, pcm)
	dst = appendPES(dst, &m.audioCC, m.pes, (ticks-pcrDelay)&(1<<33-1))

	m.blocks++
	m.frames += uint64(frames) //nolint:gosec // G115: at most BlockFrames
	return dst
}

// appendPES splits a PES packet over TS packets on the audio PID. The first
// packet carries the PCR and the random access indicator; the last one is
// padded with adaptation field stuffing. It does not allocate beyond dst.
func appendPES(dst []byte, cc *uint8, pes []byte, pcr uint64) []byte {
	for first := true; len(pes) > 0; first = false {
		var af [7]byte // adaptation field after its length byte, before stuffing
		afLen := -1    // no adaptation field
		if first {
			af = [7]byte{0x50, // random_access_indicator, PCR_flag
				byte(pcr >> 25 & 0xFF), byte(pcr >> 17 & 0xFF), byte(pcr >> 9 & 0xFF), byte(pcr >> 1 & 0xFF),
				byte(pcr<<7&0x80) | 0x7E, 0x00} // base LSB, reserved bits, extension 0
			afLen = len(af)
		}
		room := PacketSize - 4
		if afLen >= 0 {
			room -= 1 + afLen
		}
		stuffing := 0
		if len(pes) < room {
			stuffing = room - len(pes)
			if afLen < 0 {
				afLen, stuffing = 0, stuffing-1 // the length byte alone
				if stuffing > 0 {
					afLen, stuffing = 1, stuffing-1 // plus a zero flags byte
				}
			}
			room = len(pes)
		}

		b1, afc := byte(audioPID>>8), byte(0x10)
		if first {
			b1 |= 0x40 // payload_unit_start_indicator
		}
		if afLen >= 0 {
			afc = 0x30
		}
		dst = append(dst, 0x47, b1, audioPID&0xFF, afc|*cc)
		*cc = (*cc + 1) & 0x0F
		if afLen >= 0 {
			dst = append(dst, byte((afLen+stuffing)&0xFF))
			dst = append(dst, af[:afLen]...)
			dst = append(dst, ffPad[:stuffing]...)
		}
		dst = append(dst, pes[:room]...)
		pes = pes[room:]
	}
	return dst
}
