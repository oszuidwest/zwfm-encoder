package pcmts

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"

	"github.com/thesyncim/gopus"
)

const (
	// opusPacketBudget is FFmpeg's libopus output buffer; gopus, like
	// libopus, takes the buffer size as the packet size limit.
	opusPacketBudget = 1275*6 + 7

	// opusPESFrames puts 100 ms in each PES, so the tables and the PCR that
	// come with it repeat every 100 ms, as for PCM.
	opusPESFrames = 10

	// OpusPESBytes is the s16le input that fills one PES packet of an [OpusMuxer].
	OpusPESBytes = opusPESFrames * BlockBytes
)

// OpusMuxer encodes s16le stereo PCM as 10 ms Opus frames with FFmpeg's
// libopus settings and muxes them into MPEG-TS; it is not concurrency-safe.
type OpusMuxer struct {
	enc              *gopus.Encoder
	samples          []int16
	packet           []byte
	aus, muxedAUs    uint64 // encoded, and written in a PES
	pending, pes     []byte // AUs with their control headers, and the PES
	tableCC, audioCC uint8
}

// NewOpusMuxer returns an OpusMuxer for kbit kbit/s whose first output starts
// a new transport stream.
func NewOpusMuxer(kbit int) (*OpusMuxer, error) {
	enc, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: SampleRate, Channels: 2, Application: gopus.ApplicationAudio})
	if err != nil {
		return nil, fmt.Errorf("create opus encoder: %w", err)
	}
	// gopus defaults to constrained VBR, complexity 9 and 20 ms frames.
	enc.SetVBRConstraint(false)
	if err := errors.Join(enc.SetBitrate(kbit*1000), enc.SetComplexity(10), enc.SetFrameSize(BlockFrames)); err != nil {
		return nil, fmt.Errorf("configure opus encoder: %w", err)
	}
	return &OpusMuxer{enc: enc, samples: make([]int16, 2*BlockFrames), packet: make([]byte, opusPacketBudget)}, nil
}

// AppendPCM encodes the whole blocks of pcm and appends the PES packets that
// complete. At the end it encodes the rest and silence until the encoder's
// lookahead is out, marks that padding with an end trim and writes the last
// PES; partial sample frames are dropped. A panic in gopus becomes an error
// after the PES packets completed before it, as an FFmpeg crash would.
func (m *OpusMuxer) AppendPCM(dst, pcm []byte, end bool) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("opus encoder panicked", "panic", r, "stack", string(debug.Stack()))
			out, err = dst, fmt.Errorf("opus encoder panicked: %v", r)
		}
	}()
	for ; len(pcm) >= BlockBytes && err == nil; pcm = pcm[BlockBytes:] {
		dst, err = m.appendFrame(dst, pcm[:BlockBytes], 0)
	}
	if err != nil || !end || m.aus == 0 && len(pcm) < inputFrameBytes {
		return dst, err
	}
	for left := len(pcm)/inputFrameBytes + m.enc.Lookahead(); left > 0; left -= BlockFrames {
		dst, err = m.appendFrame(dst, pcm, max(BlockFrames-left, 0))
		if err != nil {
			return dst, err
		}
		pcm = nil
	}
	return m.flush(dst), nil
}

func (m *OpusMuxer) appendFrame(dst, pcm []byte, trimEnd int) ([]byte, error) {
	n := len(pcm) / inputFrameBytes * 2
	for i := range n {
		m.samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:])) //nolint:gosec // G115: s16le samples
	}
	clear(m.samples[n:])
	size, err := m.enc.EncodeInt16(m.samples, m.packet)
	if err != nil {
		return dst, fmt.Errorf("encode opus frame: %w", err)
	}
	trimStart := 0
	if m.aus == 0 {
		trimStart = m.enc.Lookahead()
	}
	m.pending = append(appendControlHeader(m.pending, size, trimStart, trimEnd), m.packet[:size]...)
	if m.aus++; m.aus-m.muxedAUs == opusPESFrames { //nolint:gocritic // counts the AU just queued
		dst = m.flush(dst)
	}
	return dst, nil
}

// appendControlHeader appends the opus_control_header of an AU of size bytes.
func appendControlHeader(dst []byte, size, trimStart, trimEnd int) []byte {
	flags := byte(0xE0) // completes the 11-bit control_header_prefix 0x3FF
	if trimStart > 0 {
		flags |= 0x10
	}
	if trimEnd > 0 {
		flags |= 0x08
	}
	dst = append(dst, 0x7F, flags)
	// au_size is a run of 0xFF bytes ended by one below 0xFF, so a multiple
	// of 255 ends in a zero.
	for ; size >= 255; size -= 255 {
		dst = append(dst, 0xFF)
	}
	dst = append(dst, byte(size)) //nolint:gosec // G115: below 255
	for _, trim := range []int{trimStart, trimEnd} {
		if trim > 0 {
			dst = binary.BigEndian.AppendUint16(dst, uint16(trim)) //nolint:gosec // G115: less than BlockFrames
		}
	}
	return dst
}

// flush writes the queued AUs as one PES after a PAT and PMT.
func (m *OpusMuxer) flush(dst []byte) []byte {
	if len(m.pending) == 0 {
		return dst
	}
	ticks := firstPTS + m.muxedAUs*ptsPerBlock
	dst = appendTables(dst, &opusTables, &m.tableCC)
	m.pes = append(appendPESHeader(m.pes[:0], len(m.pending), ticks), m.pending...)
	dst = appendPES(dst, &m.audioCC, m.pes, ticks-pcrDelay)
	m.pending, m.muxedAUs = m.pending[:0], m.aus
	return dst
}
