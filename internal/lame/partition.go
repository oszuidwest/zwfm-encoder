// Adapted to Go in December 2026 from LAME 4.1 psymodel_init in psymodel.c (LGPL, see psycho.go and COPYING).

package lame

import "math"

// partition is a group of FFT lines about a third of a Bark wide.
type partition struct {
	lines       int
	first, last int     // partitions that mask this one
	demask      float32 // stereo_demask
	lower       float32 // masking_lower
	minval, ath float32
}

// boundary places the end of a scalefactor band inside a partition.
type boundary struct {
	end    int
	weight float32
}

// resolution describes one FFT size, with one row of spread per partition.
type resolution struct {
	parts       []partition
	spread      []float32
	long, short []boundary
}

// freq2bark.
func bark(f float32) float32 {
	f = float32(float64(f) * .001)
	return float32(mul64(13, math.Atan(.76*float64(f))) + mul64(3.5, math.Atan(float64(mul(f, f))/(7.5*7.5))))
}

// s3_func is the spreading function over a distance in Bark.
func spreading(d float32) float32 {
	if d >= 0 {
		d *= 3
	} else {
		d *= 1.5
	}
	var x float32
	if d >= .5 && d <= 2.5 {
		t := d - .5
		x = float32(8 * (float64(mul(t, t)) - 2*float64(t)))
	}
	d = float32(float64(d) + .474)
	y := float32(15.811389 + mul64(7.5, float64(d)) - mul64(17.5, math.Sqrt(1+float64(mul(d, d)))))
	if y <= -60 {
		return 0
	}
	return float32(float64(float32(math.Exp(float64(x+y)*(math.Ln10/10)))) / .6609193)
}

// init_numline, compute_bark_values, init_s3_values and partition_ath.
func newResolution(size int, p *preset) (r resolution) {
	step := 48000 / float32(size)
	var center, width []float32
	for first, next := 0, 0; first <= size/2; first = next {
		low := bark(step * float32(first))
		for next = first + 1; next <= size/2 && float64(bark(step*float32(next))-low) < .34; next++ {
		}
		n := next - first
		c := float32(.5 * float64(low+bark(step*float32(next-1))))
		center = append(center, c)
		width = append(width, bark(step*(float32(next)-.5))-bark(max(0, step*(float32(first)-.5))))

		ath := float32(math.MaxFloat32)
		for i := first; i < next; i++ {
			level := p.threshold(float32(48000*i)/float32(1000*size)*1000) - 20
			ath = min(ath, mul(pow10(.1*float64(level)), float32(n)))
		}
		arg := min(float64(bark(step*float32(first+n/2))), 15.5) / 15.5
		r.parts = append(r.parts, partition{
			lines:  n,
			demask: pow10(mul64(1.25, 1-math.Cos(math.Pi*arg)) - 2.5),
			minval: float32(math.Pow(10, minimum(c, size, p.rate)/10) * float64(n)),
			ath:    ath,
		})
	}
	for i := range r.parts {
		q := &r.parts[i]
		q.lower = pow10(float64(mul(mul(-7.4, float32(len(r.parts)-i)/float32(len(r.parts))), .1)))
		norm := float32(1)
		if size == 256 {
			snr := float32(-8.25)
			if c := center[i]; c >= 13 {
				snr = mul(-4.5, c-13)/11 + mul(-8.25, 24-c)/11
			}
			norm = pow10(float64(snr) / 10)
		}
		row := len(r.spread)
		for j, w := range width {
			if v := mul(mul(spreading(center[i]-center[j]), w), norm); v > 0 {
				if len(r.spread) == row {
					q.first = j
				}
				q.last = j
				r.spread = append(r.spread, v)
			}
		}
	}
	if size == 1024 {
		r.long = r.boundaries(size, longBands[:], 576)
	}
	r.short = r.boundaries(size, shortBands[:], 192)
	return
}

// minimum is the least masking in dB at a partition's center.
func minimum(center float32, size, rate int) float64 {
	x := 20 * (float64(center/10) - 1)
	if size == 256 {
		x = 7 * (float64(center/12) - 1)
		if x > 0 {
			x *= 1 + mul64(math.Log(1+x), 3.1)
		} else {
			x *= 1 + mul64(math.Log(1-x), 2.3)
		}
	}
	if x > 6 {
		x = 30
	}
	return max(x, -5*float64(rate)/320) - 8
}

// boundaries locates each scalefactor band edge and the share of its
// partition that lies below it.
func (r *resolution) boundaries(size int, edges []int, lines int) []boundary {
	step, width := 48000/float32(size), 48000/float32(2*lines)
	bands := make([]boundary, 0, len(edges)-1)
	i, first := 0, 0
	for _, edge := range edges[1:] {
		bin := min(size/2, int(.5+mul64(float64(float32(size)/float32(2*lines)), float64(edge)-.5)))
		for first+r.parts[i].lines <= bin {
			first += r.parts[i].lines
			i++
		}
		low, high := step*float32(first), step*float32(min(first+r.parts[i].lines, size/2))
		bands = append(bands, boundary{i, min(1, max(0, (mul(width, float32(edge))-low)/(high-low)))})
	}
	return bands
}
