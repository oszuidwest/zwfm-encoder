package recording

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
)

// encoder is what a segment writes its audio to: an FFmpeg process, or the
// in-process PCM encoder, which stops and fails the way FFmpeg does.
type encoder interface {
	WriteStdin(data []byte) (int, error)
	CloseStdin()
	Cancel(cause error)
	Context() context.Context
	Wait() error
	WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error
	Stderr() string
}

var (
	_ encoder = (*ffmpeg.StartResult)(nil)
	_ encoder = (*pcmEncoder)(nil)
)

// pcmRecordingSink returns where a PCM segment writes its transport stream:
// the reserved file itself. Tests replace it to fail or hold writes.
var pcmRecordingSink = func(f *os.File) io.Writer { return f }

// errPCMEncoderKilled is the cause Kill gives, like a killed FFmpeg process.
var errPCMEncoderKilled = errors.New("pcm encoder killed")

// pcmReadBytes is the most PCM one read takes: a 100 ms capture chunk, so a
// chunk usually costs one write to the file.
const pcmReadBytes = 10 * pcmts.BlockBytes

// pcmEncoder writes a PCM recording as SMPTE 302M in MPEG-TS (internal/pcmts)
// into the reserved file, which it never closes: recordingOutput.release does
// that after Wait. Every 10 ms block goes to the file as soon as stdin
// completes it, as -flush_packets 1 makes FFmpeg do.
type pcmEncoder struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool

	done chan struct{}
	err  error
}

func startPCMEncoder(out io.Writer) *pcmEncoder {
	ctx, cancel := context.WithCancelCause(context.Background())
	e := &pcmEncoder{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	e.stdinR, e.stdinW = io.Pipe()
	// A WriteStdin that waits for the encoder returns the cause, as killing
	// FFmpeg breaks its stdin pipe.
	context.AfterFunc(ctx, func() { _ = e.stdinR.CloseWithError(context.Cause(ctx)) })
	go e.run(out)
	return e
}

func (e *pcmEncoder) run(out io.Writer) {
	defer close(e.done)
	e.err = e.encode(out)
	// Later writes fail like writes to an exited process: with the failure,
	// or after a clean end with ErrStdinClosed (only CloseStdin ends stdin).
	if e.err != nil {
		_ = e.stdinR.CloseWithError(e.err)
	} else {
		_ = e.stdinR.Close()
	}
}

// encode muxes stdin into out until stdin ends. Whole blocks go out as they
// arrive; the tail becomes a short block once stdin is closed. Cancel ends the
// run as a failure, also while a write is held: after it the tail is dropped,
// as a killed FFmpeg drops what it buffers.
func (e *pcmEncoder) encode(out io.Writer) error {
	mux := pcmts.NewMuxer()
	buf := make([]byte, pcmReadBytes)
	var ts []byte
	pending := 0
	for {
		n, readErr := e.stdinR.Read(buf[pending:])
		pending += n
		eof := errors.Is(readErr, io.EOF)
		whole := pending - pending%pcmts.BlockBytes
		if eof {
			whole = pending
		}
		if whole > 0 {
			if ts = mux.AppendBlock(ts[:0], buf[:whole]); len(ts) > 0 {
				if _, err := out.Write(ts); err != nil {
					return fmt.Errorf("write recording: %w", err)
				}
			}
			pending = copy(buf, buf[whole:pending])
		}
		switch {
		case readErr == nil:
		case eof: // Clean unless a kill came while the tail was written.
			return context.Cause(e.ctx)
		default: // Only Cancel closes stdin's reader while the run lasts.
			if cause := context.Cause(e.ctx); cause != nil {
				return cause
			}
			return readErr
		}
	}
}

// WriteStdin blocks until the encoder takes data. It returns
// ffmpeg.ErrStdinClosed after CloseStdin, the cause after Cancel and the
// failure after a failed write to the file.
func (e *pcmEncoder) WriteStdin(data []byte) (int, error) {
	n, err := e.stdinW.Write(data)
	if err != nil && e.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

// CloseStdin ends the input; the encoder writes its tail and ends cleanly.
func (e *pcmEncoder) CloseStdin() {
	e.stdinClosed.Store(true)
	_ = e.stdinW.Close()
}

// Cancel ends the run without its tail; Context reports the first cause.
func (e *pcmEncoder) Cancel(cause error) { e.cancel(cause) }

// Context reports the cause of Cancel or a kill.
func (e *pcmEncoder) Context() context.Context { return e.ctx }

// Wait returns nil after a clean end of stdin, and the failure or the cancel
// cause otherwise.
func (e *pcmEncoder) Wait() error {
	<-e.done
	return e.err
}

// WaitEscalating waits for the run like [ffmpeg.StartResult.WaitEscalating]:
// it closes stdin after signalTimeout and cancels after another killTimeout.
// A write the kernel holds, such as one to an unresponsive network share,
// still delays the end until it returns, as it would delay a killed FFmpeg.
func (e *pcmEncoder) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	ffmpeg.Escalate(e.done, signalTimeout, killTimeout,
		func() { onSignal(); e.CloseStdin() },
		func() { onKill(); e.cancel(errPCMEncoderKilled) })
	return e.Wait()
}

// Stderr is empty: the run's error describes a failure.
func (e *pcmEncoder) Stderr() string { return "" }
