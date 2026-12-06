package wasapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSession hands out queued results, then blocks until woken.
type fakeSession struct {
	results chan fakeResult
	woken   chan struct{}
	wakes   atomic.Int32
	closes  atomic.Int32
}

type fakeResult struct {
	pcm []byte
	err error
}

func newFakeSession(results ...fakeResult) *fakeSession {
	s := &fakeSession{results: make(chan fakeResult, len(results)+1), woken: make(chan struct{})}
	for _, r := range results {
		s.results <- r
	}
	return s
}

func (s *fakeSession) next() ([]byte, error) {
	select {
	case r := <-s.results:
		return r.pcm, r.err
	case <-s.woken:
		return nil, nil
	}
}

func (s *fakeSession) wake() {
	if s.wakes.Add(1) == 1 {
		close(s.woken)
	}
}

func (s *fakeSession) close() { s.closes.Add(1) }

func opened(s *fakeSession) func() (session, error) {
	return func() (session, error) { return s, nil }
}

// within fails the test when f does not return within a second.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestCaptureReadsUntilClosed(t *testing.T) {
	t.Parallel()
	s := newFakeSession(fakeResult{pcm: []byte{1, 2}}, fakeResult{}, fakeResult{pcm: []byte{3, 4}})
	c, err := start(context.Background(), opened(s))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, []byte{1, 2, 3, 4}) {
		t.Fatalf("read %v, %v; want [1 2 3 4]", got, err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	if _, err := c.Read(got); !errors.Is(err, io.EOF) {
		t.Fatalf("Read after Close = %v, want io.EOF", err)
	}
	if n := s.closes.Load(); n != 1 {
		t.Fatalf("session closed %d times, want 1", n)
	}
}

func TestCaptureCancelInterruptsPendingRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		queue []fakeResult
	}{
		// next blocks: nothing captured yet.
		{name: "waiting for audio"},
		// Write blocks: audio captured, nobody reading yet.
		{name: "audio unread", queue: []fakeResult{{pcm: []byte{1, 2, 3, 4}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newFakeSession(tt.queue...)
			ctx, cancel := context.WithCancel(context.Background())
			c, err := start(ctx, opened(s))
			if err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- c.Wait() }() // Wait runs alongside Read, as in the encoder
			if tt.queue == nil {
				read := make(chan error, 1)
				go func() { _, err := c.Read(make([]byte, 4)); read <- err }()
				time.Sleep(20 * time.Millisecond) // let Read block
				cancel()
				within(t, "pending Read", func() {
					if err := <-read; !errors.Is(err, io.EOF) {
						t.Errorf("pending Read = %v, want io.EOF", err)
					}
				})
			} else {
				time.Sleep(20 * time.Millisecond) // let the Write block
				cancel()
			}
			within(t, "Wait", func() {
				if err := <-waited; err != nil {
					t.Errorf("Wait() = %v, want nil after cancel", err)
				}
			})
			if n := s.closes.Load(); n != 1 {
				t.Fatalf("session closed %d times, want 1", n)
			}
		})
	}
}

func TestCaptureFailureEndsReadAndWait(t *testing.T) {
	t.Parallel()
	errGone := errors.New("device invalidated")
	s := newFakeSession(fakeResult{err: errGone})
	c, err := start(context.Background(), opened(s))
	if err != nil {
		t.Fatal(err)
	}
	// Wait returns without any Read.
	within(t, "Wait", func() {
		if err := c.Wait(); !errors.Is(err, errGone) {
			t.Errorf("Wait() = %v, want %v", err, errGone)
		}
	})
	if _, err := c.Read(make([]byte, 4)); !errors.Is(err, errGone) {
		t.Fatalf("Read() = %v, want %v", err, errGone)
	}
	if n := s.closes.Load(); n != 1 {
		t.Fatalf("session closed %d times, want 1", n)
	}
}

func TestCaptureWithoutReaderKeepsNewestAudio(t *testing.T) {
	t.Parallel()
	errGone := errors.New("device invalidated")
	const chunkBytes = 1920 // 10 ms
	kept := maxQueuedBytes / chunkBytes
	total := kept + 5
	var queue []fakeResult
	for i := range total {
		queue = append(queue, fakeResult{pcm: bytes.Repeat([]byte{byte(i)}, chunkBytes)})
	}
	queue = append(queue, fakeResult{err: errGone})
	c, err := start(context.Background(), opened(newFakeSession(queue...)))
	if err != nil {
		t.Fatal(err)
	}
	within(t, "Wait without Read", func() {
		if err := c.Wait(); !errors.Is(err, errGone) {
			t.Errorf("Wait() = %v, want %v", err, errGone)
		}
	})
	got, err := io.ReadAll(c)
	if !errors.Is(err, errGone) {
		t.Fatalf("ReadAll error = %v, want %v", err, errGone)
	}
	if len(got) != maxQueuedBytes || got[0] != byte(total-kept) || got[len(got)-1] != byte(total-1) {
		t.Fatalf("read %d bytes from chunk %d to %d; want the newest %d chunks", len(got), got[0], got[len(got)-1], kept)
	}
}

