/*
 * MP3 quantization
 *
 *      Copyright (c) 1999-2000 Mark Taylor
 *      Copyright (c) 1999-2003 Takehiro Tominaga
 *      Copyright (c) 2000-2019 Robert Hegemann
 *      Copyright (c) 2001-2005 Gabriel Bouvigne
 *
 * This library is free software; you can redistribute it and/or
 * modify it under the terms of the GNU Library General Public
 * License as published by the Free Software Foundation; either
 * version 2 of the License, or (at your option) any later version.
 *
 * This library is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.     See the GNU
 * Library General Public License for more details.
 *
 * You should have received a copy of the GNU Library General Public
 * License along with this library; if not, write to the
 * Free Software Foundation, Inc., 59 Temple Place - Suite 330,
 * Boston, MA 02111-1307, USA.
 */
/*
 *      quantize_pvt source file
 *
 *      Copyright (c) 1999-2002 Takehiro Tominaga
 *      Copyright (c) 2000-2012 Robert Hegemann
 *      Copyright (c) 2001 Naoki Shibata
 *      Copyright (c) 2002-2005 Gabriel Bouvigne
 *
 * This library is free software; you can redistribute it and/or
 * modify it under the terms of the GNU Library General Public
 * License as published by the Free Software Foundation; either
 * version 2 of the License, or (at your option) any later version.
 *
 * This library is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the GNU
 * Library General Public License for more details.
 *
 * You should have received a copy of the GNU Library General Public
 * License along with this library; if not, write to the
 * Free Software Foundation, Inc., 59 Temple Place - Suite 330,
 * Boston, MA 02111-1307, USA.
 */
// Adapted to Go in December 2026 from LAME 4.1 quantize.c, quantize_pvt.c and takehiro.c.

package lame

import (
	"math"
	"math/bits"
	"slices"
)

type quantizer struct {
	reservoir
	old, step    [2]int
	athFloor     float32
	athLong      [21]float32
	athShort     [12]float32
	athLevel     float32
	athBands     int
	adjusted     [21]float32
	extraShaping bool
	inv          [257]float32
	scalePower   [374]float32
	pow43        [8208]float32
	roundUp      [8207]float32
	codes        [2][2]coding
	reuse        [2][4]int
}

// iteration_init. Per-stream lookup tables avoid shared mutable setup.
func (z *quantizer) init(p *preset) {
	z.mean = 12*p.rate - 144 // one granule, without header and side information
	z.old = [2]int{180, 180}
	z.step = [2]int{4, 4}
	z.extraShaping = p.rate <= 160
	// compute_ath. The floor is the most sensitive point of the curve.
	z.athFloor = float32(10 * math.Log10(float64(p.energy(3410))))
	for i := range z.athLong {
		z.athLong[i] = p.bandEnergy(longBands[i], longBands[i+1], 576)
	}
	for i := range z.athShort {
		lo, hi := shortBands[i], shortBands[i+1]
		z.athShort[i] = mul(p.bandEnergy(lo, hi, 192), float32(hi-lo))
	}
	for i := range z.inv {
		z.inv[i] = float32(math.Exp2(float64(i-210) * -.1875))
	}
	for i := range z.scalePower {
		z.scalePower[i] = float32(math.Exp2(float64(i-326) * .25))
	}
	for i := 1; i < len(z.pow43); i++ {
		z.pow43[i] = float32(math.Pow(float64(i), 4.0/3))
		// quantize_lines_xrpow rounds y to int(y + adj43[int(y)]). For y
		// in [k, k+1) that is k or k+1 and never decreases with y, so one
		// comparison with the smallest y that rounds up gives the same
		// result without a second conversion. Search up from just below.
		mid := float64(z.pow43[i-1]+z.pow43[i]) * .5
		a := float32(float64(i) - math.Pow(mid, .75))
		next := float32(i)
		y := math.Nextafter32(next-a, 0)
		for float32(y+a) < next {
			y = math.Nextafter32(y, next)
		}
		z.roundUp[i-1] = y
	}
}

