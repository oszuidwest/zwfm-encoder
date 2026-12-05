package pcmts

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
)

// pes is one demuxed audio PES packet.
type pes struct {
	pts, pcr uint64
	payload  []byte
}

// demux checks that ts is whole 188-byte packets with continuous counters
// per PID, the PES header FFmpeg writes for s302m (private_stream_1, PTS
// only), 0xFF stuffing, and a PCR with random_access_indicator opening each
// PES. It returns the PES packets and the packet indexes of the PATs.
func demux(t *testing.T, ts []byte) (pesList []pes, patAt []int) {
	t.Helper()
	if len(ts)%PacketSize != 0 {
		t.Fatalf("%d bytes are not whole TS packets", len(ts))
	}
	nextCC := map[uint16]byte{}
	stuffed := false // the last audio packet carried stuffing, so its PES ended
	for i := 0; i*PacketSize < len(ts); i++ {
		p := ts[i*PacketSize : (i+1)*PacketSize]
		pid, cc := binary.BigEndian.Uint16(p[1:])&0x1FFF, p[3]&0x0F
		if want, seen := nextCC[pid]; p[0] != 0x47 || (seen && cc != want) {
			t.Fatalf("packet %d: sync %#x, PID %#x CC %d (want %d)", i, p[0], pid, cc, want)
		}
		nextCC[pid] = (cc + 1) & 0x0F
		body := p[4:]
		var af []byte
		if p[3]&0x20 != 0 {
			af, body = body[1:1+body[0]], body[1+body[0]:]
		}
		switch {
		case pid == 0x0000:
			patAt = append(patAt, i)
		case pid == 0x1000:
		case pid != 0x0100:
			t.Fatalf("unexpected PID %#x", pid)
		case p[1]&0x40 == 0: // continues a PES; any adaptation field is stuffing
			if stuffed || len(af) > 0 && (af[0] != 0 || !bytes.Equal(af[1:], bytes.Repeat([]byte{0xFF}, len(af)-1))) {
				t.Fatalf("packet %d: stuffing % x, or a PES continuing after stuffing", i, af)
			}
			pesList[len(pesList)-1].payload = append(pesList[len(pesList)-1].payload, body...)
			stuffed = af != nil
		case len(af) < 7 || af[0] != 0x50:
			t.Fatalf("packet %d opens a PES without PCR and random access: % x", i, af)
		default:
			stuffed = len(af) > 7
			pcr := uint64(af[1])<<25 | uint64(af[2])<<17 | uint64(af[3])<<9 | uint64(af[4])<<1 | uint64(af[5]>>7)
			pesList = append(pesList, pes{pcr: pcr, payload: bytes.Clone(body)})
		}
	}
	parsePESHeaders(t, pesList)
	return pesList, patAt
}

// parsePESHeaders checks each PES header and replaces the payload with what
// follows it.
func parsePESHeaders(t *testing.T, pesList []pes) {
	t.Helper()
	for i := range pesList {
		b := pesList[i].payload
		if !bytes.Equal(b[:4], []byte{0, 0, 1, 0xBD}) || !bytes.Equal(b[6:9], []byte{0x80, 0x80, 0x05}) ||
			int(binary.BigEndian.Uint16(b[4:])) != len(b)-6 || b[9]&0xF1 != 0x21 || b[11]&1 != 1 || b[13]&1 != 1 {
			t.Fatalf("PES %d header % x", i, b[:14])
		}
		pesList[i].pts = uint64(b[9]>>1&7)<<30 | uint64(b[10])<<22 | uint64(b[11]>>1)<<15 | uint64(b[12])<<7 | uint64(b[13]>>1)
		pesList[i].payload = b[14:]
	}
}

