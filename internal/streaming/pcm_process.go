package streaming

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// encoderProcess is a running stream encoder: an FFmpeg subprocess, or the
// in-process PCM encoder that replaces FFmpeg for PCM streams. The manager
// drives both through the same lifecycle.
type encoderProcess interface {
	WriteStdin(data []byte) (int, error)
	CloseStdin()
	Wait() error
	WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error
	EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func())
	Cancel(cause error)
	Context() context.Context
	Stderr() string
	Stdout() io.Reader
	Kill() error
}

var (
	_ encoderProcess = (*ffmpeg.StartResult)(nil)
	_ encoderProcess = (*pcmProcess)(nil)
)

// errPCMKilled is the cancel cause of [pcmProcess.Kill], the in-process
// counterpart of a killed FFmpeg process.
var errPCMKilled = errors.New("pcm encoder killed")

// pcmSink receives the muxed transport stream.
type pcmSink interface {
	Write(p []byte) (int, error)
	Close() error
}

// pcmProcess muxes s16le PCM into SMPTE 302M over MPEG-TS in-process and
// mimics an FFmpeg subprocess for the manager: stdin is a pipe, closing it
// ends the run cleanly, and Cancel or Kill ends it with an error whose cause
// Context reports.
type pcmProcess struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool

	// stdoutR and stdoutW carry the transport stream in listener mode; both
	// are nil for callers, which write to their SRT connection.
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter

	// ready closes once the sink is open; audio before it is discarded.
	ready chan struct{}

	failOnce sync.Once
	failMu   sync.Mutex
	failErr  error

	done chan struct{}
	err  error
}

// pcmConnectFunc opens the sink. It runs concurrently with reading stdin, and
// audio that arrives before it returns is discarded, as nothing could carry
// it yet. A non-nil error ends the run with that error.
type pcmConnectFunc func(ctx context.Context, fail func(error)) (pcmSink, error)

