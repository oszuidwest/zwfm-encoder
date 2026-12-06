package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

var _ encoderProcess = (*srtCaller)(nil)

// errCallerEnded closes the connection once the encoder's output is sent.
var errCallerEnded = errors.New("srt caller ended")

// srtCaller sends what a pipe encoder writes to stdout to an SRT listener,
// and drives the encoder for the manager the way an FFmpeg process with an
// SRT output was driven: start returns before the connection exists, and a
// failed connection ends the run as a failure.
type srtCaller struct {
	enc encoderProcess

	ctx    context.Context // ends with Stop; the encoder runs under it
	cancel context.CancelCauseFunc
	// failed ends with the run's first failure, or errCallerEnded. It stays
	// out of ctx, so a Stop after a failure still reads as a Stop.
	failed context.Context
	fail   context.CancelCauseFunc

	dialing   sync.WaitGroup
	connected chan struct{}
	done      chan struct{}
	err       error
	fromEnc   bool // err is the encoder's, so its stderr explains it
}

// dialFunc opens the connection; the run cancels ctx to abandon a pending dial.
type dialFunc func(ctx context.Context) (srt.Conn, error)

// dialSRT dials stream's SRT listener with cfg, normally callerSRTConfig(stream).
func dialSRT(stream *types.Stream, cfg srt.Config) dialFunc { //nolint:gocritic // hugeParam: one copy per start
	endpoint := stream.Endpoint()
	return func(ctx context.Context) (srt.Conn, error) {
		return srt.DialWithContext(ctx, "srt", endpoint, cfg)
	}
}

// startSRTCaller starts the encoder under ctx and sends its output to the
// connection dial opens.
func startSRTCaller(
	ctx context.Context, stream *types.Stream, dial dialFunc,
	startEncoder func(context.Context) (encoderProcess, error),
) (*srtCaller, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	enc, err := startEncoder(ctx)
	if err != nil {
		cancel(err)
		return nil, err
	}
	failed, fail := context.WithCancelCause(ctx)
	c := &srtCaller{enc: enc, ctx: ctx, cancel: cancel, failed: failed, fail: fail,
		connected: make(chan struct{}), done: make(chan struct{})}
	endpoint := stream.Endpoint()
	sinks := make(chan io.Writer, 1)
	c.dialing.Go(func() { c.connect(endpoint, dial, sinks) })
	go c.run(endpoint, sinks, stream.Codec.Format() == "mpegts")
	return c, nil
}

// abort ends the run with err and stops the encoder, which has nowhere to send
// to. Once the run has ended, closing the connection is no failure.
func (c *srtCaller) abort(err error) {
	if c.failed.Err() != nil {
		return
	}
	c.fail(err)
	_ = c.enc.Kill()
}

// connect dials, hands the connection to send and closes it when the run ends.
func (c *srtCaller) connect(endpoint string, dial dialFunc, sinks chan<- io.Writer) {
	conn, err := dial(c.failed)
	if err != nil {
		c.abort(fmt.Errorf("connect to %s: %w", endpoint, err))
		return
	}
	defer func() { _ = conn.Close() }()
	sinks <- payloadSink{Conn: conn, size: callerSRTPayloadSize}
	close(c.connected)
	// A caller receives no media, so Read returns only when the peer hangs up or goes idle.
	go func() {
		buf := make([]byte, srt.MAX_PAYLOAD_SIZE)
		for {
			if _, err := conn.Read(buf); err != nil {
				c.abort(fmt.Errorf("srt connection to %s closed: %w", endpoint, err))
				return
			}
		}
	}()
	<-c.failed.Done()
}

func (c *srtCaller) run(endpoint string, sinks <-chan io.Writer, mpegts bool) {
	c.send(endpoint, sinks, mpegts)
	// The output has ended: a connection error from now on cannot have
	// caused it, so it must not replace the encoder's exit error.
	c.fail(errCallerEnded)
	encErr := c.enc.Wait() // after stdout ended, as exec requires
	c.dialing.Wait()
	if cause := context.Cause(c.failed); errors.Is(cause, errCallerEnded) || errors.Is(cause, context.Cause(c.ctx)) {
		c.err, c.fromEnc = encErr, encErr != nil
	} else {
		c.err = cause
	}
	close(c.done)
}