type trial struct {
	pairsCache pairCache
	coding
	n, last             int
	edge                [40]int
	power               [576]float32
	peak, tailPeak      float32
	invXmin, distortion [39]float32
	worst               float32
	prevStep            [39]int
	prevGain, firstQuad int
	recount             bool
	raised              uint64 // bands amplified since the last noise calculation
	xr                  *[576]float32
	z                   *quantizer
}

// athAdjust scales the absolute hearing threshold in logarithmic units.
// C ends with powf, which in glibc 2.41 misses the nearest float32 in about
// one call in 2000. The port rounds the float64 result of math.Pow.
func (z *quantizer) athAdjust(a float32, bands []float32) {
	const ref = float32(90.30873362)
	w := max(0, float32(1+mul64(math.Log10(float64(mul(a, a))), float64(10/ref))))
	for i, x := range bands {
		u := float32(math.Log10(float64(x))*10) - z.athFloor
		u = mul(u, w) + (z.athFloor + ref - float32(94.82444863))
		z.adjusted[i] = pow10(float64(mul(.1, u)))
	}
}

// init_outer_loop and init_xrpow. Group the interleaved short spectra
// by scalefactor band, then by window, before the gain search.
func (q *trial) prepare() bool {
	q.gain = 210
	q.n, _ = q.kind.scalefactors()
	if q.kind == short {
		original := *q.xr
		j := 0
		for i := range 13 {
			for w := range 3 {
				q.edge[3*i+w] = j
				for k := shortBands[i]; k < shortBands[i+1]; k++ {
					q.xr[j] = original[3*k+w]
					j++
				}
			}
		}
		q.edge[39] = 576
	} else {
		copy(q.edge[:], longBands[:])
	}
	q.firstQuad = q.n
	var sum, peak float32
	last := 0
	for i, v := range q.xr {
		x := math.Abs(float64(v))
		sum += float32(x)
		q.power[i] = float32(math.Sqrt(x * math.Sqrt(x)))
		peak = max(peak, q.power[i])
		if float32(x) > 1e-12 {
			last = i
		}
	}
	q.peak = peak
	if q.kind == short {
		q.last = last/6*6 + 5
	} else {
		q.last = last | 1
		// The last long band has no scalefactor and is never amplified.
		for i := q.edge[q.n]; i <= q.last; i++ {
			q.tailPeak = max(q.tailPeak, q.power[i])
		}
	}
	return sum > 1e-20
}

// calc_xmin combines the ATH with the psychoacoustic allowance.
func (q *trial) thresholds(a float32, b *ratio) {
	// Both channels, and often successive granules, share the same
	// hearing adjustment. Short windows also share it within a band.
	z := q.z
	if a != z.athLevel || z.athBands != q.n {
		bands := z.athLong[:]
		if q.kind == short {
			bands = z.athShort[:]
		}
		z.athAdjust(a, bands)
		z.athLevel, z.athBands = a, q.n
	}
	const epsilon = 0x1p-52
	var prev float32
	for i := range q.n {
		var en, th, weight, ath float32
		if q.kind == short {
			band, w := i/3, i%3
			en, th = b.energy.short[band][w], b.threshold.short[band][w]
			weight = .988553107
			if band < 3 {
				weight = .630957365
			} else if band < 7 {
				weight = .794328213
			}
			ath = z.adjusted[band]
		} else {
			en, th = b.energy.long[i], b.threshold.long[i]
			weight = [3]float32{.891250908, .944060862, .994260073}[i/7]
			ath = z.adjusted[i]
		}
		floor := mul(ath, weight)
		x := q.xr[q.edge[i]:q.edge[i+1]]
		capLine := floor / float32(len(x))
		energy, limited := float32(0), float32(epsilon)
		for _, v := range x {
			square := mul(v, v)
			energy += square
			limited += min(square, capLine)
		}
		v := max(floor, limited)
		if energy < floor {
			v = energy
		}
		if en > 1e-12 {
			v = max(v, mul(mul(energy, th)/en, weight))
		}
		v = max(v, epsilon)
		if q.kind == short && i%3 != 0 && prev > v {
			v += mul(prev-v, .398107171)
		}
		prev = v
		q.invXmin[i] = 1 / v
	}
}