func TestStartSetup(t *testing.T) {
	errDenied := errors.New("access denied")
	tests := []struct {
		name    string
		openErr error
		cancel  bool // cancel ctx while setup hangs
		wantErr string
	}{
		{name: "open fails", openErr: errDenied, wantErr: "access denied"},
		{name: "cancelled while opening", cancel: true, wantErr: context.Canceled.Error()},
		{name: "setup times out", wantErr: "did not finish within"},
	}
	// The cases run in order, holding no setup slot between them.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Not parallel: the timeout case shortens the package-wide setupTimeout.
			if tt.wantErr == "did not finish within" {
				old := setupTimeout
				setupTimeout = 20 * time.Millisecond
				t.Cleanup(func() { setupTimeout = old })
			}
			s := newFakeSession()
			release := make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			open := func() (session, error) {
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				<-release // a hung audio service
				return s, nil
			}
			if tt.cancel {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			var c *Capture
			var err error
			within(t, "start", func() { c, err = start(ctx, open) })
			if c != nil || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("start() = %v, %v; want error containing %q", c, err, tt.wantErr)
			}
			if tt.wantErr == "did not finish within" {
				// The hung setup keeps the only slot: the next start does not open.
				_, err := start(context.Background(), func() (session, error) {
					t.Error("second setup ran while the first had not returned")
					return nil, errors.New("unexpected")
				})
				if err == nil || !strings.Contains(err.Error(), "has not returned") {
					t.Errorf("start() during a hung setup = %v, want the slot error", err)
				}
			}
			close(release)
			if tt.openErr != nil {
				return
			}
			// The stream that opens after start gave up is closed, not run.
			deadline := time.Now().Add(time.Second)
			for s.closes.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if n := s.closes.Load(); n != 1 {
				t.Fatalf("abandoned session closed %d times, want 1", n)
			}
		})
	}
}

// A session that always has audio must still stop: run checks ctx between
// calls to next.
func TestCaptureStopsBusySession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	busy := &busySession{}
	c, err := start(ctx, func() (session, error) { return busy, nil })
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, c) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	within(t, "Wait", func() {
		if err := c.Wait(); err != nil {
			t.Errorf("Wait() = %v, want nil", err)
		}
	})
	if !busy.closed.Load() {
		t.Fatal("busy session not closed")
	}
}

// busySession returns audio on every call and never waits.
type busySession struct{ closed atomic.Bool }

func (*busySession) next() ([]byte, error) { return []byte{0, 0, 0, 0}, nil }
func (*busySession) wake()                 {}
func (s *busySession) close()              { s.closed.Store(true) }

// Cancellation that races the end of setup either returns no capture or one
// that ends at once; the stream is closed exactly once either way.
func TestStartCancelledAsSetupFinishes(t *testing.T) {
	t.Parallel()
	for range 50 {
		s := newFakeSession()
		ctx, cancel := context.WithCancel(context.Background())
		c, err := start(ctx, func() (session, error) { cancel(); return s, nil })
		if err == nil {
			within(t, "Wait", func() {
				if err := c.Wait(); err != nil {
					t.Errorf("Wait() = %v, want nil", err)
				}
			})
		}
		deadline := time.Now().Add(time.Second)
		for s.closes.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if n := s.closes.Load(); n != 1 {
			t.Fatalf("session closed %d times, want 1", n)
		}
	}
}

func TestStartRefusesCancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	_, err := start(ctx, func() (session, error) { called = true; return newFakeSession(), nil })
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("start() error = %v, opened = %t; want context.Canceled without opening", err, called)
	}
}

func TestFindByDirectShowName(t *testing.T) {
	t.Parallel()
	devices := []Device{
		{ID: "a", Name: "Microphone (Realtek High Definition Audio)"},
		{ID: "b", Name: "Line In (Realtek High Definition Audio)"},
		{ID: "c", Name: "Microphone (USB Audio CODEC)"},
		{ID: "e", Name: "Mic 🎙 (Studio Interface Model X1)"},
		{ID: "f", Name: "Mic 🎙 (Studio Interface Model X2)"},
		{ID: "g", Name: "Headset Microphone"},
		{ID: "h", Name: "Headset Microphone"},
		{ID: "i", Name: "Inputs (Studio Interface Model 2)"},
		{ID: "j", Name: "Line 1-2 (Audient iD4 USB Inter"},
		{ID: "k", Name: "Line 1-2 (Audient iD4 USB Interface)"},
	}
	tests := []struct {
		name    string
		legacy  string
		wantID  string
		wantCut bool
		wantErr string
	}{
		{name: "exact name", legacy: "Microphone (USB Audio CODEC)", wantID: "c"},
		{name: "exact name shared", legacy: "Headset Microphone", wantErr: "matches 2 devices"},
		{name: "truncated by DirectShow", legacy: "Microphone (Realtek High Defini", wantID: "a", wantCut: true},
		// The old device list trimmed the space the truncation ended on.
		{name: "truncated before a space", legacy: "Inputs (Studio Interface Model", wantID: "i", wantCut: true},
		{name: "truncated into two devices", legacy: "Mic 🎙 (Studio Interface Model", wantErr: "matches 2 devices"},
		{name: "exact and truncated collide", legacy: "Line 1-2 (Audient iD4 USB Inter", wantErr: "matches 2 devices"},
		{name: "short prefix is no match", legacy: "Microphone", wantErr: "not found"},
		{name: "gone", legacy: "Stereo Mix (Realtek High Defini", wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, cut, err := FindByDirectShowName(devices, tt.legacy)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("FindByDirectShowName(%q) = %+v, %v; want error containing %q", tt.legacy, got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got.ID != tt.wantID || cut != tt.wantCut {
				t.Fatalf("FindByDirectShowName(%q) = %+v, %t, %v; want ID %q, truncated %t", tt.legacy, got, cut, err, tt.wantID, tt.wantCut)
			}
		})
	}
}

func TestTruncateUTF16(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"Microphone (Realtek High Definition Audio)", "Microphone (Realtek High Defini"},
		{"short", "short"},
		// The emoji takes two units: 30 units fit, the 31st would split it.
		{"Microphone (Realtek High Defin🎙)", "Microphone (Realtek High Defin"},
	}
	for _, tt := range tests {
		if got := truncateUTF16(tt.in, directShowNameUnits); got != tt.want {
			t.Errorf("truncateUTF16(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
