// Adapted to Go in December 2026 from LAME 4.1 psymodel.c (LGPL, see psycho.go and COPYING).

package lame

import "math"

type levels struct {
	long  [22]float32
	short [13][3]float32
}
type ratio struct{ threshold, energy levels }
type critical [62]float32
type maskingHistory struct{ last, older critical }

// power_spectrum pairs reflected Hartley coefficients.
func power(x, e []float32) {
	e[0] = mul(x[0], x[0])
	for i := 1; i < len(e); i++ {
		a, b := x[i], x[len(x)-i]
		e[i] = (mul(a, a) + mul(b, b)) * .5
	}
}

// calc_energy and calc_mask_index estimate tonality from the local
// peak-to-mean ratio over two or three critical bands.
func (r *resolution) tonality(power []float32, energy, peak *critical) (index [62]int) {
	var avg critical
	for i, p := range r.parts {
		var sum, top float32
		for _, v := range power[:p.lines] {
			sum += v
			top = max(top, v)
		}
		energy[i], peak[i] = sum, top
		avg[i] = mul(sum, 1/float32(p.lines))
		power = power[p.lines:]
	}
	for i := range r.parts {
		first, last := max(i-1, 0), min(i+1, len(r.parts)-1)
		var sum, top float32
		lines := 0
		for b := first; b <= last; b++ {
			sum += avg[b]
			top = max(top, peak[b])
			lines += r.parts[b].lines
		}
		if sum > 0 {
			v := 20 * (mul(top, float32(last-first+1)) - sum) / (sum * float32(lines-1))
			index[i] = min(8, int(v))
		}
	}
	return
}

// vbrpsy_mask_add. Nearby maskers of comparable power reinforce one another.
func addMask(a, b float32, near bool) float32 {
	hi, lo := max(a, b), min(a, b)
	if lo <= 0 {
		return hi
	}
	ratio := hi / lo
	if !near {
		if ratio >= 31.622776601683793 {
			return hi
		}
	} else if ratio < 3.6517412725483771 {
		for _, step := range &maskBoost {
			if ratio < step.upper {
				return mul(a+b, step.gain)
			}
		}
		return mul(a+b, 1.14758*1.14758)
	}
	return a + b
}

// Each bound is the first float32 ratio for which
// int(math.Log10(float64(ratio))*16) selects the next boost.
var maskBoost = [...]struct{ upper, gain float32 }{
	{1.15478206, 1.33352 * 1.33352},
	{1.33352149, 1.35879 * 1.35879},
	{1.53992653, 1.38454 * 1.38454},
	{1.77827942, 1.39497 * 1.39497},
	{2.05352521, 1.40548 * 1.40548},
	{2.37137389, 1.3537 * 1.3537},
	{2.73841977, 1.30382 * 1.30382},
	{3.1622777, 1.22321 * 1.22321},
}

// vbrpsy_compute_masking_l and _s share the same spreading function.
// Only the long transform applies the two-granule pre-echo bound.
func (r *resolution) mask(power []float32, lower float32, old blockType, h *maskingHistory, energy, threshold *critical) {
	var peak critical
	idx := r.tonality(power, energy, &peak)
	weight := [...]float32{1, .79433, .63096, .63096, .63096, .63096, .63096, .25119, .11749}
	delta := [...]int{2, 2, 2, 1, 1, 1, 0, 0, -1}
	spread := r.spread
	for i, p := range r.parts {
		sum := 0
		var v float32
		d := delta[idx[i]]
		window := idx[p.first : p.last+1]
		row := spread[:len(window)]
		spread = spread[len(window):]
		en := energy[p.first : p.last+1]
		for j, index := range window {
			sum += index
			m := mul(mul(row[j], en[j]), weight[index])
			b := p.first + j
			v = addMask(v, m, max(i-b, b-i) <= d)
		}
		avg := weight[sum/len(window)] * .5
		v = mul(v, avg)
		if h != nil {
			one, two := 2*h.last[i], 16*h.older[i]
			h.older[i], h.last[i] = h.last[i], v
			if one > 0 {
				v = min(v, one)
			} else if old == short {
				v = min(v, float32(float64(energy[i])*.3))
			}
			if old == normal && two > 0 {
				v = min(v, two)
			}
		}
		// bound_threshold. The gain is below one at every bitrate.
		v = min(v, mul(mul(peak[i], p.minval), avg))
		gain := mul(p.lower, lower)
		threshold[i] = mul(min(v, energy[i]), gain)
	}
}

// vbrpsy_compute_MS_thresholds limits mid and side noise relative to LR.
func (r *resolution) stereo(en, th *[4]critical, ath, mfix float32) {
	for i, p := range r.parts {
		l, rgt, m, s := th[0][i], th[1][i], th[2][i], th[3][i]
		em, es := en[2][i], en[3][i]
		if l <= 1.58*rgt && rgt <= 1.58*l {
			m, s = max(m, min(s, mul(p.demask, es))), max(s, min(m, mul(p.demask, em)))
		}
		floor := mul(p.ath, ath)
		limit := mul(max(min(l, rgt), floor), mfix*2)
		a, b := max(m, floor), max(s, floor)
		if limit < a+b {
			f := limit / (a + b)
			m, s = min(m, mul(a, f)), min(s, mul(b, f))
		}
		th[2][i], th[3][i] = min(m, em), min(s, es)
	}
}

// convert_partition2scalefac splits each boundary bin between adjacent bands.
func distribute(src *critical, mapping []boundary, dst []float32) {
	var carry float32
	i := 0
	for j, p := range mapping {
		for ; i < p.end; i++ {
			carry += src[i]
		}
		dst[j] = carry + mul(p.weight, src[i])
		carry = mul(1-p.weight, src[i])
		i++
	}
}

// pecalc_l and pecalc_s accumulate in single precision after each log term.
func entropy(b *ratio, kind blockType, lower float32) float32 {
	var pe float32
	add := func(t, e, c float32) {
		x := mul(t, lower)
		if t <= 0 || e <= x {
			return
		}
		v := 10 * math.Ln10
		if e <= x*1e10 {
			v = math.Log10(float64(e / x))
		}
		pe = float32(float64(pe) + mul64(float64(c), v))
	}
	if kind == short {
		pe = 1236.28 / 4
		for i, c := range [...]float32{11.8, 13.6, 17.2, 32, 46.5, 51.3, 57.5, 67.1, 71.5, 84.6, 97.6, 130} {
			for j := range 3 {
				add(b.threshold.short[i][j], b.energy.short[i][j], c)
			}
		}
	} else {
		pe = 1124.23 / 4
		for i, c := range [...]float32{6.8, 5.8, 5.8, 6.4, 6.5, 9.9, 12.1, 14.4, 15, 18.9, 21.6, 26.9, 34.2, 40.2, 46.8, 56.5, 60.7, 73.9, 85.7, 93.4, 126.1} {
			add(b.threshold.long[i], b.energy.long[i], c)
		}
	}
	return pe
}
