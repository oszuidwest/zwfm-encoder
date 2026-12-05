package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

var _ encoderProcess = (*pcmProcess)(nil)

// errPCMKilled is the cancel cause of [pcmProcess.Kill], the in-process
// counterpart of a killed FFmpeg process.
var errPCMKilled = errors.New("pcm encoder killed")

// pcmProcess muxes s16le PCM into SMPTE 302M over MPEG-TS in-process and
// mimics an FFmpeg subprocess for the manager: stdin is a pipe, closing it
// ends the run cleanly, and Cancel or Kill ends it with an error whose cause
// Context reports.
type pcmProcess struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	// failed is done once the run fails or finishes; its cause is the first
	// failure. A failure is not a cancel of ctx, so Context does not report it.
	failed     context.Context
	failCancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool

	// stdoutR and stdoutW carry the transport stream in listener mode; both
	// are nil for callers, which write to their SRT connection.
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter

	// ready closes once the sink is open; audio before it is discarded.
	ready chan struct{}

	done chan struct{}
	err  error
}

// pcmConnectFunc opens the sink. It runs concurrently with reading stdin, and
// audio that arrives before it returns is discarded, as nothing could carry
// it yet. A non-nil error ends the run with that error; fail ends the run
// later, for example when the connection closes while nothing is written.
type pcmConnectFunc func(ctx context.Context, fail func(error)) (io.WriteCloser, error)

// startPCMCaller starts a PCM encoder that sends to stream's SRT listener with
// the parameters of [BuildSRTURL]. Like an FFmpeg start it returns before the
// connection exists: a failed connection ends the run with an error.
func startPCMCaller(ctx context.Context, stream *types.Stream) (*pcmProcess, error) {
	cfg, err := callerSRTConfig(stream)
	if err != nil {
		return nil, err
	}
	host, port, endpoint := stream.Host, stream.Port, stream.Endpoint()
	return startPCMProcess(ctx, func(ctx context.Context, fail func(error)) (io.WriteCloser, error) {
		conn, err := dialSRTCaller(ctx, host, port, &cfg)
		if err != nil {
			return nil, fmt.Errorf("connect to %s: %w", endpoint, err)
		}
		// The caller never receives media, so Read returns only once the
		// connection closes: the peer hung up or went idle.
		go func() {
			buf := make([]byte, srt.MAX_PAYLOAD_SIZE)
			for {
				if _, err := conn.Read(buf); err != nil {
					fail(fmt.Errorf("srt connection to %s closed: %w", endpoint, err))
					return
				}
			}
		}()
		return payloadSink{Conn: conn, size: int(cfg.PayloadSize) / pcmts.PacketSize * pcmts.PacketSize}, nil
	})
}

// payloadSink writes the transport stream to conn in pieces of at most size
// bytes, so every SRT packet carries whole TS packets, as FFmpeg's pkt_size
// does. gosrt splits a write at its payload size, and its handshake raises
// that size above pkt_size when the peer advertises an MSS below 1500. A peer
// MSS below 1360 would make gosrt split these pieces again; gosrt does not
// expose the negotiated size, and receivers resync on the TS sync byte.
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
	p := &pcmProcess{
		ctx: ctx, cancel: cancel,
		failed: failed, failCancel: failCancel,
		ready: make(chan struct{}), done: make(chan struct{}),
	}
	p.stdinR, p.stdinW = io.Pipe()
	sinks := make(chan io.WriteCloser, 1)
	if connect == nil {
		p.stdoutR, p.stdoutW = io.Pipe()
		sinks <- p.stdoutW
		close(p.ready)
	}
	// Cancel and Kill reach failed through ctx; unblock the pipes then too.
	context.AfterFunc(failed, p.closePipes)
	go p.run(connect, sinks)
	return p, nil
}

// fail ends the run with err unless it already failed: reads from stdin stop,
// and a blocked stdin writer or stdout reader returns at once.
func (p *pcmProcess) fail(err error) {
	p.failCancel(err)
	p.closePipes()
}

// closePipes closes stdout's writer and stdin's reader with the run's failure.
// The first close of a pipe end wins, so repeating it is harmless. Stdout
// goes first: closing stdin wakes pump, whose deferred sink.Close would
// otherwise hand the stdout reader a clean EOF.
func (p *pcmProcess) closePipes() {
	cause := context.Cause(p.failed)
	if p.stdoutW != nil {
		_ = p.stdoutW.CloseWithError(cause)
	}
	_ = p.stdinR.CloseWithError(cause)
}

// run pumps stdin into the sink connect opens, or into the sink already in
// sinks when connect is nil.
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

	// Writers to a finished encoder fail, as they would on a dead process,
	// and a connection still being set up stops.
	p.fail(ffmpeg.ErrStdinClosed)
	connectWg.Wait()
	// A connection that completed after pump returned is still in sinks.
	select {
	case sink := <-sinks:
		_ = sink.Close()
	default:
	}
	p.err = err
	close(p.done)
}

