package streaming

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// fakeEncoder is an encoder whose output and exit the test controls.
type fakeEncoder struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	stdout *io.PipeReader
	out    *io.PipeWriter // the encoder's output; each Write returns once the caller read it
	stderr string
	killed atomic.Bool

	once sync.Once
	done chan struct{}
	err  error
}

var errFakeKilled = errors.New("fake encoder killed")

func startFakeEncoder(ctx context.Context, stderr string) *fakeEncoder {
	ctx, cancel := context.WithCancelCause(ctx)
	e := &fakeEncoder{ctx: ctx, cancel: cancel, stderr: stderr, done: make(chan struct{})}
	e.stdout, e.out = io.Pipe()
	context.AfterFunc(ctx, func() { e.exit(context.Cause(ctx)) }) // like exec.CommandContext
	return e
}

// exit ends the encoder with err and closes its output, as a process exit does.
func (e *fakeEncoder) exit(err error) {
	e.once.Do(func() {
		e.err = err
		_ = e.out.Close()
		close(e.done)
	})
}

func (e *fakeEncoder) WriteStdin(data []byte) (int, error) { return len(data), nil }
func (e *fakeEncoder) CloseStdin()                         { e.exit(nil) }
func (e *fakeEncoder) Wait() error                         { <-e.done; return e.err }
func (e *fakeEncoder) Cancel(cause error)                  { e.cancel(cause) }
func (e *fakeEncoder) Kill() error                         { e.killed.Store(true); e.exit(errFakeKilled); return nil }
func (e *fakeEncoder) Context() context.Context            { return e.ctx }
func (e *fakeEncoder) Stderr() string                      { return e.stderr }
func (e *fakeEncoder) Stdout() io.Reader                   { return e.stdout }

func (e *fakeEncoder) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	ffmpeg.Escalate(done, signalTimeout, killTimeout, func() { onSignal(); e.CloseStdin() }, func() { onKill(); _ = e.Kill() })
}

func (e *fakeEncoder) WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	e.EscalateUntil(e.done, signalTimeout, killTimeout, onSignal, onKill)
	return e.Wait()
}

// write hands output to the caller and waits until the caller has handled all
// earlier output: an empty write returns only once the caller reads again.
func (e *fakeEncoder) write(t *testing.T, chunks ...[]byte) {
	t.Helper()
	for _, chunk := range append(chunks, nil) {
		if _, err := e.out.Write(chunk); err != nil {
			t.Fatalf("encoder output write: %v", err)
		}
	}
}

// fakeConn records every SRT message the caller sends.
type fakeConn struct {
	srt.Conn // the caller uses only Write, Read and Close
	writeErr error
	hangup   chan struct{} // closing it makes Read fail, like a peer hanging up
	closed   chan struct{}
	once     sync.Once

	mu   sync.Mutex
	msgs [][]byte
}

func newFakeConn() *fakeConn {
	return &fakeConn{hangup: make(chan struct{}), closed: make(chan struct{})}
}

func (c *fakeConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, bytes.Clone(p))
	return len(p), nil
}

func (c *fakeConn) Read([]byte) (int, error) {
	select {
	case <-c.hangup:
		return 0, errors.New("peer hung up")
	case <-c.closed:
		return 0, io.EOF
	}
}

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeConn) messages() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.msgs)
}

