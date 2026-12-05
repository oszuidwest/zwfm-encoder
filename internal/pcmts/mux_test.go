package pcmts

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
)

// The PAT and PMT packets FFmpeg 9.1 writes for
// `ffmpeg -f s16le -ar 48000 -ac 2 -i - -c:a s302m -strict -2 -f mpegts`,
// copied from its output. Matching them byte for byte also pins the CRC.
var (
	ffmpegPATPacket = ffmpegPacket("474000100000b00d0001c100000001f0002ab104b2")
	ffmpegPMTPacket = ffmpegPacket("475000100002b0180001c10000e100f00006e100f006050442535344a81baaf5")
)

func ffmpegPacket(prefix string) []byte {
	b, err := hex.DecodeString(prefix + strings.Repeat("ff", PacketSize-len(prefix)/2))
	if err != nil {
		panic(err)
	}
	return b
}

type tsPacket struct {
	pid     uint16
	pusi    bool
	cc      uint8
	af      []byte // adaptation field after its length byte; nil when absent
	payload []byte
}

func parsePackets(t *testing.T, ts []byte) []tsPacket {
	t.Helper()
	if len(ts)%PacketSize != 0 {
		t.Fatalf("transport stream is %d bytes, not a whole number of packets", len(ts))
	}
	var packets []tsPacket
	for off := 0; off < len(ts); off += PacketSize {
		raw := ts[off : off+PacketSize]
		if raw[0] != syncByte {
			t.Fatalf("packet at %d starts with %#x", off, raw[0])
		}
		p := tsPacket{
			pid:  binary.BigEndian.Uint16(raw[1:]) & 0x1FFF,
			pusi: raw[1]&0x40 != 0,
			cc:   raw[3] & 0x0F,
		}
		body := raw[4:]
		switch afc := raw[3] >> 4 & 0x3; afc {
		case 0x1:
		case 0x3:
			n := int(body[0])
			p.af = body[1 : 1+n]
			body = body[1+n:]
		default:
			t.Fatalf("packet at %d has adaptation_field_control %d", off, afc)
		}
		p.payload = body
		packets = append(packets, p)
	}
	return packets
}

type pes struct {
	pcr     *uint64
	rai     bool
	pts     uint64
	payload []byte
}

// demux checks continuity counters and returns the audio PES packets and the
// indexes of the packets that carry a PAT.
func demux(t *testing.T, packets []tsPacket) (pesList []pes, patAt []int) {
	t.Helper()
	nextCC := map[uint16]uint8{}
	var cur *pes
	var buf []byte
	flush := func() {
		if cur == nil {
			return
		}
		if !bytes.Equal(buf[:4], []byte{0, 0, 1, 0xBD}) { // private_stream_1, as FFmpeg writes for s302m
			t.Fatalf("PES starts with % x", buf[:4])
		}
		if got, want := int(binary.BigEndian.Uint16(buf[4:])), len(buf)-6; got != want {
			t.Fatalf("PES_packet_length = %d, want %d", got, want)
		}
		if !bytes.Equal(buf[6:9], []byte{0x80, 0x80, 0x05}) {
			t.Fatalf("PES flags = % x, want 80 80 05 (PTS only)", buf[6:9])
		}
		p := buf[9:14]
		cur.pts = uint64(p[0]>>1&0x07)<<30 | uint64(p[1])<<22 | uint64(p[2]>>1)<<15 | uint64(p[3])<<7 | uint64(p[4]>>1)
		if p[0]&0xF1 != 0x21 || p[2]&1 != 1 || p[4]&1 != 1 {
			t.Fatalf("PTS marker bits wrong: % x", p)
		}
		cur.payload = bytes.Clone(buf[14:])
		pesList = append(pesList, *cur)
	}
	for i, p := range packets {
		if want, seen := nextCC[p.pid]; seen && p.cc != want {
			t.Fatalf("packet %d on PID %#x has CC %d, want %d", i, p.pid, p.cc, want)
		}
		nextCC[p.pid] = (p.cc + 1) & 0x0F

		switch p.pid {
		case patPID:
			patAt = append(patAt, i)
		case pmtPID:
		case audioPID:
			if p.pusi {
				flush()
				cur = &pes{}
				buf = nil
				if len(p.af) > 0 {
					cur.rai = p.af[0]&0x40 != 0
					if p.af[0]&0x10 != 0 {
						a := p.af[1:7]
						base := uint64(a[0])<<25 | uint64(a[1])<<17 | uint64(a[2])<<9 | uint64(a[3])<<1 | uint64(a[4]>>7)
						cur.pcr = &base
					}
				}
			} else if cur == nil {
				t.Fatalf("audio packet %d continues a PES that never started", i)
			}
			buf = append(buf, p.payload...)
		default:
			t.Fatalf("unexpected PID %#x", p.pid)
		}
	}
	flush()
	return pesList, patAt
}

