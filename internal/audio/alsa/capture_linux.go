//go:build linux

package alsa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	sampleRate = 48000
	// targetPeriod is 20 ms: frequent enough for low latency, rare enough
	// for a Raspberry Pi.
	targetPeriod = sampleRate / 50
	// targetBuffer is 500 ms, arecord's default, so a short scheduling
	// stall does not overrun.
	targetBuffer = sampleRate / 2
	// resumeRetry is how often a suspended device is asked to resume.
	resumeRetry = 100 * time.Millisecond
)

// Capture is a running ALSA capture: s16le stereo at 48 kHz.
type Capture struct {
	reader   *io.PipeReader
	writer   *io.PipeWriter
	done     chan struct{}
	terminal error
}

// Open starts capturing from the named PCM (see parseDevice). The device is
// opened non-blocking and every setup call is non-blocking, so Open returns
// promptly unless a driver blocks inside the kernel. Cancelling ctx ends the
// capture, ends a pending Read with io.EOF and releases the device; a caller
// that stops reading must cancel ctx, or the capture waits for it.
func Open(ctx context.Context, name string) (*Capture, error) {
	addr, err := parseDevice(name)
	if err != nil {
		return nil, err
	}
	p, err := openPCM(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("open ALSA device %q: %w", name, err)
	}
	slog.Info("ALSA capture opened", "device", name, "format", p.conv.String(),
		"period_frames", p.period, "buffer_frames", p.buffer)
	return start(ctx, p), nil
}

func start(ctx context.Context, p *pcm) *Capture {
	r, w := io.Pipe()
	c := &Capture{reader: r, writer: w, done: make(chan struct{})}
	go c.run(ctx, p)
	return c
}

// Read reads interleaved s16le stereo PCM. It returns io.EOF after the
// capture was cancelled and the capture's error after it failed.
func (c *Capture) Read(b []byte) (int, error) {
	return c.reader.Read(b)
}

// Wait blocks until the capture has stopped and released the device. It
// returns nil when ctx ended the capture, else why the capture failed.
func (c *Capture) Wait() error {
	<-c.done
	return c.terminal
}

// run owns p. Cancellation wins over a failure that happens at the same time:
// Wait then returns nil.
func (c *Capture) run(ctx context.Context, p *pcm) {
	stopInterrupt := context.AfterFunc(ctx, func() {
		p.interrupt()
		_ = c.writer.Close()
	})
	err := c.pump(ctx, p)
	if ctx.Err() != nil {
		err = nil
	}
	stopInterrupt()
	p.close()
	_ = c.writer.CloseWithError(err)
	c.terminal = err
	close(c.done)
}

// pump moves captured periods into the pipe until a read or write fails for
// good.
func (c *Capture) pump(ctx context.Context, p *pcm) error {
	if err := p.cmd(ioctlStart); err != nil {
		return fmt.Errorf("start capture: %w", err)
	}
	raw := make([]byte, p.period*p.conv.frameBytes())
	var out []byte
	overruns := 0
	for {
		frames, err := p.read(raw)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := p.recover(ctx, err, &overruns); err != nil {
				return err
			}
			continue
		}
		out = p.conv.convert(out[:0], raw[:frames*p.conv.frameBytes()])
		if len(out) == 0 {
			continue
		}
		if _, err := c.writer.Write(out); err != nil {
			return err
		}
	}
}

// pcm is an open, configured capture PCM. xfer and cmd are the kernel calls,
// replaced in tests.
type pcm struct {
	f      *os.File
	rc     syscall.RawConn
	conv   converter
	period int // frames
	buffer int // frames
	xfer   func(fd uintptr, raw []byte) (frames int, err error)
	cmd    func(request uintptr) error
}