func TestMuxerStream(t *testing.T) {
	t.Parallel()
	const blocks = 25
	pcm := make([]byte, blocks*BlockBytes)
	for i := range pcm {
		pcm[i] = byte(i*7 + i/3)
	}
	m := NewMuxer()
	var ts []byte
	for b := range blocks {
		before := len(ts)
		ts = m.AppendBlock(ts, pcm[b*BlockBytes:(b+1)*BlockBytes])
		// A 2418-byte PES in 14 packets, plus PAT and PMT every 10 blocks.
		want := 14 * PacketSize
		if b%10 == 0 {
			want += 2 * PacketSize
		}
		if len(ts)-before != want {
			t.Fatalf("block %d wrote %d bytes, want %d", b, len(ts)-before, want)
		}
	}

	// The PAT and PMT FFmpeg 9.1 writes for this stream, from its output.
	for i, prefix := range []string{
		"474000100000b00d0001c100000001f0002ab104b2",
		"475000100002b0180001c10000e100f00006e100f006050442535344a81baaf5",
	} {
		want, _ := hex.DecodeString(prefix + strings.Repeat("ff", PacketSize-len(prefix)/2))
		if got := ts[i*PacketSize : (i+1)*PacketSize]; !bytes.Equal(got, want) {
			t.Fatalf("table packet %d\n got % x\nwant % x", i, got, want)
		}
	}

	pesList, patAt := demux(t, ts)
	if want := []int{0, 16 + 9*14, 2*16 + 18*14}; !slices.Equal(patAt, want) {
		t.Fatalf("PAT at packets %v, want %v", patAt, want)
	}
	var ref s302mEncoder
	for b, p := range pesList {
		// FFmpeg starts at PTS 126000 with its PCR 63000 (0.7 s) earlier.
		wantPTS := uint64(126000 + 900*b) //nolint:gosec // G115: b < 25
		if p.pts != wantPTS || p.pcr != wantPTS-63000 {
			t.Fatalf("block %d PTS/PCR = %d/%d, want %d/%d", b, p.pts, p.pcr, wantPTS, wantPTS-63000)
		}
		if !bytes.Equal(p.payload, ref.appendFrame(nil, pcm[b*BlockBytes:(b+1)*BlockBytes])) {
			t.Fatalf("block %d PES payload differs from its s302m frame", b)
		}
	}
}

func TestMuxerTimestamps(t *testing.T) {
	t.Parallel()
	oneFrameBlocks := slices.Repeat([][]byte{make([]byte, 4)}, 16)
	tests := []struct {
		name      string
		frames    uint64 // already muxed
		blocks    [][]byte
		wantPES   int
		wantPTS   []uint64 // of the last PES packets
		wantSizes []int    // their s302m frame sizes, when checked
	}{
		{
			// A full block, one sample frame and a stray byte, then a block
			// 480 + 1 frames, 900 + 1 ticks (truncated), later.
			name:      "short tail block",
			blocks:    [][]byte{append(make([]byte, BlockBytes), 1, 0, 2, 0, 9), make([]byte, BlockBytes)},
			wantPES:   3,
			wantPTS:   []uint64{126000, 126900, 126901},
			wantSizes: []int{2404, 9, 2404},
		},
		{
			// 16 one-frame blocks are 30 ticks exactly, not 16 x 1.
			name:    "short blocks do not drift",
			blocks:  append(oneFrameBlocks, make([]byte, BlockBytes)),
			wantPES: 17,
			wantPTS: []uint64{126030},
		},
		{
			// 126000 + 4581231248 frames x 90000/48000 = 2^33 - 2 ticks.
			name:    "33-bit wrap",
			frames:  4581231248,
			blocks:  [][]byte{make([]byte, 2*BlockBytes)},
			wantPES: 2,
			wantPTS: []uint64{1<<33 - 2, 898},
		},
		{
			// 18 + 105 x 5 = 543 bytes: 176 + 184 + 183, so the last packet
			// is stuffed with a lone adaptation field length byte.
			name:      "one byte of stuffing",
			blocks:    [][]byte{make([]byte, 105*4)},
			wantPES:   1,
			wantPTS:   []uint64{126000},
			wantSizes: []int{4 + 105*5},
		},
		{name: "no whole sample frame writes nothing", blocks: [][]byte{{1, 2, 3}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := &Muxer{frames: tt.frames}
			var ts []byte
			for _, b := range tt.blocks {
				ts = m.AppendBlock(ts, b)
			}
			pesList, _ := demux(t, ts)
			if len(pesList) != tt.wantPES {
				t.Fatalf("%d PES packets, want %d", len(pesList), tt.wantPES)
			}
			pesList = pesList[len(pesList)-len(tt.wantPTS):]
			for i, want := range tt.wantPTS {
				if wantPCR := (want - 63000) & (1<<33 - 1); pesList[i].pts != want || pesList[i].pcr != wantPCR {
					t.Fatalf("PES %d PTS/PCR = %d/%d, want %d/%d", i, pesList[i].pts, pesList[i].pcr, want, wantPCR)
				}
				if i < len(tt.wantSizes) && len(pesList[i].payload) != tt.wantSizes[i] {
					t.Fatalf("PES %d s302m frame = %d bytes, want %d", i, len(pesList[i].payload), tt.wantSizes[i])
				}
			}
		})
	}
}
