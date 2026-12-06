//go:build linux

package alsa

import (
	"testing"
	"unsafe"
)

// The expected layouts follow include/uapi/sound/asound.h (Linux v6.12): 64
// is amd64 and arm64 (LP64), 32 is arm EABI.
func TestABILayout(t *testing.T) {
	t.Parallel()
	is64 := unsafe.Sizeof(uintptr(0)) == 8
	pick := func(lp64, ilp32 uintptr) uintptr {
		if is64 {
			return lp64
		}
		return ilp32
	}
	var hw hwParams
	var sw swParams
	var x xferi
	var info pcmInfo
	var card ctlCardInfo
	tests := []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof snd_interval", unsafe.Sizeof(interval{}), 12},
		{"sizeof snd_mask", unsafe.Sizeof(mask{}), 32},
		{"sizeof snd_pcm_hw_params", unsafe.Sizeof(hw), pick(608, 604)},
		{"hw_params.masks", unsafe.Offsetof(hw.masks), 4},
		{"hw_params.mres", unsafe.Offsetof(hw.mres), 100},
		{"hw_params.intervals", unsafe.Offsetof(hw.intervals), 260},
		{"hw_params.ires", unsafe.Offsetof(hw.ires), 404},
		{"hw_params.rmask", unsafe.Offsetof(hw.rmask), 512},
		{"hw_params.rate_num", unsafe.Offsetof(hw.rateNum), 528},
		{"hw_params.fifo_size", unsafe.Offsetof(hw.fifoSize), 536},
		{"hw_params.sync", unsafe.Offsetof(hw.sync), pick(544, 540)},
		{"hw_params.reserved", unsafe.Offsetof(hw.reserved), pick(560, 556)},
		{"sizeof snd_pcm_sw_params", unsafe.Sizeof(sw), pick(136, 104)},
		{"sw_params.avail_min", unsafe.Offsetof(sw.availMin), pick(16, 12)},
		{"sw_params.start_threshold", unsafe.Offsetof(sw.startThreshold), pick(32, 20)},
		{"sw_params.stop_threshold", unsafe.Offsetof(sw.stopThreshold), pick(40, 24)},
		{"sw_params.boundary", unsafe.Offsetof(sw.boundary), pick(64, 36)},
		{"sw_params.proto", unsafe.Offsetof(sw.proto), pick(72, 40)},
		{"sw_params.reserved", unsafe.Offsetof(sw.reserved), pick(80, 48)},
		{"sizeof snd_xferi", unsafe.Sizeof(x), pick(24, 12)},
		{"xferi.buf", unsafe.Offsetof(x.buf), pick(8, 4)},
		{"xferi.frames", unsafe.Offsetof(x.frames), pick(16, 8)},
		{"sizeof snd_pcm_info", unsafe.Sizeof(info), 288},
		{"pcm_info.id", unsafe.Offsetof(info.id), 16},
		{"pcm_info.name", unsafe.Offsetof(info.name), 80},
		{"pcm_info.dev_class", unsafe.Offsetof(info.devClass), 192},
		{"pcm_info.sync", unsafe.Offsetof(info.sync), 208},
		{"pcm_info.reserved", unsafe.Offsetof(info.reserved), 224},
		{"sizeof snd_ctl_card_info", unsafe.Sizeof(card), 376},
		{"card_info.id", unsafe.Offsetof(card.id), 8},
		{"card_info.name", unsafe.Offsetof(card.name), 40},
		{"card_info.components", unsafe.Offsetof(card.components), 248},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

func TestIoctlNumbers(t *testing.T) {
	t.Parallel()
	is64 := unsafe.Sizeof(uintptr(0)) == 8
	pick := func(lp64, ilp32 uintptr) uintptr {
		if is64 {
			return lp64
		}
		return ilp32
	}
	tests := []struct {
		name      string
		got, want uintptr
	}{
		{"SNDRV_PCM_IOCTL_INFO", ioctlPCMInfo, 0x81204101},
		{"SNDRV_PCM_IOCTL_HW_REFINE", ioctlHWRefine, pick(0xC2604110, 0xC25C4110)},
		{"SNDRV_PCM_IOCTL_HW_PARAMS", ioctlHWParams, pick(0xC2604111, 0xC25C4111)},
		{"SNDRV_PCM_IOCTL_SW_PARAMS", ioctlSWParams, pick(0xC0884113, 0xC0684113)},
		{"SNDRV_PCM_IOCTL_PREPARE", ioctlPrepare, 0x4140},
		{"SNDRV_PCM_IOCTL_START", ioctlStart, 0x4142},
		{"SNDRV_PCM_IOCTL_DROP", ioctlDrop, 0x4143},
		{"SNDRV_PCM_IOCTL_RESUME", ioctlResume, 0x4147},
		{"SNDRV_PCM_IOCTL_READI_FRAMES", ioctlReadIFrames, pick(0x80184151, 0x800C4151)},
		{"SNDRV_CTL_IOCTL_CARD_INFO", ioctlCtlCardInfo, 0x81785501},
		{"SNDRV_CTL_IOCTL_PCM_NEXT_DEVICE", ioctlCtlPCMNextDev, 0x80045530},
		{"SNDRV_CTL_IOCTL_PCM_INFO", ioctlCtlPCMInfo, 0xC1205531},
		{"SNDRV_CTL_IOCTL_PCM_PREFER_SUBDEVICE", ioctlCtlPreferSubdv, 0x40045532},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %#x, want %#x", tt.name, tt.got, tt.want)
		}
	}
}

func TestHWParams(t *testing.T) {
	t.Parallel()
	var p hwParams
	p.any()
	if !p.hasFormat(pcmFormatS24_3LE) || p.mres[0].bits[0] != 0 || p.ires[0].max != 0 {
		t.Fatal("any() must open the three masks and leave the reserved ones zero")
	}
	if iv := p.interval(hwParamRate); iv.min != 0 || iv.max != ^uint32(0) || iv.flags != 0 {
		t.Fatalf("any() rate = %+v, want [0, max]", *iv)
	}
	p.setMask(hwParamFormat, pcmFormatS24_3LE)
	if p.hasFormat(pcmFormatS16LE) || !p.hasFormat(pcmFormatS24_3LE) || p.masks[hwParamFormat].bits[1] != 1 {
		t.Fatal("setMask(S24_3LE) must leave only bit 32 set")
	}
	p.setInteger(hwParamRate, 48000)
	if iv := p.intervals[hwParamRate-hwParamFirstInterval]; iv != (interval{min: 48000, max: 48000, flags: intervalInteger}) {
		t.Fatalf("setInteger(rate) = %+v", iv)
	}

	open := interval{min: 1, max: 4, flags: intervalOpenMin | intervalOpenMax}
	if open.contains(1) || !open.contains(2) || !open.contains(3) || open.contains(4) || open.lowest() != 2 || open.highest() != 3 {
		t.Fatalf("open interval (1,4) handled wrongly")
	}
	if (&interval{min: 2, max: 2, flags: intervalEmpty}).contains(2) {
		t.Fatal("an empty interval contains nothing")
	}
}