// send reads stdout until the encoder ends. Output from before the connection
// is discarded, so the encoder never waits and old audio adds no delay. A
// transport stream goes out as whole TS packets from a PAT on, so a receiver
// gets the tables first. Each read goes out at once in messages of at most
// pkt_size: FFmpeg's libsrt output sent each muxer flush the same way.
func (c *srtCaller) send(endpoint string, sinks <-chan io.Writer, mpegts bool) {
	unit, started := 1, !mpegts
	if mpegts {
		unit = pcmts.PacketSize
	}
	var (
		sink    io.Writer
		pending []byte // starts at a packet boundary of the stream
		buf     = make([]byte, encoderStdoutBufferSize)
		stdout  = c.enc.Stdout()
	)
	for {
		n, readErr := stdout.Read(buf)
		if sink == nil {
			select {
			case sink = <-sinks:
			default:
			}
		}
		pending = append(pending, buf[:n]...)
		whole := len(pending) - len(pending)%unit
		if out := pending[:whole]; sink != nil {
			if !started {
				out, started = fromPAT(out)
			}
			if _, err := sink.Write(out); err != nil {
				c.abort(fmt.Errorf("send to %s: %w", endpoint, err))
			}
		}
		pending = append(pending[:0], pending[whole:]...)
		if readErr != nil {
			// EOF: the encoder ended or was killed. A trailing partial packet
			// cannot occur, since FFmpeg and the PCM muxer write whole packets.
			if !errors.Is(readErr, io.EOF) {
				c.abort(fmt.Errorf("read encoder output: %w", readErr))
			}
			return
		}
	}
}

// fromPAT returns ts from its first PAT on, and whether it has one.
func fromPAT(ts []byte) ([]byte, bool) {
	for off := 0; off+pcmts.PacketSize <= len(ts); off += pcmts.PacketSize {
		// Sync byte, payload_unit_start_indicator and PID 0.
		if ts[off] == 0x47 && ts[off+1]&0x5F == 0x40 && ts[off+2] == 0 {
			return ts[off:], true
		}
	}
	return nil, false
}

// payloadSink keeps every SRT message at most pkt_size (1316 bytes). gosrt
// raises its payload size for a peer MSS below 1500 (dial.go, v0.13), and a
// libsrt receiver reading with a pkt_size buffer truncates larger messages.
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

// WriteStdin writes to the encoder.
func (c *srtCaller) WriteStdin(data []byte) (int, error) { return c.enc.WriteStdin(data) }

// CloseStdin ends the encoder's input; the run sends what it encodes and ends cleanly.
func (c *srtCaller) CloseStdin() { c.enc.CloseStdin() }

// Wait returns the run's failure, such as a lost connection, or else the
// encoder's exit error.
func (c *srtCaller) Wait() error {
	<-c.done
	return c.err
}

// EscalateUntil escalates as the encoder does.
func (c *srtCaller) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	c.enc.EscalateUntil(done, signalTimeout, killTimeout, onSignal, onKill)
}

// WaitEscalating waits for the run with [srtCaller.EscalateUntil].
func (c *srtCaller) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	c.EscalateUntil(c.done, signalTimeout, killTimeout, onSignal, onKill)
	return c.Wait()
}

// Cancel stops the encoder and the connection; Context reports the first cause.
func (c *srtCaller) Cancel(cause error) { c.cancel(cause) }

// Kill kills the encoder, which ends the run.
func (c *srtCaller) Kill() error { return c.enc.Kill() }

// Context reports the cause of Cancel.
func (c *srtCaller) Context() context.Context { return c.ctx }

// Stderr is the encoder's when it caused the run's error; read it after Wait.
func (c *srtCaller) Stderr() string {
	if !c.fromEnc {
		return ""
	}
	return c.enc.Stderr()
}

// Stdout is nil: the output goes to the connection.
func (c *srtCaller) Stdout() io.Reader { return nil }
