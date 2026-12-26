/*
 *      bit reservoir source file
 *
 *      Copyright (c) 1999-2000 Mark Taylor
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
// Adapted to Go in December 2026 from LAME 4.1 reservoir.c and quantize_pvt.c.

package lame

// ResvFrameBegin. MPEG-1 carries a nine-bit main_data_begin, in bytes.
const maxReservoir = 511 * 8

type reservoir struct {
	size, mean       int // bits
	begin, pre, post int // back pointer in bytes, stuffing in bits
}

// ResvMaxBits and on_pe. Reserve ten percent unless nearly full.
func (r *reservoir) targets(gr, mode int, g *granule) [2]int {
	available := r.size + gr*r.mean
	add := max(0, available-maxReservoir*9/10)
	budget := r.mean + add
	if add == 0 {
		budget = int(float64(r.mean) - mul64(.1, float64(r.mean)))
	}
	extra := max(0, min(available, maxReservoir*6/10)-add)
	base := budget / 2
	var target [2]int
	for ch := range 2 {
		want := float32(float64(mul(float32(base), g.pe[mode+ch]))/700 - float64(base))
		target[ch] = min(4095-base, r.mean*3/4, max(0, int(want)))
	}
	capBits := func(n int) {
		sum := target[0] + target[1]
		if sum > n {
			for ch := range 2 {
				target[ch] = target[ch] * n / sum
			}
		}
	}
	capBits(extra)
	target[0] += base
	target[1] += base
	capBits(7680)
	if mode == 2 {
		// reduce_side leaves at least 125 bits on the side.
		f := min(.5, max(0, float32(.33*(.5-float64(g.side))/.5)))
		move := min(4095-target[0], int(float64(f)*.5*float64(target[0]+target[1])))
		if target[1]-move <= 125 {
			target[0] += target[1] - 125
			target[1] = 125
		} else {
			if target[0] < r.mean {
				target[0] += move
			}
			target[1] -= move
		}
	}
	return target
}

// ResvFrameEnd. Drain whole bytes before the header where possible.
func (r *reservoir) finish() {
	r.size += 2 * r.mean
	stuffing := max(r.size%8, r.size-maxReservoir)
	r.pre = min(r.begin, stuffing/8) * 8
	r.begin -= r.pre / 8
	r.post = stuffing - r.pre
	r.size -= stuffing
}
