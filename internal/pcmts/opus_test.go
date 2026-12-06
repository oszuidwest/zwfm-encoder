package pcmts

import (
	"bytes"
	"context"
	"encoding/binary"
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

// demuxOpus returns the PES packets and the AUs in each.
func demuxOpus(t *testing.T, ts []byte) (pesList []pes, patAt []int, aus [][]opusAU) {
	t.Helper()
	pesList, patAt = demux(t, ts)
	for _, p := range pesList {
		var pesAUs []opusAU
		for b := p.payload; len(b) > 0; {
			if len(b) < 3 || b[0] != 0x7F || b[1]&0xE7 != 0xE0 {
				t.Fatalf("control header % x", b[:min(len(b), 3)])
			}
			au, i, size := opusAU{trimStart: -1, trimEnd: -1}, 2, 0
			for ; b[i] == 0xFF; i++ {
				size += 255
			}
			size += int(b[i])
			i++
			if b[1]&0x10 != 0 {
				au.trimStart, i = int(binary.BigEndian.Uint16(b[i:])), i+2
			}
			if b[1]&0x08 != 0 {
				au.trimEnd, i = int(binary.BigEndian.Uint16(b[i:])), i+2
			}
			if len(b) < i+size {
				t.Fatalf("AU of %d bytes in %d", size, len(b)-i)
			}
			au.packet, b = b[i:i+size], b[i+size:]
			pesAUs = append(pesAUs, au)
		}
		aus = append(aus, pesAUs)
	}
	return pesList, patAt, aus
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
	if err == nil {
		var ts []byte
		if ts, err = m.AppendPCM(nil, pcm, true); err == nil {
			return ts
		}
	}
	t.Fatal(err)
	return nil
}

// runOpusEncoder writes pcm to an Encoder in chunks of the given size and
// returns its output.
func runOpusEncoder(t *testing.T, kbit int, pcm []byte, chunk int) []byte {
	t.Helper()
	e, err := StartEncoder(context.Background(), nil, types.CodecOpus, kbit)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(e.Stdout()); got <- b }()
	for b := range slices.Chunk(pcm, chunk) {
		if _, err := e.WriteStdin(b); err != nil {
			t.Fatal(err)
		}
	}
	e.CloseStdin()
	if err := e.Wait(); err != nil {
		t.Fatal(err)
	}
	return <-got
}

func TestOpusControlHeader(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		size, trimStart, trimEnd int
		want                     []byte
	}{
		{100, 312, 0, []byte{0x7F, 0xF0, 100, 0x01, 0x38}},
		{255, 0, 0, []byte{0x7F, 0xE0, 0xFF, 0x00}}, // a multiple of 255 ends in a zero
		{600, 312, 168, []byte{0x7F, 0xF8, 0xFF, 0xFF, 90, 0x01, 0x38, 0x00, 0xA8}},
	} {
		if got := appendControlHeader(nil, tt.size, tt.trimStart, tt.trimEnd); !bytes.Equal(got, tt.want) {
			t.Errorf("header for %d bytes, trims %d/%d = % x, want % x", tt.size, tt.trimStart, tt.trimEnd, got, tt.want)
		}
	}
}

// The AU counts and trims are FFmpeg 9.1's for these input lengths.
func TestOpusMuxerStream(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		frames            int
		wantAUs, wantTrim int // -1: no end trim
	}{
		{frames: 0},
		{frames: 100, wantAUs: 1, wantTrim: 68},
		{frames: 168, wantAUs: 1, wantTrim: -1},
		{frames: 169, wantAUs: 2, wantTrim: 479},
		{frames: 14400 + 1024, wantAUs: 33, wantTrim: 104},
	} {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			// A partial sample frame at the end is dropped.
			pesList, patAt, aus := demuxOpus(t, encodeOpus(t, 128, append(testMusic(tt.frames), 1, 2, 3)))
			if tt.frames == 0 {
				if len(pesList) != 0 {
					t.Fatalf("empty input wrote %d PES, want none", len(pesList))
				}
				return
			}
			if len(patAt) != len(pesList) {
				t.Fatalf("%d PES and %d PATs, want tables before each PES", len(pesList), len(patAt))
			}
			for i, p := range pesList {
				if want := uint64(firstPTS + i*opusPESFrames*ptsPerBlock); p.pts != want || p.pcr != want-pcrDelay {
					t.Fatalf("PES %d PTS %d PCR %d, want %d %d", i, p.pts, p.pcr, want, want-pcrDelay)
				}
				if i < len(pesList)-1 && len(aus[i]) != opusPESFrames {
					t.Fatalf("PES %d holds %d AUs, want %d", i, len(aus[i]), opusPESFrames)
				}
			}
			all := slices.Concat(aus...)
			if len(all) != tt.wantAUs || all[0].trimStart != 312 || all[len(all)-1].trimEnd != tt.wantTrim {
				t.Fatalf("%d AUs, start trim %d, end trim %d; want %d, 312, %d",
					len(all), all[0].trimStart, all[len(all)-1].trimEnd, tt.wantAUs, tt.wantTrim)
			}
			for i := 1; i < len(all)-1; i++ {
				if all[i].trimStart >= 0 || all[i].trimEnd >= 0 {
					t.Fatalf("AU %d has trims %d/%d, want none", i, all[i].trimStart, all[i].trimEnd)
				}
			}
		})
	}
}

func TestOpusEncoderWritesMuxerOutput(t *testing.T) {
	t.Parallel()
	pcm := testMusic(37*BlockFrames + 11)
	// 3001-byte writes split blocks and sample frames; 0 is the default.
	if b := runOpusEncoder(t, 0, pcm, 3001); !bytes.Equal(b, encodeOpus(t, 128, pcm)) {
		t.Fatalf("encoder wrote %d bytes, want the OpusMuxer's 128 kbit/s output", len(b))
	}
}