func (q *trial) step(i int) int {
	return q.gain - ((q.sf[i] + q.preflag*pretab[i]) << (q.scale + 1)) - 8*q.sub[i%3]
}

func (q *trial) quantize(lo, hi int, inv float32) {
	roundUp := &q.z.roundUp
	ix := q.ix[lo:hi]
	for j, p := range q.power[lo:hi] {
		y := mul(p, inv)
		v := int(y)
		if y >= roundUp[v] {
			v++
		}
		ix[j] = int32(v)
	}
}

// count_bits and quantize_xrpow. Reuse unchanged bands and use
// the two-level threshold only beyond the previous count1 boundary.
func (q *trial) count(cached bool) int {
	inv := q.z.inv[q.gain]
	if q.peak > 8206/inv {
		return tooMany
	}
	end := q.last + 1
	// If even the largest input rounds to zero, omit the entire
	// unshaped band. An earlier, finer gain may have left nonzeros.
	if q.kind != short && end > q.edge[q.n] && mul(q.tailPeak, inv) < q.z.roundUp[0] {
		end = q.edge[q.n]
		if q.end > end {
			clear(q.ix[end:q.end])
		}
	}
	lo, hi := 0, end
	if cached && q.prevGain == q.gain {
		lo, hi = q.quantizeRaised(inv)
	} else {
		q.quantizeBands(end, inv)
	}
	q.huffman.count(q.ix[:end], &q.pairsCache, lo, hi)
	if cached {
		q.firstQuad = q.n
		// Only shaped bands can have a positive cached step.
		if q.kind == normal && q.big > 0 && q.big <= longBands[q.n-1] {
			q.firstQuad = q.n - 1
			for longBands[q.firstQuad-1] >= q.big {
				q.firstQuad--
			}
		}
	}
	return q.bits
}

// At fixed gain each amplification strictly lowers the band's step.
// All other steps stay unchanged, even when switching scale or preflag.
// Thus only raised bands need quantizing, and none use the count1 cut.
// Return the span of lines written, including a possible cutoff clear.
func (q *trial) quantizeRaised(inv float32) (lo, hi int) {
	lo = q.last
	mask := q.raised
	// Unshaped bands have a cached step of zero. Short windows
	// can still change their subblock gain. The last long band
	// never changes, but visiting it can clear the cutoff line.
	if q.kind == short {
		mask &= (1 << q.n) - 1
		for i := q.n; i < 39; i++ {
			if q.step(i) != 0 {
				mask |= 1 << i
			}
		}
	} else if q.last < q.edge[q.n] && q.gain != 0 {
		mask |= 1 << q.n
	}
	for ; mask != 0; mask &= mask - 1 {
		i := bits.TrailingZeros64(mask)
		if q.edge[i] > q.last {
			// quantize_xrpow clears from the last line inclusively
			// when it reaches an uncached band beyond the cutoff.
			hi = q.last + 1
			q.ix[q.last] = 0
			break
		}
		lo = min(lo, q.edge[i])
		hi = min(q.edge[i+1], q.last+1)
		q.quantize(q.edge[i], hi, inv)
		if hi > q.last {
			break
		}
	}
	return
}

// At a new gain only complete normal bands past the old big_values
// boundary can use the two-level quantizer. Quantize the intervening
// runs in bulk, including the final partial band.
func (q *trial) quantizeBands(end int, inv float32) {
	start := 0
	cut := (1 - float32(.4054)) / inv
	for i := q.firstQuad; i < q.n && longBands[i+1] <= q.last; i++ {
		if q.prevStep[i] <= 0 || q.step(i) < q.prevStep[i] {
			continue
		}
		lo, hi := longBands[i], longBands[i+1]
		if start < lo {
			q.quantize(start, lo, inv)
		}
		for j := lo; j < hi; j++ {
			v := int32(0)
			if q.power[j] >= cut {
				v = 1
			}
			q.ix[j] = v
		}
		start = hi
	}
	if start < end {
		q.quantize(start, end, inv)
	}
}

