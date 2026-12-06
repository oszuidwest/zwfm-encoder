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

// encoder is the FFmpeg process or in-process PCM encoder a segment writes to.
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

// pcmRecordingSink lets tests fail or hold PCM file writes.
var pcmRecordingSink = func(f *os.File) io.Writer { return f }

var errPCMEncoderKilled = errors.New("pcm encoder killed")

// pcmReadBytes is one 100 ms capture chunk, so a chunk usually costs one write.
const pcmReadBytes = 10 * pcmts.BlockBytes

// pcmEncoder writes SMPTE 302M in MPEG-TS into the reserved file, each block as
// soon as it is complete. recordingOutput owns the file and closes it after Wait.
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
	// Cancel unblocks a pending WriteStdin with its cause.
	context.AfterFunc(ctx, func() { _ = e.stdinR.CloseWithError(context.Cause(ctx)) })
	go e.run(out)
	return e
}

func (e *pcmEncoder) run(out io.Writer) {
	defer close(e.done)
	e.err = e.encode(out)
	if e.err != nil {
		_ = e.stdinR.CloseWithError(e.err)
	} else {
		_ = e.stdinR.Close()
	}
}

// encode writes whole blocks as they arrive and the tail as a short block on EOF.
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
		case eof: // A cancel during the tail write still fails the run.
			return context.Cause(e.ctx)
		default:
			if cause := context.Cause(e.ctx); cause != nil {
				return cause
			}
			return readErr
		}
	}
}

// WriteStdin blocks until the encoder takes data. After CloseStdin it returns
// ffmpeg.ErrStdinClosed.
func (e *pcmEncoder) WriteStdin(data []byte) (int, error) {
	n, err := e.stdinW.Write(data)
	if err != nil && e.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

func (e *pcmEncoder) CloseStdin() {
	e.stdinClosed.Store(true)
	_ = e.stdinW.Close()
}

func (e *pcmEncoder) Cancel(cause error) { e.cancel(cause) }

func (e *pcmEncoder) Context() context.Context { return e.ctx }

func (e *pcmEncoder) Wait() error {
	<-e.done
	return e.err
}

// WaitEscalating closes stdin after signalTimeout and cancels after another
// killTimeout while the encoder still runs. A file write the kernel holds still
// delays the end.
func (e *pcmEncoder) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	ffmpeg.Escalate(e.done, signalTimeout, killTimeout,
		func() { onSignal(); e.CloseStdin() },
		func() { onKill(); e.cancel(errPCMEncoderKilled) })
	return e.Wait()
}

func (e *pcmEncoder) Stderr() string { return "" }