// startPCMCaller starts a PCM encoder that sends to stream's SRT listener with
// the parameters of [BuildSRTURL]. Like an FFmpeg start it returns before the
// connection exists: a failed connection ends the run with an error.
func startPCMCaller(ctx context.Context, stream *types.Stream) (*pcmProcess, error) {
	host, port := stream.Host, stream.Port
	cfg, cfgErr := callerSRTConfig(stream)
	return startPCMProcess(ctx, false, func(ctx context.Context, fail func(error)) (pcmSink, error) {
		if cfgErr != nil {
			return nil, cfgErr
		}
		conn, err := dialSRTCaller(ctx, host, port, &cfg)
		if err != nil {
			return nil, err
		}
		// The caller never receives media, so Read returns only once the
		// connection closes: the peer hung up or went idle.
		go func() {
			buf := make([]byte, srt.MAX_PAYLOAD_SIZE)
			for {
				if _, err := conn.Read(buf); err != nil {
					fail(fmt.Errorf("srt connection to %s closed: %w", net.JoinHostPort(host, strconv.Itoa(port)), err))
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
	return startPCMProcess(ctx, true, nil)
}

func startPCMProcess(ctx context.Context, listener bool, connect pcmConnectFunc) (*pcmProcess, error) {
	if err := ctx.Err(); err != nil {
		// Like exec.CommandContext, refuse to start under a cancelled context.
		return nil, fmt.Errorf("start pcm encoder: %w", err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	p := &pcmProcess{ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
	p.stdinR, p.stdinW = io.Pipe()
	sinks := make(chan pcmSink, 1)
	if listener {
		p.stdoutR, p.stdoutW = io.Pipe()
		sinks <- p.stdoutW
		close(p.ready)
	}
	// Cancellation fails the run, which unblocks both pipes.
	context.AfterFunc(ctx, func() { p.fail(context.Cause(ctx)) })
	go p.run(connect, sinks)
	return p, nil
}

// fail ends the run with err: reads from stdin return err, so the run stops,
// and a blocked stdin writer or stdout reader returns at once. The first
// failure wins.
func (p *pcmProcess) fail(err error) {
	p.failOnce.Do(func() {
		p.failMu.Lock()
		p.failErr = err
		p.failMu.Unlock()
		_ = p.stdinR.CloseWithError(err)
		if p.stdoutW != nil {
			_ = p.stdoutW.CloseWithError(err)
		}
	})
}

// failure returns the error fail recorded. A pipe reader closed with
// CloseWithError reports io.ErrClosedPipe to its own reads, so the run takes
// its error from here.
func (p *pcmProcess) failure() error {
	p.failMu.Lock()
	defer p.failMu.Unlock()
	return p.failErr
}

// run pumps stdin into the sink that connect opens, or into the sink already
// in sinks when connect is nil.
func (p *pcmProcess) run(connect pcmConnectFunc, sinks chan pcmSink) {
	runCtx, stopRun := context.WithCancel(p.ctx)
	var connectWg sync.WaitGroup
	if connect != nil {
		connectWg.Go(func() {
			sink, err := connect(runCtx, p.fail)
			if err != nil {
				p.fail(err)
				return
			}
			sinks <- sink
			close(p.ready)
		})
	}

	err := p.pump(sinks)

	stopRun()
	connectWg.Wait()
	// A connection that completed after pump returned is still in sinks.
	select {
	case sink := <-sinks:
		_ = sink.Close()
	default:
	}
	if err == nil && p.stdoutW != nil {
		_ = p.stdoutW.Close() // EOF for the listener's stdout reader
	}
	// Writers to a finished encoder fail, as they would on a dead process.
	if err == nil {
		p.fail(ffmpeg.ErrStdinClosed)
	} else {
		p.fail(err)
	}
	p.err = err
	close(p.done)
}

// pump encodes stdin until it ends, returning nil when stdin was closed and
// the failure that ended the run otherwise. It closes the sink it took.
func (p *pcmProcess) pump(sinks <-chan pcmSink) error {
	var (
		sink pcmSink
		mux  *pcmts.Muxer
		out  []byte
		buf  = make([]byte, pcmts.BlockBytes)
	)
	defer func() {
		if sink != nil && sink != pcmSink(p.stdoutW) {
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
			out = mux.AppendBlock(out[:0], buf[:n])
			if len(out) > 0 {
				if _, err := sink.Write(out); err != nil {
					// An earlier failure, such as a cancel, may have caused this one.
					p.fail(fmt.Errorf("write transport stream: %w", err))
					return p.failure()
				}
			}
		}
		switch {
		case readErr == nil:
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			return nil // stdin closed; whole frames of a partial block were sent
		case p.failure() != nil:
			return p.failure()
		default:
			return readErr
		}
	}
}

// WriteStdin writes PCM to the encoder, blocking until the encoder takes it.
// It returns ffmpeg.ErrStdinClosed after CloseStdin, and the run's failure
// once the run has failed.
func (p *pcmProcess) WriteStdin(data []byte) (int, error) {
	if p.stdinClosed.Load() {
		return 0, ffmpeg.ErrStdinClosed
	}
	n, err := p.stdinW.Write(data)
	if err != nil && p.stdinClosed.Load() {
		return n, ffmpeg.ErrStdinClosed
	}
	return n, err
}

// CloseStdin ends the input; the run then sends what it has and exits cleanly.
func (p *pcmProcess) CloseStdin() {
	if p.stdinClosed.CompareAndSwap(false, true) {
		_ = p.stdinW.Close()
	}
}

// Wait blocks until the run ends and returns nil after a clean end of stdin.
func (p *pcmProcess) Wait() error {
	<-p.done
	return p.err
}

// EscalateUntil mirrors [ffmpeg.StartResult.EscalateUntil]: the graceful step
// closes stdin and the forced step cancels the run.
func (p *pcmProcess) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	select {
	case <-done:
		return
	case <-time.After(signalTimeout):
		onSignal()
		p.CloseStdin()
	}
	select {
	case <-done:
		return
	case <-time.After(killTimeout):
		onKill()
		_ = p.Kill()
	}
	<-done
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
// an FFmpeg caller. gosrt's own Config.UnmarshalURL does not fit: it reads
// latency in milliseconds where FFmpeg uses microseconds, and has no pkt_size.
// An option without a translation is an error rather than silently dropped.
func callerSRTConfig(stream *types.Stream) (srt.Config, error) {
	cfg := srt.DefaultConfig()
	_, rawQuery, _ := strings.Cut(BuildSRTURL(stream), "?")
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return cfg, fmt.Errorf("parse srt options: %w", err)
	}
	for key, values := range params {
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
// tries the next resolved address when a connection attempt fails.
func dialSRTCaller(ctx context.Context, host string, port int, cfg *srt.Config) (srt.Conn, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, addr := range addrs {
		var conn srt.Conn
		conn, err = srt.DialWithContext(ctx, "srt", net.JoinHostPort(addr, strconv.Itoa(port)), *cfg)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("connect to %s: %w", net.JoinHostPort(host, strconv.Itoa(port)), err)
}
