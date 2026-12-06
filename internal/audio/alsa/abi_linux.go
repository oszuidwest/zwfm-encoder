//go:build linux

// Package alsa captures PCM from ALSA sound cards through the kernel's ioctl
// interface (include/uapi/sound/asound.h), without alsa-lib or cgo.
package alsa

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Values from include/uapi/sound/asound.h.
const (
	pcmStreamCapture       = 1
	pcmAccessRWInterleaved = 3
	pcmSubformatStd        = 0

	pcmFormatS16LE   = 2
	pcmFormatS24LE   = 6 // 24 bits in the low three bytes of four
	pcmFormatS32LE   = 10
	pcmFormatS24_3LE = 32

	hwParamAccess        = 0
	hwParamFormat        = 1
	hwParamSubformat     = 2
	hwParamFirstInterval = 8
	hwParamChannels      = 10
	hwParamRate          = 11
	hwParamPeriodSize    = 13
	hwParamPeriods       = 15
	hwParamBufferSize    = 17
)

// snd_interval flag bits; GCC allocates bit-fields from the least significant
// bit on arm, arm64 and x86.
const (
	intervalOpenMin = 1 << 0
	intervalOpenMax = 1 << 1
	intervalInteger = 1 << 2
	intervalEmpty   = 1 << 3
)

type mask struct{ bits [8]uint32 }

type interval struct {
	min, max uint32
	flags    uint32
}

// hwParams is struct snd_pcm_hw_params. uint matches snd_pcm_uframes_t
// (unsigned long) on every Linux GOARCH.
type hwParams struct {
	_         uint32 // flags
	masks     [3]mask
	mres      [5]mask
	intervals [12]interval
	ires      [9]interval
	rmask     uint32
	_         uint32 // cmask
	info      uint32
	_         uint32 // msbits
	rateNum   uint32
	rateDen   uint32
	fifoSize  uint
	sync      [16]byte
	reserved  [48]byte
}

// swParams is struct snd_pcm_sw_params.
type swParams struct {
	_              int32 // tstampMode
	periodStep     uint32
	_              uint32 // sleepMin
	availMin       uint
	_              uint // xferAlign
	startThreshold uint
	stopThreshold  uint
	_              uint // silenceThreshold
	_              uint // silenceSize
	boundary       uint
	proto          uint32
	_              uint32 // tstampType
	reserved       [56]byte
}

// xferi is struct snd_xferi.
type xferi struct {
	result int
	buf    uintptr
	frames uint
}

// pcmInfo is struct snd_pcm_info.
type pcmInfo struct {
	device    uint32
	subdevice uint32
	stream    int32
	_         int32 // card
	id        [64]byte
	name      [80]byte
	_         [32]byte // subname
	devClass  int32
	_         int32  // devSubclass
	_         uint32 // subdevicesCount
	_         uint32 // subdevicesAvail
	sync      [16]byte
	reserved  [64]byte
}

// ctlCardInfo is struct snd_ctl_card_info.
type ctlCardInfo struct {
	_          int32 // card
	_          int32 // pad
	id         [16]byte
	_          [16]byte // driver
	name       [32]byte
	_          [80]byte // longname
	_          [16]byte // reserved
	_          [80]byte // mixername
	components [128]byte
}

// ioc encodes an ioctl request like the asm-generic _IOC macro, which arm,
// arm64 and x86 use.
func ioc(dir, typ, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | typ<<8 | nr
}

const (
	iocNone  = 0
	iocWrite = 1
	iocRead  = 2
)