// gatedDial returns conn once release closes; the run abandoning the dial ends it first.
func gatedDial(conn srt.Conn, release <-chan struct{}) dialFunc {
	return func(ctx context.Context) (srt.Conn, error) {
		select {
		case <-release:
			return conn, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func connectedDial(conn srt.Conn) dialFunc {
	return func(context.Context) (srt.Conn, error) { return conn, nil }
}

func startFakeCaller(t *testing.T, codec types.Codec, dial dialFunc) (*srtCaller, *fakeEncoder) {
	t.Helper()
	var enc *fakeEncoder
	c, err := startSRTCaller(context.Background(), &types.Stream{Host: "127.0.0.1", Port: 9000, Codec: codec}, dial,
		func(ctx context.Context) (encoderProcess, error) {
			enc = startFakeEncoder(ctx, "[aost] warning from the encoder")
			return enc, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Cancel(errStoppedByUser); _ = c.Wait() })
	return c, enc
}

func chunked(b []byte, size int) [][]byte {
	var chunks [][]byte
	for len(b) > 0 {
		n := min(size, len(b))
		chunks, b = append(chunks, b[:n]), b[n:]
	}
	return chunks
}

func TestSRTCallerFramesEncoderOutput(t *testing.T) {
	t.Parallel()
	// 50 PCM blocks: tables at blocks 0, 10, 20... The PAT of block 10 follows
	// one 16-packet and nine 14-packet blocks.
	ts := pcmts.NewMuxer().AppendBlock(nil, testPCM(50*pcmts.BlockFrames))
	secondPAT := (16 + 9*14) * pcmts.PacketSize
	mp3 := testPCM(2000) // the caller treats MP3 as plain bytes

	for _, tc := range []struct {
		name  string
		codec types.Codec
		out   []byte
		// before goes out before the connection, after it the rest, in
		// chunks that split TS packets.
		before int
		want   []byte
	}{
		// The first PAT is gone with the discarded output, and output resumes
		// at the next one even though the connection came mid-packet.
		{"transport stream starts at a PAT", types.CodecOpus, ts, 5000, ts[secondPAT:]},
		{"mp3 is sent from the connection on", types.CodecMP3, mp3, 1234, mp3[1234:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn, release := newFakeConn(), make(chan struct{})
			c, enc := startFakeCaller(t, tc.codec, gatedDial(conn, release))
			enc.write(t, tc.out[:tc.before])
			close(release)
			waitDone(t, c.connected, "the connection")
			enc.write(t, chunked(tc.out[tc.before:], 1000)...)
			enc.CloseStdin()
			if err := c.Wait(); err != nil {
				t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
			}
			waitDone(t, conn.closed, "the connection to close")

			var got []byte
			for i, msg := range conn.messages() {
				if len(msg) == 0 || len(msg) > callerSRTPayloadSize {
					t.Fatalf("message %d has %d bytes, want 1 to %d", i, len(msg), callerSRTPayloadSize)
				}
				if tc.codec != types.CodecMP3 && len(msg)%pcmts.PacketSize != 0 {
					t.Fatalf("message %d has %d bytes, want whole TS packets", i, len(msg))
				}
				got = append(got, msg...)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("sent %d bytes, want the %d bytes from the connection on", len(got), len(tc.want))
			}
		})
	}
}

func TestSRTCallerEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		conn func() *fakeConn
		dial func(*fakeConn) dialFunc
		end  func(*fakeConn, *fakeEncoder, *srtCaller)
		// wantErr is text Wait's error must contain; empty for a clean end.
		wantErr    string
		wantCause  error
		wantKill   bool // the encoder is killed instead of ending on its own
		wantStderr bool // Stderr explains the error
	}{
		{
			name: "dial fails",
			dial: func(*fakeConn) dialFunc {
				return func(context.Context) (srt.Conn, error) { return nil, errors.New("connection rejected") }
			},
			wantErr: "connect to 127.0.0.1:9000: connection rejected", wantKill: true,
		},
		{
			name:    "peer hangs up",
			end:     func(conn *fakeConn, _ *fakeEncoder, _ *srtCaller) { close(conn.hangup) },
			wantErr: "srt connection to 127.0.0.1:9000 closed: peer hung up", wantKill: true,
		},
		{
			name: "send fails",
			conn: func() *fakeConn { conn := newFakeConn(); conn.writeErr = errors.New("queue full"); return conn },
			end: func(_ *fakeConn, enc *fakeEncoder, _ *srtCaller) {
				_, _ = enc.out.Write(make([]byte, 2000)) // the caller kills the encoder, which may refuse later output
			},
			wantErr: "send to 127.0.0.1:9000: queue full", wantKill: true,
		},
		{
			name: "encoder output fails",
			end: func(_ *fakeConn, enc *fakeEncoder, _ *srtCaller) {
				_ = enc.out.CloseWithError(errors.New("bad file descriptor"))
			},
			wantErr: "read encoder output: bad file descriptor", wantKill: true,
		},
		{
			name:    "encoder fails",
			end:     func(_ *fakeConn, enc *fakeEncoder, _ *srtCaller) { enc.exit(errors.New("exit status 1")) },
			wantErr: "exit status 1", wantStderr: true,
		},
		{
			name:    "stop",
			end:     func(_ *fakeConn, _ *fakeEncoder, c *srtCaller) { c.Cancel(errStoppedByUser) },
			wantErr: errStoppedByUser.Error(), wantCause: errStoppedByUser, wantStderr: true,
		},
		{
			name: "stop while connecting",
			dial: func(conn *fakeConn) dialFunc { return gatedDial(conn, nil) },
			end:  func(_ *fakeConn, _ *fakeEncoder, c *srtCaller) { c.Cancel(errStoppedByUser) },
			// The run abandons the dial instead of waiting for it.
			wantErr: errStoppedByUser.Error(), wantCause: errStoppedByUser, wantStderr: true,
		},
		{
			name: "close stdin while connecting",
			dial: func(conn *fakeConn) dialFunc { return gatedDial(conn, nil) },
			end:  func(_ *fakeConn, enc *fakeEncoder, _ *srtCaller) { enc.CloseStdin() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newFakeConn()
			if tc.conn != nil {
				conn = tc.conn()
			}
			dial := connectedDial(conn)
			if tc.dial != nil {
				dial = tc.dial(conn)
			}
			c, enc := startFakeCaller(t, types.CodecMP3, dial)
			if tc.end != nil {
				if tc.dial == nil {
					waitDone(t, c.connected, "the connection")
				}
				tc.end(conn, enc, c)
			}
			done := make(chan struct{})
			go func() { _ = c.Wait(); close(done) }()
			waitDone(t, done, "the run to end")

			err := c.Wait()
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Wait() = %v, want %q", err, tc.wantErr)
			}
			if cause := context.Cause(c.Context()); !errors.Is(cause, tc.wantCause) {
				t.Fatalf("context cause = %v, want %v: a failure must not read as a Stop", cause, tc.wantCause)
			}
			if enc.killed.Load() != tc.wantKill {
				t.Fatalf("encoder killed = %t, want %t", enc.killed.Load(), tc.wantKill)
			}
			if got := c.Stderr() != ""; got != tc.wantStderr {
				t.Fatalf("Stderr() = %q; want the encoder's only when it explains the error", c.Stderr())
			}
			if tc.dial == nil {
				waitDone(t, conn.closed, "the connection to close")
			}
		})
	}
}

