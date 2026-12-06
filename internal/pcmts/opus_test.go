package pcmts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

type opusAU struct {
	packet             []byte
	trimStart, trimEnd int // -1 when the flag is not set
}

// parseOpusAUs splits a PES payload into access units; it rejects the control
// extension, which FFmpeg's parser would also accept.
func parseOpusAUs(t *testing.T, payload []byte) (aus []opusAU) {
	t.Helper()
	for len(payload) > 0 {
		if len(payload) < 3 || payload[0] != 0x7F || payload[1]&0xE7 != 0xE0 {
			t.Fatalf("control header % x", payload[:min(len(payload), 3)])
		}
		flags := payload[1]
		size, i := 0, 2
		for ; payload[i] == 0xFF; i++ {
			size += 255
		}
		size += int(payload[i])
		i++
		au := opusAU{trimStart: -1, trimEnd: -1}
		if flags&0x10 != 0 {
			au.trimStart = int(binary.BigEndian.Uint16(payload[i:]))
			i += 2
		}
		if flags&0x08 != 0 {
			au.trimEnd = int(binary.BigEndian.Uint16(payload[i:]))
			i += 2
		}
		if len(payload) < i+size {
			t.Fatalf("AU of %d bytes in %d", size, len(payload)-i)
		}
		au.packet = payload[i : i+size]
		aus = append(aus, au)
		payload = payload[i+size:]
	}
	return aus
}

// demuxOpus checks the tables and returns the PES packets and their AUs.
func demuxOpus(t *testing.T, ts []byte) (pesList []pes, aus [][]opusAU, patAt []int) {
	t.Helper()
	pesList, patAt = demux(t, ts)
	for _, at := range patAt {
		want := opusTables
		cc := ts[at*PacketSize+3] & 0x0F
		want[3] |= cc
		want[PacketSize+3] |= cc
		if !bytes.Equal(ts[at*PacketSize:(at+2)*PacketSize], want[:]) {
			t.Fatalf("tables at packet %d differ from FFmpeg's", at)
		}
	}
	for _, p := range pesList {
		aus = append(aus, parseOpusAUs(t, p.payload))
	}
	return pesList, aus, patAt
}

// testMusic is a deterministic signal with tones, beats and noise, so that
// Opus packet sizes vary.
func testMusic(frames int) []byte {
	pcm := make([]byte, 0, frames*inputFrameBytes)
	seed := uint32(0x2545F491)
	for i := range frames {
		x := float64(i) / SampleRate
		seed ^= seed << 13
		seed ^= seed >> 17
		seed ^= seed << 5
		noise := float64(int32(seed)) / (1 << 31) //nolint:gosec // G115: test noise
		beat := math.Exp(-12 * math.Mod(x, 0.25))
		l := 0.3*math.Sin(2*math.Pi*220*x) + 0.15*math.Sin(2*math.Pi*1330*x)*beat + 0.1*noise*beat
		r := 0.25*math.Sin(2*math.Pi*330*x+1) + 0.2*math.Sin(2*math.Pi*4410*x)*(1-beat) + 0.05*noise
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(int16(l*32767))) //nolint:gosec // G115: |l| < 1
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(int16(r*32767))) //nolint:gosec // G115: |r| < 1
	}
	return pcm
}

