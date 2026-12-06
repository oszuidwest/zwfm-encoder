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

// within fails the test when f does not return in time.
func within[T any](t *testing.T, f func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- f() }()
	select {
	case v := <-done:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("capture did not return")
		var zero T
		return zero
	}
}

func TestCaptureDeliversWholePeriods(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	p.period = 4
	read := p.xfer
	p.xfer = func(fd uintptr, raw []byte) (int, error) { return read(fd, raw[:min(len(raw), 3*4)]) }
	ctx, cancel := context.WithCancel(context.Background())
	c := start(ctx, p)
	pcm := make([]byte, 2*4*4)
	for i := range pcm {
		pcm[i] = byte(i)
	}
	if _, err := d.dev.Write(pcm); err != nil {
		t.Fatal(err)
	}
	// Each Read returns at most one queued chunk, so two Reads get all the
	// audio only if each chunk is a whole period.
	got := within(t, func() []byte {
		var got []byte
		for range 2 {
			b := make([]byte, 64)
			n, _ := c.Read(b)
			got = append(got, b[:n]...)
		}
		return got
	})
	if !bytes.Equal(got, pcm) {
		t.Fatalf("read % x, want % x", got, pcm)
	}
	if cmds := d.commands(); len(cmds) == 0 || cmds[0] != ioctlStart {
		t.Fatalf("commands %#x, want START before reading", cmds)
	}
	cancel()
	if err := within(t, c.Wait); err != nil {
		t.Fatalf("Wait after cancel = %v, want nil", err)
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
	if err := within(t, c.Wait); !errors.Is(err, unix.EIO) {
		t.Fatalf("Wait = %v, want EIO", err)
	}
}

func TestCancelReleasesDevice(t *testing.T) {
	t.Parallel()
	for _, beforeStart := range []bool{true, false} {
		t.Run(fmt.Sprintf("before start %v", beforeStart), func(t *testing.T) {
			t.Parallel()
			_, p := newFakeDevice(t)
			release := p.release
			p.release = func() { time.Sleep(20 * time.Millisecond); release() } // Wait must outlast it
			ctx, cancel := context.WithCancel(context.Background())
			if beforeStart {
				cancel()
			}
			c := start(ctx, p)
			time.Sleep(50 * time.Millisecond) // let the pump block in a read
			cancel()
			if err := within(t, c.Wait); err != nil {
				t.Fatalf("Wait = %v, want nil", err)
			}
			if err := p.f.SetReadDeadline(time.Time{}); err == nil {
				t.Fatal("device file still open after Wait")
			}
		})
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
	if err := within(t, c.Wait); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if slices.Contains(d.commands(), ioctlPrepare) {
		t.Fatalf("commands %#x: cancelled resume must not prepare", d.commands())
	}
}

func TestFailedCommandEndsCapture(t *testing.T) {
	t.Parallel()
	for name, request := range map[string]uintptr{"START": ioctlStart, "PREPARE after overrun": ioctlPrepare} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			d.cmd = func(r uintptr) error {
				if r == request {
					return unix.EBADFD
				}
				return nil
			}
			c := start(context.Background(), p)
			d.fail(unix.EPIPE)
			if err := within(t, c.Wait); !errors.Is(err, unix.EBADFD) {
				t.Fatalf("Wait = %v, want the %s error", err, name)
			}
		})
	}
}

func TestBadFrameCountEndsCapture(t *testing.T) {
	t.Parallel()
	for _, frames := range []int{0, -1, 5} {
		t.Run(fmt.Sprintf("%d frames", frames), func(t *testing.T) {
			t.Parallel()
			_, p := newFakeDevice(t)
			p.xfer = func(uintptr, []byte) (int, error) { return frames, nil }
			if err := within(t, start(context.Background(), p).Wait); err == nil || !strings.Contains(err.Error(), "frames") {
				t.Fatalf("Wait = %v, want a frame count error", err)
			}
		})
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
			err := within(t, c.Wait)
			if !errors.Is(err, errno) {
				t.Fatalf("Wait = %v, want %v", err, errno)
			}
			unplugged := errors.Is(errno, unix.ENODEV) || errors.Is(errno, unix.ENXIO)
			if strings.Contains(err.Error(), "disconnected") != unplugged {
				t.Fatalf("Wait = %v; disconnected should be named only for ENODEV and ENXIO", err)
			}
		})
	}
}

func TestRecoveryRestartsStream(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		fail    error
		resumes []error
		want    []uintptr
	}{
		{
			name: "overrun",
			fail: unix.EPIPE,
			want: []uintptr{ioctlStart, ioctlPrepare, ioctlStart},
		},
		{
			name:    "suspend resumed after EAGAIN",
			fail:    unix.ESTRPIPE,
			resumes: []error{unix.EAGAIN, nil},
			want:    []uintptr{ioctlStart, ioctlResume, ioctlResume},
		},
		{
			name:    "suspend without resume support",
			fail:    unix.ESTRPIPE,
			resumes: []error{unix.ENOSYS},
			want:    []uintptr{ioctlStart, ioctlResume, ioctlPrepare, ioctlStart},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			resumes := tt.resumes
			d.cmd = func(request uintptr) error { // only the pump calls it
				if request != ioctlResume {
					return nil
				}
				err := resumes[0]
				resumes = resumes[1:]
				return err
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := start(ctx, p)
			d.fail(tt.fail)
			if err := within(t, func() error { _, err := io.ReadFull(c, make([]byte, 4)); return err }); err != nil {
				t.Fatalf("Read after recovery = %v", err)
			}
			if got := d.commands(); !slices.Equal(got, tt.want) {
				t.Fatalf("commands %#x, want %#x", got, tt.want)
			}
		})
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