// bin_search_StepSize starts at the last successful gain for this channel.
func (q *trial) search(ch, target int) {
	start, step := q.z.old[ch], q.z.step[ch]
	q.gain = start
	direction := 0
	crossed := false
	for {
		q.bits = q.count(false)
		if step == 1 || q.bits == target {
			break
		}
		d := 1
		if q.bits < target {
			d = -1
		}
		if direction == -d {
			crossed = true
		}
		if crossed {
			step /= 2
		}
		direction = d
		q.gain += step * d
		if q.gain < 0 || q.gain > 255 {
			crossed = true
			q.gain = min(255, max(0, q.gain))
		}
	}
	for q.bits > target && q.gain < 255 {
		q.gain++
		q.bits = q.count(false)
	}
	q.z.step[ch] = 2
	if start-q.gain >= 4 {
		q.z.step[ch] = 4
	}
	q.z.old[ch] = q.gain
}

type score struct {
	bits, ssd int
	peak      float32
}

// calc_noise. The default comparison uses only the peak and the sum
// of squared positive distortions in dB.
func (q *trial) noise(bestSSD int) score {
	// A gain change can affect every band. At fixed gain only the
	// bands raised by balance can have a new effective step.
	mask := uint64(1)<<q.n - 1
	if q.gain == q.prevGain {
		mask &= q.raised
	}
	pow43 := &q.z.pow43
	for ; mask != 0; mask &= mask - 1 {
		i := bits.TrailingZeros64(mask)
		step := q.step(i)
		if step == q.prevStep[i] {
			continue
		}
		q.prevStep[i] = step
		scale := q.z.scalePower[step+116]
		lo, hi := q.edge[i], min(q.edge[i+1], q.last+1)
		var total float32
		if lo < hi {
			x := q.xr[lo:hi]
			ix := q.ix[lo:hi]
			for j, v := range x {
				d := float32(math.Abs(float64(v))) - mul(pow43[ix[j]], scale)
				total += mul(d, d)
			}
		}
		q.distortion[i] = mul(q.invXmin[i], total)
	}
	worst := slices.Max(q.distortion[:q.n])
	q.worst = worst
	q.raised = 0
	q.prevGain = q.gain

	// A masked trial needs just one logarithm: log10 preserves the
	// order of the positive float32 ratios. Keep the linear maximum
	// for balance. With an already masked best, any peak >= 0 loses.
	s := score{bits: q.bits}
	if worst <= 1 {
		s.peak = max(-20, float32(math.Log10(float64(max(1e-20, worst)))))
	} else if bestSSD != 0 {
		for _, d := range q.distortion[:q.n] {
			if d > 1 {
				db := float32(math.Log10(float64(d)))
				v := max(1, int(float64(db*10)+.5))
				s.ssd += v * v
				if s.ssd > bestSSD {
					break
				}
			}
		}
	}
	return s
}

// quant_compare, mode 9.
func (s score) better(best score) bool {
	if best.ssd != 0 {
		return s.ssd < best.ssd || s.ssd == best.ssd && s.bits < best.bits
	}
	return s.peak < 0 && s.bits < best.bits && mul(s.peak, 10)+float32(s.bits) <= mul(best.peak, 10)+float32(best.bits)
}

func (q *trial) amplify(i int, factor float32) {
	q.raised |= 1 << i
	power := q.power[q.edge[i]:q.edge[i+1]]
	peak := q.peak
	for j := range power {
		power[j] *= factor
		peak = max(peak, power[j])
	}
	q.peak = peak
}

func (q *trial) allRaised() bool {
	for i := range q.n {
		if q.sf[i]+q.sub[i%3] == 0 {
			return false
		}
	}
	return true
}

