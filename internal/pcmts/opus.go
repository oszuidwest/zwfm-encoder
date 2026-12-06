package pcmts

import (
	"encoding/binary"
	"fmt"

	"github.com/thesyncim/gopus"
)

const (
	// opusPacketBudget is FFmpeg's libopus output buffer; gopus, like
	// libopus, takes the buffer size as the packet size limit.
	opusPacketBudget = 1275*6 + 7

	// FFmpeg's mpegts muxer starts a new PES when the next AU, with its
	// control header, would take the payload past 2930 bytes or to 120 ms.
	opusPESPayloadSize = 2930
	opusPESMaxSamples  = 5760

	tablePeriodTicks = 9000 // FFmpeg's default pat_period of 0.1 s
)

// OpusMuxer encodes s16le stereo PCM as 10 ms Opus frames with FFmpeg's
// libopus settings, and muxes them into MPEG-TS like FFmpeg's mpegts muxer
// without its SDT; it is not concurrency-safe.
type OpusMuxer struct {
	enc     *gopus.Encoder
	samples []int16
	packet  []byte
	ts      opusTS
	frames  uint64 // input sample frames, without padding
}

// NewOpusMuxer returns an OpusMuxer for kbit kbit/s whose first output starts
// a new transport stream.
func NewOpusMuxer(kbit int) (*OpusMuxer, error) {
	// FFmpeg's limits for stereo; gopus would clamp instead.
	if kbit < 1 || kbit > 512 {
		return nil, fmt.Errorf("opus bitrate %d kbit/s: want 1 to 512", kbit)
	}
	enc, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: SampleRate, Channels: 2, Application: gopus.ApplicationAudio})
	if err != nil {
		return nil, fmt.Errorf("create opus encoder: %w", err)
	}
	// FFmpeg sets each of these; gopus defaults to constrained VBR and
	// complexity 9.
	enc.SetVBR(true)
	enc.SetVBRConstraint(false)
	enc.SetFEC(false)
	enc.SetDTX(false)
	enc.SetPhaseInversionDisabled(false)
	for _, set := range []func() error{
		func() error { return enc.SetBitrate(kbit * 1000) },
		func() error { return enc.SetComplexity(10) },
		func() error { return enc.SetPacketLoss(0) },
		func() error { return enc.SetFrameSize(BlockFrames) },
	} {
		if err := set(); err != nil {
			return nil, fmt.Errorf("configure opus encoder: %w", err)
		}
	}
	return &OpusMuxer{
		enc:     enc,
		samples: make([]int16, 2*BlockFrames),
		packet:  make([]byte, opusPacketBudget),
		ts:      opusTS{trimStart: enc.Lookahead()},
	}, nil
}

// AppendBlocks encodes pcm, a multiple of [BlockBytes], and appends the PES
// packets that complete.
func (m *OpusMuxer) AppendBlocks(dst, pcm []byte) ([]byte, error) {
	if len(pcm)%BlockBytes != 0 {
		return dst, fmt.Errorf("opus input of %d bytes is not whole blocks", len(pcm))
	}
	for ; len(pcm) > 0; pcm = pcm[BlockBytes:] {
		var err error
		if dst, err = m.appendFrame(dst, pcm[:BlockBytes], 0); err != nil {
			return dst, err
		}
	}
	return dst, nil
}

// AppendEnd ends the stream like FFmpeg: it encodes tail, shorter than a
// block, and silence until the encoder's lookahead is out, and marks the
// padding with an end trim on the last frame. Partial sample frames are
// dropped.
func (m *OpusMuxer) AppendEnd(dst, tail []byte) ([]byte, error) {
	if len(tail) >= BlockBytes {
		return dst, fmt.Errorf("opus tail of %d bytes is not a partial block", len(tail))
	}
	tail = tail[:len(tail)-len(tail)%inputFrameBytes]
	if m.frames == 0 && len(tail) == 0 {
		return dst, nil
	}
	end := m.frames + uint64(len(tail)/inputFrameBytes+m.enc.Lookahead()) //nolint:gosec // G115: small positive counts
	for len(tail) > 0 || m.ts.aus*BlockFrames < end {
		trimEnd := 0
		if out := (m.ts.aus + 1) * BlockFrames; out >= end {
			trimEnd = int(out - end) //nolint:gosec // G115: less than BlockFrames
		}
		var err error
		if dst, err = m.appendFrame(dst, tail, trimEnd); err != nil {
			return dst, err
		}
		tail = nil
	}
	return m.ts.flush(dst), nil
}

