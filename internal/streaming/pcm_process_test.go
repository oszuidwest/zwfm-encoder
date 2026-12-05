package streaming

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"reflect"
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

// testPCM returns frames of s16le stereo audio: a sine on the left and
// deterministic noise on the right, so every bit position changes.
func testPCM(frames int) []byte {
	pcm := make([]byte, 0, frames*4)
	seed := uint32(0x2545F491)
	for i := range frames {
		left := int(20000 * math.Sin(2*math.Pi*997*float64(i)/pcmts.SampleRate))
		seed ^= seed << 13
		seed ^= seed >> 17
		seed ^= seed << 5
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(left&0xFFFF)) // two's complement
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(seed&0xFFFF))
	}
	return pcm
}

// startTestSRTServer runs a gosrt server on a free local port and returns
// the port.
func startTestSRTServer(t *testing.T, connect func(srt.ConnRequest) srt.ConnType, publish func(srt.Conn)) int {
	t.Helper()
	port := freeUDPPort(t)
	cfg := srt.DefaultConfig()
	server := &srt.Server{
		Addr:          net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		Config:        &cfg,
		HandleConnect: connect,
		HandlePublish: publish,
	}
	if err := server.Listen(); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	go func() { _ = server.Serve() }()
	t.Cleanup(server.Shutdown)
	return port
}

// noFFmpeg is the FFmpeg path of managers that only run PCM streams.
const noFFmpeg = "/nonexistent/ffmpeg-not-needed-for-pcm"

// waitDone waits for done. The 10 s leave room for gosrt's 5 s peer idle
// timeout, which ends a connection whose shutdown packet got lost.
func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitUntil polls cond until it holds, for at most 15 s: SRT delivery adds
// the caller's 2 s latency, and a lost shutdown gosrt's 5 s idle timeout.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startMonitor runs MonitorAndRetry for stream and, at cleanup, stops the
// stream and waits for the monitor to return.
func startMonitor(t *testing.T, m *Manager, stream *types.Stream) <-chan struct{} {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stop)
	}()
	t.Cleanup(func() {
		_ = m.Stop(stream.ID)
		close(stop)
		waitMonitorDone(t, done)
	})
	return done
}

// encodeWithPCMEncoder runs pcm through the listener-mode PCM encoder, the
// production path, and returns its transport stream once stdin is closed.
func encodeWithPCMEncoder(t *testing.T, pcm []byte) ([]byte, *pcmProcess) {
	t.Helper()
	p, err := startPCMListenerEncoder(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan []byte)
	go func() { b, _ := io.ReadAll(p.Stdout()); out <- b }()
	for rest := pcm; len(rest) > 0; {
		n := min(len(rest), 4096) // capture reads do not line up with blocks
		if _, err := p.WriteStdin(rest[:n]); err != nil {
			t.Fatalf("WriteStdin() error = %v", err)
		}
		rest = rest[n:]
	}
	p.CloseStdin()
	ts := <-out
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
	}
	return ts, p
}

func TestCallerSRTConfigUsesBuildSRTURLParameters(t *testing.T) {
	t.Parallel()
	for _, password := range []string{"", "correct horse"} {
		stream := &types.Stream{Host: "srt.example.com", Port: 9000, StreamID: "studio", Password: password, Codec: types.CodecPCM}
		cfg, err := callerSRTConfig(stream)
		if err != nil {
			t.Fatalf("callerSRTConfig() error = %v; every BuildSRTURL option needs a gosrt translation", err)
		}
		want := srt.DefaultConfig()
		want.PayloadSize = 1316         // pkt_size
		want.OverheadBW = 100           // oheadbw
		want.MaxBW = -1                 // maxbw
		want.TransmissionType = "live"  // transtype
		want.Latency = callerSRTLatency // latency, given to FFmpeg in microseconds
		want.StreamId = "studio"        // streamid
		if password != "" {
			want.Passphrase = password // passphrase
			want.PBKeylen = 16         // pbkeylen
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("password %q: config = %+v, want %+v", password, cfg, want)
		}
		// gosrt applies Latency to both directions, as libsrt's SRTO_LATENCY does.
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if cfg.ReceiverLatency != callerSRTLatency || cfg.PeerLatency != callerSRTLatency {
			t.Errorf("receiver/peer latency = %v/%v, want %v", cfg.ReceiverLatency, cfg.PeerLatency, callerSRTLatency)
		}
	}
}

