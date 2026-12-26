/*
 *      LAME MP3 encoding engine
 *
 *      Copyright (c) 1999 Mark Taylor
 *      Copyright (c) 2000-2002 Takehiro Tominaga
 *      Copyright (c) 2000-2011 Robert Hegemann
 *      Copyright (c) 2001 Gabriel Bouvigne
 *      Copyright (c) 2001 John Dahlstrom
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
// Adapted to Go in December 2026 from LAME 4.1 encoder.c and psymodel.c (see psycho.go).

package lame

import "math"

type granule struct {
	kind     blockType
	masks    [4]ratio
	pe       [4]float32
	side     float32
	loudness [2]float32
	xr       [2][576]float32
}

type analyzer struct {
	preset            *preset
	long, short       resolution
	equal             [512]float32
	athOffset         float32
	win               windows
	cutoff            int
	history           [2][2]bands
	pending           blockType
	masks             [4]ratio
	attacks           [4]transientState
	noise             [4]maskingHistory
	loudness          [2]float32
	total             [4]float32
	ath, limit, lower float32
	peHistory         [19]float32
}

func (a *analyzer) init(p *preset) {
	a.preset = p
	a.long, a.short = newResolution(1024, p), newResolution(256, p)
	a.equal = p.loudness()
	a.athOffset = pow10(float64(mul(p.ath, .1)))
	a.cutoff = p.cutoff
	a.win.init()
	a.ath, a.limit, a.lower = .01, 1, 1
	for i := range a.peHistory {
		a.peHistory[i] = 2800
	}
	for i := range 4 {
		for j := range a.attacks[i].previous {
			a.attacks[i].previous[j] = 10
		}
		for j := range a.noise[i].last {
			a.noise[i].last[j], a.noise[i].older[j] = 1e20, 1e20
		}
		b := &a.masks[i]
		for j := range b.energy.long {
			b.energy.long[j] = 1e20
		}
		for j := range b.energy.short {
			b.energy.short[j] = [3]float32{1e20, 1e20, 1e20}
		}
		b.threshold = b.energy
	}
}

func midSide(l, r []float32, scale float32) {
	for i, v := range l {
		l[i], r[i] = mul(v+r[i], scale), mul(v-r[i], scale)
	}
}

// L3psycho_anal_vbr is also the CBR model. One granule of lookahead
// permits an attack to change the preceding window.
func (a *analyzer) psycho(pcm [2][]float32, g *granule) {
	g.masks, g.loudness = a.masks, a.loudness
	g.side = a.total[2] + a.total[3]
	if g.side > 0 {
		g.side = a.total[3] / g.side
	}
	var filtered [2][576]float32
	for ch := range 2 {
		highpass(pcm[ch], &filtered[ch])
	}
	useShort := false
	for ch := range 4 {
		if ch == 2 {
			midSide(filtered[0][:], filtered[1][:], 1)
		}
		t := a.preset.attack
		if ch == 3 {
			t = a.preset.sideAttack
		}
		if a.attacks[ch].detect(filtered[ch%2][:], t) {
			useShort = true
		}
	}
	a.spectrum(pcm, -1, !useShort)
	if useShort {
		for block := range 3 {
			a.spectrum(pcm, block, true)
		}
	}
	g.kind, a.pending = switchBlock(a.pending, useShort)
	for ch := range 4 {
		a.attacks[ch].limit(&g.masks[ch].threshold.short, &a.masks[ch].threshold.short)
		g.pe[ch] = entropy(&g.masks[ch], g.kind, a.lower)
	}
}

// vbrpsy_compute_fft_l and _s. A negative block selects the long FFT.
func (a *analyzer) spectrum(pcm [2][]float32, block int, active bool) {
	r, w, offset := &a.long, a.win.long[:], 0
	if block >= 0 {
		r, w, offset = &a.short, a.win.short[:], 192*(1+block)
	}
	var fft [2][1024]float32
	var en, th [4]critical
	for ch := range 4 {
		x := fft[ch%2][:len(w)]
		if ch < 2 {
			transform(x, pcm[ch][offset:], w)
		} else if ch == 2 {
			midSide(x, fft[1][:len(w)], math.Sqrt2/2)
		}
		var e [513]float32
		power(x, e[:len(w)/2+1])
		var h *maskingHistory
		if block < 0 {
			h = &a.noise[ch]
			if ch < 2 {
				var loud float32
				for i, c := range &a.equal {
					loud += mul(c, e[i])
				}
				a.loudness[ch] = float32(float64(loud) * (1.0 / (14752 * 14752) / 512))
			} else {
				// Only the mid and side totals enter the side energy ratio.
				var total float32
				for _, v := range e[11:] {
					total += v
				}
				a.total[ch] = total
			}
		}
		r.mask(e[:], a.lower, a.pending, h, &en[ch], &th[ch])
	}
	if active {
		r.stereo(&en, &th, mul(a.athOffset, a.ath), a.preset.msFix)
	}
	for ch := range 4 {
		b := &a.masks[ch]
		first, last, scale := block, block, float32(1)
		if block < 0 {
			distribute(&en[ch], r.long, b.energy.long[:])
			distribute(&th[ch], r.long, b.threshold.long[:])
			if !active {
				continue
			}
			// Without short transforms, estimate all three from the long one.
			first, last, scale = 0, 2, 1./64
		}
		var energy, threshold [13]float32
		distribute(&en[ch], r.short, energy[:])
		distribute(&th[ch], r.short, threshold[:])
		for i := range 13 {
			for j := first; j <= last; j++ {
				b.energy.short[i][j], b.threshold.short[i][j] = energy[i], mul(threshold[i], scale)
			}
		}
	}
}

// adjust_ATH slowly releases the hearing threshold in quiet passages.
func (a *analyzer) adjust(loud float32) {
	if loud > .03125 {
		a.ath = min(1, max(a.ath, a.limit))
		a.limit = 1
		return
	}
	target := float32(mul64(31.98, float64(loud)) + .000625)
	if a.ath >= target {
		decay := mul64(.075, float64(target)) + .925
		a.ath = max(target, float32(float64(a.ath)*decay))
	} else {
		a.ath = max(a.ath, min(a.limit, target))
	}
	a.limit = target
}

// run_psymodel, choose_mode_ext and smooth_pe. Return the first
// channel of the chosen pair (0 for LR, 2 for MS).
func (a *analyzer) frame(pcm *[2][1904]float32, gr *[2]granule) int {
	var sum [2]float32
	var loud float32
	for i := range gr {
		g := &gr[i]
		off := 304 + 576*i
		a.psycho([2][]float32{pcm[0][off:], pcm[1][off:]}, g)
		loud = max(loud, g.loudness[0]+g.loudness[1])
		for j, v := range g.pe {
			sum[j/2] += v
		}
		for ch := range 2 {
			history := &a.history[ch]
			analyze(pcm[ch][576*i:], &history[i], &history[1-i], g.kind, a.cutoff, &g.xr[ch])
		}
	}
	a.adjust(loud * .5)
	masking := a.preset.masking
	if gr[1].kind == short {
		masking = float32(1.1 * float64(masking))
	}
	a.lower = pow10(.1 * float64(masking))
	mode := 0
	if sum[1] <= sum[0] {
		mode = 2
	}
	h := &a.peHistory
	copy(h[:], h[1:])
	h[18] = sum[mode/2]
	f := h[9]
	for i, v := range [...]float32{-.0207887 * 5, -.0378413 * 5, -.0432472 * 5, -.031183 * 5, 7.79609e-18 * 5, .0467745 * 5, .10091 * 5, .151365 * 5, .187098 * 5} {
		f += mul(h[i]+h[18-i], v)
	}
	if f > 0 {
		for i := range gr {
			for ch := range 2 {
				gr[i].pe[mode+ch] *= 13400 / f
			}
		}
	}
	return mode
}
