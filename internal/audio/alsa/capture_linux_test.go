//go:build linux

package alsa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeDevice uses a pipe to exercise the netpoller path without ALSA hardware.
type fakeDevice struct {
	dev *os.File

	mu   sync.Mutex
	cmds []uintptr
	errs []error
	cmd  func(request uintptr) error
}

func newFakeDevice(t *testing.T) (*fakeDevice, *pcm) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close(); _ = r.Close() })
	p, err := newPCM(r)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDevice{dev: w}
	p.conv = converter{format: captureFormats[0], channels: 2}
	p.period = 1
	p.xfer = func(fd uintptr, raw []byte) (int, error) {
		d.mu.Lock()
		if len(d.errs) > 0 {
			err := d.errs[0]
			d.errs = d.errs[1:]
			d.mu.Unlock()
			return 0, err
		}
		d.mu.Unlock()
		n, err := unix.Read(int(fd), raw)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, unix.ENODEV
		}
		return n / 4, nil
	}
	p.cmd = func(request uintptr) error {
		d.mu.Lock()
		d.cmds = append(d.cmds, request)
		hook := d.cmd
		d.mu.Unlock()
		if hook != nil {
			return hook(request)
		}
		return nil
	}
	return d, p
}

func (d *fakeDevice) fail(errs ...error) {
	d.mu.Lock()
	d.errs = append(d.errs, errs...)
	d.mu.Unlock()
	// Wake the reader: a transfer error is only seen after readiness.
	_, _ = d.dev.Write([]byte{0, 0, 0, 0})
}

func (d *fakeDevice) commands() []uintptr {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.cmds)
}

func readFull(t *testing.T, c *Capture, n int) []byte {
	t.Helper()
	got := make([]byte, n)
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(c, got); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not return")
	}
	return got
}

func waitDone(t *testing.T, c *Capture) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
		return nil
	}
}

func TestCaptureDeliversAudio(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	c := start(ctx, p)
	pcm := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if _, err := d.dev.Write(pcm); err != nil {
		t.Fatal(err)
	}
	if got := readFull(t, c, len(pcm)); !bytes.Equal(got, pcm) {
		t.Fatalf("read % x, want % x", got, pcm)
	}
	if cmds := d.commands(); len(cmds) == 0 || cmds[0] != ioctlStart {
		t.Fatalf("commands %#x, want START before reading", cmds)
	}
	cancel()
	if err := waitDone(t, c); err != nil {
		t.Fatalf("Wait after cancel = %v, want nil", err)
	}
}