// pump encodes stdin until it ends, returning nil when stdin was closed and
// the failure that ended the run otherwise. It closes the sink it took; for a
// listener that is the EOF its stdout reader sees.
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
				// A new connection starts a new transport stream, tables first.
				mux = pcmts.NewMuxer()
			default:
			}
		}
		if sink != nil && n > 0 {
			if out = mux.AppendBlock(out[:0], buf[:n]); len(out) > 0 {
				if _, err := sink.Write(out); err != nil {
					// An earlier failure, such as a cancel, may have caused this one.
					p.fail(fmt.Errorf("write transport stream: %w", err))
					return context.Cause(p.failed)
				}
			}
		}
		switch {
		case readErr == nil:
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			return nil // stdin closed; whole frames of a partial block were sent
		default:
			return context.Cause(p.failed) // only a failure closes stdin's reader
		}
	}
}

// WriteStdin writes PCM to the encoder, blocking until the encoder takes it.
// It returns ffmpeg.ErrStdinClosed after CloseStdin, and the run's failure
// once the run has failed.
func (p *pcmProcess) WriteStdin(data []byte) (int, error) {
	n, err := p.stdinW.Write(data)
	if err != nil && p.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

// CloseStdin ends the input; the run then sends what it has and exits cleanly.
func (p *pcmProcess) CloseStdin() {
	p.stdinClosed.Store(true)
	_ = p.stdinW.Close()
}

// Wait blocks until the run ends and returns nil after a clean end of stdin.
func (p *pcmProcess) Wait() error {
	<-p.done
	return p.err
}

// EscalateUntil escalates like [ffmpeg.StartResult.EscalateUntil]: the
// graceful step closes stdin and the forced step kills the run.
func (p *pcmProcess) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	ffmpeg.Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); p.CloseStdin() },
		func() { onKill(); _ = p.Kill() })
}

// WaitEscalating waits for the run to end with [pcmProcess.EscalateUntil].
func (p *pcmProcess) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	p.EscalateUntil(p.done, signalTimeout, killTimeout, onSignal, onKill)
	return p.Wait()
}

// Cancel ends the run with cause; Context reports the first cause.
func (p *pcmProcess) Cancel(cause error) { p.cancel(cause) }

// Kill ends the run as a failure, like killing an FFmpeg process.
func (p *pcmProcess) Kill() error {
	p.cancel(errPCMKilled)
	return nil
}

// Context returns the run's context for cause inspection.
func (p *pcmProcess) Context() context.Context { return p.ctx }

// Stderr returns "": the run's error already describes a failure.
func (p *pcmProcess) Stderr() string { return "" }

// Stdout returns the transport stream in listener mode, and nil for callers.
func (p *pcmProcess) Stdout() io.Reader {
	if p.stdoutR == nil {
		return nil
	}
	return p.stdoutR
}

// callerSRTConfig translates the FFmpeg (libsrt) options of [BuildSRTURL]
// into a gosrt config, so a PCM caller connects with the same parameters as
// an FFmpeg caller. gosrt's own Config.UnmarshalQuery does not fit: it reads
// latency in milliseconds where FFmpeg uses microseconds, has no pkt_size,
// and ignores options it does not know. An option without a translation is
// an error here.
func callerSRTConfig(stream *types.Stream) (srt.Config, error) {
	cfg := srt.DefaultConfig()
	for key, values := range callerSRTParams(stream) {
		value := values[len(values)-1]
		var err error
		switch key {
		case "pkt_size": // SRTO_PAYLOADSIZE
			var n uint64
			n, err = strconv.ParseUint(value, 10, 32)
			cfg.PayloadSize = uint32(n)
		case "oheadbw": // SRTO_OHEADBW
			cfg.OverheadBW, err = strconv.ParseInt(value, 10, 64)
		case "maxbw": // SRTO_MAXBW
			cfg.MaxBW, err = strconv.ParseInt(value, 10, 64)
		case "transtype": // SRTO_TRANSTYPE
			cfg.TransmissionType = value
		case "latency": // SRTO_LATENCY; FFmpeg takes microseconds
			var us int64
			us, err = strconv.ParseInt(value, 10, 64)
			cfg.Latency = time.Duration(us) * time.Microsecond
		case "mode":
			if value != string(types.StreamModeCaller) {
				err = fmt.Errorf("only caller mode is supported")
			}
		case "streamid": // SRTO_STREAMID
			cfg.StreamId = value
		case "passphrase": // SRTO_PASSPHRASE
			cfg.Passphrase = value
		case "pbkeylen": // SRTO_PBKEYLEN
			cfg.PBKeylen, err = strconv.Atoi(value)
		default:
			err = errors.New("no gosrt equivalent")
		}
		if err != nil {
			return cfg, fmt.Errorf("srt option %s=%q: %w", key, value, err)
		}
	}
	return cfg, nil
}

// dialSRTCaller connects to host:port and, like FFmpeg's libsrt protocol,
// tries the next resolved address when a connection attempt fails. It
// returns the last attempt's error.
func dialSRTCaller(ctx context.Context, host string, port int, cfg *srt.Config) (srt.Conn, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, addr := range addrs {
		var conn srt.Conn
		conn, err = srt.DialWithContext(ctx, "srt", net.JoinHostPort(addr, strconv.Itoa(port)), *cfg)
		if err == nil || ctx.Err() != nil {
			return conn, err
		}
	}
	return nil, err
}
