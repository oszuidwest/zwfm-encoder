// Package proctest provides a configurable [proc.Process] for tests.
package proctest

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/proc"
)

var (
	// ErrKilled is the result of a run ended by [Fake.Kill].
	ErrKilled = errors.New("fake encoder killed")
	// ErrSignalled is the result of a run ended by an untrapped signal.
	ErrSignalled = errors.New("fake encoder interrupted")
	// ErrBrokenPipe indicates that the run no longer accepts input.
	ErrBrokenPipe = errors.New("fake encoder: broken pipe")
)

// Behavior configures a [Fake]. The zero value discards input and exits cleanly on CloseStdin.
type Behavior struct {
	// ExitErr makes the run fail at startup when non-nil.
	ExitErr error
	// Echo copies accepted input to stdout.
	Echo bool
	// IgnoreStdinEnd keeps the run alive after CloseStdin.
	IgnoreStdinEnd bool
	// RejectStdin rejects writes to open stdin with [ErrBrokenPipe] and implies IgnoreStdinEnd.
	RejectStdin bool
	// BlockStdin delays writes to open stdin until the run ends unless RejectStdin is set.
	BlockStdin bool
	// TrapSignal makes [Fake.Signal] end the run cleanly.
	TrapSignal bool
}

// Fake implements [proc.Process] with a scripted [Behavior].
type Fake struct {
	b      Behavior
	ctx    context.Context
	cancel context.CancelCauseFunc

	stdinMu     sync.Mutex
	stdinClosed bool
	stdoutR     *io.PipeReader
	stdoutW     *io.PipeWriter

	// Written counts accepted input bytes.
	Written atomic.Int64

	endOnce sync.Once
	done    chan struct{}
	err     error
}

var _ proc.Process = (*Fake)(nil)

// Start creates a run that inherits cancellation from ctx.
func Start(ctx context.Context, b Behavior) *Fake {
	ctx, cancel := context.WithCancelCause(ctx)
	f := &Fake{b: b, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	f.stdoutR, f.stdoutW = io.Pipe()
	if b.ExitErr != nil {
		f.end(b.ExitErr)
	}
	context.AfterFunc(ctx, func() { f.end(context.Cause(ctx)) })
	return f
}

func (f *Fake) end(err error) {
	f.endOnce.Do(func() {
		f.err = err
		if err == nil {
			_ = f.stdoutW.Close()
		} else {
			_ = f.stdoutW.CloseWithError(err)
		}
		close(f.done)
	})
}

// WriteStdin accepts input according to the run's [Behavior].
func (f *Fake) WriteStdin(data []byte) (int, error) {
	f.stdinMu.Lock()
	closed := f.stdinClosed
	f.stdinMu.Unlock()
	switch {
	case closed:
		return 0, proc.ErrStdinClosed
	case f.Ended() || f.b.RejectStdin:
		return 0, ErrBrokenPipe
	case f.b.BlockStdin:
		<-f.done
		return 0, ErrBrokenPipe
	case f.b.Echo:
		n, err := f.stdoutW.Write(data)
		f.Written.Add(int64(n))
		if err != nil {
			return n, ErrBrokenPipe
		}
		return n, nil
	}
	f.Written.Add(int64(len(data)))
	return len(data), nil
}

// CloseStdin closes input and ends the run unless it ignores end of input.
func (f *Fake) CloseStdin() {
	f.stdinMu.Lock()
	f.stdinClosed = true
	f.stdinMu.Unlock()
	if !f.b.IgnoreStdinEnd && !f.b.RejectStdin {
		f.end(nil)
	}
}

// CloseStdout closes the output pipe without ending the run.
func (f *Fake) CloseStdout() { _ = f.stdoutW.Close() }

// Wait returns the run's error once it has ended.
func (f *Fake) Wait() error {
	<-f.done
	return f.err
}

// Done returns a channel that closes when the run ends.
func (f *Fake) Done() <-chan struct{} { return f.done }

// Ended reports whether the run has ended.
func (f *Fake) Ended() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// EscalateUntil waits for done, simulating a signal and then a kill on successive timeouts.
func (f *Fake) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	proc.Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); f.Signal() },
		func() { onKill(); _ = f.Kill() })
}

// Signal ends the run with [ErrSignalled] unless it traps the signal.
func (f *Fake) Signal() {
	if f.b.TrapSignal {
		f.end(nil)
		return
	}
	f.end(ErrSignalled)
}

// Kill ends the run with [ErrKilled].
func (f *Fake) Kill() error {
	f.end(ErrKilled)
	return nil
}

// Cancel ends the run's context with cause.
func (f *Fake) Cancel(cause error) { f.cancel(cause) }

// Context returns the run's cancellation context.
func (f *Fake) Context() context.Context { return f.ctx }

// Stdout returns a pipe that reports the run's final error if still open when it ends.
func (f *Fake) Stdout() io.Reader { return f.stdoutR }
