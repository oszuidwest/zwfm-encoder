// Adapted to Go in December 2026 from LAME 4.1 newmdct.c (LGPL, see filter.go and COPYING).

package lame

type blockType int

const (
	normal blockType = iota
	start
	short
	stop
)

var bandOrder = [32]int{
	0, 1, 16, 17, 8, 9, 24, 25, 4, 5, 20, 21, 12, 13, 28, 29,
	2, 3, 18, 19, 10, 11, 26, 27, 6, 7, 22, 23, 14, 15, 30, 31,
}

type bands [18][32]float32

// mdct_sub48. Keep one granule of overlap. Odd time slots invert odd bands.
func analyze(pcm []float32, prev, next *bands, kind blockType, cutoff int, spectrum *[576]float32) {
	for i := range next {
		subband(pcm[i*32:], &next[i])
		if i%2 != 0 {
			for j := 1; j < 32; j += 2 {
				next[i][j] = -next[i][j]
			}
		}
	}
	constants := mdctWindow[short][:]
	for band, col := range &bandOrder {
		offset := 18 * band
		out := spectrum[offset : offset+18]
		if band >= cutoff {
			clear(out)
		} else if kind == short {
			for i := range 3 {
				w := constants[i]
				out[3*i] = mul(prev[6+i][col], w) - prev[11-i][col]
				out[3*i+1] = mul(prev[12+i][col], w) - prev[17-i][col]
				out[3*i+2] = mul(next[i][col], w) - next[5-i][col]
				out[3*i+9] = mul(prev[17-i][col], w) + prev[12+i][col]
				out[3*i+10] = mul(next[5-i][col], w) + next[i][col]
				out[3*i+11] = mul(next[11-i][col], w) + next[6+i][col]
			}
			for i := range 3 {
				mdctShort(out[i:])
			}
		} else {
			w := mdctWindow[kind][:]
			var work [18]float32
			for i := range 9 {
				a := mul(w[18+i], next[i][col]) + mul(w[27+i], next[17-i][col])
				b := mul(w[i], prev[i][col]) - mul(w[9+i], prev[17-i][col])
				tan := constants[3+i]
				work[i], work[i+9] = a-mul(b, tan), mul(a, tan)+b
			}
			mdctLong(out, &work)
		}
		// Alias reduction straddles the low-pass cutoff.
		if kind != short && band != 0 {
			for i := range 8 {
				ca, cs := constants[20+i], constants[28+i]
				a, b := out[i], spectrum[offset-1-i]
				spectrum[offset-1-i], out[i] = mul(a, ca)+mul(b, cs), mul(a, cs)-mul(b, ca)
			}
		}
	}
}

// mdct_short processes one of three interleaved six-line transforms.
func mdctShort(x []float32) {
	w := mdctWindow[short][:]
	a, b := mul(x[6], w[0])-x[15], mul(x[0], w[2])-x[9]
	c, d := mul(x[15], w[0])+x[6], mul(x[9], w[2])+x[0]
	u := float32(float64(mul(x[3], w[1])-x[12]) * 2.069978111953089e-11)
	v := float32(float64(mul(x[12], w[1])+x[3]) * 2.069978111953089e-11)
	const scale = 1.907525191737281e-11
	const sin = 0.86602540378443870761
	x[0] = float32(mul64(float64(a+b), 1.907525191737280e-11) + float64(u))
	x[15] = float32(mul64(-float64(c+d), 1.907525191737280e-11) + float64(v))
	p := float32(float64(a-b) * sin * scale)
	q := float32(mul64(float64(c+d)*.5, scale) + float64(v))
	x[3], x[6] = p-q, p+q
	p = float32(mul64(float64(a+b)*.5, scale) - float64(u))
	q = float32(float64(d-c) * sin * scale)
	x[9], x[12] = p+q, p-q
}

// mdct_long separates symmetric and antisymmetric pairs.
func mdctLong(out []float32, x *[18]float32) {
	w := mdctWindow[short][12:]
	pair := func(i int, c, s float32) { out[i], out[i+1] = c+s, c-s }
	a, b, c, d := x[17]-x[9], mul(x[16]-x[10], w[6]), x[15]-x[11], x[14]-x[12]
	e, f, g, h := x[0]+x[8], x[1]+x[7], x[2]+x[6], x[3]+x[5]
	out[17] = (e + g - h) - (f - x[4])
	pair(5, mul(a-c-d, w[6]), mul(e+g-h, w[7])+(f-x[4]))
	f = mul(f, w[7]) + x[4]
	pair(1, mul(a, w[0])+b+mul(c, w[1])+mul(d, w[2]), -mul(e, w[4])+f-mul(g, w[5])+mul(h, w[3]))
	pair(9, mul(a, w[1])-b-mul(c, w[2])+mul(d, w[0]), -mul(e, w[5])+f-mul(g, w[3])+mul(h, w[4]))
	pair(13, mul(a, w[2])-b+mul(c, w[0])-mul(d, w[1]), mul(e, w[3])-f+mul(g, w[4])-mul(h, w[5]))

	a, b, c, d = x[8]-x[0], mul(x[7]-x[1], w[6]), x[6]-x[2], x[5]-x[3]
	e, f, g, h = x[17]+x[9], x[16]+x[10], x[15]+x[11], x[14]+x[12]
	out[0] = (e + g + h) + (f + x[13])
	pair(11, mul(e+g+h, w[7])-(f+x[13]), mul(a-c+d, w[6]))
	f = x[13] - mul(f, w[7])
	pair(3, mul(e, w[3])-f+mul(g, w[4])+mul(h, w[5]), mul(a, w[2])+b+mul(c, w[0])+mul(d, w[1]))
	pair(7, -mul(e, w[5])+f-mul(g, w[3])-mul(h, w[4]), mul(a, w[1])+b-mul(c, w[2])-mul(d, w[0]))
	pair(15, -mul(e, w[4])+f-mul(g, w[5])-mul(h, w[3]), mul(a, w[0])-b+mul(c, w[1])-mul(d, w[2]))
}
