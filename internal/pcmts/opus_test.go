package pcmts

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"
)

type opusAU struct{ trimStart, trimEnd int }

func opusTrims(t *testing.T, payload []byte) (aus []opusAU) {
	t.Helper()
	for b := payload; len(b) > 0; {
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
		b = b[i+size:]
		aus = append(aus, au)
	}
	return aus
}

func TestOpusMuxerStream(t *testing.T) {
	t.Parallel()
	if got := appendControlHeader(nil, 255, 0, 0); !bytes.Equal(got, []byte{0x7f, 0xe0, 0xff, 0}) {
		t.Fatalf("255-byte AU header %x", got)
	}
	if got := hex.EncodeToString(opusTables[PacketSize+5 : PacketSize+36]); got != "02b01c0001c10000e100f00006e100f00a05044f7075737f028002a5e2bd28" {
		t.Fatalf("Opus PMT section %s", got)
	}
	for _, n := range []int{0, 3, 4, 100*4 + 3, 168 * 4, 169 * 4, 479 * 4, 480 * 4, 481 * 4, 15424*4 + 3} {
		frames := n / 4
		m, err := NewOpusMuxer(128)
		if err != nil {
			t.Fatal(err)
		}
		if m.enc.VBRConstraint() || m.enc.Complexity() != 10 {
			t.Fatal("unexpected Opus encoder settings")
		}
		ts, err := m.AppendPCM(nil, bytes.Repeat([]byte{1}, n), true)
		if err != nil {
			t.Fatal(err)
		}
		if frames == 0 {
			if len(ts) != 0 {
				t.Fatal("empty input emitted TS")
			}
			continue
		}
		if frames == 481 && slices.ContainsFunc(m.samples[2:], func(x int16) bool { return x != 0 }) {
			t.Fatal("partial AU reused previous PCM")
		}
		checkOpusPES(t, ts, frames)
	}
}

func checkOpusPES(t *testing.T, ts []byte, frames int) {
	t.Helper()
	packets, _ := demux(t, ts)
	wantCount := (frames + 312 + 479) / 480
	if len(packets) != (wantCount+9)/10 {
		t.Fatalf("%d sample frames: got %d PES", frames, len(packets))
	}
	for i, p := range packets {
		group := opusTrims(t, p.payload)
		if len(group) != min(10, wantCount-10*i) || p.pts != 126000+uint64(i)*9000 || p.pcr != p.pts-63000 {
			t.Fatalf("PES %d: %d AUs, timestamps %d/%d", i, len(group), p.pts, p.pcr)
		}
		pid := func(at int) uint16 { return binary.BigEndian.Uint16(ts[at*PacketSize+1:]) & 0x1fff }
		if p.at < 2 || pid(p.at-2) != 0 || pid(p.at-1) != 0x1000 {
			t.Fatalf("missing PAT/PMT before PES %d", i)
		}
		for j, au := range group {
			index := 10*i + j
			start, end := -1, -1
			if index == 0 {
				start = 312
			}
			if trim := wantCount*480 - frames - 312; index == wantCount-1 && trim > 0 {
				end = trim
			}
			if au.trimStart != start || au.trimEnd != end {
				t.Fatalf("%d frames, AU %d: trims %d/%d, want %d/%d", frames, index, au.trimStart, au.trimEnd, start, end)
			}
		}
	}
}

func TestOpusDrainError(t *testing.T) {
	m, err := NewOpusMuxer(128)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.AppendPCM(nil, make([]byte, BlockBytes), false); err != nil {
		t.Fatal(err)
	}
	m.packet = nil
	if ts, err := m.AppendPCM(nil, nil, true); err == nil || len(ts) != 0 {
		t.Fatalf("failed drain emitted %d bytes, error %v", len(ts), err)
	}
	m.enc = nil // gopus panics
	if ts, err := m.AppendPCM([]byte("done"), make([]byte, BlockBytes), false); err == nil || string(ts) != "done" {
		t.Fatalf("panic returned %q, %v; want the earlier output and an error", ts, err)
	}
}
