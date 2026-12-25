package encoder

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// fakeCapture is a native source on the real capture queue.
type fakeCapture struct {
	*capture.Queue
	done  chan struct{}
	once  sync.Once
	waits atomic.Int32
}

func openFakeCapture(ctx context.Context) *fakeCapture {
	c := &fakeCapture{Queue: capture.NewQueue(), done: make(chan struct{})}
	context.AfterFunc(ctx, func() { c.end(nil) })
	return c
}

// end ends capture with err; nil means cancelled.
func (c *fakeCapture) end(err error) {
	c.once.Do(func() {
		c.End(err)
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
	return c.Queue.Wait()
}

// feed queues silent PCM; zero chunks means until capture ends.
func (c *fakeCapture) feed(chunks int) {
	chunk := make([]byte, audio.BytesPerSecond/10)
	for i := 0; chunks == 0 || i < chunks; i++ {
		c.Push(chunk)
		select {
		case <-c.done:
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// fakeOpen opens a fake capture: "exit" fails at once, "pcm" delivers silence
// until cancelled, "burst" delivers PCM spanning 3.2 s with a 2.5 s pause and
// then nothing, and any other mode delivers nothing until cancelled.
func fakeOpen(mode string) func(context.Context, string) (audio.Source, error) {
	return func(ctx context.Context, _ string) (audio.Source, error) {
		c := openFakeCapture(ctx)
		switch mode {
		case "exit":
			c.end(errors.New("capture failed"))
		case "pcm":
			go c.feed(0)
		case "burst":
			go func() {
				for _, pause := range []time.Duration{100, 100, 2500, 100, 100, 100, 100, 100, 100} {
					c.Push(make([]byte, audio.BytesPerSecond/10))
					select {
					case <-c.done:
						return
					case <-time.After(pause * time.Millisecond):
					}
				}
			}()
		}
		return c, nil
	}
}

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
	e = newSourceLifecycleTestEncoder(t)
	e.OpenNativeCapture = opener.Open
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
	t.Parallel()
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
	t.Parallel()
	errUnplugged := errors.New("device unplugged")
	opener := &captureOpener{open: func(ctx context.Context, attempt int) (*fakeCapture, error) {
		c := openFakeCapture(ctx)
		if attempt <= 3 {
			go func() { c.feed(2); c.end(errUnplugged) }()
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
	events, _, err := eventlog.ReadLast(logPath, eventlog.MaxReadLimit, 0, eventlog.FilterInput)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	if len(events) != 2 || events[0].Type != eventlog.InputRestored || events[1].Type != eventlog.InputLost {
		t.Fatalf("input events = %+v, want input_restored after one input_lost", events)
	}
	restored, _ := events[0].Details.(map[string]any)
	if lost, _ := events[1].Details.(map[string]any); lost["error"] != errUnplugged.Error() {
		t.Fatalf("input_lost error = %v, want the capture's failure %q", lost["error"], errUnplugged)
	}
	if restored["input"] != "test-device" {
		t.Fatalf("input_restored input = %v, want test-device", restored["input"])
	}
	if duration, _ := restored["duration_ms"].(float64); duration <= 0 {
		t.Fatalf("input_restored duration_ms = %v, want > 0", restored["duration_ms"])
	}
	if status := e.Status(); status.SourceRetryCount != 0 || status.Input != types.InputReady {
		t.Fatalf("after recovery: SourceRetryCount = %d, Input = %q; want 0, ready", status.SourceRetryCount, status.Input)
	}
	if c := opener.opened(); len(c) < 2 || !c[0].ended() {
		t.Fatalf("opened %d captures, want the failed one ended and reopened", len(c))
	}
}

func TestNativeCaptureOutlivesTheOpenTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
		waitForCondition(t, 5*time.Second, "input ready", func() bool { return e.Status().Input == types.InputReady })
		time.Sleep(3 * e.inputStartupTimeout)
		if got := opener.attempts.Load(); got != 1 {
			t.Fatalf("opens = %d, want 1: the capture was ended after opening in time", got)
		}
		if c := opener.opened()[0]; c.ended() {
			t.Fatal("a capture that opened in time was ended")
		}
	})
}

func TestNativeCaptureWithoutAudioIsReopened(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
			return openFakeCapture(ctx), nil
		}}
		e, logPath := newNativeCaptureTestEncoder(t, opener)
		e.inputStableDelay = time.Millisecond
		e.inputStartupTimeout = 300 * time.Millisecond

		if err := e.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		waitForCondition(t, 10*time.Second, "silent capture reopened twice", func() bool {
			e.mu.RLock()
			defer e.mu.RUnlock()
			return e.retryCount >= 2
		})
		if status := e.Status(); status.LastError != "no audio from input within 300ms" || status.Input == types.InputReady {
			t.Fatalf("Status() LastError = %q, Input = %q; want the startup timeout, not ready", status.LastError, status.Input)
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
		if got := countEvents(t, e, logPath, eventlog.InputRestored); got != 0 {
			t.Fatalf("input_restored events = %d, want 0 for a source that never delivered audio", got)
		}
	})
}

func TestNativeCaptureOpenIsBounded(t *testing.T) {
	t.Parallel()
	t.Run("open that hangs until cancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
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
			waitForCondition(t, 10*time.Second, "hung open retried with the open timeout", func() bool {
				return opener.attempts.Load() >= 3 && e.Status().LastError == "audio input did not open within 200ms"
			})
			if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
				t.Fatalf("input_lost events = %d, want 1", got)
			}
			waitForCondition(t, 5*time.Second, "abandoned opens cancelled", func() bool {
				return returned.Load() >= 2
			})
		})
	})

	t.Run("open that ignores cancellation, then returns a source", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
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

			close(release)
			waitForCondition(t, 10*time.Second, "input ready on a new open", func() bool { return e.Status().Input == types.InputReady })
			late := opener.opened()[0]
			if !late.ended() || late.waits.Load() != 1 {
				t.Fatalf("late source ended = %t, waits = %d; want ended and waited once", late.ended(), late.waits.Load())
			}
			stopped := make(chan struct{})
			go func() { _ = e.Stop(); close(stopped) }()
			receive(t, stopped, "Stop")
		})
	})

	for _, honoursCtx := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop during a hung open, honours ctx %t", honoursCtx), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}, 1), make(chan struct{})
				defer close(release)
				opener := &captureOpener{open: func(ctx context.Context, _ int) (*fakeCapture, error) {
					entered <- struct{}{}
					if honoursCtx {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					<-release
					return openFakeCapture(ctx), nil
				}}
				e, _ := newNativeCaptureTestEncoder(t, opener)
				if err := e.Start(); err != nil {
					t.Fatalf("Start() error = %v", err)
				}
				receive(t, entered, "native open")
				stopped := make(chan struct{})
				go func() {
					if err := e.Stop(); err != nil && honoursCtx {
						t.Errorf("Stop() error = %v", err)
					}
					close(stopped)
				}()
				receive(t, stopped, "Stop with the open still out")
				if got := e.State(); got != types.StateStopped {
					t.Fatalf("State() = %q, want %q", got, types.StateStopped)
				}
			})
		})
	}
}

