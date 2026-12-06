package encoder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

type fakeNativeSource struct{ io.Reader }

func (fakeNativeSource) Wait() error { return nil }

func TestOpenSourcePrefersNativeCapture(t *testing.T) {
	t.Parallel()
	errOpen := errors.New("device busy")
	tests := []struct {
		name    string
		openErr error
	}{
		{name: "opened"},
		{name: "open failed", openErr: errOpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var gotDevice string
			e := &Encoder{
				inputStartupTimeout: time.Minute,
				buildCaptureCommand: func(string, string) (string, []string, error) {
					t.Error("buildCaptureCommand called despite native capture")
					return "", nil, errors.New("unexpected")
				},
				openNativeCapture: func(_ context.Context, device string) (audio.Source, error) {
					gotDevice = device
					if tt.openErr != nil {
						return nil, tt.openErr
					}
					return fakeNativeSource{bytes.NewReader([]byte{1, 2, 3, 4})}, nil
				},
			}
			src, err := e.openSource(context.Background(), "mic-1")
			if gotDevice != "mic-1" {
				t.Fatalf("native capture opened %q, want mic-1", gotDevice)
			}
			if tt.openErr != nil {
				if !errors.Is(err, tt.openErr) || src != nil {
					t.Fatalf("openSource() = %v, %v; want nil source and %v", src, err, tt.openErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("openSource() error = %v", err)
			}
			if got, _ := io.ReadAll(src); !bytes.Equal(got, []byte{1, 2, 3, 4}) {
				t.Fatalf("source read %v, want the native capture's PCM", got)
			}
		})
	}
}

// fakeCapture follows the audio.Source contract: Read returns what feed
// writes, cancelling the open's ctx unblocks a pending Read, and Wait returns
// once capture ended, whether or not anyone reads.
type fakeCapture struct {
	*io.PipeReader
	w     *io.PipeWriter
	done  chan struct{}
	once  sync.Once
	err   error
	waits atomic.Int32 // Wait calls so far
}

func openFakeCapture(ctx context.Context) *fakeCapture {
	r, w := io.Pipe()
	c := &fakeCapture{PipeReader: r, w: w, done: make(chan struct{})}
	context.AfterFunc(ctx, func() { c.end(nil) })
	return c
}

// end stops capture with err, nil meaning a cancellation.
func (c *fakeCapture) end(err error) {
	c.once.Do(func() {
		c.err = err
		_ = c.w.CloseWithError(err)
		close(c.done)
	})
}

func (c *fakeCapture) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *fakeCapture) Wait() error {
	c.waits.Add(1)
	<-c.done
	return c.err
}

