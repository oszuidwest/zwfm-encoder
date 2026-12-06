package wasapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// fakeSession hands out results and fails once woken, as a device may while
// capture stops; a busy one always has audio.
type fakeSession struct {
	results chan fakeResult
	woken   chan struct{}
	busy    bool
	wakes   atomic.Int32
	closes  atomic.Int32
}

type fakeResult struct {
	pcm []byte
	err error
}

func newFakeSession(results ...fakeResult) *fakeSession {
	s := &fakeSession{results: make(chan fakeResult, len(results)), woken: make(chan struct{})}
	for _, r := range results {
		s.results <- r
	}
	return s
}

func (s *fakeSession) next() ([]byte, error) {
	if s.busy {
		return []byte{0, 0, 0, 0}, nil
	}
	select {
	case r := <-s.results:
		return r.pcm, r.err
	case <-s.woken:
		return nil, errors.New("device failed while stopping")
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

// Synctest fails a test whose goroutines all block, so a missed wake or End
// fails instead of hanging.

func TestCaptureCancelWakesPendingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeSession(fakeResult{pcm: []byte{1, 2}}, fakeResult{}, fakeResult{pcm: []byte{3, 4}})
		ctx, cancel := context.WithCancel(t.Context())
		src, err := start(ctx, opened(s))
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 4)
		if _, err := io.ReadFull(src, got); err != nil || !bytes.Equal(got, []byte{1, 2, 3, 4}) {
			t.Fatalf("read %v, %v; want [1 2 3 4]", got, err)
		}
		read := make(chan error)
		go func() { _, err := src.Read(got); read <- err }()
		synctest.Wait() // Read and next both wait
		cancel()
		if err := <-read; !errors.Is(err, io.EOF) {
			t.Fatalf("pending Read = %v, want io.EOF after cancel", err)
		}
		if err := src.Wait(); err != nil || s.closes.Load() != 1 {
			t.Fatalf("Wait() = %v with %d closes, want nil and 1", err, s.closes.Load())
		}
	})
}

func TestCaptureCancelStopsBusySession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeSession()
		s.busy = true
		ctx, cancel := context.WithCancel(t.Context())
		src, err := start(ctx, opened(s))
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, src) }()
		cancel()
		if err := src.Wait(); err != nil || s.closes.Load() != 1 {
			t.Fatalf("Wait() = %v with %d closes, want nil and 1", err, s.closes.Load())
		}
	})
}

func TestCaptureFailureEndsAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errGone := errors.New("device invalidated")
		s := newFakeSession(fakeResult{err: errGone})
		ctx, cancel := context.WithCancel(t.Context())
		src, err := start(ctx, opened(s))
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Wait(); !errors.Is(err, errGone) || s.closes.Load() != 1 {
			t.Fatalf("Wait() = %v with %d closes, want %v after 1", err, s.closes.Load(), errGone)
		}
		if _, err := src.Read(make([]byte, 4)); !errors.Is(err, errGone) {
			t.Fatalf("Read() = %v, want %v", err, errGone)
		}
		cancel()
		synctest.Wait()
		if n := s.wakes.Load(); n != 0 {
			t.Fatalf("closed session woken %d times, want 0", n)
		}
	})
}

func TestStart(t *testing.T) {
	t.Run("open fails", func(t *testing.T) {
		errDenied := errors.New("access denied")
		src, err := start(t.Context(), func() (session, error) { return nil, errDenied })
		if src != nil || !errors.Is(err, errDenied) {
			t.Fatalf("start() = %v, %v; want nil, %v", src, err, errDenied)
		}
	})
	t.Run("cancelled while opening", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newFakeSession()
			ctx, cancel := context.WithCancel(t.Context())
			src, err := start(ctx, func() (session, error) { cancel(); return s, nil })
			if err != nil {
				t.Fatal(err)
			}
			if err := src.Wait(); err != nil || s.closes.Load() != 1 {
				t.Fatalf("Wait() = %v with %d closes, want nil and 1", err, s.closes.Load())
			}
		})
	})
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
