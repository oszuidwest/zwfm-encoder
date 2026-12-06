package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

var _ encoderProcess = (*pcmProcess)(nil)

var errPCMKilled = errors.New("pcm encoder killed")

// Failures stay out of Context so the manager can distinguish Stop, even after a failure.
type pcmProcess struct {
	ctx, failed        context.Context
	cancel, failCancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool
	// stdoutR and stdoutW carry the transport stream of a listener; nil for callers.
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter

	ready chan struct{} // closed once the sink is open
	done  chan struct{}
	err   error
}

// The run cancels a pending connection; fail reports later connection errors.
type pcmConnectFunc func(ctx context.Context, fail func(error)) (io.WriteCloser, error)

// Connection errors end the run after start returns.
func startPCMCaller(ctx context.Context, stream *types.Stream, cfg srt.Config) (*pcmProcess, error) { //nolint:gocritic // hugeParam: one copy per start
	endpoint := stream.Endpoint()
	return startPCMProcess(ctx, func(ctx context.Context, fail func(error)) (io.WriteCloser, error) {
		conn, err := srt.DialWithContext(ctx, "srt", endpoint, cfg)
		if err != nil {
			return nil, fmt.Errorf("connect to %s: %w", endpoint, err)
		}
		// A caller receives no media, so Read returns only when the peer hangs up or goes idle.
		go func() {
			buf := make([]byte, srt.MAX_PAYLOAD_SIZE)
			for {
				if _, err := conn.Read(buf); err != nil {
					fail(fmt.Errorf("srt connection to %s closed: %w", endpoint, err))
					return
				}
			}
		}()
		return payloadSink{Conn: conn, size: callerSRTPayloadSize}, nil
	})
}

// gosrt raises payload size for a peer MSS below 1500; libsrt receivers can truncate it.
// Limit messages to pkt_size (1316 bytes) to prevent truncation.
type payloadSink struct {
	srt.Conn
	size int
}

func (s payloadSink) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n, err := s.Conn.Write(p[:min(len(p), s.size)])
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func startPCMListenerEncoder(ctx context.Context) (*pcmProcess, error) {
	return startPCMProcess(ctx, nil)
}

func startPCMProcess(ctx context.Context, connect pcmConnectFunc) (*pcmProcess, error) {
	if err := ctx.Err(); err != nil {
		// Like exec.CommandContext, so a Stop during startup prevents the run.
		return nil, fmt.Errorf("start pcm encoder: %w", err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	failed, failCancel := context.WithCancelCause(ctx)
	p := &pcmProcess{ctx: ctx, cancel: cancel, failed: failed, failCancel: failCancel,
		ready: make(chan struct{}), done: make(chan struct{})}
	p.stdinR, p.stdinW = io.Pipe()
	sinks := make(chan io.WriteCloser, 1)
	if connect == nil {
		p.stdoutR, p.stdoutW = io.Pipe()
		sinks <- p.stdoutW
		close(p.ready)
	}
	context.AfterFunc(failed, p.closePipes) // Cancel and Kill reach failed through ctx
	go p.run(connect, sinks)
	return p, nil
}

func (p *pcmProcess) fail(err error) {
	p.failCancel(err)
	p.closePipes()
}

// Close stdout first: closing stdin wakes pump, whose sink.Close could mask the failure with EOF.
func (p *pcmProcess) closePipes() {
	cause := context.Cause(p.failed)
	if p.stdoutW != nil {
		_ = p.stdoutW.CloseWithError(cause)
	}
	_ = p.stdinR.CloseWithError(cause)
}

func (p *pcmProcess) run(connect pcmConnectFunc, sinks chan io.WriteCloser) {
	var connectWg sync.WaitGroup
	if connect != nil {
		connectWg.Go(func() {
			sink, err := connect(p.failed, p.fail)
			if err != nil {
				p.fail(err)
				return
			}
			sinks <- sink
			close(p.ready)
		})
	}
	err := p.pump(sinks)
	// Even after a clean end: stops a pending dial and fails later writes.
	p.fail(ffmpeg.ErrStdinClosed)
	connectWg.Wait()
	select {
	case sink := <-sinks: // connected after pump returned
		_ = sink.Close()
	default:
	}
	p.err = err
	close(p.done)
}

func (p *pcmProcess) pump(sinks <-chan io.WriteCloser) error {
	var (
		sink io.WriteCloser
		mux  *pcmts.Muxer
		out  []byte
		buf  = make([]byte, pcmts.BlockBytes)
	)
	defer func() {
		if sink != nil {
			_ = sink.Close()
		}
	}()
	for {
		n, readErr := io.ReadFull(p.stdinR, buf)
		// Discard audio before connect so writers do not wait and stale audio adds no delay.
		if sink == nil {
			select {
			case sink = <-sinks:
				mux = pcmts.NewMuxer()
			default:
			}
		}
		if sink != nil && n > 0 {
			if out = mux.AppendBlock(out[:0], buf[:n]); len(out) > 0 {
				if _, err := sink.Write(out); err != nil {
					p.fail(fmt.Errorf("write transport stream: %w", err))
					return context.Cause(p.failed) // maybe an earlier failure
				}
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

// Stdout returns a listener's transport stream, and nil for callers.
func (p *pcmProcess) Stdout() io.Reader {
	if p.stdoutR == nil {
		return nil // untyped, so callers can compare the io.Reader with nil
	}
	return p.stdoutR
}
