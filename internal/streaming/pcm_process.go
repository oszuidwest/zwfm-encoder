package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
)

var _ encoderProcess = (*pcmProcess)(nil)

var errPCMKilled = errors.New("pcm encoder killed")

// pcmProcess muxes stdin into SMPTE 302M in MPEG-TS on Stdout, like FFmpeg
// writing to pipe:1. Failures stay out of Context so the manager can
// distinguish Stop, even after a failure.
type pcmProcess struct {
	ctx, failed        context.Context
	cancel, failCancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool
	stdoutR     *io.PipeReader
	stdoutW     *io.PipeWriter

	done chan struct{}
	err  error
}

func startPCMEncoder(ctx context.Context) (*pcmProcess, error) {
	if err := ctx.Err(); err != nil {
		// Like exec.CommandContext, so a Stop during startup prevents the run.
		return nil, fmt.Errorf("start pcm encoder: %w", err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	failed, failCancel := context.WithCancelCause(ctx)
	p := &pcmProcess{ctx: ctx, cancel: cancel, failed: failed, failCancel: failCancel, done: make(chan struct{})}
	p.stdinR, p.stdinW = io.Pipe()
	p.stdoutR, p.stdoutW = io.Pipe()
	context.AfterFunc(failed, p.closePipes) // Cancel and Kill reach failed through ctx
	go p.run()
	return p, nil
}

// Close stdout first: closing stdin wakes pump, whose stdout.Close could mask the failure with EOF.
func (p *pcmProcess) closePipes() {
	cause := context.Cause(p.failed)
	_ = p.stdoutW.CloseWithError(cause)
	_ = p.stdinR.CloseWithError(cause)
}

func (p *pcmProcess) run() {
	err := p.pump()
	// Even after a clean end: later writes fail as on an exited process.
	p.failCancel(ffmpeg.ErrStdinClosed)
	p.closePipes()
	p.err = err
	close(p.done)
}

func (p *pcmProcess) pump() error {
	defer func() { _ = p.stdoutW.Close() }() // EOF after a clean end; a failure closed it first
	var (
		mux = pcmts.NewMuxer()
		out []byte
		buf = make([]byte, pcmts.BlockBytes)
	)
	for {
		n, readErr := io.ReadFull(p.stdinR, buf)
		if out = mux.AppendBlock(out[:0], buf[:n]); len(out) > 0 {
			if _, err := p.stdoutW.Write(out); err != nil {
				return context.Cause(p.failed) // only a failure closes stdout
			}
		}
		switch {
		case readErr == nil:
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			return nil
		default:
			return context.Cause(p.failed) // only a failure closes stdin's reader
		}
	}
}

// WriteStdin blocks until consumed; after CloseStdin it returns ffmpeg.ErrStdinClosed.
func (p *pcmProcess) WriteStdin(data []byte) (int, error) {
	n, err := p.stdinW.Write(data)
	if err != nil && p.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

// CloseStdin ends the input; the run sends what it has and ends cleanly.
func (p *pcmProcess) CloseStdin() {
	p.stdinClosed.Store(true)
	_ = p.stdinW.Close()
}

// Wait returns nil after a clean end of stdin, and the failure otherwise.
func (p *pcmProcess) Wait() error {
	<-p.done
	return p.err
}

// EscalateUntil escalates like FFmpeg's: closing stdin, then Kill.
func (p *pcmProcess) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	ffmpeg.Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); p.CloseStdin() },
		func() { onKill(); _ = p.Kill() })
}

// WaitEscalating waits for the run with [pcmProcess.EscalateUntil].
func (p *pcmProcess) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	p.EscalateUntil(p.done, signalTimeout, killTimeout, onSignal, onKill)
	return p.Wait()
}

// Cancel ends the run; Context reports the first cause.
func (p *pcmProcess) Cancel(cause error) { p.cancel(cause) }

// Kill ends the run as a failure.
func (p *pcmProcess) Kill() error { p.cancel(errPCMKilled); return nil }

// Context reports the cause of Cancel or Kill.
func (p *pcmProcess) Context() context.Context { return p.ctx }

// Stderr is empty: the run's error describes a failure.
func (p *pcmProcess) Stderr() string { return "" }

// Stdout returns the transport stream.
func (p *pcmProcess) Stdout() io.Reader { return p.stdoutR }
