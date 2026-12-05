package pcmts

import "encoding/binary"

const (
	// PacketSize is the size of one MPEG-TS packet.
	PacketSize = 188

	syncByte = 0x47

	patPID   = 0x0000
	pmtPID   = 0x1000 // FFmpeg's default -mpegts_pmt_start_pid.
	audioPID = 0x0100 // FFmpeg's default -mpegts_start_pid.

	transportStreamID = 1
	programNumber     = 1

	// streamTypePrivatePES is stream_type 0x06, which FFmpeg writes for s302m.
	streamTypePrivatePES = 0x06
	// streamIDPrivate1 is the PES stream ID FFmpeg's get_pes_stream_id
	// returns for s302m (STREAM_ID_PRIVATE_STREAM_1).
	streamIDPrivate1 = 0xBD

	// ptsPerBlock is BlockDuration in 90 kHz ticks.
	ptsPerBlock = 90000 / 100
	// firstPTS matches the first PTS FFmpeg writes for this pipeline (1.4 s).
	firstPTS = 126000
	// pcrDelay puts the PCR 0.7 s before the PTS, FFmpeg's default muxdelay.
	pcrDelay = 63000
	// timestampMask keeps PTS and PCR base within their 33 bits.
	timestampMask = 1<<33 - 1

	// tablePeriodBlocks repeats PAT and PMT every 100 ms, like -pat_period 0.1,
	// so a receiver that joins mid-stream finds them quickly.
	tablePeriodBlocks = 10

	tsHeaderLen  = 4
	pcrFieldLen  = 6
	pesHeaderLen = 14 // start code, stream ID, length, flags, header length, PTS
)

// Muxer turns s16le PCM blocks into MPEG-TS packets carrying SMPTE 302M audio.
// It is not safe for concurrent use.
type Muxer struct {
	enc    s302mEncoder
	blocks uint64
	frames uint64 // sample frames muxed so far; timestamps derive from it

	patCC, pmtCC, audioCC uint8

	pes []byte
}

// NewMuxer returns a Muxer whose first block starts a new transport stream.
func NewMuxer() *Muxer {
	return &Muxer{}
}

// AppendBlock appends the transport stream packets for s16le stereo PCM to
// dst. Each BlockBytes of pcm becomes one s302m frame in one PES packet; a
// shorter remainder (the tail of a stream) becomes a shorter frame, and a
// trailing partial sample frame is dropped. Every PES packet starts with a
// PCR, and the PAT and PMT precede the first block and every tenth after it.
// The result is always a whole number of 188-byte packets.
func (m *Muxer) AppendBlock(dst, pcm []byte) []byte {
	for len(pcm) >= inputFrameBytes {
		n := min(len(pcm), BlockBytes)
		dst = m.appendOneBlock(dst, pcm[:n])
		pcm = pcm[n:]
	}
	return dst
}

// appendOneBlock muxes at most BlockBytes of PCM, so the s302m and PES
// length fields cannot overflow.
func (m *Muxer) appendOneBlock(dst, pcm []byte) []byte {
	frames := len(pcm) / inputFrameBytes
	if m.blocks%tablePeriodBlocks == 0 {
		dst = m.appendTables(dst)
	}

	// Derived from the total sample count, so short blocks cannot accumulate
	// rounding error.
	ticks := firstPTS + m.frames*ptsPerBlock/BlockFrames
	pts := ticks & timestampMask
	pcr := (ticks - pcrDelay) & timestampMask
	m.pes = appendPESHeader(m.pes[:0], aes3HeaderLen+frames*s302mFrameBytes, pts)
	m.pes = m.enc.appendFrame(m.pes, pcm)
	dst = appendPES(dst, &m.audioCC, m.pes, pcr)

	m.blocks++
	m.frames += uint64(frames) //nolint:gosec // G115: at most BlockFrames
	return dst
}

// The tables never change, so their sections and CRCs are built once.
var (
	patSectionBytes = patSection()
	pmtSectionBytes = pmtSection()
)

func (m *Muxer) appendTables(dst []byte) []byte {
	dst = appendSection(dst, patPID, &m.patCC, patSectionBytes)
	return appendSection(dst, pmtPID, &m.pmtCC, pmtSectionBytes)
}

// patSection returns the PAT: one program pointing at the PMT PID.
func patSection() []byte {
	body := []byte{
		byte(programNumber >> 8), byte(programNumber),
		0xE0 | byte(pmtPID>>8), byte(pmtPID & 0xFF),
	}
	return psiSection(0x00, transportStreamID, body)
}

// pmtSection returns the PMT: PCR on the audio PID and one private PES stream
// tagged with the 'BSSD' registration descriptor that FFmpeg's demuxer maps to
// s302m.
func pmtSection() []byte {
	body := []byte{
		0xE0 | byte(audioPID>>8), byte(audioPID & 0xFF), // PCR_PID
		0xF0, 0x00, // program_info_length 0
		streamTypePrivatePES,
		0xE0 | byte(audioPID>>8), byte(audioPID & 0xFF),
		0xF0, 0x06, // ES_info_length 6
		0x05, 0x04, 'B', 'S', 'S', 'D', // registration_descriptor
	}
	return psiSection(0x02, programNumber, body)
}