func encodeOpus(t *testing.T, kbit int, pcm []byte) []byte {
	t.Helper()
	m, err := NewOpusMuxer(kbit)
	if err != nil {
		t.Fatal(err)
	}
	whole := len(pcm) - len(pcm)%BlockBytes
	ts, err := m.AppendBlocks(nil, pcm[:whole])
	if err == nil {
		ts, err = m.AppendEnd(ts, pcm[whole:])
	}
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestOpusControlHeaders(t *testing.T) {
	t.Parallel()
	pkt := func(n int) []byte { return bytes.Repeat([]byte{0xF4}, n) }
	tests := []struct {
		name      string
		trimStart int // of the opusTS
		size      int
		trimEnd   int
		want      []byte // control header
	}{
		{"start trim", 312, 100, 0, []byte{0x7F, 0xF0, 100, 0x01, 0x38}},
		{"no trims", 0, 254, 0, []byte{0x7F, 0xE0, 254}},
		{"255 bytes end in a zero", 0, 255, 0, []byte{0x7F, 0xE0, 0xFF, 0x00}},
		{"510 bytes", 0, 510, 0, []byte{0x7F, 0xE0, 0xFF, 0xFF, 0x00}},
		{"600 bytes and an end trim", 0, 600, 168, []byte{0x7F, 0xE8, 0xFF, 0xFF, 90, 0x00, 0xA8}},
		// FFmpeg limits the end trim to what the start trim leaves.
		{"both trims", 312, 10, 400, []byte{0x7F, 0xF8, 10, 0x01, 0x38, 0x00, 0xA8}},
		{"start trim beyond one frame", 700, 10, 0, []byte{0x7F, 0xF0, 10, 0x01, 0xE0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := opusTS{trimStart: tt.trimStart}
			out := ts.flush(ts.appendAU(nil, pkt(tt.size), tt.trimEnd))
			pesList, aus, _ := demuxOpus(t, out)
			if want := append(slices.Clone(tt.want), pkt(tt.size)...); len(pesList) != 1 || !bytes.Equal(pesList[0].payload, want) {
				t.Fatalf("PES payload starts % x, want % x", pesList[0].payload[:min(len(tt.want)+2, len(pesList[0].payload))], tt.want)
			}
			if len(aus[0][0].packet) != tt.size {
				t.Fatalf("parsed %d packet bytes, want %d", len(aus[0][0].packet), tt.size)
			}
		})
	}
	ts := opusTS{trimStart: 700}
	ts.appendAU(nil, pkt(10), 0)
	if out := ts.flush(ts.appendAU(nil, pkt(10), 0)); !bytes.Contains(out, []byte{0x7F, 0xF0, 10, 0x00, 0xDC}) {
		t.Fatal("the rest of a start trim beyond one frame does not go on the second AU")
	}
}

func TestOpusPESGrouping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		aus      uint64 // already muxed
		sizes    []int
		wantAUs  []int    // per PES
		wantPTS  []uint64 // per PES
		wantPATs []int    // PES indexes with tables
	}{
		{
			// The twelfth 10 ms frame starts a new PES.
			name:     "120 ms limit",
			sizes:    slices.Repeat([]int{100}, 25),
			wantAUs:  []int{11, 11, 3},
			wantPTS:  []uint64{126000, 135900, 145800},
			wantPATs: []int{0, 1, 2},
		},
		{
			// 5 x 586 bytes fill 2930 exactly; tables come again after 9000 ticks.
			name:     "payload limit",
			sizes:    slices.Repeat([]int{581}, 20),
			wantAUs:  []int{5, 5, 5, 5},
			wantPTS:  []uint64{126000, 130500, 135000, 139500},
			wantPATs: []int{0, 2},
		},
		{
			name: "33-bit wrap",
			// 126000 + 9544231*900 = 2^33 - 692 ticks.
			aus:      9544231,
			sizes:    slices.Repeat([]int{100}, 12),
			wantAUs:  []int{11, 1},
			wantPTS:  []uint64{1<<33 - 692, 9900 - 692},
			wantPATs: []int{0, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := opusTS{aus: tt.aus}
			var out []byte
			for _, n := range tt.sizes {
				out = ts.appendAU(out, bytes.Repeat([]byte{0xF4}, n), 0)
			}
			out = ts.flush(out)
			pesList, aus, patAt := demuxOpus(t, out)
			var gotAUs []int
			var gotPTS []uint64
			var gotPATs []int
			for i, p := range pesList {
				gotAUs, gotPTS = append(gotAUs, len(aus[i])), append(gotPTS, p.pts)
				if wantPCR := (p.pts - 63000) & (1<<33 - 1); p.pcr != wantPCR {
					t.Fatalf("PES %d PCR %d, want %d", i, p.pcr, wantPCR)
				}
			}
			// PAT and PMT are the two packets right before a PES sent with tables.
			starts := pesStarts(out)
			for i, at := range starts {
				if slices.Contains(patAt, at-2) {
					gotPATs = append(gotPATs, i)
				}
			}
			if !slices.Equal(gotAUs, tt.wantAUs) || !slices.Equal(gotPTS, tt.wantPTS) || !slices.Equal(gotPATs, tt.wantPATs) {
				t.Fatalf("AUs %v PTS %v tables %v; want %v %v %v", gotAUs, gotPTS, gotPATs, tt.wantAUs, tt.wantPTS, tt.wantPATs)
			}
		})
	}
}