// inc_subblock_gain absorbs two coarse steps into a window's gain.
func (q *trial) raiseWindows() bool {
	for w := range 3 {
		overflow := false
		for i := w; i < 36; i += 3 {
			if q.sf[i] >= 16 || i >= 18 && q.sf[i] >= 8 {
				overflow = true
			}
		}
		if !overflow {
			continue
		}
		if q.sub[w] >= 7 {
			return false
		}
		q.sub[w]++
		for i := w; i < 36; i += 3 {
			q.sf[i] -= 2
			if q.sf[i] < 0 {
				q.amplify(i, q.z.inv[210+4*q.sf[i]])
				q.sf[i] = 0
			}
		}
		q.amplify(36+w, q.z.inv[202])
	}
	return !q.allRaised()
}

// balance_noise and inc_scalefac_scale. Raise every unmasked band.
func (q *trial) balance() bool {
	// One scalefactor step equals two gain steps, or four when coarse.
	factor := q.z.inv[208-2*q.scale]
	trigger := float32(1)
	if q.worst <= 1 {
		trigger = float32(float64(q.worst) * .95)
	}
	for i, d := range q.distortion[:q.n] {
		if d >= trigger {
			q.sf[i]++
			q.amplify(i, factor)
		}
	}
	if q.allRaised() {
		return false
	}
	if q.scaleCost(false) {
		return true
	}
	if !q.z.extraShaping {
		return false
	}
	if q.scale == 0 {
		for i := range q.n {
			v := q.sf[i] + q.preflag*pretab[i]
			if v%2 != 0 {
				q.amplify(i, factor)
			}
			q.sf[i] = (v + 1) / 2
		}
		q.scale, q.preflag = 1, 0
	} else if q.kind != short || !q.raiseWindows() {
		return false
	}
	return q.scaleCost(false)
}

// raise_gain_until_fits. Repeating a successful count at the same
// gain can only change the result if the count1 boundary moved.
func (q *trial) fit(limit int) bool {
	for q.gain <= 255-q.scale {
		first := q.firstQuad
		if q.count(true) <= limit {
			q.recount = q.gain != q.prevGain && first != q.firstQuad
			return true
		}
		q.gain++
	}
	return false
}

// outer_loop. Save just the code and quantized spectrum of the best
// trial. Stop after four unsuccessful attempts with all noise masked.
func (q *trial) outer(ch, target int) {
	q.search(ch, target)
	best := q.noise(math.MaxInt)
	saved := q.coding
	age, ceiling := 0, tooMany
	for q.balance() {
		limit := target - q.scaleBits
		if limit <= 0 || !q.fit(limit) {
			break
		}
		if best.ssd == 0 && (q.recount || q.bits > ceiling) {
			// Unless the count1 cut can change, this gain has
			// already failed the tighter limit.
			if !q.recount {
				q.gain++
			}
			if !q.fit(ceiling) {
				break
			}
		}
		s := q.noise(best.ssd)
		if s.better(best) {
			saved, best, ceiling, age = q.coding, s, q.bits, 0
		} else {
			age++
			if age > 3 && best.ssd == 0 {
				break
			}
		}
		if q.gain+q.scale >= 255 {
			break
		}
	}
	q.coding = saved
}

// CBR_iteration_loop and iteration_finish_one.
func (z *quantizer) encode(gr *[2]granule, mode int, ath float32) {
	z.begin = z.size / 8
	z.reuse = [2][4]int{}
	for i := range gr {
		g := &gr[i]
		target := z.targets(i, mode, g)
		if mode == 2 {
			midSide(g.xr[0][:], g.xr[1][:], math.Sqrt2/2)
		}
		for ch := range 2 {
			q := trial{z: z, xr: &g.xr[ch]}
			q.kind = g.kind
			if q.prepare() {
				q.thresholds(ath, &g.masks[mode+ch])
				q.outer(ch, target[ch])
			}
			q.store(ch, i == 1 && gr[0].kind != short && g.kind != short)
			q.optimize(q.ix[:])
			z.codes[i][ch] = q.coding
			z.size -= q.bits + q.scaleBits
		}
	}
	z.finish()
}