// Once the encoder's output ends, a connection error must not replace the
// encoder's exit error, which explains the end.
func TestSRTCallerReleasesConnectionWhenOutputEnds(t *testing.T) {
	t.Parallel()
	for _, connected := range []bool{true, false} {
		t.Run("connected="+strconv.FormatBool(connected), func(t *testing.T) {
			t.Parallel()
			conn, released := newFakeConn(), make(chan struct{})
			dial := connectedDial(conn)
			if !connected {
				dial = func(ctx context.Context) (srt.Conn, error) {
					<-ctx.Done() // a dial that would time out later
					close(released)
					return nil, errors.New("connection timeout")
				}
			}
			c, enc := startFakeCaller(t, types.CodecMP3, dial)
			if connected {
				waitDone(t, c.connected, "the connection")
				released = conn.closed
			}
			_ = enc.out.Close() // the output ends while the encoder still runs
			waitDone(t, released, "the run to let go of the connection")
			enc.exit(errors.New("exit status 1"))
			if err := c.Wait(); err == nil || err.Error() != "exit status 1" || c.Stderr() == "" || enc.killed.Load() {
				t.Fatalf("Wait() = %v, Stderr() = %q, killed = %t; want the encoder's error, explained, without a kill",
					err, c.Stderr(), enc.killed.Load())
			}
		})
	}
}

func TestSRTCallerLoopback(t *testing.T) {
	t.Parallel()
	const password = "loopback-secret"
	var (
		mu       sync.Mutex
		received []byte
		largest  int
	)
	gotStreamID := make(chan string, 1)
	port := startTestSRTServer(t,
		func(req srt.ConnRequest) srt.ConnType {
			gotStreamID <- req.StreamId()
			if !req.IsEncrypted() || req.SetPassphrase(password) != nil {
				return srt.REJECT
			}
			return srt.PUBLISH
		},
		func(conn srt.Conn) {
			for buf := make([]byte, 2048); ; {
				n, err := conn.Read(buf) // one SRT message per read
				mu.Lock()
				received, largest = append(received, buf[:n]...), max(largest, n)
				mu.Unlock()
				if err != nil {
					return
				}
			}
		})
	stream := &types.Stream{Host: "127.0.0.1", Port: port, StreamID: "studio", Password: password, Codec: types.CodecPCM}
	cfg := callerSRTConfig(stream)
	// 100 ms keeps the test fast; 1456 simulates gosrt's payload increase for a smaller peer MSS.
	// A gosrt listener never advertises that MSS, so verify payloadSink's pkt_size limit here.
	cfg.Latency, cfg.PayloadSize = 100*time.Millisecond, 1456
	c, err := startSRTCaller(context.Background(), stream, dialSRT(stream, cfg), func(ctx context.Context) (encoderProcess, error) {
		return asProcess(startPCMEncoder(ctx))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.Cancel(errStoppedByUser); _ = c.Wait() }()
	waitDone(t, c.connected, "the caller to connect")
	if id := <-gotStreamID; id != "studio" {
		t.Fatalf("stream id = %q, want studio", id)
	}

	pcm := testPCM(50 * pcmts.BlockFrames)
	for rest := pcm; len(rest) > 0; rest = rest[min(len(rest), 1000):] {
		if _, err := c.WriteStdin(rest[:min(len(rest), 1000)]); err != nil {
			t.Fatal(err)
		}
	}
	// Closing before delivery would drop what the receiver still buffers.
	want := pcmts.NewMuxer().AppendBlock(nil, pcm)
	var got []byte
	var gotLargest int
	waitUntil(t, "the muxer output to arrive", func() bool {
		mu.Lock()
		defer mu.Unlock()
		got, gotLargest = bytes.Clone(received), largest
		return len(got) >= len(want)
	})
	if !bytes.Equal(got, want) || gotLargest != callerSRTPayloadSize {
		t.Fatalf("received %d bytes in messages of up to %d; want the %d-byte muxer output in messages of up to %d",
			len(got), gotLargest, len(want), callerSRTPayloadSize)
	}
	c.CloseStdin()
	if err := c.Wait(); err != nil {
		t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
	}
}