// pesStarts returns the packet indexes that start an audio PES.
func pesStarts(ts []byte) (at []int) {
	for i := 0; i*PacketSize < len(ts); i++ {
		p := ts[i*PacketSize:]
		if binary.BigEndian.Uint16(p[1:])&0x1FFF == audioPID && p[1]&0x40 != 0 {
			at = append(at, i)
		}
	}
	return at
}

func TestOpusMuxerEnd(t *testing.T) {
	t.Parallel()
	// The frame counts and trims FFmpeg 9.1 writes for these input lengths.
	tests := []struct {
		frames            int
		wantAUs, wantTrim int // -1: no end trim
	}{
		{frames: 0},
		{frames: 100, wantAUs: 1, wantTrim: 68},
		{frames: 168, wantAUs: 1, wantTrim: -1},
		{frames: 169, wantAUs: 2, wantTrim: 479},
		{frames: 1024, wantAUs: 3, wantTrim: 104},
		{frames: 144000, wantAUs: 301, wantTrim: 168},
	}
	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			// A partial sample frame at the end is dropped.
			ts := encodeOpus(t, 128, append(testMusic(tt.frames), 1, 2, 3))
			if tt.frames == 0 {
				if len(ts) != 0 {
					t.Fatalf("empty input wrote %d bytes, want none", len(ts))
				}
				return
			}
			_, pesAUs, _ := demuxOpus(t, ts)
			aus := slices.Concat(pesAUs...)
			if len(aus) != tt.wantAUs || aus[0].trimStart != 312 || aus[len(aus)-1].trimEnd != tt.wantTrim {
				t.Fatalf("%d AUs, start trim %d, end trim %d; want %d, 312, %d",
					len(aus), aus[0].trimStart, aus[len(aus)-1].trimEnd, tt.wantAUs, tt.wantTrim)
			}
			for i := 1; i < len(aus)-1; i++ {
				if aus[i].trimStart >= 0 || aus[i].trimEnd >= 0 {
					t.Fatalf("AU %d has trims %d/%d, want none", i, aus[i].trimStart, aus[i].trimEnd)
				}
			}
		})
	}
	m, _ := NewOpusMuxer(128)
	if _, err := m.AppendBlocks(nil, make([]byte, BlockBytes+4)); err == nil {
		t.Error("AppendBlocks() takes a partial block")
	}
	if _, err := m.AppendEnd(nil, make([]byte, BlockBytes)); err == nil {
		t.Error("AppendEnd() takes a whole block")
	}
}

