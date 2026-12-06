//go:build linux

package alsa

import (
	"context"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

type combo struct {
	channels uint32
	format   int
}

// fakeHardware plays the kernel's part in HW_REFINE and HW_PARAMS for a
// device with a fixed set of rates, formats per channel count, and period
// and buffer ranges. HW_PARAMS chooses like snd_pcm_hw_params_choose: first
// format, fewest channels, lowest rate, smallest period, largest buffer.
type fakeHardware struct {
	rates       []uint32
	formats     map[uint32][]int // channel count -> formats
	period      [2]uint32
	buffer      [2]uint32
	failParams  int   // HW_PARAMS refuses this format although refine allows it
	refineError error // an operational failure of every refine
}

func (f *fakeHardware) apply(request uintptr, hw *hwParams) error {
	if f.refineError != nil {
		return f.refineError
	}
	if request == ioctlHWParams && f.failParams != 0 && hw.hasFormat(f.failParams) {
		return unix.EINVAL
	}
	rate := hw.interval(hwParamRate)
	var rates []uint32
	for _, r := range f.rates {
		if rate.contains(r) {
			rates = append(rates, r)
		}
	}
	var combos []combo
	for format := range 64 { // every format the device may offer, in mask order
		for channels, formats := range f.formats {
			if hw.interval(hwParamChannels).contains(channels) && hw.hasFormat(format) && slices.Contains(formats, format) {
				combos = append(combos, combo{channels, format})
			}
		}
	}
	narrow := func(param int, bounds [2]uint32) bool {
		iv := hw.interval(param)
		lo, hi := max(iv.lowest(), bounds[0]), min(iv.highest(), bounds[1])
		*iv = interval{min: lo, max: hi, flags: intervalInteger}
		return lo <= hi
	}
	if len(rates) == 0 || len(combos) == 0 || !narrow(hwParamPeriodSize, f.period) || !narrow(hwParamBufferSize, f.buffer) {
		return unix.EINVAL
	}
	slices.Sort(rates)
	hw.setRange(hwParamRate, rates[0], rates[len(rates)-1])
	channels := []uint32{}
	hw.masks[hwParamFormat] = mask{}
	for _, c := range combos {
		channels = append(channels, c.channels)
		hw.masks[hwParamFormat].bits[c.format>>5] |= 1 << (c.format & 31)
	}
	hw.setRange(hwParamChannels, slices.Min(channels), slices.Max(channels))
	if request == ioctlHWParams {
		choose(hw, combos, rates[0])
	}
	return nil
}

// choose settles every parameter like snd_pcm_hw_params_choose.
func choose(hw *hwParams, combos []combo, rate uint32) {
	c := combos[0] // the first format; its fewest channels
	for _, o := range combos {
		if o.format == c.format && o.channels < c.channels {
			c = o
		}
	}
	hw.setInteger(hwParamChannels, c.channels)
	hw.setMask(hwParamFormat, c.format)
	hw.setInteger(hwParamRate, rate)
	hw.setInteger(hwParamPeriodSize, hw.interval(hwParamPeriodSize).lowest())
	hw.setInteger(hwParamBufferSize, hw.interval(hwParamBufferSize).highest())
	hw.rateNum, hw.rateDen = rate, 1
}

func TestConfigureNegotiates(t *testing.T) {
	t.Parallel()
	wide := [2]uint32{32, 1 << 20}
	tests := []struct {
		name       string
		hw         fakeHardware
		wantFormat string
		wantCh     int
		wantPeriod int
		wantBuffer int
		wantErr    string
	}{
		{
			name: "HiFiBerry-like S16 stereo",
			hw: fakeHardware{rates: []uint32{44100, 48000, 96000}, formats: map[uint32][]int{2: {pcmFormatS16LE, pcmFormatS24LE, pcmFormatS32LE}},
				period: wide, buffer: wide},
			wantFormat: "S16_LE", wantCh: 2, wantPeriod: targetPeriod, wantBuffer: targetBuffer,
		},
		{
			name: "stereo only in S32, mono in S16: stereo S32 wins",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{1: {pcmFormatS16LE}, 2: {pcmFormatS32LE}},
				period: wide, buffer: wide},
			wantFormat: "S32_LE", wantCh: 2, wantPeriod: targetPeriod, wantBuffer: targetBuffer,
		},
		{
			name: "USB mic: mono S24_3LE",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{1: {pcmFormatS24_3LE}},
				period: wide, buffer: wide},
			wantFormat: "S24_3LE", wantCh: 1, wantPeriod: targetPeriod, wantBuffer: targetBuffer,
		},
		{
			name: "interface with eight channels only",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{8: {pcmFormatS32LE}},
				period: wide, buffer: wide},
			wantFormat: "S32_LE", wantCh: 8, wantPeriod: targetPeriod, wantBuffer: targetBuffer,
		},
		{
			name: "small periods, large minimum buffer",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{2: {pcmFormatS16LE}},
				period: [2]uint32{64, 512}, buffer: [2]uint32{32768, 65536}},
			wantFormat: "S16_LE", wantCh: 2, wantPeriod: 512, wantBuffer: 65536,
		},
		{
			name: "HW_PARAMS refuses S16 after refine allowed it: S32",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{2: {pcmFormatS16LE, pcmFormatS32LE}},
				period: wide, buffer: wide, failParams: pcmFormatS16LE},
			wantFormat: "S32_LE", wantCh: 2, wantPeriod: targetPeriod, wantBuffer: targetBuffer,
		},
		{
			name: "device gone while negotiating",
			hw: fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{2: {pcmFormatS16LE}},
				period: wide, buffer: wide, refineError: unix.ENODEV},
			wantErr: "no such device",
		},
		{
			name:    "no 48 kHz",
			hw:      fakeHardware{rates: []uint32{44100}, formats: map[uint32][]int{2: {pcmFormatS16LE}}, period: wide, buffer: wide},
			wantErr: "does not support 48000 Hz",
		},
		{
			name:    "only unsupported formats",
			hw:      fakeHardware{rates: []uint32{48000}, formats: map[uint32][]int{2: {7 /* S24_BE */}}, period: wide, buffer: wide},
			wantErr: "offers none of",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			var sw swParams
			p.hw = tt.hw.apply
			p.sw = func(s *swParams) error { sw = *s; return nil }
			err := p.configure(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("configure() = %v, want an error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("configure() = %v", err)
			}
			if p.conv.format.name != tt.wantFormat || p.conv.channels != tt.wantCh || p.period != tt.wantPeriod || p.buffer != tt.wantBuffer {
				t.Fatalf("configured %s, period %d, buffer %d; want %s %d channels, period %d, buffer %d",
					p.conv, p.period, p.buffer, tt.wantFormat, tt.wantCh, tt.wantPeriod, tt.wantBuffer)
			}
			if sw.availMin != uint(p.period) || sw.stopThreshold != uint(p.buffer) || sw.startThreshold != 1 || sw.periodStep != 1 { //nolint:gosec // G115: small positive test values
				t.Fatalf("sw params %+v do not match period %d, buffer %d", sw, p.period, p.buffer)
			}
			if cmds := d.commands(); !slices.Equal(cmds, []uintptr{ioctlPrepare}) {
				t.Fatalf("commands %#x, want PREPARE", cmds)
			}
		})
	}
}

func TestCheckParamsRejectsWrongRate(t *testing.T) {
	t.Parallel()
	var hw hwParams
	hw.any()
	hw.setInteger(hwParamRate, sampleRate)
	hw.setInteger(hwParamChannels, 2)
	hw.setMask(hwParamFormat, pcmFormatS16LE)
	hw.setInteger(hwParamPeriodSize, 960)
	hw.setInteger(hwParamBufferSize, 24000)
	hw.rateNum, hw.rateDen = 48001, 1 // a clock the driver reports as off
	var p pcm
	if err := p.checkParams(&hw, converter{format: captureFormats[0], channels: 2}); err == nil {
		t.Fatal("checkParams accepted 48001/1 Hz")
	}
	hw.rateNum = 48000
	if err := p.checkParams(&hw, converter{format: captureFormats[0], channels: 2}); err != nil || p.period != 960 || p.buffer != 24000 {
		t.Fatalf("checkParams = %v, period %d, buffer %d", err, p.period, p.buffer)
	}
}