func TestPCMCallerSRTLoopback(t *testing.T) {
	t.Parallel()
	const password = "loopback-secret"
	var (
		mu       sync.Mutex
		received []byte
	)
	gotStreamID := make(chan string, 1)
	published := make(chan struct{})
	port := startTestSRTServer(t,
		func(req srt.ConnRequest) srt.ConnType {
			gotStreamID <- req.StreamId()
			if !req.IsEncrypted() || req.SetPassphrase(password) != nil {
				return srt.REJECT
			}
			return srt.PUBLISH
		},
		func(conn srt.Conn) {
			close(published)
			buf := make([]byte, 2048)
			for {
				n, err := conn.Read(buf)
				mu.Lock()
				received = append(received, buf[:n]...)
				mu.Unlock()
				if err != nil {
					return
				}
			}
		})

	stream := &types.Stream{Host: "127.0.0.1", Port: port, StreamID: "studio", Password: password, Codec: types.CodecPCM}
	p, err := startPCMCaller(context.Background(), stream)
	if err != nil {
		t.Fatalf("startPCMCaller() error = %v", err)
	}
	defer func() {
		p.Cancel(errStoppedByUser)
		_ = p.Wait()
	}()
	waitDone(t, published, "the listener to accept")
	waitDone(t, p.ready, "the caller to connect")
	if id := <-gotStreamID; id != "studio" {
		t.Fatalf("stream id = %q, want studio", id)
	}

	// 50 blocks written in uneven pieces. A short tail block would only go
	// out on CloseStdin, which closes the connection; the listener encoder
	// tests cover the tail.
	pcm := testPCM(50 * pcmts.BlockFrames)
	for rest := pcm; len(rest) > 0; {
		n := min(len(rest), 1000)
		if _, err := p.WriteStdin(rest[:n]); err != nil {
			t.Fatalf("WriteStdin() error = %v", err)
		}
		rest = rest[n:]
	}
	want := pcmts.NewMuxer().AppendBlock(nil, pcm)
	// SRT delivers after the 2 s latency the caller asks for. Closing the
	// connection earlier would drop what the receiver still buffers.
	var got []byte
	waitUntil(t, "the muxer output to arrive", func() bool {
		mu.Lock()
		defer mu.Unlock()
		got = bytes.Clone(received)
		return len(got) >= len(want)
	})
	if !bytes.Equal(got, want) {
		t.Fatalf("received %d bytes that differ from the %d-byte muxer output", len(got), len(want))
	}
	p.CloseStdin()
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
	}
}

func TestPCMCallerFailsWhenPeerRejectsOrCloses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		connect func(srt.ConnRequest) srt.ConnType
		wantErr string
	}{
		{
			name:    "rejected",
			connect: func(srt.ConnRequest) srt.ConnType { return srt.REJECT },
			wantErr: "connect to 127.0.0.1:",
		},
		{
			// The caller writes nothing, so only its read side sees the close.
			name:    "closed while idle",
			connect: func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH },
			wantErr: "closed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			port := startTestSRTServer(t, tt.connect, func(conn srt.Conn) {
				// A shutdown sent while the caller still finishes its handshake
				// is lost, and gosrt then needs its 5 s peer idle timeout.
				time.Sleep(200 * time.Millisecond)
				_ = conn.Close()
			})
			p, err := startPCMCaller(context.Background(), &types.Stream{Host: "127.0.0.1", Port: port, Codec: types.CodecPCM})
			if err != nil {
				t.Fatalf("startPCMCaller() error = %v", err)
			}
			waitDone(t, p.done, "the run to fail")
			if err := p.Wait(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Wait() = %v, want an error containing %q", err, tt.wantErr)
			}
			if cause := context.Cause(p.Context()); cause != nil {
				t.Fatalf("context cause = %v; a failure must not look like a stop", cause)
			}
			// Writers to the ended run fail instead of blocking.
			if _, err := p.WriteStdin(make([]byte, 4)); err == nil {
				t.Fatal("WriteStdin() to a failed run succeeded")
			}
		})
	}
}

func TestPCMCallerDiscardsAudioAndStopsWhileConnecting(t *testing.T) {
	t.Parallel()
	// Nothing answers on this port, so the handshake waits for its timeout.
	stream := &types.Stream{Host: "127.0.0.1", Port: freeUDPPort(t), Codec: types.CodecPCM}
	p, err := startPCMCaller(context.Background(), stream)
	if err != nil {
		t.Fatalf("startPCMCaller() error = %v", err)
	}
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		for range 20 {
			if _, err := p.WriteStdin(make([]byte, pcmts.BlockBytes)); err != nil {
				t.Errorf("WriteStdin() while connecting = %v", err)
				return
			}
		}
	}()
	waitDone(t, wrote, "writes while connecting; they must not wait for the connection")

	p.Cancel(errStoppedByUser)
	waitDone(t, p.done, "a stop during the handshake")
	if !errors.Is(context.Cause(p.Context()), errStoppedByUser) {
		t.Fatalf("context cause = %v, want errStoppedByUser", context.Cause(p.Context()))
	}
	if _, err := p.WriteStdin([]byte{0, 0, 0, 0}); err == nil {
		t.Fatal("WriteStdin() after stop succeeded")
	}
}

func TestPCMCallerCloseStdinWhileConnectingEndsPromptly(t *testing.T) {
	t.Parallel()
	// The connection never completes on its own; only the end of the run can
	// cancel it.
	dialing := make(chan struct{})
	p, err := startPCMProcess(context.Background(), func(ctx context.Context, _ func(error)) (io.WriteCloser, error) {
		close(dialing)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, dialing, "the connection attempt to start")
	p.CloseStdin()
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("a clean end waited for the pending connection")
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait() = %v, want a clean end", err)
	}
}