func TestOpusEncoderWritesMuxerOutput(t *testing.T) {
	t.Parallel()
	pcm := testMusic(37*BlockFrames + 11)
	for kbit, want := range map[int]int{0: 128, 64: 64} {
		e, err := StartEncoder(context.Background(), nil, types.CodecOpus, kbit)
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan []byte, 1)
		go func() { b, _ := io.ReadAll(e.Stdout()); got <- b }()
		for chunk := range slices.Chunk(pcm, 3001) { // splits blocks and sample frames
			if _, err := e.WriteStdin(chunk); err != nil {
				t.Fatal(err)
			}
		}
		e.CloseStdin()
		if err := e.Wait(); err != nil {
			t.Fatal(err)
		}
		if b := <-got; !bytes.Equal(b, encodeOpus(t, want, pcm)) {
			t.Fatalf("encoder at %d kbit/s wrote %d bytes, want the OpusMuxer's %d kbit/s output", kbit, len(b), want)
		}
	}
	if _, err := StartEncoder(context.Background(), nil, types.CodecMP3, 0); err == nil {
		t.Fatal("StartEncoder() accepts MP3")
	}
	for _, kbit := range []int{0, 513} {
		if _, err := NewOpusMuxer(kbit); err == nil {
			t.Errorf("NewOpusMuxer(%d) succeeds", kbit)
		}
	}
	for _, kbit := range []int{1, 512} {
		if _, err := NewOpusMuxer(kbit); err != nil {
			t.Errorf("NewOpusMuxer(%d) = %v", kbit, err)
		}
	}
}

// Unconstrained VBR on testMusic lands up to a quarter above the target.
func TestOpusBitrateFollowsSetting(t *testing.T) {
	t.Parallel()
	for _, kbit := range []int{64, 128, 256} {
		size, aus := 0, 0
		for _, au := range slices.Concat(demuxAUs(t, encodeOpus(t, kbit, testMusic(300*BlockFrames)))...) {
			size, aus = size+len(au.packet), aus+1
		}
		if got := float64(size*8) / float64(aus*10); got < float64(kbit) || got > 1.25*float64(kbit) {
			t.Errorf("%d kbit/s gives %.1f kbit/s", kbit, got)
		}
	}
}

// The PMT FFmpeg 9.1 writes for stereo Opus, and section CRCs that check.
func TestOpusTablesAreFFmpegs(t *testing.T) {
	t.Parallel()
	const pmt = "02b01c0001c10000e100f00006e100f00a05044f7075737f028002a5e2bd28"
	if got := hex.EncodeToString(opusTables[PacketSize+5 : PacketSize+5+len(pmt)/2]); got != pmt {
		t.Fatalf("PMT section %s, want %s", got, pmt)
	}
	crc := func(b []byte) uint32 {
		c := uint32(0xFFFFFFFF)
		for _, x := range b {
			c ^= uint32(x) << 24
			for range 8 {
				if c&0x80000000 != 0 {
					c = c<<1 ^ 0x04C11DB7
				} else {
					c <<= 1
				}
			}
		}
		return c
	}
	if crc(opusTables[5:5+3+0x0D]) != 0 || crc(opusTables[PacketSize+5:PacketSize+5+3+0x1C]) != 0 {
		t.Fatal("a table section has a bad CRC")
	}
}

func TestOpusPESBoundaries(t *testing.T) {
	t.Parallel()
	type au struct{ size, trimEnd int }
	tests := []struct {
		name      string
		trimStart int
		aus       []au
		wantAUs   []int
	}{
		// 253 + 2677 = 2930 bytes fit; one more byte does not.
		{"payload exactly full", 0, []au{{250, 0}, {2664, 0}}, []int{2}},
		{"payload one over", 0, []au{{250, 0}, {2665, 0}}, []int{1, 1}},
		// The au_size bytes and both trims count toward the limit.
		{"au_size bytes count", 0, slices.Repeat([]au{{584, 0}}, 5), []int{4, 1}},
		{"end trim counts", 0, []au{{250, 0}, {2663, 100}}, []int{1, 1}},
		{"start trim counts", 312, []au{{248, 0}, {2665, 0}}, []int{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := opusTS{trimStart: tt.trimStart}
			var out []byte
			for _, a := range tt.aus {
				out = ts.appendAU(out, bytes.Repeat([]byte{0xF4}, a.size), a.trimEnd)
			}
			var got []int
			for _, p := range demuxAUs(t, ts.flush(out)) {
				got = append(got, len(p))
			}
			if !slices.Equal(got, tt.wantAUs) {
				t.Fatalf("AUs per PES %v, want %v", got, tt.wantAUs)
			}
		})
	}
}