// psiSection wraps body in a long-form PSI section, version 0, with CRC.
func psiSection(tableID byte, idExtension uint16, body []byte) []byte {
	sectionLength := 5 + len(body) + 4 // fields after section_length, body, CRC
	s := make([]byte, 0, 3+sectionLength)
	s = append(s, tableID, 0xB0|byte(sectionLength>>8&0x0F), byte(sectionLength&0xFF))
	s = binary.BigEndian.AppendUint16(s, idExtension)
	s = append(s, 0xC1, 0x00, 0x00) // version 0, current_next 1, section 0 of 0
	s = append(s, body...)
	return binary.BigEndian.AppendUint32(s, crc32MPEG2(s))
}

// appendSection writes a section that fits one packet, with pointer_field 0
// and 0xFF padding, as FFmpeg does.
func appendSection(dst []byte, pid uint16, cc *uint8, section []byte) []byte {
	start := len(dst)
	dst = appendTSHeader(dst, pid, true, 0x1, cc)
	dst = append(dst, 0x00) // pointer_field
	dst = append(dst, section...)
	return appendFF(dst, PacketSize-(len(dst)-start))
}

// appendPESHeader appends a private_stream_1 PES header with only a PTS.
func appendPESHeader(dst []byte, payloadLen int, pts uint64) []byte {
	dst = append(dst, 0x00, 0x00, 0x01, streamIDPrivate1)
	// payloadLen is at most one block's s302m frame, far below 16 bits.
	dst = binary.BigEndian.AppendUint16(dst, uint16((pesHeaderLen-6+payloadLen)&0xFFFF))
	dst = append(dst, 0x80, 0x80, 0x05) // marker bits, PTS only, 5 header bytes
	return append(dst,
		0x20|byte(pts>>29&0x0E)|0x01,
		byte(pts>>22&0xFF),
		byte(pts>>14&0xFE)|0x01,
		byte(pts>>7&0xFF),
		byte(pts<<1&0xFF)|0x01,
	)
}

// appendPES splits a PES packet over TS packets on the audio PID. The first
// packet carries the PCR and the random access indicator; the last one is
// padded with adaptation field stuffing. It does not allocate beyond dst.
func appendPES(dst []byte, cc *uint8, pes []byte, pcr uint64) []byte {
	for first := true; len(pes) > 0; first = false {
		var af [8]byte // adaptation field after its length byte, before stuffing
		afLen := -1    // no adaptation field
		if first {
			appendPCR(append(af[:0], 0x50), pcr) // random_access_indicator, PCR_flag
			afLen = 1 + pcrFieldLen
		}
		room := PacketSize - tsHeaderLen
		if afLen >= 0 {
			room -= 1 + afLen
		}
		stuffing := 0
		if len(pes) < room {
			// Stuff the adaptation field so the payload fills the packet.
			stuffing = room - len(pes)
			if afLen < 0 {
				afLen, stuffing = 0, stuffing-1 // the length byte alone
				if stuffing > 0 {
					afLen, stuffing = 1, stuffing-1 // plus a zero flags byte
				}
			}
			room = len(pes)
		}

		afc := byte(0x1)
		if afLen >= 0 {
			afc = 0x3
		}
		dst = appendTSHeader(dst, audioPID, first, afc, cc)
		if afLen >= 0 {
			dst = append(dst, byte((afLen+stuffing)&0xFF)) // at most 183
			dst = append(dst, af[:afLen]...)
			dst = appendFF(dst, stuffing)
		}
		dst = append(dst, pes[:room]...)
		pes = pes[room:]
	}
	return dst
}

var ffPad = func() (b [PacketSize]byte) {
	for i := range b {
		b[i] = 0xFF
	}
	return b
}()

func appendFF(dst []byte, n int) []byte {
	return append(dst, ffPad[:n]...)
}

// appendPCR appends a 6-byte PCR with the given 33-bit base and extension 0.
func appendPCR(dst []byte, base uint64) []byte {
	return append(dst,
		byte(base>>25&0xFF),
		byte(base>>17&0xFF),
		byte(base>>9&0xFF),
		byte(base>>1&0xFF),
		byte(base<<7&0x80)|0x7E, // base LSB, 6 reserved bits, extension MSB 0
		0x00,
	)
}

// appendTSHeader appends a 4-byte TS header. The continuity counter advances
// on every packet, since each one carries payload.
func appendTSHeader(dst []byte, pid uint16, pusi bool, afc byte, cc *uint8) []byte {
	b1 := byte(pid >> 8 & 0x1F)
	if pusi {
		b1 |= 0x40
	}
	dst = append(dst, syncByte, b1, byte(pid&0xFF), afc<<4|*cc&0x0F)
	*cc = (*cc + 1) & 0x0F
	return dst
}

var crcTable = func() (t [256]uint32) {
	for i := range t {
		c := uint32(i) << 24
		for range 8 {
			if c&0x80000000 != 0 {
				c = c<<1 ^ 0x04C11DB7
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}()

// crc32MPEG2 is the CRC used by PSI sections: polynomial 0x04C11DB7, initial
// value 0xFFFFFFFF, no reflection and no final XOR.
func crc32MPEG2(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc = crc<<8 ^ crcTable[byte(crc>>24)^b]
	}
	return crc
}
