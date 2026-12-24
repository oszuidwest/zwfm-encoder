package lame

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// stressPCM alternates mono, clipped DC, clicks, tones and quiet and loud noise.
func stressPCM() (pcm []byte) {
	r := rand.New(rand.NewPCG(1, 2))
	for part := range 120 {
		period, volume, step := 70+r.IntN(6000), 32767*r.Float64(), r.Float64()
		for i := range 2000 + r.IntN(9000) {
			left, right := int16(r.Uint32()), int16(r.Uint32())
			switch part % 6 {
			case 0:
				right = left
			case 1:
				left, right = 32767, -32768
			case 2:
				left = 0
				if i%period >= 35 {
					right = 0
				}
			case 3:
				sin, cos := math.Sincos(float64(i) * step)
				left, right = int16(volume*sin), int16(volume*cos)
			case 4:
				left, right = left>>12, right>>12
			}
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(left))
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(right))
		}
	}
	return
}

// TestReference compares the MP3 and the results of the hearing model with
// the C encoder. See testdata/reference/README.md.
func TestReference(t *testing.T) {
	driver := os.Getenv("LAME_DRIVER")
	if driver == "" {
		t.Skip("Set LAME_DRIVER to the C program from testdata/reference")
	}
	compare := func(name string, pcm []byte, step int) {
		for rate := 64; rate <= 320; rate += step {
			t.Run(name+"/"+strconv.Itoa(rate), func(t *testing.T) {
				t.Parallel()
				run := func(mode ...string) []byte {
					cmd := exec.Command(driver, append([]string{strconv.Itoa(rate)}, mode...)...)
					cmd.Stdin = bytes.NewReader(pcm)
					out, err := cmd.Output()
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				var model bytes.Buffer
				writeModel(t, &model, rate, pcm)
				if i := difference(model.Bytes(), run("model")); i >= 0 {
					t.Fatalf("model differs at value %d", i/4)
				}
				want := run()
				enc := testEncoder(t, rate)
				var got []byte
				rest := pcm
				for i := 0; len(rest) > 0; i++ {
					n := min(len(rest), 4*[]int{1, 123, 1152, 4095, 23}[i%5])
					got = appendPCM(t, enc, got, rest[:n], false)
					rest = rest[n:]
				}
				got = appendPCM(t, enc, got, nil, true)
				if i := difference(got, want); i >= 0 {
					t.Fatalf("%d and %d bytes, first difference at %d", len(got), len(want), i)
				}
			})
		}
	}
	golden := goldenPCM()
	compare("golden", golden, 1)
	for _, n := range streamLengths {
		compare(strconv.Itoa(n)+" samples", golden[len(golden)-4*n:], 64)
	}
	// A step of 16 covers all ten MPEG-1 rates in presets.
	compare("stress", stressPCM(), 16)
	paths, err := filepath.Glob(filepath.Join(os.Getenv("LAME_CORPUS"), "*.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		pcm, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		compare(filepath.Base(path), pcm, 16)
	}
}

// difference returns the first unequal byte offset, or -1.
func difference(got, want []byte) int {
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			return i
		}
	}
	return -1
}

func writeValues(t *testing.T, w io.Writer, values ...any) {
	t.Helper()
	for _, v := range values {
		if err := binary.Write(w, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
}

// writeModel writes the results of the hearing model and the spectrum for
// every frame. They are a stricter test than the MP3, which often stays the
// same after a small difference in the model.
func writeModel(t *testing.T, w io.Writer, rate int, pcm []byte) {
	s := testEncoder(t, rate).state
	frames := 1 + (len(pcm)/4+1151)/1152
	padded := make([]byte, 4*((frames-1)*1152+len(s.pcm[0])))
	copy(padded[4*s.buffered:], pcm[:len(pcm)/4*4])
	for frame := range frames {
		loadPCM(padded[4*1152*frame:], s.model.preset.scale, s.pcm[0][:], s.pcm[1][:])
		var gr [2]granule
		writeValues(t, w, s.model.lower)
		mode := s.model.frame(&s.pcm, &gr)
		for i := range gr {
			g := &gr[i]
			writeValues(t, w, int32(g.kind), g.masks, g.side, g.pe, g.loudness, g.xr)
		}
		writeValues(t, w, s.model.ath, int32(mode))
	}
}
