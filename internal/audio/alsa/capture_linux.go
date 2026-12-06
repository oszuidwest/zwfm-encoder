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
	sampleRate   = 48000
	targetPeriod = sampleRate / 50 // 20 ms
	targetBuffer = sampleRate / 2  // 500 ms, arecord's default
	resumeRetry  = 100 * time.Millisecond

	// queueDuration is how much converted audio waits for Read before
	// capture drops it, so a slow reader never stalls the device.
	queueDuration = time.Second

	maxChannels    = 64
	maxPeriodBytes = 16 << 20
	maxBuffer      = 10 * sampleRate
)

// Capture is a running ALSA capture of s16le stereo at 48 kHz.
type Capture struct {
	chunks   chan []byte
	pending  []byte
	done     chan struct{}
	terminal error
}

// Open starts capturing from the named PCM (see parseDevice). Cancelling ctx
// stops the capture and releases the device. Setup uses non-blocking calls,
// but a driver can still block inside the kernel.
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
		"msbits", p.msbits, "period_frames", p.period, "buffer_frames", p.buffer)
	return start(ctx, p), nil
}

func start(ctx context.Context, p *pcm) *Capture {
	perSecond := max(sampleRate/p.period, 1)
	c := &Capture{
		chunks: make(chan []byte, max(int(queueDuration.Seconds())*perSecond, 2)),
		done:   make(chan struct{}),
	}
	go c.run(ctx, p)
	return c
}