var (
	ioctlPCMInfo        = ioc(iocRead, 'A', 0x01, unsafe.Sizeof(pcmInfo{}))
	ioctlHWRefine       = ioc(iocRead|iocWrite, 'A', 0x10, unsafe.Sizeof(hwParams{}))
	ioctlHWParams       = ioc(iocRead|iocWrite, 'A', 0x11, unsafe.Sizeof(hwParams{}))
	ioctlSWParams       = ioc(iocRead|iocWrite, 'A', 0x13, unsafe.Sizeof(swParams{}))
	ioctlPrepare        = ioc(iocNone, 'A', 0x40, 0)
	ioctlStart          = ioc(iocNone, 'A', 0x42, 0)
	ioctlDrop           = ioc(iocNone, 'A', 0x43, 0)
	ioctlResume         = ioc(iocNone, 'A', 0x47, 0)
	ioctlReadIFrames    = ioc(iocRead, 'A', 0x51, unsafe.Sizeof(xferi{}))
	ioctlCtlCardInfo    = ioc(iocRead, 'U', 0x01, unsafe.Sizeof(ctlCardInfo{}))
	ioctlCtlPCMNextDev  = ioc(iocRead, 'U', 0x30, unsafe.Sizeof(int32(0)))
	ioctlCtlPCMInfo     = ioc(iocRead|iocWrite, 'U', 0x31, unsafe.Sizeof(pcmInfo{}))
	ioctlCtlPreferSubdv = ioc(iocWrite, 'U', 0x32, unsafe.Sizeof(int32(0)))
)

// ioctlArg runs request on fd with a kernel struct, retrying EINTR.
func ioctlArg[T any](fd, request uintptr, arg *T) error {
	return ioctl(fd, request, unsafe.Pointer(arg)) //nolint:gosec // G103: the uapi struct the request is defined with
}

// ioctl runs request on fd with arg, retrying EINTR.
func ioctl(fd, request uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, request, uintptr(arg))
		switch {
		case errno == 0:
			return nil
		case errors.Is(errno, unix.EINTR):
			continue
		default:
			return errno
		}
	}
}

// any initialises p to every configuration, like alsa-lib's
// snd_pcm_hw_params_any and tinyalsa's param_init.
func (p *hwParams) any() {
	*p = hwParams{}
	for i := range p.masks {
		for j := range p.masks[i].bits {
			p.masks[i].bits[j] = ^uint32(0)
		}
	}
	for i := range p.intervals {
		p.intervals[i] = interval{max: ^uint32(0)}
	}
	p.rmask = ^uint32(0)
	p.info = ^uint32(0)
}

func (p *hwParams) setMask(param, value int) {
	m := &p.masks[param]
	*m = mask{}
	m.bits[value>>5] = 1 << (value & 31)
}

func (p *hwParams) hasFormat(format int) bool {
	return p.masks[hwParamFormat].bits[format>>5]&(1<<(format&31)) != 0
}

func (p *hwParams) interval(param int) *interval {
	return &p.intervals[param-hwParamFirstInterval]
}

// setInteger pins param to v.
func (p *hwParams) setInteger(param int, v uint32) {
	*p.interval(param) = interval{min: v, max: v, flags: intervalInteger}
}

// setRange limits param to the closed range [lo, hi].
func (p *hwParams) setRange(param int, lo, hi uint32) {
	*p.interval(param) = interval{min: lo, max: hi, flags: intervalInteger}
}

// contains reports whether integer v lies in the interval.
func (i *interval) contains(v uint32) bool {
	if i.flags&intervalEmpty != 0 {
		return false
	}
	lo, hi := i.min, i.max
	if i.flags&intervalOpenMin != 0 {
		lo++
	}
	if i.flags&intervalOpenMax != 0 {
		hi--
	}
	return lo <= v && v <= hi
}

// lowest is the smallest integer the interval admits.
func (i *interval) lowest() uint32 {
	if i.flags&intervalOpenMin != 0 {
		return i.min + 1
	}
	return i.min
}

// highest is the largest integer the interval admits.
func (i *interval) highest() uint32 {
	if i.flags&intervalOpenMax != 0 {
		return i.max - 1
	}
	return i.max
}

// cString returns b up to its first NUL.
func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