// feed writes 100 ms of silent PCM every 100 ms, chunks in total (0: until
// capture ends).
func (c *fakeCapture) feed(chunks int) {
	chunk := make([]byte, audio.BytesPerSecond/10)
	for i := 0; chunks == 0 || i < chunks; i++ {
		if _, err := c.w.Write(chunk); err != nil {
			return
		}
		select {
		case <-c.done:
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// captureOpener counts opens and records every fake capture they return.
type captureOpener struct {
	attempts atomic.Int32
	mu       sync.Mutex
	captures []*fakeCapture
	open     func(ctx context.Context, attempt int) (*fakeCapture, error)
}

func (o *captureOpener) Open(ctx context.Context, _ string) (audio.Source, error) {
	c, err := o.open(ctx, int(o.attempts.Add(1)))
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.captures = append(o.captures, c)
	o.mu.Unlock()
	return c, nil
}

func (o *captureOpener) opened() []*fakeCapture {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.captures)
}

func newNativeCaptureTestEncoder(t *testing.T, opener *captureOpener) (e *Encoder, logPath string) {
	t.Helper()
	e = newSourceLifecycleTestEncoder(t, "exit")
	e.buildCaptureCommand = func(string, string) (string, []string, error) {
		t.Error("buildCaptureCommand called despite native capture")
		return "", nil, errors.New("unexpected")
	}
	e.openNativeCapture = opener.Open
	e.backoff = util.NewBackoff(time.Millisecond, 2*time.Millisecond)
	return e, attachEventLog(t, e)
}

func receive(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNativeCaptureStopEndsBlockedReadAndRestarts(t *testing.T) {
	// A capture that opens but never delivers: the distributor's Read blocks.
	opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
		return openFakeCapture(ctx), nil
	}}
	e, _ := newNativeCaptureTestEncoder(t, opener)

	for run := 1; run <= 2; run++ {
		if err := e.Start(); err != nil {
			t.Fatalf("run %d: Start() error = %v", run, err)
		}
		waitForCondition(t, 5*time.Second, "native capture running", func() bool {
			e.mu.RLock()
			defer e.mu.RUnlock()
			return e.state == types.StateRunning && e.sourceStdout != nil && len(opener.opened()) == run
		})
		c := opener.opened()[run-1]
		if err := e.Stop(); err != nil {
			t.Fatalf("run %d: Stop() error = %v", run, err)
		}
		if got := e.State(); got != types.StateStopped {
			t.Fatalf("run %d: State() = %q, want %q", run, got, types.StateStopped)
		}
		if !c.ended() || c.waits.Load() == 0 {
			t.Fatalf("run %d: after Stop the capture ended = %t, waited = %d; want ended and waited", run, c.ended(), c.waits.Load())
		}
	}
}

func TestNativeCaptureFailureIsReopenedAndRestored(t *testing.T) {
	errUnplugged := errors.New("device unplugged")
	opener := &captureOpener{open: func(ctx context.Context, attempt int) (*fakeCapture, error) {
		c := openFakeCapture(ctx)
		if attempt == 1 {
			go func() { c.feed(2); c.end(errUnplugged) }() // Audio, then a failure.
		} else {
			go c.feed(0)
		}
		return c, nil
	}}
	e, logPath := newNativeCaptureTestEncoder(t, opener)
	e.inputStableDelay = 300 * time.Millisecond

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 10*time.Second, "input_restored logged", func() bool {
		return countEvents(t, e, logPath, eventlog.InputRestored) == 1
	})
	if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
		t.Fatalf("input_lost events = %d, want 1", got)
	}
	events, _, err := eventlog.ReadLast(logPath, eventlog.MaxReadLimit, 0, eventlog.FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	var lostError any
	for i := range events {
		if events[i].Type == eventlog.InputLost {
			details, _ := events[i].Details.(map[string]any)
			lostError = details["error"]
		}
	}
	if lostError != errUnplugged.Error() {
		t.Fatalf("input_lost error = %v, want the capture's failure %q", lostError, errUnplugged)
	}
	if status := e.Status(); status.SourceRetryCount != 0 || !status.InputReady {
		t.Fatalf("after recovery: SourceRetryCount = %d, InputReady = %t; want 0, true", status.SourceRetryCount, status.InputReady)
	}
	if c := opener.opened(); len(c) < 2 || !c[0].ended() {
		t.Fatalf("opened %d captures, want the failed one ended and reopened", len(c))
	}
}

func TestNativeCaptureOutlivesTheOpenTimeout(t *testing.T) {
	// The open bound must stop with Open: a capture that opened in time
	// keeps running past the startup timeout.
	opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
		c := openFakeCapture(ctx)
		go c.feed(0)
		return c, nil
	}}
	e, _ := newNativeCaptureTestEncoder(t, opener)
	e.inputStartupTimeout = 500 * time.Millisecond
	e.inputStableDelay = 100 * time.Millisecond

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 5*time.Second, "input ready", func() bool { return e.Status().InputReady })
	time.Sleep(3 * e.inputStartupTimeout)
	if got := opener.attempts.Load(); got != 1 {
		t.Fatalf("opens = %d, want 1: the capture was ended after opening in time", got)
	}
	if c := opener.opened()[0]; c.ended() {
		t.Fatal("a capture that opened in time was ended")
	}
}

func TestNativeCaptureWithoutAudioIsReopened(t *testing.T) {
	opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
		return openFakeCapture(ctx), nil
	}}
	e, logPath := newNativeCaptureTestEncoder(t, opener)
	e.inputStartupTimeout = 300 * time.Millisecond

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 10*time.Second, "silent capture reopened twice", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.retryCount >= 2
	})
	if got := e.Status().LastError; got != "no audio from input within 300ms" {
		t.Fatalf("LastError = %q, want the startup timeout", got)
	}
	captures := opener.opened()
	for i, c := range captures[:len(captures)-1] {
		if !c.ended() {
			t.Fatalf("capture %d was replaced without being ended", i+1)
		}
	}
	if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
		t.Fatalf("input_lost events = %d, want 1", got)
	}
}

