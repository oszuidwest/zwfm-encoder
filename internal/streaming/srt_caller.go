package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// callerSRTLatency is the SRT receiver buffer for caller-mode streams. It bounds
// how long the link can recover lost packets before audio must play out, so it
// dominates end-to-end latency. SRT negotiates the effective value as the
// maximum of both peers, so the receiving server must be configured at or below
// this value to benefit.
const callerSRTLatency = 2 * time.Second

const (
	callerSRTPayloadSize = 1316 // pkt_size: 7 TS packets
	srtPBKeyLen          = 16   // pbkeylen when a password is set
)

// callerSRTConfig sets the latency for both directions; gosrt v0.13 ignores OverheadBW and MaxBW.
func callerSRTConfig(stream *types.Stream) srt.Config {
	cfg := srt.DefaultConfig()
	cfg.PayloadSize = callerSRTPayloadSize
	cfg.TransmissionType = "live"
	cfg.Latency = callerSRTLatency
	cfg.StreamId = stream.StreamID
	if stream.Password != "" {
		cfg.Passphrase = stream.Password
		cfg.PBKeylen = srtPBKeyLen
	}
	return cfg
}

// errCallerEnded marks the end of the encoder's output, which releases the connection.
var errCallerEnded = errors.New("srt caller ended")

// srtCaller sends a pipe encoder's stdout to an SRT listener. The connection
// opens after start returns, and losing it fails the run.
type srtCaller struct {
	ffmpeg.Process // its WriteStdin, CloseStdin, EscalateUntil and Kill serve the caller

	ctx    context.Context
	cancel context.CancelCauseFunc
	// failed holds the run's first failure, out of ctx so a later Stop still reads as a Stop.
	failed context.Context
	fail   context.CancelCauseFunc

	dialing        sync.WaitGroup
	done           chan struct{}
	err            error
	stderrExplains bool
}

// dialFunc must return once ctx is canceled, so the run can end.
type dialFunc func(ctx context.Context) (srt.Conn, error)

func dialSRT(stream *types.Stream, cfg srt.Config) dialFunc { //nolint:gocritic // hugeParam: one copy per start
	endpoint := stream.Endpoint()
	return func(ctx context.Context) (srt.Conn, error) {
		return srt.DialWithContext(ctx, "srt", endpoint, cfg)
	}
}

func startSRTCaller(
	ctx context.Context, stream *types.Stream, dial dialFunc,
	startEncoder func(context.Context) (ffmpeg.Process, error),
) (*srtCaller, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	enc, err := startEncoder(ctx)
	if err != nil {
		cancel(err)
		return nil, err
	}
	failed, fail := context.WithCancelCause(ctx)
	c := &srtCaller{Process: enc, ctx: ctx, cancel: cancel, failed: failed, fail: fail, done: make(chan struct{})}
	// Killing a launcher such as a Chocolatey shim leaves FFmpeg running with
	// the pipes; stdin EOF ends it.
	context.AfterFunc(failed, enc.CloseStdin)
	endpoint := stream.Endpoint()
	sinks := make(chan io.Writer, 1)
	c.dialing.Go(func() { c.connect(endpoint, dial, sinks) })
	go c.run(endpoint, sinks, stream.Codec.Format() == "mpegts")
	return c, nil
}

// abort fails the run and kills the encoder, unless the run has already ended.
func (c *srtCaller) abort(err error) {
	if c.failed.Err() != nil {
		return
	}
	c.fail(err)
	_ = c.Kill()
}

func (c *srtCaller) connect(endpoint string, dial dialFunc, sinks chan<- io.Writer) {
	conn, err := dial(c.failed)
	if err != nil {
		c.abort(fmt.Errorf("connect to %s: %w", endpoint, err))
		return
	}
	defer func() { _ = conn.Close() }()
	sinks <- payloadSink{Conn: conn, size: callerSRTPayloadSize}
	// Read only detects the end of the connection; anything the peer sends is ignored.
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
	// From here on, a connection error must not replace the encoder's exit error.
	c.fail(errCallerEnded)
	encErr := c.Process.Wait() // exec requires Wait after all stdout reads
	c.dialing.Wait()
	if cause := context.Cause(c.failed); errors.Is(cause, errCallerEnded) || errors.Is(cause, context.Cause(c.ctx)) {
		c.err, c.stderrExplains = encErr, encErr != nil
	} else {
		c.err = cause
	}
	close(c.done)
}

// send discards output while no connection is up, so stale audio does not
// queue, and starts a transport stream at a PAT so the receiver gets the tables
// first.
func (c *srtCaller) send(endpoint string, sinks <-chan io.Writer, mpegts bool) {
	unit, started := 1, !mpegts
	if mpegts {
		unit = pcmts.PacketSize
	}
	var (
		sink    io.Writer
		pending = make([]byte, 0, encoderStdoutBufferSize+pcmts.PacketSize) // starts at a packet boundary of the stream
		stdout  = c.Process.Stdout()
	)
	for {
		n, readErr := stdout.Read(pending[len(pending) : len(pending)+encoderStdoutBufferSize])
		pending = pending[:len(pending)+n]
		if sink == nil {
			select {
			case sink = <-sinks:
			default:
			}
		}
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
			if !errors.Is(readErr, io.EOF) {
				c.abort(fmt.Errorf("read encoder output: %w", readErr))
			}
			return
		}
	}
}

func fromPAT(ts []byte) ([]byte, bool) {
	for off := 0; off+pcmts.PacketSize <= len(ts); off += pcmts.PacketSize {
		// Sync byte, payload_unit_start_indicator and PID 0.
		if ts[off] == 0x47 && ts[off+1]&0x5F == 0x40 && ts[off+2] == 0 {
			return ts[off:], true
		}
	}
	return nil, false
}

// payloadSink caps messages at pkt_size (1316 bytes): gosrt sets a larger payload
// size for a peer MSS between 1361 and 1499, and libsrt receivers can truncate it.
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

// Wait returns the run's failure, or the encoder's exit error when its output ended first.
func (c *srtCaller) Wait() error {
	<-c.done
	return c.err
}

func (c *srtCaller) Cancel(cause error) { c.cancel(cause) }

func (c *srtCaller) Context() context.Context { return c.ctx }

// Stderr is the encoder's only when it explains Wait's error; read it after Wait.
func (c *srtCaller) Stderr() string {
	if !c.stderrExplains {
		return ""
	}
	return c.Process.Stderr()
}

// Stdout is nil: the caller consumes the encoder's output itself.
func (c *srtCaller) Stdout() io.Reader { return nil }
