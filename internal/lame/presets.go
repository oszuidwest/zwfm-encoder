// Adapted to Go in December 2026 from LAME 4.1 presets.c, Copyright (c) 2002-2008 Gabriel Bouvigne
// and Copyright (c) 2007-2012 Robert Hegemann, and from util.c (see lame.go). LGPL, see COPYING.

package lame

import "math"

// preset is one row of abr_switch_map. The cutoff is the number of subbands
// that lame_init_params_ppflt keeps at 48 kHz.
type preset struct {
	rate, cutoff                     int
	scale, attack, sideAttack, msFix float32
	masking, ath                     float32 // offsets in dB
	curve                            float32 // weight of the high-frequency tail
}

var presets = [...]preset{
	{64, 15, .95, 6.6, 145, 3.5, 0, 2, 11},
	{80, 18, .95, 6.6, 145, 3.5, 0, 0, 8},
	{96, 20, .95, 6.6, 145, 2.5, 0, -1, 5.5},
	{112, 21, .95, 6.6, 145, 2.25, 0, -2, 4.5},
	{128, 22, .95, 6.4, 140, 1.95, 0, -3, 4},
	{160, 23, .95, 6, 135, 1.79, -2, -5, 3.5},
	{192, 25, .97, 5.6, 125, 1.49, -4, -7, 3},
	{224, 26, .98, 5.2, 125, 1.25, -6, -9, 2},
	{256, 26, 1, 5.2, 125, .97, -8, -10, 1},
	{320, 27, 1, 5.2, 125, .9, -10, -12, 0},
}

// ATHformula is the absolute threshold of hearing in dB at f Hz.
func (p *preset) threshold(f float32) float32 {
	x := float64(min(24, max(.1, f/1000)))
	a, b := x-3.4, x-8.7
	return float32(mul64(3.64, math.Pow(x, -.8)) -
		mul64(6.8, math.Exp(-.6*float64(a*a))) +
		mul64(6, math.Exp(-.15*float64(b*b))) +
		mul64((.6+mul64(.04, float64(p.curve)))*.001, math.Pow(x, 4)))
}

// ATHmdct is the same threshold on the energy scale of the spectrum.
func (p *preset) energy(f float32) float32 { return pow10(float64(mul(p.threshold(f)-100+p.ath, .1))) }

// ath_band_min returns the lowest threshold in a scalefactor band.
func (p *preset) bandEnergy(lo, hi, lines int) float32 {
	lowest := float32(math.MaxFloat32)
	for i := lo; i < hi; i++ {
		lowest = min(lowest, p.energy(mul(float32(i), 48000)/float32(2*lines)))
	}
	return lowest
}

// loudness returns the equal loudness weights of psymodel_init, which sum to one.
func (p *preset) loudness() (weights [512]float32) {
	var sum float32
	for i := range weights {
		weights[i] = float32(1 / math.Pow(10, float64(p.threshold(46.875*float32(i+1))/10)))
		sum += weights[i]
	}
	for i := range weights {
		weights[i] *= 1 / sum
	}
	return
}