func TestNativeCaptureOpenIsBounded(t *testing.T) {
	t.Run("open that hangs until cancelled", func(t *testing.T) {
		var returned atomic.Int32
		opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
			<-ctx.Done()
			returned.Add(1)
			return nil, ctx.Err()
		}}
		e, logPath := newNativeCaptureTestEncoder(t, opener)
		e.inputStartupTimeout = 200 * time.Millisecond
		if err := e.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		waitForCondition(t, 10*time.Second, "hung open retried", func() bool { return opener.attempts.Load() >= 3 })
		if got := e.Status().LastError; got != "audio input did not open within 200ms" {
			t.Fatalf("LastError = %q, want the open timeout", got)
		}
		if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
			t.Fatalf("input_lost events = %d, want 1", got)
		}
		// Giving up cancels the open, so every abandoned call returns.
		waitForCondition(t, 5*time.Second, "abandoned opens cancelled", func() bool {
			return returned.Load() >= 2
		})
	})

	t.Run("open that ignores cancellation, then returns a source", func(t *testing.T) {
		// Like a device ioctl that does not return on cancel: the source
		// loop gives up on it, makes no further calls while it is out, ends
		// the source it returns late, and opens again after that.
		release := make(chan struct{})
		opener := &captureOpener{open: func(ctx context.Context, attempt int) (*fakeCapture, error) {
			if attempt == 1 {
				<-release
			}
			c := openFakeCapture(ctx)
			if attempt > 1 {
				go c.feed(0)
			}
			return c, nil
		}}
		e, logPath := newNativeCaptureTestEncoder(t, opener)
		e.inputStartupTimeout = 200 * time.Millisecond
		e.inputStableDelay = 100 * time.Millisecond
		if err := e.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		waitForCondition(t, 10*time.Second, "retries refused while the open is out", func() bool {
			e.mu.RLock()
			defer e.mu.RUnlock()
			return e.retryCount >= 3
		})
		if got := e.Status().LastError; got != "audio input is still opening from an earlier attempt" {
			t.Fatalf("LastError = %q, want the pending-open refusal", got)
		}
		if got := opener.attempts.Load(); got != 1 {
			t.Fatalf("opens = %d, want 1 while the first is stuck", got)
		}
		if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
			t.Fatalf("input_lost events = %d, want 1", got)
		}

		close(release) // The stuck open returns a source nobody wants.
		waitForCondition(t, 10*time.Second, "input ready on a new open", func() bool { return e.Status().InputReady })
		late := opener.opened()[0]
		if !late.ended() || late.waits.Load() != 1 {
			t.Fatalf("late source ended = %t, waits = %d; want ended and waited once", late.ended(), late.waits.Load())
		}
		stopped := make(chan struct{})
		go func() { _ = e.Stop(); close(stopped) }()
		receive(t, stopped, "Stop")
	})

	t.Run("stop with an open that ignores cancellation", func(t *testing.T) {
		entered, release := make(chan struct{}, 1), make(chan struct{})
		defer close(release)
		opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
			entered <- struct{}{}
			<-release
			return openFakeCapture(ctx), nil
		}}
		e, _ := newNativeCaptureTestEncoder(t, opener)
		if err := e.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		receive(t, entered, "native open") // inputStartupTimeout is 30 s.
		stopped := make(chan struct{})
		go func() { _ = e.Stop(); close(stopped) }()
		receive(t, stopped, "Stop with an open still stuck")
		if got := e.State(); got != types.StateStopped {
			t.Fatalf("State() = %q, want %q", got, types.StateStopped)
		}
	})

	t.Run("stop during a hung open", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		e, _ := newNativeCaptureTestEncoder(t, opener)
		if err := e.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		receive(t, entered, "native open") // inputStartupTimeout is 30 s: only Stop can end it.
		stopped := make(chan struct{})
		go func() {
			if err := e.Stop(); err != nil {
				t.Errorf("Stop() error = %v", err)
			}
			close(stopped)
		}()
		receive(t, stopped, "Stop to cancel a hung open")
		if got := e.State(); got != types.StateStopped {
			t.Fatalf("State() = %q, want %q", got, types.StateStopped)
		}
	})
}

func TestOpenNativeReportsWhyItGaveUp(t *testing.T) {
	t.Parallel()
	hang := func(ctx context.Context, _ string) (audio.Source, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		e := &Encoder{inputStartupTimeout: 50 * time.Millisecond, openNativeCapture: hang}
		_, err := e.openNative(context.Background(), "mic")
		if err == nil || err.Error() != "audio input did not open within 50ms" {
			t.Fatalf("openNative() error = %v, want the open timeout", err)
		}
	})
	t.Run("cancelled before the timeout", func(t *testing.T) {
		t.Parallel()
		e := &Encoder{inputStartupTimeout: time.Minute, openNativeCapture: hang}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancel)
		_, err := e.openNative(ctx, "mic")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("openNative() error = %v, want context.Canceled", err)
		}
	})
}
