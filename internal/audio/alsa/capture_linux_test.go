//go:build linux

package alsa

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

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

func TestCaptureDeliversWholePeriods(t *testing.T) {
	t.Parallel()
	d, p := newFakeDevice(t)
	p.period = 4
	read := p.xfer
	p.xfer = func(fd uintptr, raw []byte) (int, error) { return read(fd, raw[:min(len(raw), 3*4)]) }
	ctx, cancel := context.WithCancel(t.Context())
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
	var got []byte
	for range 2 {
		b := make([]byte, 64)
		n, _ := c.Read(b)
		got = append(got, b[:n]...)
	}
	if !bytes.Equal(got, pcm) {
		t.Fatalf("read % x, want % x", got, pcm)
	}
	if cmds := d.commands(); len(cmds) == 0 || cmds[0] != ioctlStart {
		t.Fatalf("commands %#x, want START before reading", cmds)
	}
	cancel() // Wake must end the blocked read
	if err := c.Wait(); err != nil {
		t.Fatalf("Wait after cancel = %v, want nil", err)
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
	ctx, cancel := context.WithCancel(t.Context())
	c := start(ctx, p)
	d.fail(unix.ESTRPIPE)
	<-resuming
	cancel()
	if err := c.Wait(); err != nil {
		t.Fatalf("Wait = %v, want nil", err)
	}
	if slices.Contains(d.commands(), ioctlPrepare) {
		t.Fatalf("commands %#x: cancelled resume must not prepare", d.commands())
	}
}

func TestFailureEndsCapture(t *testing.T) {
	t.Parallel()
	frames := func(n int) func(uintptr, []byte) (int, error) {
		return func(uintptr, []byte) (int, error) { return n, nil }
	}
	tests := []struct {
		name    string
		failCmd uintptr // fails with EBADFD
		fail    error   // the transfer error
		xfer    func(uintptr, []byte) (int, error)
		want    error
		msg     string
	}{
		{name: "START", failCmd: ioctlStart, want: unix.EBADFD, msg: "start capture"},
		{name: "PREPARE after overrun", failCmd: ioctlPrepare, fail: unix.EPIPE, want: unix.EBADFD, msg: "recover capture: prepare"},
		{name: "0 frames", xfer: frames(0), msg: "device returned 0 frames"},
		{name: "-1 frames", xfer: frames(-1), msg: "device returned -1 frames"},
		{name: "5 frames", xfer: frames(5), msg: "device returned 5 frames"},
		{name: "ENODEV", fail: unix.ENODEV, want: unix.ENODEV, msg: "disconnected"},
		{name: "ENXIO", fail: unix.ENXIO, want: unix.ENXIO, msg: "disconnected"},
		{name: "EBADFD", fail: unix.EBADFD, want: unix.EBADFD, msg: "read capture"},
		{name: "EIO", fail: unix.EIO, want: unix.EIO, msg: "read capture"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d, p := newFakeDevice(t)
			d.cmd = func(r uintptr) error {
				if r == tt.failCmd {
					return unix.EBADFD
				}
				return nil
			}
			if tt.xfer != nil {
				p.xfer = tt.xfer
			}
			c := start(t.Context(), p)
			if tt.fail != nil {
				d.fail(tt.fail)
			}
			err := c.Wait()
			if err == nil || tt.want != nil && !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.msg) {
				t.Fatalf("Wait = %v, want %v containing %q", err, tt.want, tt.msg)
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
			c := start(t.Context(), p)
			d.fail(tt.fail)
			if _, err := io.ReadFull(c, make([]byte, 4)); err != nil {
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