func (m *OpusMuxer) appendFrame(dst, pcm []byte, trimEnd int) ([]byte, error) {
	clear(m.samples)
	for i := range len(pcm) / 2 {
		m.samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:])) //nolint:gosec // G115: s16le samples
	}
	n, err := m.enc.EncodeInt16(m.samples, m.packet)
	if err != nil {
		return dst, fmt.Errorf("encode opus frame: %w", err)
	}
	m.frames += uint64(len(pcm) / inputFrameBytes) //nolint:gosec // G115: at most BlockFrames
	return m.ts.appendAU(dst, m.packet[:n], trimEnd), nil
}

// opusTS packs Opus access units of one 10 ms frame each into PES packets the
// way FFmpeg's mpegts muxer does.
type opusTS struct {
	aus              uint64 // AU k has PTS firstPTS + k*ptsPerBlock
	trimStart        int    // encoder delay still to trim
	pending          []byte // queued AUs with their control headers
	pendingAUs       int
	tablesWritten    bool
	lastTables       uint64 // unwrapped PTS of the last PES with tables
	pes              []byte
	tableCC, audioCC uint8
}

// appendAU queues packet as the next access unit; an AU that does not fit in
// the queued PES starts the next one.
func (t *opusTS) appendAU(dst, packet []byte, trimEnd int) []byte {
	trimStart := min(t.trimStart, BlockFrames)
	t.trimStart -= trimStart
	trimEnd = min(trimEnd, BlockFrames-trimStart)
	size := 2 + len(packet)/255 + 1 + len(packet)
	if trimStart > 0 {
		size += 2
	}
	if trimEnd > 0 {
		size += 2
	}
	if t.pendingAUs > 0 && (len(t.pending)+size > opusPESPayloadSize || (t.pendingAUs+1)*BlockFrames >= opusPESMaxSamples) {
		dst = t.flush(dst)
	}

	flags := byte(0xE0) // completes the 11-bit control_header_prefix 0x3FF
	if trimStart > 0 {
		flags |= 0x10
	}
	if trimEnd > 0 {
		flags |= 0x08
	}
	t.pending = append(t.pending, 0x7F, flags)
	// au_size is a run of 0xFF bytes ended by one below 0xFF, so a multiple
	// of 255 ends in a zero.
	for n := len(packet); ; n -= 255 {
		t.pending = append(t.pending, byte(min(n, 255))) //nolint:gosec // G115: 0 to 255
		if n < 255 {
			break
		}
	}
	if trimStart > 0 {
		t.pending = binary.BigEndian.AppendUint16(t.pending, uint16(trimStart)) //nolint:gosec // G115: at most BlockFrames
	}
	if trimEnd > 0 {
		t.pending = binary.BigEndian.AppendUint16(t.pending, uint16(trimEnd)) //nolint:gosec // G115: at most BlockFrames
	}
	t.pending = append(t.pending, packet...)
	t.pendingAUs++
	t.aus++
	return dst
}

// flush appends the queued AUs as one PES, after PAT and PMT once 100 ms have
// passed since the last ones.
func (t *opusTS) flush(dst []byte) []byte {
	if t.pendingAUs == 0 {
		return dst
	}
	ticks := firstPTS + (t.aus-uint64(t.pendingAUs))*ptsPerBlock //nolint:gosec // G115: pendingAUs <= aus
	if !t.tablesWritten || ticks-t.lastTables >= tablePeriodTicks {
		dst = appendTables(dst, &opusTables, &t.tableCC)
		t.tablesWritten, t.lastTables = true, ticks
	}
	t.pes = appendPESHeader(t.pes[:0], len(t.pending), ticks)
	t.pes = append(t.pes, t.pending...)
	dst = appendPES(dst, &t.audioCC, t.pes, ticks-pcrDelay)
	t.pending, t.pendingAUs = t.pending[:0], 0
	return dst
}
