package pcmts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// ErrKilled is the cause [Encoder.Kill] ends a run with.
var ErrKilled = errors.New("encoder killed")

// muxer encodes s16le stereo PCM, given in whole blocks, as MPEG-TS.
type muxer interface {
	AppendBlocks(dst, pcm []byte) ([]byte, error)
	// AppendEnd ends the stream at EOF, also for an empty tail; the tail is
	// shorter than a block.
	AppendEnd(dst, tail []byte) ([]byte, error)
}

type s302mMuxer struct{ Muxer }

func (m *s302mMuxer) AppendBlocks(dst, pcm []byte) ([]byte, error) {
	return m.AppendBlock(dst, pcm), nil
}

func (m *s302mMuxer) AppendEnd(dst, tail []byte) ([]byte, error) {
	return m.AppendBlock(dst, tail), nil
}

// readBytes is one 100 ms capture chunk, so a chunk usually costs one write.
const readBytes = 10 * BlockBytes

// Encoder encodes the PCM written to its stdin and writes the transport stream
// that each read completes to out, with the lifecycle of an FFmpeg process.
// The run's own end leaves Context alone, so a later Cancel still sets the
// cause.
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

// StartEncoder starts a run that encodes PCM as codec, SMPTE 302M or Opus at
// kbit kbit/s (0 for the default), and ends with ctx, unless ctx has already
// ended, like exec.CommandContext. It never closes out; with a nil out, the
// run writes to [Encoder.Stdout] instead.
func StartEncoder(ctx context.Context, out io.Writer, codec types.Codec, kbit int) (*Encoder, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start %s encoder: %w", codec, err)
	}
	var mux muxer
	switch codec {
	case types.CodecPCM:
		mux = &s302mMuxer{}
	case types.CodecOpus:
		m, err := NewOpusMuxer(cmp.Or(kbit, codec.DefaultBitrate()))
		if err != nil {
			return nil, fmt.Errorf("start opus encoder: %w", err)
		}
		mux = m
	default:
		return nil, fmt.Errorf("start encoder: codec %q is not encoded in process", codec)
	}
	return start(ctx, out, mux), nil
}

func start(ctx context.Context, out io.Writer, mux muxer) *Encoder {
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
		e.err = e.encodeRecovered(mux, out)
		stop()
		end(e.err) // reject later writes
		close(e.done)
	}()
	return e
}

// encodeRecovered turns a panic in the codec into a failed run, as a crash
// of FFmpeg would be, so it does not take down the other streams.
func (e *Encoder) encodeRecovered(mux muxer, out io.Writer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("in-process encoder panicked", "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("encoder panicked: %v", r)
		}
	}()
	return e.encode(mux, out)
}

func (e *Encoder) encode(mux muxer, out io.Writer) error {
	buf := make([]byte, readBytes)
	var ts []byte
	pending := 0
	for {
		n, readErr := e.stdinR.Read(buf[pending:])
		pending += n
		whole := pending - pending%BlockBytes
		var muxErr error
		if ts, muxErr = mux.AppendBlocks(ts[:0], buf[:whole]); muxErr == nil && errors.Is(readErr, io.EOF) {
			ts, muxErr = mux.AppendEnd(ts, buf[whole:pending])
			whole = pending
		}
		if len(ts) > 0 {
			if _, err := out.Write(ts); err != nil {
				if e.stdout != nil { // a closed pipe carries the cancel cause
					return cmp.Or(context.Cause(e.ctx), err)
				}
				return errors.Join(context.Cause(e.ctx), fmt.Errorf("write output: %w", err))
			}
		}
		if muxErr != nil {
			return muxErr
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
