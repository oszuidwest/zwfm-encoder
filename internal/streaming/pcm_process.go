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

// errPCMKilled is the cause Kill gives, like a killed FFmpeg process.
var errPCMKilled = errors.New("pcm encoder killed")

// pcmProcess muxes s16le PCM into SMPTE 302M over MPEG-TS in-process and
// behaves like an FFmpeg process for the manager: stdin is a pipe, closing it
// ends the run cleanly, and Cancel or Kill end it with a cause that Context
// reports. A failure ends the run through failed, which Context does not see.
type pcmProcess struct {
	ctx, failed        context.Context
	cancel, failCancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool
	// stdoutR and stdoutW carry the transport stream of a listener; nil for callers.
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter

	ready chan struct{} // closed once the sink is open; earlier audio is discarded
	done  chan struct{}
	err   error
}

// pcmConnectFunc opens the sink while stdin is already being read. fail ends
// the run later, for example when the connection closes while idle.
type pcmConnectFunc func(ctx context.Context, fail func(error)) (io.WriteCloser, error)

// startPCMCaller starts a PCM encoder that sends to stream's SRT listener with
// cfg, normally callerSRTConfig(stream). Like FFmpeg it returns before the
// connection exists, so a failed connection ends the run instead of the start.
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

// payloadSink keeps every SRT message at most pkt_size (1316 bytes, 7 TS
// packets), the send limit libsrt enforces for FFmpeg callers. gosrt raises
// its payload size above the configured one when the peer advertises an MSS
// below 1500 (dial.go, v0.13), and a libsrt receiver reading with a
// pkt_size buffer silently truncates larger messages.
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

// startPCMListenerEncoder starts a PCM encoder whose transport stream is read
// from Stdout, like a listener-mode FFmpeg writing to pipe:1.
func startPCMListenerEncoder(ctx context.Context) (*pcmProcess, error) {
	return startPCMProcess(ctx, nil)
}

// startPCMProcess starts a run that writes to the sink connect opens, or to
// Stdout when connect is nil.
func startPCMProcess(ctx context.Context, connect pcmConnectFunc) (*pcmProcess, error) {
	if err := ctx.Err(); err != nil {
		// Like exec.CommandContext, refuse to start under a cancelled context.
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

// fail ends the run with err unless it already ended.
func (p *pcmProcess) fail(err error) {
	p.failCancel(err)
	p.closePipes()
}

// closePipes hands the run's failure to stdin writers and the stdout reader.
// Stdout goes first: closing stdin wakes pump, whose deferred sink.Close would
// otherwise give the stdout reader a clean EOF.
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
	// Later writes fail as on a dead process, and a pending connection stops.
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

// pump encodes stdin until it ends: nil when stdin was closed, else the
// failure. It closes the sink it took, which is a listener's EOF.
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
		if sink == nil {
			select {
			case sink = <-sinks:
				mux = pcmts.NewMuxer() // a new connection starts with tables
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

// WriteStdin blocks until the encoder takes data. It returns
// ffmpeg.ErrStdinClosed after CloseStdin and the failure after a failed run.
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
		return nil
	}
	return p.stdoutR
}