func TestOpenNativePassesTheDeviceAndAFailure(t *testing.T) {
	t.Parallel()
	errBusy := errors.New("device busy")
	var device string
	e := &Encoder{inputStartupTimeout: time.Minute, OpenNativeCapture: func(_ context.Context, d string) (audio.Source, error) {
		device = d
		return (*fakeCapture)(nil), errBusy // a typed nil must not leak out
	}}
	if src, err := e.openNative(context.Background(), "mic-1"); src != nil || !errors.Is(err, errBusy) || device != "mic-1" {
		t.Fatalf("openNative() = %v, %v with device %q; want nil, %v with mic-1", src, err, device, errBusy)
	}
}

func TestOpenNativeReportsACancel(t *testing.T) {
	t.Parallel()
	hang := func(ctx context.Context, _ string) (audio.Source, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	e := &Encoder{inputStartupTimeout: time.Minute, OpenNativeCapture: hang}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := e.openNative(ctx, "mic"); !errors.Is(err, context.Canceled) {
		t.Fatalf("openNative() error = %v, want context.Canceled", err)
	}
}

func TestNativeCaptureStallAlertsBeforeTheSourceExits(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	opener := &captureOpener{open: func(_ context.Context, _ int) (*fakeCapture, error) {
		c := &fakeCapture{Queue: capture.NewQueue(), done: make(chan struct{})}
		// Ignores cancel like a driver call that does not return.
		go func() { c.feed(3); <-release; c.end(nil) }()
		return c, nil
	}}
	e, logPath := newNativeCaptureTestEncoder(t, opener)
	e.inputStallTimeout = 300 * time.Millisecond

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 10*time.Second, "input_lost while the source is stuck", func() bool {
		return countEvents(t, e, logPath, eventlog.InputLost) == 1
	})
	if c := opener.opened(); len(c) != 1 || c[0].ended() {
		t.Fatalf("opened %d captures; want the stuck one still running", len(c))
	}
}