func TestPCMListenerEncoderStdinAndStdoutLifecycle(t *testing.T) {
	t.Parallel()
	t.Run("close stdin ends cleanly after the tail", func(t *testing.T) {
		t.Parallel()
		pcm := testPCM(3*pcmts.BlockFrames + 7)
		got, p := encodeWithPCMEncoder(t, pcm)
		if want := pcmts.NewMuxer().AppendBlock(nil, pcm); !bytes.Equal(got, want) {
			t.Fatalf("stdout = %d bytes, want the %d-byte muxer output", len(got), len(want))
		}
		if _, err := p.WriteStdin([]byte{0, 0, 0, 0}); !errors.Is(err, ffmpeg.ErrStdinClosed) {
			t.Fatalf("WriteStdin() after CloseStdin = %v, want ErrStdinClosed", err)
		}
	})
	t.Run("kill while idle ends stdout with the cause, not EOF", func(t *testing.T) {
		t.Parallel()
		p, err := startPCMListenerEncoder(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// The run blocks reading stdin; Kill must reach the stdout reader as
		// the failure, not as the EOF of a clean end.
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(p.Stdout()); !errors.Is(err, errPCMKilled) {
			t.Fatalf("stdout read after Kill = %v, want errPCMKilled", err)
		}
	})
	t.Run("kill unblocks a writer and a reader", func(t *testing.T) {
		t.Parallel()
		p, err := startPCMListenerEncoder(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// Nobody reads stdout, so the run blocks writing its first block and
		// the next stdin write blocks too.
		writeErr := make(chan error, 1)
		go func() {
			_, err := p.WriteStdin(make([]byte, 3*pcmts.BlockBytes))
			writeErr <- err
		}()
		time.Sleep(50 * time.Millisecond)
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-writeErr:
			if !errors.Is(err, errPCMKilled) {
				t.Fatalf("blocked WriteStdin() = %v, want errPCMKilled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Kill left a stdin writer blocked")
		}
		if _, err := io.ReadAll(p.Stdout()); !errors.Is(err, errPCMKilled) {
			t.Fatalf("stdout read after Kill = %v, want errPCMKilled", err)
		}
		if err := p.Wait(); !errors.Is(err, errPCMKilled) {
			t.Fatalf("Wait() = %v, want errPCMKilled", err)
		}
	})
}

// failingSink accepts writeOK writes and fails the rest.
type failingSink struct {
	writeOK int
	writes  atomic.Int32
	closed  atomic.Bool
}

func (s *failingSink) Write(p []byte) (int, error) {
	if int(s.writes.Add(1)) > s.writeOK {
		return 0, errors.New("queue full")
	}
	return len(p), nil
}

func (s *failingSink) Close() error { s.closed.Store(true); return nil }

func TestPCMEncoderSinkWriteFailureEndsTheRun(t *testing.T) {
	t.Parallel()
	sink := &failingSink{writeOK: 2}
	p, err := startPCMProcess(context.Background(), func(context.Context, func(error)) (io.WriteCloser, error) {
		return sink, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, p.ready, "the sink")
	// The third block's write fails; later writes must not block.
	var writeErr error
	for i := 0; i < 10 && writeErr == nil; i++ {
		_, writeErr = p.WriteStdin(make([]byte, pcmts.BlockBytes))
	}
	if writeErr == nil {
		t.Fatal("WriteStdin() kept succeeding after the sink failed")
	}
	err = p.Wait()
	if err == nil || !strings.Contains(err.Error(), "write transport stream: queue full") {
		t.Fatalf("Wait() = %v, want the sink's write error", err)
	}
	if context.Cause(p.Context()) != nil {
		t.Fatal("a write failure must not look like a stop")
	}
	if !sink.closed.Load() {
		t.Fatal("the failed sink was not closed")
	}
}

// recordingConn stands in for a gosrt connection whose payload size the
// handshake raised to payload: like gosrt's Write, it cuts every write into
// packets of at most that size.
type recordingConn struct {
	srt.Conn
	payload int
	packets []int
}

func (c *recordingConn) Write(p []byte) (int, error) {
	for rest := len(p); rest > 0; rest -= min(rest, c.payload) {
		c.packets = append(c.packets, min(rest, c.payload))
	}
	return len(p), nil
}

func TestPCMCallerKeepsSRTPayloadsAtPktSize(t *testing.T) {
	t.Parallel()
	// gosrt's dialer sets its payload size to MSS - 44 when the listener
	// advertises a smaller MSS, so an MSS of 1400 yields 1356-byte packets.
	conn := &recordingConn{payload: 1356}
	sink := payloadSink{Conn: conn, size: 1316}
	ts := pcmts.NewMuxer().AppendBlock(nil, testPCM(20*pcmts.BlockFrames))
	if n, err := sink.Write(ts); err != nil || n != len(ts) {
		t.Fatalf("Write() = %d, %v; want %d, nil", n, err, len(ts))
	}
	for i, n := range conn.packets {
		if n > 1316 || n%pcmts.PacketSize != 0 {
			t.Fatalf("SRT packet %d carries %d bytes; want whole TS packets, at most pkt_size 1316", i, n)
		}
	}
}
