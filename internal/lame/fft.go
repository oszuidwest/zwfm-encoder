/*
** FFT and FHT routines
**  Copyright 1988, 1993; Ron Mayer
**      Copyright (c) 1999-2000 Takehiro Tominaga
**
**  fht(fz,n);
**      Does a hartley transform of "n" points in the array "fz".
**
** NOTE: This routine uses at least 2 patented algorithms, and may be
**       under the restrictions of a bunch of different organizations.
**       Although I wrote it completely myself; it is kind of a derivative
**       of a routine I once authored and released under the GPL, so it
**       may fall under the free software foundation's restrictions;
**       it was worked on as a Stanford Univ project, so they claim
**       some rights to it; it was further optimized at work here, so
**       I think this company claims parts of it.  The patents are
**       held by R. Bracewell (the FHT algorithm) and O. Buneman (the
**       trig generator), both at Stanford Univ.
**       If it were up to me, I'd say go do whatever you want with it;
**       but it would be polite to give credit to the following people
**       if you use this anywhere:
**           Euler     - probable inventor of the fourier transform.
**           Gauss     - probable inventor of the FFT.
**           Hartley   - probable inventor of the hartley transform.
**           Buneman   - for a really cool trig generator
**           Mayer(me) - for authoring this particular version and
**                       including all the optimizations in one package.
**       Thanks,
**       Ron Mayer; mayer@acuson.com
** and added some optimization by
**           Mather    - idea of using lookup table
**           Takehiro  - some dirty hack for speed up
 */

// Adapted to Go in December 2026 from LAME 4.1 fft.c and fft_pvt.h. See COPYING.

package lame

import (
	"math"
	"math/bits"
)

// mul explicitly rounds every product before addition, even on FMA hosts.
func mul(a, b float32) float32   { return float32(a * b) }
func mul64(a, b float64) float64 { return float64(a * b) }
func pow10(x float64) float32    { return float32(math.Pow(10, x)) }
func root2(x float32) float32    { return float32(mul64(math.Sqrt2, float64(x))) }

type windows struct {
	long  [1024]float32
	short [256]float32
}

// init_fft. The short Hann window is reflected around its midpoint.
func (w *windows) init() {
	for i := range w.long {
		t := 2 * math.Pi * (float64(i) + .5) / 1024
		w.long[i] = float32(.42 - mul64(.5, math.Cos(t)) + mul64(.08, math.Cos(2*t)))
	}
	for i := range 128 {
		v := float32(.5 * (1 - math.Cos(2*math.Pi*(float64(i)+.5)/256)))
		w.short[i], w.short[255-i] = v, v
	}
}

// fft_long and fft_short. Fuse windowing, bit reversal and the first pass.
func transform(x, pcm, w []float32) {
	n := len(x) / 4
	shift := bits.LeadingZeros8(uint8(n - 1))
	for j := range n {
		i := int(bits.Reverse8(uint8(j)) >> shift)
		a, b := mul(w[i], pcm[i]), mul(w[i+2*n], pcm[i+2*n])
		c, d := mul(w[i+n], pcm[i+n]), mul(w[i+3*n], pcm[i+3*n])
		butterfly(x[4*j:], 1, a, b, c+d, c-d)
	}
	hartley(x)
}

func butterfly(x []float32, k int, a, b, sum, diff float32) {
	x[0], x[2*k] = a+b+sum, a+b-sum
	x[k], x[3*k] = a-b+diff, a-b-diff
}

func rotate(c, s, a, b float32) (float32, float32) {
	return mul(c, a) + mul(s, b), mul(s, a) - mul(c, b)
}

// fht. Each radix-4 pass pairs rotations at reflected offsets.
func hartley(x []float32) {
	steps := [4][2]float32{
		{9.238795325112867e-01, 3.826834323650898e-01},
		{9.951847266721969e-01, 9.801714032956060e-02},
		{9.996988186962042e-01, 2.454122852291229e-02},
		{9.999811752826011e-01, 6.135884649154475e-03},
	}
	k := 4
	for _, step := range steps {
		for j := 0; j < len(x); j += 4 * k {
			f, g := x[j:], x[j+k/2:]
			butterfly(f, k, f[0], f[k], f[2*k]+f[3*k], f[2*k]-f[3*k])
			butterfly(g, k, g[0], g[k], root2(g[2*k]), root2(g[3*k]))
		}
		c, s := step[0], step[1]
		for i := 1; i < k/2; i++ {
			cc, ss := 1-mul(2*s, s), mul(2*s, c)
			for j := 0; j < len(x); j += 4 * k {
				f, g := x[j+i:], x[j+k-i:]
				a, b := rotate(cc, ss, f[k], g[k])
				f0, f1, g0, g1 := f[0]+a, f[0]-a, g[0]+b, g[0]-b
				a, b = rotate(cc, ss, f[3*k], g[3*k])
				f2, f3, g2, g3 := f[2*k]+a, f[2*k]-a, g[2*k]+b, g[2*k]-b
				a, b = rotate(c, s, f2, g3)
				f[0], f[2*k], g[k], g[3*k] = f0+a, f0-a, g1+b, g1-b
				a, b = rotate(s, c, g2, f3)
				g[0], g[2*k], f[k], f[3*k] = g0+a, g0-a, f1+b, f1-b
			}
			c, s = mul(c, step[0])-mul(s, step[1]), mul(c, step[1])+mul(s, step[0])
		}
		k *= 4
		if k == len(x) {
			break
		}
	}
}
