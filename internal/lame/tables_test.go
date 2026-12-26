package lame

import (
	"crypto/sha256"
	"fmt"
	"math"
	"testing"
)

// The tables come from transcendental functions, which may round
// differently on another platform or Go release. Hash the tables in
// the order written by put_tables in testdata/reference/driver.c.
func TestTables(t *testing.T) {
	h := sha256.New()
	for _, preset := range presets {
		s := testEncoder(t, preset.rate)
		a, z := &s.model, &s.q
		for _, r := range []resolution{a.long, a.short} {
			for _, p := range r.parts {
				writeValues(t, h, int32(p.lines), int32(p.first), int32(p.last), p.demask, p.lower, p.minval, p.ath)
			}
			writeValues(t, h, r.spread)
			for _, b := range append(r.long, r.short...) {
				writeValues(t, h, int32(b.end), b.weight)
			}
		}
		writeValues(t, h, a.equal, a.athOffset, z.athFloor, z.athLong, z.athShort)
		writeValues(t, h, a.win.long, a.win.short[:128])
		writeValues(t, h, z.inv, z.scalePower, z.pow43, z.roundUp)
	}
	if got, want := fmt.Sprintf("%x", h.Sum(nil)), "4788fd5ae284cb22deaa7f9a772c0b23c9a01b718ea8277a9834eabfc28ef622"; got != want {
		t.Errorf("digest %s, want %s", got, want)
	}
}

// vbrpsy_mask_add indexes its table with (int)(log10(ratio) * 16).
func TestMaskBoostBounds(t *testing.T) {
	index := func(ratio float32) int { return int(math.Log10(float64(ratio)) * 16) }
	for i, step := range maskBoost {
		if below := math.Nextafter32(step.upper, 0); index(below) != i || index(step.upper) != i+1 {
			t.Errorf("bound %d: index %d just below it and %d at it", i, index(below), index(step.upper))
		}
	}
}