func TestPartialReadsMakeWholePeriods(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	p.period = 4
	read := p.xfer
	p.xfer = func(fd uintptr, raw []byte) (int, error) { return read(fd, raw[:min(len(raw), 3*4)]) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := start(ctx, p)
	if _, err := d.dev.Write(make([]byte, 2*4*4)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := c.Read(make([]byte, 64)); n != 16 || err != nil {
			t.Fatalf("Read = %d, %v; want one whole period of 16 bytes", n, err)
		}
	}
}

func TestCancelDuringCleanupKeepsFailure(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	release := p.release
	p.release = func() { cancel(); release() }
	c := start(ctx, p)
	d.fail(unix.EIO)
	if err := waitDone(t, c); !errors.Is(err, unix.EIO) {
		t.Fatalf("Wait = %v, want EIO", err)
	}
}

func TestCancelEndsPendingReadAndWait(t *testing.T) {
	t.Parallel()
	_, p := newFakeDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	c := start(ctx, p)
	readErr := make(chan error, 1)
	go func() { _, err := c.Read(make([]byte, 64)); readErr <- err }()
	time.Sleep(50 * time.Millisecond) // let both block
	cancel()
	select {
	case err := <-readErr:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("pending Read = %v, want io.EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending Read did not return after cancel")
	}
	if err := waitDone(t, c); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if err := p.f.SetReadDeadline(time.Time{}); err == nil {
		t.Fatal("device file still open after Wait")
	}
}

func TestUnreadCaptureDropsAndStillEnds(t *testing.T) {
	t.Parallel()
	_, p := newFakeDevice(t)
	p.period = sampleRate / 10
	var reads atomic.Int32
	readMany := make(chan struct{})
	p.xfer = func(_ uintptr, raw []byte) (int, error) {
		if reads.Add(1) == 50 { // well past the one-second queue
			close(readMany)
		}
		return len(raw) / 4, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := start(ctx, p)
	<-readMany
	cancel()
	if err := waitDone(t, c); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if got, err := io.ReadAll(c); err != nil || len(got) != cap(c.chunks)*sampleRate/10*4 {
		t.Fatalf("ReadAll after cancel = %d bytes, %v; want the full queue", len(got), err)
	}
}

func TestCancelDuringResume(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	resuming := make(chan struct{}, 1)
	d.cmd = func(request uintptr) error {
		if request == ioctlResume {
			select {
			case resuming <- struct{}{}:
			default:
			}
			return unix.EAGAIN
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := start(ctx, p)
	d.fail(unix.ESTRPIPE)
	<-resuming
	cancel()
	if err := waitDone(t, c); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if slices.Contains(d.commands(), ioctlPrepare) {
		t.Fatalf("commands %#x: cancelled resume must not prepare", d.commands())
	}
}

func TestBadStartOrFrameCountEndsCapture(t *testing.T) {
	t.Parallel()
	t.Run("START fails", func(t *testing.T) {
		t.Parallel()
		d, p := newFakeDevice(t)
		d.cmd = func(request uintptr) error {
			if request == ioctlStart {
				return unix.EIO
			}
			return nil
		}
		if err := waitDone(t, start(context.Background(), p)); !errors.Is(err, unix.EIO) {
			t.Fatalf("Wait = %v, want EIO", err)
		}
	})
	for _, frames := range []int{0, -1, 5} {
		t.Run(fmt.Sprintf("%d frames", frames), func(t *testing.T) {
			t.Parallel()
			_, p := newFakeDevice(t)
			p.xfer = func(uintptr, []byte) (int, error) { return frames, nil }
			if err := waitDone(t, start(context.Background(), p)); err == nil || !strings.Contains(err.Error(), "frames") {
				t.Fatalf("Wait = %v, want a frame count error", err)
			}
		})
	}
}

func TestCancelledBeforeStart(t *testing.T) {
	t.Parallel()
	_, p := newFakeDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := start(ctx, p)
	if err := waitDone(t, c); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if _, err := c.Read(make([]byte, 4)); !errors.Is(err, io.EOF) {
		t.Fatalf("Read = %v, want io.EOF", err)
	}
}

func TestDisconnectEndsCapture(t *testing.T) {
	t.Parallel()
	for _, errno := range []error{unix.ENODEV, unix.ENXIO, unix.EBADFD, unix.EIO} {
		t.Run(errno.Error(), func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			c := start(context.Background(), p)
			d.fail(errno)
			_, readErr := io.ReadAll(c)
			err := waitDone(t, c)
			if !errors.Is(err, errno) || !errors.Is(readErr, errno) {
				t.Fatalf("Wait = %v, Read = %v; want both to carry %v", err, readErr, errno)
			}
			unplugged := errors.Is(errno, unix.ENODEV) || errors.Is(errno, unix.ENXIO)
			if strings.Contains(err.Error(), "disconnected") != unplugged {
				t.Fatalf("Wait = %v; disconnected should be named only for ENODEV and ENXIO", err)
			}
		})
	}
}

func TestOverrunRestartsStream(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := start(ctx, p)
	d.fail(unix.EPIPE)
	if got := readFull(t, c, 4); !bytes.Equal(got, []byte{0, 0, 0, 0}) {
		t.Fatalf("audio after overrun = % x", got)
	}
	want := []uintptr{ioctlStart, ioctlPrepare, ioctlStart}
	if got := d.commands(); !slices.Equal(got, want) {
		t.Fatalf("commands %#x, want %#x", got, want)
	}
}

func TestSuspendResumes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		resumes []error
		want    []uintptr
	}{
		{
			name:    "resumed after EAGAIN",
			resumes: []error{unix.EAGAIN, nil},
			want:    []uintptr{ioctlStart, ioctlResume, ioctlResume},
		},
		{
			name:    "no resume support",
			resumes: []error{unix.ENOSYS},
			want:    []uintptr{ioctlStart, ioctlResume, ioctlPrepare, ioctlStart},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			var mu sync.Mutex
			resumes := slices.Clone(tt.resumes)
			d.cmd = func(request uintptr) error {
				if request != ioctlResume {
					return nil
				}
				mu.Lock()
				defer mu.Unlock()
				err := resumes[0]
				resumes = resumes[1:]
				return err
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := start(ctx, p)
			d.fail(unix.ESTRPIPE)
			readFull(t, c, 4)
			if got := d.commands(); !slices.Equal(got, tt.want) {
				t.Fatalf("commands %#x, want %#x", got, tt.want)
			}
		})
	}
}

func TestFailedRecoveryEndsCapture(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	d.cmd = func(request uintptr) error {
		if request == ioctlPrepare {
			return unix.EBADFD
		}
		return nil
	}
	c := start(context.Background(), p)
	d.fail(unix.EPIPE)
	if err := waitDone(t, c); !errors.Is(err, unix.EBADFD) {
		t.Fatalf("Wait = %v, want the PREPARE error", err)
	}
}

func TestDevicesWithoutCards(t *testing.T) {
	devDir = t.TempDir()
	t.Cleanup(func() { devDir = "/dev/snd" })
	if devices, err := Devices(); len(devices) != 0 || err != nil {
		t.Fatalf("Devices() = %v, %v; want none", devices, err)
	}
	if _, err := Open(context.Background(), "default:CARD=missing"); err == nil {
		t.Fatal("Open of a missing card succeeded")
	}
	if _, err := Open(context.Background(), "hw:3,0"); err == nil {
		t.Fatal("Open of a missing card index succeeded")
	}
}