func openPCM(ctx context.Context, addr pcmAddress) (*pcm, error) {
	if addr.subdevice >= 0 {
		// The kernel applies a preferred subdevice to PCM opens by the
		// thread that opened the control device, so both happen on one.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	c, err := findCard(addr.card)
	if err != nil {
		return nil, err
	}
	// Like alsa-lib, keep the control device open while the PCM opens.
	defer c.close()
	if addr.subdevice >= 0 {
		sub := int32(addr.subdevice) //nolint:gosec // G115: parsed as a small non-negative int
		if err := cardIoctl(c, ioctlCtlPreferSubdv, &sub); err != nil {
			return nil, fmt.Errorf("select subdevice %d: %w", addr.subdevice, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	path := filepath.Join(devDir, fmt.Sprintf("pcmC%dD%dc", c.index, addr.device))
	// O_NONBLOCK: a busy device fails with EBUSY instead of blocking the
	// open, and reads return EAGAIN for the netpoller to wait on.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: an ALSA device node by number
	if errors.Is(err, unix.EBUSY) {
		return nil, fmt.Errorf("%s is in use by another program", path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("card %q has no capture device %d", c.id(), addr.device)
	}
	if errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("no permission to open %s; the user needs the audio group: %w", path, err)
	}
	if err != nil {
		return nil, err
	}
	p, err := newPCM(f)
	if err == nil && addr.subdevice >= 0 {
		err = p.checkSubdevice(addr.subdevice)
	}
	if err == nil {
		err = p.configure(ctx)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return p, nil
}

// newPCM wraps an open PCM file. The file must be pollable: cancellation
// interrupts a waiting read through its deadline.
func newPCM(f *os.File) (*pcm, error) {
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("device cannot be polled: %w", err)
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	p := &pcm{f: f, rc: rc}
	p.xfer = p.readFrames
	p.cmd = func(request uintptr) error {
		var opErr error
		if err := p.rc.Control(func(fd uintptr) { opErr = ioctl(fd, request, nil) }); err != nil {
			return err
		}
		return opErr
	}
	return p, nil
}

// pcmIoctl runs a request with a kernel struct on the PCM.
func pcmIoctl[T any](p *pcm, request uintptr, arg *T) error {
	var opErr error
	if err := p.rc.Control(func(fd uintptr) { opErr = ioctlArg(fd, request, arg) }); err != nil {
		return err
	}
	return opErr
}

func (p *pcm) checkSubdevice(want int) error {
	var info pcmInfo
	if err := pcmIoctl(p, ioctlPCMInfo, &info); err != nil {
		return fmt.Errorf("read PCM info: %w", err)
	}
	if int(info.subdevice) != want {
		return fmt.Errorf("subdevice %d is in use (got %d)", want, info.subdevice)
	}
	return nil
}

// refine narrows hw to what the device supports with it, or fails and leaves
// the caller's copy untouched. Every parameter is re-constrained.
func (p *pcm) refine(hw *hwParams) error {
	hw.rmask = ^uint32(0)
	return pcmIoctl(p, ioctlHWRefine, hw)
}

// configure negotiates 48 kHz interleaved capture in the best supported
// channel count and format, asks for 20 ms periods in a buffer of at most
// 500 ms, and prepares the stream.
func (p *pcm) configure(ctx context.Context) error {
	var base hwParams
	base.any()
	base.setMask(hwParamAccess, pcmAccessRWInterleaved)
	base.setMask(hwParamSubformat, pcmSubformatStd)
	if err := p.refine(&base); err != nil {
		return fmt.Errorf("device does not support interleaved capture: %w", err)
	}

	rates := *base.interval(hwParamRate)
	withRate := base
	withRate.setInteger(hwParamRate, sampleRate)
	if err := p.refine(&withRate); err != nil {
		return fmt.Errorf("device does not support %d Hz interleaved capture (it offers %d-%d Hz): %w",
			sampleRate, rates.lowest(), rates.highest(), err)
	}

	// A range is no proof that every value in it combines with every
	// format, so each candidate pair is refined from the same snapshot.
	hw, conv, ok := p.pickFormat(&withRate)
	if !ok {
		ch := withRate.interval(hwParamChannels)
		return fmt.Errorf("device offers no supported format (S16_LE, S32_LE, S24_LE, S24_3LE) with 1-%d channels at %d Hz (it offers %d-%d channels)",
			maxChannels, sampleRate, ch.lowest(), ch.highest())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.pickBuffer(&hw)
	hw.rmask = ^uint32(0)
	if err := pcmIoctl(p, ioctlHWParams, &hw); err != nil {
		return fmt.Errorf("set hardware parameters: %w", err)
	}
	if err := p.checkParams(&hw, conv); err != nil {
		return err
	}
	p.conv = conv

	sw := swParams{
		periodStep:     1,
		availMin:       uint(p.period), //nolint:gosec // G115: checked positive
		startThreshold: 1,              // pump starts the stream before reading
		stopThreshold:  uint(p.buffer), //nolint:gosec // G115: a full buffer is an overrun
	}
	if err := pcmIoctl(p, ioctlSWParams, &sw); err != nil {
		return fmt.Errorf("set software parameters: %w", err)
	}
	if err := p.cmd(ioctlPrepare); err != nil {
		return fmt.Errorf("prepare capture: %w", err)
	}
	return nil
}

// maxChannels bounds the channel counts tried; the first two are kept.
const maxChannels = 64

// pickFormat finds the first channel count (2, 1, then 3 up) and format (in
// captureFormats order) that the device accepts together.
func (p *pcm) pickFormat(withRate *hwParams) (hwParams, converter, bool) {
	counts := withRate.interval(hwParamChannels)
	candidates := []uint32{2, 1}
	for n := max(counts.lowest(), 3); n <= min(counts.highest(), maxChannels); n++ {
		candidates = append(candidates, n)
	}
	for _, channels := range candidates {
		if !counts.contains(channels) {
			continue
		}
		for _, format := range captureFormats {
			if !withRate.hasFormat(format.alsa) {
				continue
			}
			try := *withRate
			try.setInteger(hwParamChannels, channels)
			try.setMask(hwParamFormat, format.alsa)
			if p.refine(&try) == nil {
				return try, converter{format: format, channels: int(channels)}, true
			}
		}
	}
	return hwParams{}, converter{}, false
}

// pickBuffer narrows the period to at least targetPeriod (else the largest
// the device offers) and the buffer to at most targetBuffer. HW_PARAMS then
// takes the smallest period time and the largest buffer left. A narrowing
// the device refuses is skipped.
func (p *pcm) pickBuffer(hw *hwParams) {
	sizes := *hw.interval(hwParamPeriodSize)
	if sizes.highest() >= targetPeriod {
		try := *hw
		try.setRange(hwParamPeriodSize, max(targetPeriod, sizes.lowest()), sizes.highest())
		if p.refine(&try) == nil {
			*hw = try
		}
	} else {
		try := *hw
		try.setInteger(hwParamPeriodSize, sizes.highest())
		if p.refine(&try) == nil {
			*hw = try
		}
	}
	buffers := *hw.interval(hwParamBufferSize)
	if buffers.lowest() <= targetBuffer {
		try := *hw
		try.setRange(hwParamBufferSize, buffers.lowest(), min(buffers.highest(), targetBuffer))
		if p.refine(&try) == nil {
			*hw = try
		}
	}
}

// maxPeriodBytes bounds the read buffer a device can make us allocate.
const maxPeriodBytes = 16 << 20

// checkParams verifies what HW_PARAMS chose and records the period and buffer.
func (p *pcm) checkParams(hw *hwParams, conv converter) error {
	rate := hw.interval(hwParamRate)
	if rate.lowest() != sampleRate || rate.highest() != sampleRate ||
		(hw.rateDen != 0 && uint64(hw.rateNum) != uint64(sampleRate)*uint64(hw.rateDen)) {
		return fmt.Errorf("device chose %d-%d Hz (%d/%d), not %d Hz", rate.lowest(), rate.highest(), hw.rateNum, hw.rateDen, sampleRate)
	}
	if ch := hw.interval(hwParamChannels); ch.lowest() != uint32(conv.channels) || ch.highest() != uint32(conv.channels) { //nolint:gosec // G115: at most maxChannels
		return fmt.Errorf("device chose %d-%d channels, not %d", ch.lowest(), ch.highest(), conv.channels)
	}
	if !hw.hasFormat(conv.format.alsa) {
		return fmt.Errorf("device did not keep format %s", conv.format.name)
	}
	period, buffer := hw.interval(hwParamPeriodSize).lowest(), hw.interval(hwParamBufferSize).lowest()
	if period == 0 || buffer < period || uint64(period)*uint64(conv.frameBytes()) > maxPeriodBytes { //nolint:gosec // G115: frameBytes is positive
		return fmt.Errorf("device chose period %d and buffer %d frames", period, buffer)
	}
	p.period, p.buffer = int(period), int(buffer)
	return nil
}

// readFrames is one non-blocking READI_FRAMES call into raw.
func (p *pcm) readFrames(fd uintptr, raw []byte) (int, error) {
	x := xferi{
		buf: uintptr(unsafe.Pointer(&raw[0])), //nolint:gosec // G103: the kernel writes the frames here; KeepAlive below

		frames: uint(len(raw) / p.conv.frameBytes()), //nolint:gosec // G115: positive
	}
	err := ioctlArg(fd, ioctlReadIFrames, &x)
	runtime.KeepAlive(raw)
	if err != nil {
		return 0, err
	}
	return x.result, nil
}

// read reads at least one frame into raw, parking on the netpoller while the
// device has none. It fails with the deadline error once interrupted.
func (p *pcm) read(raw []byte) (int, error) {
	var frames int
	var opErr error
	err := p.rc.Read(func(fd uintptr) bool {
		frames, opErr = p.xfer(fd, raw)
		return !errors.Is(opErr, unix.EAGAIN)
	})
	if err != nil {
		return 0, err
	}
	return frames, opErr
}

// recover handles a failed read: an overrun or a suspend restarts the
// stream; anything else ends the capture.
func (p *pcm) recover(ctx context.Context, err error, overruns *int) error {
	switch {
	case errors.Is(err, unix.EPIPE):
		*overruns++
		if *overruns == 1 || *overruns%100 == 0 {
			slog.Warn("ALSA capture overrun, audio was lost", "overruns", *overruns)
		}
	case errors.Is(err, unix.ESTRPIPE):
		slog.Warn("ALSA capture device suspended, resuming")
		if p.resume(ctx) == nil {
			return nil
		}
	case errors.Is(err, unix.ENODEV), errors.Is(err, unix.ENXIO):
		return fmt.Errorf("capture device disconnected: %w", err)
	default:
		return fmt.Errorf("read capture: %w", err)
	}
	if err := p.cmd(ioctlPrepare); err != nil {
		return fmt.Errorf("recover capture: prepare: %w", err)
	}
	if err := p.cmd(ioctlStart); err != nil {
		return fmt.Errorf("recover capture: start: %w", err)
	}
	return nil
}

// resume waits for a suspended device to resume; an error means it must be
// prepared again instead.
func (p *pcm) resume(ctx context.Context) error {
	for {
		err := p.cmd(ioctlResume)
		if !errors.Is(err, unix.EAGAIN) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(resumeRetry):
		}
	}
}

// interrupt makes a waiting or later read fail.
func (p *pcm) interrupt() {
	_ = p.f.SetReadDeadline(time.Unix(1, 0))
}

// close stops the stream and releases the device.
func (p *pcm) close() {
	_ = p.cmd(ioctlDrop)
	_ = p.f.Close()
}
