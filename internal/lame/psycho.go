/*
 *      psymodel.c
 *
 *      Copyright (c) 1999-2000 Mark Taylor
 *      Copyright (c) 2001-2002 Naoki Shibata
 *      Copyright (c) 2000-2003 Takehiro Tominaga
 *      Copyright (c) 2000-2012 Robert Hegemann
 *      Copyright (c) 2000-2005 Gabriel Bouvigne
 *      Copyright (c) 2000-2005 Alexander Leidinger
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
// Adapted to Go in December 2026 from LAME 4.1 psymodel.c for coupled short blocks.

package lame

import "math"

type transientState struct {
	previous [5]float32
	last     int
	position [4]int
	factor   [3]float32
}

// vbrpsy_attack_detection uses two high-pass sums, then nine peak
// measurements per granule. The side channel has its own threshold.
func highpass(pcm []float32, out *[576]float32) {
	window := pcm[397 : 397+len(out)+21]
	for i := range out {
		x := window[i : i+22]
		a, b := x[10], float32(0)
		// With scaled int16 PCM, each even tap contributes less than
		// 8e-12. A nonzero center has magnitude above 0.9, so each
		// addition rounds back to a. At zero all five taps matter.
		if a == 0 {
			a += mul(-8.65163e-18*2, x[0]+x[21])
			a += mul(-6.74764e-18*2, x[2]+x[19])
			a += mul(-3.36639e-17*2, x[4]+x[17])
			a += mul(-1.54175e-17*2, x[6]+x[15])
			a += mul(-5.52212e-17*2, x[8]+x[13])
		}
		b += mul(-.00851586*2, x[1]+x[20])
		b += mul(.0209036*2, x[3]+x[18])
		b += mul(-.0438162*2, x[5]+x[16])
		b += mul(.0931738*2, x[7]+x[14])
		b += mul(-.313819*2, x[9]+x[12])
		out[i] = a + b
	}
}

func (s *transientState) detect(x []float32, threshold float32) bool {
	var peak, intensity [12]float32
	var energy [4]float32
	for i := range 3 {
		peak[i] = s.previous[i+2]
		intensity[i] = peak[i] / s.previous[i]
		energy[0] += peak[i]
	}
	for i := range 9 {
		p := float32(1)
		for _, v := range x[64*i : 64*i+64] {
			p = max(p, v, -v)
		}
		peak[i+3] = p
		energy[1+i/3] += p
		old := peak[i+1]
		if p > old {
			intensity[i+3] = p / old
		} else if old > 10*p {
			intensity[i+3] = old / (10 * p)
		}
	}
	s.previous = [5]float32(peak[7:])
	for i := range 3 {
		f := float32(1)
		if peak[3*i+5]*6 < energy[i+1] {
			f = .5
			if peak[3*i+4]*6 < energy[i+1] {
				f = .25
			}
		}
		s.factor[i] = f
	}
	var pos [4]int
	for i, v := range intensity {
		if pos[i/3] == 0 && v > threshold {
			pos[i/3] = i%3 + 1
		}
	}
	for i := 1; i < 4; i++ {
		u, v := energy[i-1], energy[i]
		if max(u, v) < 40000 && u < 1.7*v && v < 1.7*u {
			if i == 1 && pos[0] <= pos[i] {
				pos[0] = 0
			}
			pos[i] = 0
		}
	}
	if pos[0] <= s.last {
		pos[0] = 0
	}
	useShort := s.last == 3 || pos != [4]int{}
	for i := 1; i < 4; i++ {
		if pos[i-1] != 0 {
			pos[i] = 0
		}
	}
	s.position = pos
	return useShort
}

// NS_INTERP. C rounds powf before multiplying by the threshold.
func interpolate(prev, x, r float32) float32 {
	if x <= 0 {
		return 0
	}
	return mul(float32(math.Pow(float64(prev/x), float64(r))), x)
}

// vbrpsy_short_preecho. Use the already limited threshold as history.
func (s *transientState) limit(prev, cur *[13][3]float32) {
	pos := s.position
	for band := range cur {
		older, last := prev[band][1], prev[band][2]
		prior := s.last
		for i := range 3 {
			v := float32(float64(cur[band][i]) * .8)
			if pos[i] >= 2 || pos[i+1] == 1 {
				v = min(v, interpolate(last, v, float32(.6*float64(float32(.6)))))
			}
			const r = float32(.3 * float64(float32(.6)))
			if pos[i] == 1 {
				v = min(v, interpolate(last, v, r))
			} else if prior == 3 {
				v = min(v, interpolate(older, v, r))
			}
			cur[band][i] = mul(v, s.factor[i])
			older, last, prior = last, cur[band][i], pos[i]
		}
	}
	s.last = pos[2]
}

// vbrpsy_apply_block_type. A new attack can still turn a pending
// normal block into a start, or cancel a stop.
func switchBlock(old blockType, useShort bool) (output, next blockType) {
	if useShort {
		if old == normal {
			return start, short
		}
		return short, short
	}
	if old == short {
		return short, stop
	}
	return old, normal
}
