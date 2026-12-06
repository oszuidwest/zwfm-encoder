package pcmts

import "encoding/binary"

const (
	// PacketSize is the size of one MPEG-TS packet.
	PacketSize = 188

	audioPID         = 0x0100 // FFmpeg's default -mpegts_start_pid
	streamIDPrivate1 = 0xBD   // the PES stream ID FFmpeg writes for s302m and Opus

	ptsPerBlock = 90000 / 100 // BlockDuration in 90 kHz ticks
	firstPTS    = 126000      // FFmpeg's first PTS for this pipeline (1.4 s)
	pcrDelay    = 63000       // PCR 0.7 s before the PTS, FFmpeg's muxdelay

	// Repeat tables so receivers joining mid-stream find them quickly.
	tablePeriodBlocks = 10
)

// tablePackets returns a PAT and a PMT packet; a change within a section
// needs a new CRC.
func tablePackets(pmt []byte) (b [2 * PacketSize]byte) {
	for i := range b {
		b[i] = 0xFF
	}
	copy(b[:], []byte{0x47, 0x40, 0x00, 0x10, 0x00,
		0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00, 0x00, 0x01, 0xF0, 0x00, 0x2A, 0xB1, 0x04, 0xB2})
	copy(b[PacketSize:], pmt)
	return b
}

var (
	// FFmpeg's demuxer maps BSSD to s302m.
	s302mTables = tablePackets([]byte{0x47, 0x50, 0x00, 0x10, 0x00,
		0x02, 0xB0, 0x18, 0x00, 0x01, 0xC1, 0x00, 0x00, 0xE1, 0x00, 0xF0, 0x00,
		0x06, 0xE1, 0x00, 0xF0, 0x06, 0x05, 0x04, 'B', 'S', 'S', 'D', 0xA8, 0x1B, 0xAA, 0xF5})
	// The Opus registration identifies the codec; DVB extension descriptor
	// 0x80 carries channel_config_code 2, stereo.
	opusTables = tablePackets([]byte{0x47, 0x50, 0x00, 0x10, 0x00,
		0x02, 0xB0, 0x1C, 0x00, 0x01, 0xC1, 0x00, 0x00, 0xE1, 0x00, 0xF0, 0x00,
		0x06, 0xE1, 0x00, 0xF0, 0x0A, 0x05, 0x04, 'O', 'p', 'u', 's', 0x7F, 0x02, 0x80, 0x02, 0xA5, 0xE2, 0xBD, 0x28})
)

var ffPad = func() (b [PacketSize]byte) {
	for i := range b {
		b[i] = 0xFF
	}
	return b
}()

// Muxer packs s16le PCM into MPEG-TS with SMPTE 302M audio; it is not concurrency-safe.
type Muxer struct {
	enc              s302mEncoder
	blocks, frames   uint64 // timestamps derive from frames, so short blocks do not drift
	tableCC, audioCC uint8
	pes              []byte // reused for every block
}

// NewMuxer returns a Muxer whose first block starts a new transport stream.
func NewMuxer() *Muxer {
	return &Muxer{}
}

// AppendBlock appends s16le stereo PCM as MPEG-TS; partial sample frames are dropped.
// Each PES contains one s302m frame, as required by FFmpeg's decoder.
func (m *Muxer) AppendBlock(dst, pcm []byte) []byte {
	for len(pcm) >= inputFrameBytes {
		n := min(len(pcm), BlockBytes)
		dst = m.appendOneBlock(dst, pcm[:n])
		pcm = pcm[n:]
	}
	return dst
}

// AppendPCM is AppendBlock for the in-process encoder; s302m has no end.
func (m *Muxer) AppendPCM(dst, pcm []byte, _ bool) ([]byte, error) {
	return m.AppendBlock(dst, pcm), nil
}

func (m *Muxer) appendOneBlock(dst, pcm []byte) []byte {
	if m.blocks%tablePeriodBlocks == 0 {
		dst = appendTables(dst, &s302mTables, &m.tableCC)
	}

	frames := len(pcm) / inputFrameBytes
	ticks := firstPTS + m.frames*ptsPerBlock/BlockFrames
	m.pes = appendPESHeader(m.pes[:0], aes3HeaderLen+frames*s302mFrameBytes, ticks)
	m.pes = m.enc.appendFrame(m.pes, pcm)
	dst = appendPES(dst, &m.audioCC, m.pes, ticks-pcrDelay)

	m.blocks++
	m.frames += uint64(frames) //nolint:gosec // G115: at most BlockFrames
	return dst
}

func appendTables(dst []byte, tables *[2 * PacketSize]byte, cc *uint8) []byte {
	start := len(dst)
	dst = append(dst, tables[:]...)
	dst[start+3] |= *cc
	dst[start+PacketSize+3] |= *cc
	*cc = (*cc + 1) & 0x0F
	return dst
}

// appendPESHeader appends a private_stream_1 PES header with a PTS for
// payloadLen bytes; ticks wrap to 33 bits.
func appendPESHeader(dst []byte, payloadLen int, ticks uint64) []byte {
	pts := ticks & (1<<33 - 1)
	// PES_packet_length counts the 8 header bytes after it.
	dst = append(dst, 0x00, 0x00, 0x01, streamIDPrivate1)
	dst = binary.BigEndian.AppendUint16(dst, uint16((8+payloadLen)&0xFFFF))
	return append(dst, 0x80, 0x80, 0x05,
		0x20|byte(pts>>29&0x0E)|0x01, byte(pts>>22&0xFF), byte(pts>>14&0xFE)|0x01, byte(pts>>7&0xFF), byte(pts<<1&0xFF)|0x01)
}

// TS payloads cannot be padded; stuffing goes in the adaptation field.
// The PCR base wraps at 33 bits.
func appendPES(dst []byte, cc *uint8, pes []byte, pcr uint64) []byte {
	pcr &= 1<<33 - 1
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

		b1, afc := byte(audioPID>>8), byte(0x10) // adaptation_field_control: payload only
		if first {
			b1 |= 0x40 // payload_unit_start_indicator
		}
		if afLen >= 0 {
			afc = 0x30 // adaptation field, then payload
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
