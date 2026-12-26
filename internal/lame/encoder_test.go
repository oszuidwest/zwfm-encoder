package lame

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"
)

// goldenPCM starts with silence to build up the reservoir, then has mono
// noise, attacks, clipped DC and stereo noise.
func goldenPCM() []byte {
	pcm := make([]byte, 0, 24001*4)
	seed := uint32(123)
	for i := range 24001 {
		seed = seed*1664525 + 1013904223
		l, r := uint16(seed), uint16(seed>>16)
		switch {
		case i < 3600:
			l, r = 0, 0
		case i < 8000:
			r = l
		case i < 12600:
			r = 0
			if i%1023 >= 3 {
				l = 0
			}
		case i < 16000:
			l, r = 32767, 32768
		}
		pcm = binary.LittleEndian.AppendUint16(pcm, l)
		pcm = binary.LittleEndian.AppendUint16(pcm, r)
	}
	return pcm
}

func testEncoder(t testing.TB, rate int) *Encoder {
	t.Helper()
	enc, err := NewEncoder(rate)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func appendPCM(t *testing.T, enc *Encoder, dst, pcm []byte, end bool) []byte {
	t.Helper()
	out, err := enc.AppendPCM(dst, pcm, end)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGolden(t *testing.T) {
	pcm := goldenPCM()
	// SHA-256 of complete files from the original scalar C driver.
	for rate, want := range map[int]string{
		64:  "aa65be4df75eb16bae6b23917acafa65990ab82670a51a1c4c0613856df26906",
		80:  "2ad975cc31751d4f255bb4f5b79d78a354615eccd253f9f07f8f6b84ae28eb27",
		96:  "3563536338917e9e79fa9a22f568a0be304b30061f53f1c5c33946ae5607cc2a",
		112: "9b573e714413df92b3048ff833fab9d2b9da1e96677bdc071045762a3a3676d0",
		128: "78926889f229625a2fa679d2f4b63133cc7cb758d73c195446f546a6fff030b6",
		144: "4806e1ff7257c5c38ba2bd8afc03afe8dbde0760cefad6f8ed913b184c4ac997", // a tie: 128 kbit/s with the bandwidth of 160
		160: "ea62ae366ee2b670f7a3329193dd0024c1038063c4e89a29c10b5e87b7f99f2b",
		192: "55d4f8072a9ba345a7c6b10822ace6f8e39cffb62229e137979adba9db1f786a",
		224: "ffbd5ec27bdcccc416628a896a868b0bdda7077047e315476be5ad7a78a5ab0f",
		256: "1fa39869a7f8f658dab273545501fa3358ce7d0533d30eaf77f488755509e939",
		320: "a6fe19cb92b8d006baf8b3b2c0fd304faee8782ee8ee6469784edb7b49fb12b6",
	} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			t.Parallel()
			enc := testEncoder(t, rate)
			out := appendPCM(t, enc, nil, pcm[:48000], false)
			out = appendPCM(t, enc, out, pcm[48000:], true)
			if got := fmt.Sprintf("%x", sha256.Sum256(out)); got != want {
				t.Fatalf("file digest %s, want %s", got, want)
			}
		})
	}
}

func TestModel(t *testing.T) {
	pcm := goldenPCM()
	h := sha256.New()
	for _, p := range presets {
		writeModel(t, h, p.rate, pcm)
	}
	// SHA-256 of the same values from the C program at all ten rates.
	if got, want := fmt.Sprintf("%x", h.Sum(nil)), "d41b93a38c52f7f6933fdf4a1a2e0a6d79c4c4e4edf6f25d4abc60c724ac21ab"; got != want {
		t.Errorf("digest %s, want %s", got, want)
	}
}

var streamLengths = []int{0, 1, 575, 576, 577, 1151, 1152, 1153, 1375, 1376, 1377, 2304, 4608}

func TestStreamBoundaries(t *testing.T) {
	for _, n := range streamLengths {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			e := testEncoder(t, 144) // tie between 128 and 160
			out := []byte{123}
			for i := range n {
				out = appendPCM(t, e, out, []byte{byte(i), 1, 0, 0, 42}, false)
			}
			out = appendPCM(t, e, out, nil, true)
			if want := 1 + 384*(1+(n+1151)/1152); len(out) != want || out[0] != 123 || out[3] != 0x94 {
				t.Fatalf("prefix %x, length %d, want %d", out[:min(5, len(out))], len(out), want)
			}
			if _, err := e.AppendPCM(nil, make([]byte, 4), false); err == nil {
				t.Fatal("flushed encoder accepted data")
			}
		})
	}
}

func TestSteadyStateAllocations(t *testing.T) {
	enc := testEncoder(t, 128)
	pcm := goldenPCM()[16000*4 : 17152*4]
	dst := make([]byte, 0, 2048)
	allocs := testing.AllocsPerRun(30, func() {
		if _, err := enc.AppendPCM(dst, pcm, false); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Errorf("%g allocations per call with spare destination capacity", allocs)
	}
}

func BenchmarkEncode(b *testing.B) {
	pcm := goldenPCM()
	for _, rate := range []int{128, 320} {
		b.Run(fmt.Sprint(rate), func(b *testing.B) {
			enc := testEncoder(b, rate)
			var out []byte
			var err error
			b.SetBytes(int64(len(pcm)))
			for b.Loop() {
				if out, err = enc.AppendPCM(out[:0], pcm, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
