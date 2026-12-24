/*
 *      MP3 window subband -> subband filtering -> mdct routine
 *
 *      Copyright (c) 1999-2000 Takehiro Tominaga
 *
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

/*
 *         Special Thanks to Patrick De Smet for your advices.
 */
// Adapted to Go in December 2026 from LAME 4.1 newmdct.c. See COPYING.

package lame

import "math"

// window_subband. The two halves of the analysis window run in
// opposite directions. Each row advances one sample toward the centre.
func subband(x []float32, a *[32]float32) {
	for i := range 15 {
		w := analysisWindow[18*i:]
		left, right := 224+i, 286-i
		s, t := mul(x[left-224], w[0]), mul(x[right+224], w[0])
		for j := 1; j < 8; j++ {
			d := 64*j - 224
			s += mul(x[left+d], w[j])
			t += mul(x[right-d], w[j])
		}
		for j := range 8 {
			d := 64*j - 256
			s += mul(x[right+d], w[j+8])
			t -= mul(x[left-d], w[j+8])
		}
		s = mul(s, w[16])
		a[2*i], a[2*i+1] = t+s, mul(w[17], t-s)
	}
	w := analysisWindow[270:]
	const mid = 271
	t, s := mul(x[mid-16], w[0]), mul(x[mid-32], w[8])
	for j := 1; j < 8; j++ {
		v := x[mid+32*j-16]
		if j%2 != 0 {
			v = -v
		}
		t += mul(x[mid-32*j-16]+v, w[j])
	}
	for j := 1; j < 4; j++ {
		s += mul(x[mid-32-64*j], w[8+j])
	}
	for j := range 3 {
		s -= mul(x[mid+32+64*j], w[12+j])
	}
	s -= x[mid+224]
	u, v := s-t, s+t
	t = a[14]
	s = a[15] - t
	a[31], a[30], a[15], a[14] = v+t, u+s, u-s, v-t
	cosine32(a)
}

func split(a *[32]float32, i, j int) {
	a[i], a[j] = a[j]-a[i], a[j]+a[i]
}

// cosine32 is the factored cosine transform in window_subband.
// Leave the result in butterfly order until the MDCT reads it.
func cosine32(a *[32]float32) {
	for i := range 14 {
		j := 28 - i + 2*(i%2)
		d := a[j] - a[i]
		a[i] += a[j]
		if i == 6 || i == 7 {
			a[j] = root2(d)
			if i == 7 {
				a[j] = float32(mul64(math.Sqrt2, float64(d)) - float64(a[i]))
			}
		} else {
			a[j] = mul(d, analysisWindow[(13-i+i%2)*18+17])
		}
	}
	a[7] -= a[6]
	a[22] -= a[7]
	a[23] -= a[22]
	split(a, 6, 31)
	split(a, 7, 30)
	split(a, 22, 15)
	split(a, 23, 14)

	weighted := func(i, j, row int, negate bool) {
		d := a[i] - a[j]
		if negate {
			d = -d
		}
		a[i] += a[j]
		a[j] = mul(d, analysisWindow[18*row+17])
	}
	weighted(20, 24, 3, true)
	weighted(21, 25, 3, true)
	weighted(4, 8, 3, false)
	weighted(5, 9, 3, false)
	weighted(0, 12, 11, false)
	weighted(1, 13, 11, false)
	weighted(16, 28, 11, false)
	weighted(17, 29, 11, true)

	for _, i := range [...]int{2, 3, 18, 19} {
		v := root2(a[i] - a[i+8])
		a[i] += a[i+8]
		if i >= 16 {
			v = -v - a[i]
		}
		a[i+8] = v
	}
	a[19] -= a[3]
	a[3] -= a[2]
	a[11] -= a[19]
	a[18] -= a[3]
	a[27] -= a[11]
	a[19] -= a[18]
	a[10] -= a[19]
	a[11] -= a[10]
	a[26] -= a[11]
	a[27] -= a[26]
	split(a, 2, 31)
	split(a, 3, 30)
	split(a, 18, 15)
	split(a, 19, 14)
	split(a, 10, 23)
	split(a, 11, 22)
	split(a, 26, 7)
	split(a, 27, 6)
	for _, i := range [...]int{0, 1, 16, 17, 8, 9, 25, 24} {
		b := a[i+4]
		if i == 24 {
			b = -b
		}
		d := a[i] - b
		a[i] += b
		if i&8 == 0 {
			a[i+4] = root2(d)
		} else {
			a[i+4] = root2(-d) - a[i]
		}
	}
	for _, i := range [...]int{16, 17} {
		a[i+8] -= a[i]
		a[i+4] -= a[i+8]
		a[i+12] -= a[i+4]
	}
	prev := 1
	for _, i := range [...]int{17, 9, 25, 5, 21, 13, 29} {
		a[i] -= a[prev]
		prev = i
	}
	prev = 0
	for _, i := range bandOrder[1:16] {
		a[i] -= a[prev]
		prev = i
	}
	for _, i := range bandOrder[:16] {
		a[i], a[31-i] = a[i]+a[31-i], a[31-i]-a[i]
	}
}
