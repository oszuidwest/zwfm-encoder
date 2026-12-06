package pcmts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
)

// ErrKilled is the cause [Encoder.Kill] ends a run with.
var ErrKilled = errors.New("pcm encoder killed")

// readBytes is one 100 ms capture chunk, so a chunk usually costs one write.
const readBytes = 10 * BlockBytes

// Encoder muxes the PCM written to its stdin and writes each block to out as
// soon as it is complete, with the lifecycle of an FFmpeg process. The run's
// own end leaves Context alone, so a later Cancel still sets the cause.
type Encoder struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool
	stdout      io.Reader

	done chan struct{}
	err  error
}

// StartEncoder starts a run that ends with ctx. It never closes out; with a
// nil out, the run writes to [Encoder.Stdout] instead.
func StartEncoder(ctx context.Context, out io.Writer) *Encoder {
	ctx, cancel := context.WithCancelCause(ctx)
	e := &Encoder{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	e.stdinR, e.stdinW = io.Pipe()
	end := func(err error) { _ = e.stdinR.CloseWithError(err) }
	if out == nil {
		r, w := io.Pipe()
		e.stdout, out = r, w
		end = func(err error) { _ = e.stdinR.CloseWithError(err); _ = w.CloseWithError(err) }
	}
	// Cancel and Kill end a pending WriteStdin, and a write nobody reads.
	stop := context.AfterFunc(ctx, func() { end(context.Cause(ctx)) })
	go func() {
		e.err = e.encode(out)
		stop()
		end(e.err) // reject later writes
		close(e.done)
	}()
	return e
}

// encode writes whole blocks as they arrive and the tail as a short block at EOF.
func (e *Encoder) encode(out io.Writer) error {
	mux := NewMuxer()
	buf := make([]byte, readBytes)
	var ts []byte
	pending := 0
	for {
		n, readErr := e.stdinR.Read(buf[pending:])
		pending += n
		whole := pending - pending%BlockBytes
		if errors.Is(readErr, io.EOF) {
			whole = pending
		}
		if ts = mux.AppendBlock(ts[:0], buf[:whole]); len(ts) > 0 {
			if _, err := out.Write(ts); err != nil {
				if e.stdout != nil { // only Cancel and Kill close it
					return context.Cause(e.ctx)
				}
				return errors.Join(context.Cause(e.ctx), fmt.Errorf("write output: %w", err))
			}
		}
		pending = copy(buf, buf[whole:pending])
		if readErr != nil {
			// Only Cancel or Kill close stdin's reader, and one that came
			// during the tail write still fails the run.
			return context.Cause(e.ctx)
		}
	}
}

// WriteStdin blocks until the run takes data; after CloseStdin it returns
// [ffmpeg.ErrStdinClosed].
func (e *Encoder) WriteStdin(data []byte) (int, error) {
	n, err := e.stdinW.Write(data)
	if err != nil && e.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

// CloseStdin ends the input; the run writes the tail and ends cleanly.
func (e *Encoder) CloseStdin() {
	e.stdinClosed.Store(true)
	_ = e.stdinW.Close()
}

// Wait returns once the last write has returned: nil after a clean end of
// stdin, the failure otherwise.
func (e *Encoder) Wait() error {
	<-e.done
	return e.err
}

// EscalateUntil escalates like FFmpeg's: closing stdin, then Kill. A write
// the kernel holds still delays the end.
func (e *Encoder) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	ffmpeg.Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); e.CloseStdin() },
		func() { onKill(); _ = e.Kill() })
}

// WaitEscalating waits for the run with [Encoder.EscalateUntil].
func (e *Encoder) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	e.EscalateUntil(e.done, signalTimeout, killTimeout, onSignal, onKill)
	return e.Wait()
}

// Cancel ends the run; Context reports the first cause.
func (e *Encoder) Cancel(cause error) { e.cancel(cause) }

// Kill ends the run as a failure.
func (e *Encoder) Kill() error { e.cancel(ErrKilled); return nil }

// Context reports the cause of Cancel or Kill.
func (e *Encoder) Context() context.Context { return e.ctx }

// Stderr is empty: Wait's error describes a failure.
func (e *Encoder) Stderr() string { return "" }

// Stdout ends like a process's: at EOF after a clean end, or with the failure.
// It is nil when StartEncoder got an out.
func (e *Encoder) Stdout() io.Reader { return e.stdout }