// Read returns captured s16le stereo PCM. Once capture has ended and the
// queued audio is read, it returns io.EOF after cancellation and the
// capture's error after a failure. Read is not safe for concurrent use.
func (c *Capture) Read(b []byte) (int, error) {
	if len(c.pending) == 0 {
		chunk, ok := <-c.chunks
		if !ok {
			<-c.done
			if c.terminal != nil {
				return 0, c.terminal
			}
			return 0, io.EOF
		}
		c.pending = chunk
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// Wait blocks until capture has ended and released the device, and returns
// nil after cancellation or the failure that ended it.
func (c *Capture) Wait() error {
	<-c.done
	return c.terminal
}

func (c *Capture) run(ctx context.Context, p *pcm) {
	stop := context.AfterFunc(ctx, p.interrupt)
	err := c.pump(ctx, p)
	stop()
	p.close()
	if ctx.Err() != nil {
		err = nil
	}
	c.terminal = err
	close(c.done)
	close(c.chunks)
}

func (c *Capture) pump(ctx context.Context, p *pcm) error {
	if err := p.cmd(ioctlStart); err != nil {
		return fmt.Errorf("start capture: %w", err)
	}
	frameBytes := p.conv.frameBytes()
	raw := make([]byte, p.period*frameBytes)
	overruns, drops := 0, 0
	for {
		frames, err := p.read(raw)
		if err == nil && (frames <= 0 || frames > p.period) {
			err = fmt.Errorf("device returned %d frames for %d", frames, p.period)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := p.recover(ctx, err, &overruns); err != nil {
				return err
			}
			continue
		}
		select {
		case c.chunks <- p.conv.convert(nil, raw[:frames*frameBytes]):
		default:
			drops++
			if drops == 1 || drops%100 == 0 {
				slog.Warn("ALSA capture is not being read, dropping audio", "drops", drops)
			}
		}
	}
}

// pcm is an open, configured capture PCM. The function fields are the
// kernel calls; tests replace them.
type pcm struct {
	f      *os.File
	rc     syscall.RawConn
	conv   converter
	msbits uint32
	period int // frames
	buffer int // frames
	xfer   func(fd uintptr, raw []byte) (frames int, err error)
	cmd    func(request uintptr) error
	hw     func(request uintptr, hw *hwParams) error // HW_REFINE or HW_PARAMS
	sw     func(sw *swParams) error
}

func openPCM(ctx context.Context, addr pcmAddress) (*pcm, error) {
	if addr.subdevice >= 0 {
		// The kernel applies PREFER_SUBDEVICE to PCM opens by the thread
		// that opened the control device.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	c, err := findCard(addr.card)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if addr.subdevice >= 0 {
		sub := int32(addr.subdevice) //nolint:gosec // G115: parseNumber bounds it
		if err := cardIoctl(c, ioctlCtlPreferSubdv, &sub); err != nil {
			return nil, fmt.Errorf("select subdevice %d: %w", addr.subdevice, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	path := filepath.Join(devDir, fmt.Sprintf("pcmC%dD%dc", c.index, addr.device))
	// Without O_NONBLOCK, opening a busy PCM waits for it to be free.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: an ALSA device node by number
	switch {
	case errors.Is(err, unix.EBUSY):
		return nil, fmt.Errorf("%s is in use by another program", path)
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("card %q has no capture device %d", c.id(), addr.device)
	case errors.Is(err, os.ErrPermission):
		return nil, fmt.Errorf("no permission to open %s; add the user to the audio group: %w", path, err)
	case err != nil:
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

// newPCM wraps an open PCM. Cancellation interrupts reads through the read
// deadline, so the file must be registered with the netpoller.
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
		if err := rc.Control(func(fd uintptr) { opErr = ioctl(fd, request, nil) }); err != nil {
			return err
		}
		return opErr
	}
	p.hw = func(request uintptr, hw *hwParams) error { return pcmIoctl(p, request, hw) }
	p.sw = func(sw *swParams) error { return pcmIoctl(p, ioctlSWParams, sw) }
	return p, nil
}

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

// refine narrows hw in place. Only EINVAL means the device cannot do it.
func (p *pcm) refine(hw *hwParams) (bool, error) {
	hw.rmask = ^uint32(0)
	err := p.hw(ioctlHWRefine, hw)
	if errors.Is(err, unix.EINVAL) {
		return false, nil
	}
	return err == nil, err
}

// configure sets up 48 kHz interleaved capture and prepares the stream.
func (p *pcm) configure(ctx context.Context) error {
	var base hwParams
	base.any()
	base.setMask(hwParamAccess, pcmAccessRWInterleaved)
	base.setMask(hwParamSubformat, pcmSubformatStd)
	if ok, err := p.refine(&base); !ok {
		return errors.Join(errors.New("device does not support interleaved read access"), err)
	}
	rates := *base.interval(hwParamRate)
	withRate := base
	withRate.setInteger(hwParamRate, sampleRate)
	if ok, err := p.refine(&withRate); !ok {
		return errors.Join(fmt.Errorf("device does not support %d Hz (it offers %d-%d Hz)",
			sampleRate, rates.lowest(), rates.highest()), err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.setHardware(&withRate); err != nil {
		return err
	}

	sw := swParams{
		periodStep:     1,
		availMin:       uint(p.period), //nolint:gosec // G115: checkParams bounds it
		startThreshold: 1,              // pump starts the stream itself
		stopThreshold:  uint(p.buffer), //nolint:gosec // G115: a full buffer is an overrun
	}
	if err := p.sw(&sw); err != nil {
		return fmt.Errorf("set software parameters: %w", err)
	}
	if err := p.cmd(ioctlPrepare); err != nil {
		return fmt.Errorf("prepare capture: %w", err)
	}
	return nil
}

// setHardware tries channel counts (2, 1, then 3 up) and formats in
// captureFormats order until HW_PARAMS accepts one. A refined range does not
// promise that every value in it combines, so each try starts from withRate.
func (p *pcm) setHardware(withRate *hwParams) error {
	counts := *withRate.interval(hwParamChannels)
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
			hw := *withRate
			hw.setInteger(hwParamChannels, channels)
			hw.setMask(hwParamFormat, format.alsa)
			if ok, err := p.refine(&hw); err != nil {
				return fmt.Errorf("refine %d channels %s: %w", channels, format.name, err)
			} else if !ok {
				continue
			}
			if err := p.pickBuffer(&hw); err != nil {
				return err
			}
			hw.rmask = ^uint32(0)
			err := p.hw(ioctlHWParams, &hw)
			if errors.Is(err, unix.EINVAL) {
				continue
			}
			if err != nil {
				return fmt.Errorf("set hardware parameters: %w", err)
			}
			return p.checkParams(&hw, converter{format: format, channels: int(channels)})
		}
	}
	return fmt.Errorf("device offers none of S16_LE, S32_LE, S24_LE, S24_3LE with 1-%d channels at %d Hz (it offers %d-%d channels)",
		maxChannels, sampleRate, counts.lowest(), counts.highest())
}

// pickBuffer asks for a period of at least targetPeriod (else the largest)
// and a buffer of at most targetBuffer. HW_PARAMS then picks the smallest
// period time and, for it, the largest buffer, so both are best effort.
func (p *pcm) pickBuffer(hw *hwParams) error {
	sizes := *hw.interval(hwParamPeriodSize)
	try := *hw
	if sizes.highest() >= targetPeriod {
		try.setRange(hwParamPeriodSize, max(targetPeriod, sizes.lowest()), sizes.highest())
	} else {
		try.setInteger(hwParamPeriodSize, sizes.highest())
	}
	if ok, err := p.refine(&try); err != nil {
		return err
	} else if ok {
		*hw = try
	}
	buffers := *hw.interval(hwParamBufferSize)
	if buffers.lowest() > targetBuffer {
		return nil
	}
	try = *hw
	try.setRange(hwParamBufferSize, buffers.lowest(), min(buffers.highest(), targetBuffer))
	if ok, err := p.refine(&try); err != nil {
		return err
	} else if ok {
		*hw = try
	}
	return nil
}

// checkParams verifies what HW_PARAMS chose.
func (p *pcm) checkParams(hw *hwParams, conv converter) error {
	single := func(param int) (uint32, bool) {
		iv := hw.interval(param)
		return iv.lowest(), iv.flags&intervalEmpty == 0 && iv.lowest() == iv.highest()
	}
	rate, okRate := single(hwParamRate)
	if !okRate || rate != sampleRate || (hw.rateDen != 0 && uint64(hw.rateNum) != sampleRate*uint64(hw.rateDen)) {
		return fmt.Errorf("device chose %d Hz (%d/%d), not %d Hz", rate, hw.rateNum, hw.rateDen, sampleRate)
	}
	channels, okChannels := single(hwParamChannels)
	if !okChannels || channels != uint32(conv.channels) { //nolint:gosec // G115: at most maxChannels
		return fmt.Errorf("device chose %d channels, not %d", channels, conv.channels)
	}
	var want hwParams
	want.setMask(hwParamFormat, conv.format.alsa)
	if hw.masks[hwParamFormat] != want.masks[hwParamFormat] {
		return fmt.Errorf("device did not settle on format %s", conv.format.name)
	}
	period, okPeriod := single(hwParamPeriodSize)
	buffer, okBuffer := single(hwParamBufferSize)
	if !okPeriod || !okBuffer || period == 0 || buffer < period || buffer > maxBuffer ||
		uint64(period)*uint64(conv.frameBytes()) > maxPeriodBytes { //nolint:gosec // G115: frameBytes is positive
		return fmt.Errorf("device chose period %d and buffer %d frames", period, buffer)
	}
	p.conv, p.msbits, p.period, p.buffer = conv, hw.msbits, int(period), int(buffer)
	return nil
}

// readFrames is one non-blocking READI_FRAMES into raw.
func (p *pcm) readFrames(fd uintptr, raw []byte) (int, error) {
	var pin runtime.Pinner
	pin.Pin(&raw[0]) // the kernel writes here through a pointer inside x
	defer pin.Unpin()
	x := xferi{buf: unsafe.Pointer(&raw[0]), frames: uint(len(raw) / p.conv.frameBytes())} //nolint:gosec // G103, G115: the uapi buffer pointer; a positive count
	if err := ioctlArg(fd, ioctlReadIFrames, &x); err != nil {
		return 0, err
	}
	return x.result, nil
}

// read waits on the netpoller until the device has frames, or until
// interrupt passes the read deadline.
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

// recover restarts the stream after an overrun or suspend; other errors end
// the capture.
func (p *pcm) recover(ctx context.Context, err error, overruns *int) error {
	switch {
	case errors.Is(err, unix.EPIPE):
		*overruns++
		if *overruns == 1 || *overruns%100 == 0 {
			slog.Warn("ALSA capture overrun, audio was lost", "overruns", *overruns)
		}
	case errors.Is(err, unix.ESTRPIPE):
		slog.Warn("ALSA capture device suspended, resuming")
		// A resumed stream is running again; only a failed resume needs START.
		if p.resume(ctx) == nil {
			return nil
		}
	case errors.Is(err, unix.ENODEV), errors.Is(err, unix.ENXIO):
		return fmt.Errorf("capture device disconnected: %w", err)
	default:
		return fmt.Errorf("read capture: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.cmd(ioctlPrepare); err != nil {
		return fmt.Errorf("recover capture: prepare: %w", err)
	}
	if err := p.cmd(ioctlStart); err != nil {
		return fmt.Errorf("recover capture: start: %w", err)
	}
	return nil
}

// resume retries RESUME while the driver answers EAGAIN.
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

func (p *pcm) interrupt() {
	_ = p.f.SetReadDeadline(time.Unix(1, 0))
}

func (p *pcm) close() {
	_ = p.cmd(ioctlDrop)
	_ = p.f.Close()
}