func TestMuxerTablesMatchFFmpeg(t *testing.T) {
	t.Parallel()
	ts := NewMuxer().AppendBlock(nil, make([]byte, BlockBytes))
	if got := ts[:PacketSize]; !bytes.Equal(got, ffmpegPATPacket) {
		t.Errorf("PAT packet\n got % x\nwant % x", got, ffmpegPATPacket)
	}
	if got := ts[PacketSize : 2*PacketSize]; !bytes.Equal(got, ffmpegPMTPacket) {
		t.Errorf("PMT packet\n got % x\nwant % x", got, ffmpegPMTPacket)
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
	var sizes []int
	for b := range blocks {
		before := len(ts)
		ts = m.AppendBlock(ts, pcm[b*BlockBytes:(b+1)*BlockBytes])
		sizes = append(sizes, len(ts)-before)
	}

	for b, size := range sizes {
		// 2412-byte PES (14 + 4 + 480*5) in 14 packets, plus PAT and PMT every 10 blocks.
		want := 14 * PacketSize
		if b%tablePeriodBlocks == 0 {
			want += 2 * PacketSize
		}
		if size != want {
			t.Errorf("block %d wrote %d bytes, want %d", b, size, want)
		}
	}

	packets := parsePackets(t, ts)
	pesList, patAt := demux(t, packets)
	if want := []int{0, 16 + 9*14, 2*16 + 18*14}; !slices.Equal(patAt, want) {
		t.Errorf("PAT at packets %v, want %v (every %d blocks)", patAt, want, tablePeriodBlocks)
	}
	if len(pesList) != blocks {
		t.Fatalf("demuxed %d PES packets, want %d", len(pesList), blocks)
	}

	var ref s302mEncoder
	for b, p := range pesList {
		assertBlockPES(t, uint64(b), p, ref.appendFrame(nil, pcm[b*BlockBytes:(b+1)*BlockBytes])) //nolint:gosec // G115: b < 25
	}
	assertStuffing(t, packets)
}

// assertBlockPES checks the timing fields and payload of block b's PES.
func assertBlockPES(t *testing.T, b uint64, p pes, wantFrame []byte) {
	t.Helper()
	// FFmpeg starts this pipeline at PTS 126000 with its PCR 63000 (0.7 s) earlier.
	wantPTS := 126000 + b*900
	if p.pts != wantPTS {
		t.Errorf("block %d PTS = %d, want %d", b, p.pts, wantPTS)
	}
	if p.pcr == nil || *p.pcr != wantPTS-63000 {
		t.Errorf("block %d PCR = %v, want %d", b, p.pcr, wantPTS-63000)
	}
	if !p.rai {
		t.Errorf("block %d first packet lacks random_access_indicator", b)
	}
	if !bytes.Equal(p.payload, wantFrame) {
		t.Fatalf("block %d PES payload differs from its s302m frame", b)
	}
}

// assertStuffing checks that only a PES packet's last TS packet is stuffed,
// and only with 0xFF.
func assertStuffing(t *testing.T, packets []tsPacket) {
	t.Helper()
	for i, p := range packets {
		if p.pid != audioPID || p.pusi || p.af == nil {
			continue
		}
		if i+1 < len(packets) && packets[i+1].pid == audioPID && !packets[i+1].pusi {
			t.Errorf("packet %d is stuffed but the PES continues", i)
		}
		if len(p.af) > 0 && (p.af[0] != 0 || bytes.Count(p.af[1:], []byte{0xFF}) != len(p.af)-1) {
			t.Errorf("packet %d stuffing = % x", i, p.af)
		}
	}
}

func TestMuxerTailBlock(t *testing.T) {
	t.Parallel()
	m := NewMuxer()
	// One full block, one sample frame and a stray byte.
	pcm := append(make([]byte, BlockBytes), 1, 0, 2, 0, 9)
	pesList, _ := demux(t, parsePackets(t, m.AppendBlock(nil, pcm)))
	if len(pesList) != 2 {
		t.Fatalf("got %d PES packets, want 2", len(pesList))
	}
	if got := len(pesList[1].payload); got != aes3HeaderLen+s302mFrameBytes {
		t.Fatalf("tail PES payload = %d bytes, want one sample frame", got)
	}
	// The next block starts 480 + 1 frames, 900 + 1 ticks (truncated), later.
	next, _ := demux(t, parsePackets(t, m.AppendBlock(nil, make([]byte, BlockBytes))))
	if want := uint64(126000 + 900 + 1); next[0].pts != want {
		t.Fatalf("PTS after the tail = %d, want %d", next[0].pts, want)
	}
}

func TestMuxerShortBlocksDoNotAccumulateRoundingError(t *testing.T) {
	t.Parallel()
	m := NewMuxer()
	for range 16 {
		m.AppendBlock(nil, make([]byte, inputFrameBytes)) // 1 frame = 1.875 ticks
	}
	next, _ := demux(t, parsePackets(t, m.AppendBlock(nil, make([]byte, BlockBytes))))
	if want := uint64(126000 + 30); next[0].pts != want { // 16 frames = 30 ticks exactly
		t.Fatalf("PTS after 16 one-frame blocks = %d, want %d", next[0].pts, want)
	}
}

func TestMuxerTimestampsWrapAt33Bits(t *testing.T) {
	t.Parallel()
	m := NewMuxer()
	// 126000 + 4581231248 frames * 90000/48000 = 2^33 - 2 ticks.
	m.frames = 4581231248
	pesList, _ := demux(t, parsePackets(t, m.AppendBlock(nil, make([]byte, 2*BlockBytes))))
	if pesList[0].pts != 1<<33-2 || pesList[1].pts != 898 {
		t.Fatalf("PTS = %d, %d; want %d, 898", pesList[0].pts, pesList[1].pts, uint64(1<<33-2))
	}
	if want := uint64(1<<33 - 2 - 63000); *pesList[0].pcr != want {
		t.Fatalf("PCR = %d, want %d", *pesList[0].pcr, want)
	}
}

func TestMuxerIgnoresInputWithoutWholeSampleFrame(t *testing.T) {
	t.Parallel()
	if got := NewMuxer().AppendBlock(nil, []byte{1, 2, 3}); len(got) != 0 {
		t.Fatalf("wrote %d bytes for less than one sample frame", len(got))
	}
}
