package streaming

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// callerSRTLatency is the SRT receiver buffer for caller-mode streams. It bounds
// how long the link can recover lost packets before audio must play out, so it
// dominates end-to-end latency. SRT negotiates the effective value as the
// maximum of both peers, so the receiving server must be configured at or below
// this value to benefit.
const callerSRTLatency = 2 * time.Second

// callerSRTConfig sets the latency for both directions; gosrt v0.15 ignores OverheadBW and MaxBW.
func callerSRTConfig(stream *types.Stream) srt.Config {
	cfg := srt.DefaultConfig()
	cfg.PayloadSize = srtfanout.PayloadSize
	cfg.Latency = callerSRTLatency
	cfg.StreamId = stream.StreamID
	cfg.Passphrase = stream.Password // empty disables encryption; the default key length is AES-128
	return cfg
}

// errCallerEnded marks the end of the encoder's output, which releases the connection.
var errCallerEnded = errors.New("srt caller ended")

// srtCaller dials asynchronously. A connection failure ends the encoder run.
type srtCaller struct {
	proc.Process // its WriteStdin, CloseStdin, EscalateUntil and Kill serve the caller

	ctx    context.Context
	cancel context.CancelCauseFunc
	// failed holds the run's first failure, out of ctx so a later Stop still reads as a Stop.
	failed context.Context
	fail   context.CancelCauseFunc

	dialing   sync.WaitGroup
	connected chan struct{} // closed once the SRT connection is up
	done      chan struct{}
	err       error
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
	ctx context.Context, stream *types.Stream, dial dialFunc, startEncoder StartEncoderFunc,
) (*srtCaller, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	enc, err := startEncoder(ctx, stream)
	if err != nil {
		cancel(err)
		return nil, err
	}
	failed, fail := context.WithCancelCause(ctx)
	c := &srtCaller{Process: enc, ctx: ctx, cancel: cancel, failed: failed, fail: fail, connected: make(chan struct{}), done: make(chan struct{})}
	endpoint := stream.Endpoint()
	sinks := make(chan io.Writer, 1)
	c.dialing.Go(func() { c.connect(endpoint, dial, sinks) })
	go c.run(endpoint, sinks, stream.Codec != types.CodecMP3)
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
	sinks <- conn
	close(c.connected)
	// Read only detects the end of the connection; anything the peer sends is ignored.
	go func() {
		_, err := io.Copy(io.Discard, conn)
		err = cmp.Or(err, conn.CloseReason(), io.EOF)
		if errors.Is(err, srt.ErrClosed) {
			return // closed on this side: the run is over, or a failed send reports why
		}
		c.abort(fmt.Errorf("connection to %s closed: %w", endpoint, err))
	}()
	<-c.failed.Done()
}

func (c *srtCaller) run(endpoint string, sinks <-chan io.Writer, mpegts bool) {
	c.send(endpoint, sinks, mpegts)
	// From here on, a connection error must not replace the encoder's exit error.
	c.fail(errCallerEnded)
	encErr := c.Process.Wait()
	c.dialing.Wait()
	if cause := context.Cause(c.failed); errors.Is(cause, errCallerEnded) || errors.Is(cause, context.Cause(c.ctx)) {
		c.err = encErr
	} else {
		c.err = cause
	}
	close(c.done)
}

// send discards output while no connection is up, so stale audio does not
// queue, and starts a transport stream at a PAT so the receiver gets the tables
// first.
func (c *srtCaller) send(endpoint string, sinks <-chan io.Writer, mpegts bool) {
	var (
		sink    io.Writer
		started = !mpegts
		buf     = make([]byte, encoderStdoutBufferSize)
		stdout  = c.Process.Stdout()
	)
	for {
		n, readErr := stdout.Read(buf)
		if sink == nil {
			select {
			case sink = <-sinks:
			default:
			}
		}
		out := buf[:n]
		if sink != nil && !started {
			out, started = fromPAT(out)
		}
		if sink != nil && len(out) > 0 { // gosrt fails an empty write
			if _, err := sink.Write(out); err != nil {
				c.abort(fmt.Errorf("send to %s: %w", endpoint, err))
			}
		}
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

// Wait returns the run's failure, or the encoder's exit error when its output ended first.
func (c *srtCaller) Wait() error {
	<-c.done
	return c.err
}

func (c *srtCaller) Cancel(cause error) { c.cancel(cause) }

func (c *srtCaller) Context() context.Context { return c.ctx }

// Stdout is nil: the caller consumes the encoder's output itself.
func (c *srtCaller) Stdout() io.Reader { return nil }
