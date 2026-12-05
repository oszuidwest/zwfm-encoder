package streaming

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// noFFmpeg is the FFmpeg path of managers that only run PCM streams.
const noFFmpeg = "/nonexistent/ffmpeg-not-needed-for-pcm"

// testPCM returns s16le stereo audio: a sine on the left and deterministic
// noise on the right, so every bit position changes.
func testPCM(frames int) []byte {
	pcm := make([]byte, 0, frames*4)
	seed := uint32(0x2545F491)
	for i := range frames {
		left := int(20000 * math.Sin(2*math.Pi*997*float64(i)/pcmts.SampleRate))
		seed ^= seed << 13
		seed ^= seed >> 17
		seed ^= seed << 5
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(left&0xFFFF))
		pcm = binary.LittleEndian.AppendUint16(pcm, uint16(seed&0xFFFF))
	}
	return pcm
}

// startTestSRTServer runs a gosrt server on a free local port.
func startTestSRTServer(t *testing.T, connect func(srt.ConnRequest) srt.ConnType, publish func(srt.Conn)) int {
	t.Helper()
	port := freeUDPPort(t)
	cfg := srt.DefaultConfig()
	server := &srt.Server{Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Config: &cfg,
		HandleConnect: connect, HandlePublish: publish}
	if err := server.Listen(); err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	go func() { _ = server.Serve() }()
	t.Cleanup(server.Shutdown)
	return port
}

// waitDone waits up to 10 s, room for gosrt's 5 s peer idle timeout.
func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitUntil polls cond for up to 15 s: SRT delivery adds the caller's 2 s
// latency, and a lost shutdown gosrt's 5 s idle timeout.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// startMonitor runs MonitorAndRetry for stream until the test ends.
func startMonitor(t *testing.T, m *Manager, stream *types.Stream) <-chan struct{} {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stop) }()
	t.Cleanup(func() { _ = m.Stop(stream.ID); close(stop); waitMonitorDone(t, done) })
	return done
}

// encodeWithPCMEncoder runs pcm through the listener-mode PCM encoder, the
// production path, in capture-sized writes, and returns its transport stream.
func encodeWithPCMEncoder(t *testing.T, pcm []byte) ([]byte, *pcmProcess) {
	t.Helper()
	p, err := startPCMListenerEncoder(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan []byte)
	go func() { b, _ := io.ReadAll(p.Stdout()); out <- b }()
	for rest := pcm; len(rest) > 0; rest = rest[min(len(rest), 4096):] {
		if _, err := p.WriteStdin(rest[:min(len(rest), 4096)]); err != nil {
			t.Fatalf("WriteStdin() error = %v", err)
		}
	}
	p.CloseStdin()
	ts := <-out
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
	}
	return ts, p
}

func TestCallerSRTConfigMatchesBuildSRTURL(t *testing.T) {
	t.Parallel()
	for _, password := range []string{"", "correct horse"} {
		stream := &types.Stream{Host: "srt.example.com", Port: 9000, StreamID: "studio", Password: password}
		u, err := url.Parse(BuildSRTURL(stream))
		if err != nil {
			t.Fatal(err)
		}
		cfg, q := callerSRTConfig(stream), u.Query()
		// Options gosrt acts on, and their gosrt values; FFmpeg takes latency
		// in microseconds. A caller dials, and gosrt carries live mode.
		want := map[string]string{
			"pkt_size": strconv.Itoa(int(cfg.PayloadSize)), "latency": strconv.FormatInt(cfg.Latency.Microseconds(), 10),
			"streamid": cfg.StreamId, "transtype": cfg.TransmissionType, "mode": "caller",
		}
		if password != "" {
			want["passphrase"], want["pbkeylen"] = cfg.Passphrase, strconv.Itoa(cfg.PBKeylen)
		} else if cfg.Passphrase != "" {
			t.Fatalf("gosrt passphrase %q without a password", cfg.Passphrase)
		}
		// FFmpeg-only: gosrt v0.13 ignores OverheadBW and MaxBW.
		ffmpegOnly := map[string]bool{"oheadbw": true, "maxbw": true}
		for key := range q {
			if _, ok := want[key]; !ok && !ffmpegOnly[key] {
				t.Errorf("BuildSRTURL option %s needs a gosrt counterpart or a place in ffmpegOnly", key)
			}
		}
		for key, value := range want {
			if q.Get(key) != value {
				t.Errorf("password %q: %s = %q in the URL, %q in the gosrt config", password, key, q.Get(key), value)
			}
		}
	}
}

func TestPCMCallerSRTLoopback(t *testing.T) {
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
	stream := &types.Stream{Host: "127.0.0.1", Port: port, StreamID: "studio", Password: password}
	cfg := callerSRTConfig(stream)
	// A short latency keeps the test fast. PayloadSize 1456 is what gosrt
	// switches to when the peer advertises an MSS below 1500 (dial.go:524-527),
	// which a gosrt listener never does: messages must stay at pkt_size.
	cfg.Latency, cfg.PayloadSize = 100*time.Millisecond, 1456
	p, err := startPCMCaller(context.Background(), stream, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { p.Cancel(errStoppedByUser); _ = p.Wait() }()
	waitDone(t, p.ready, "the caller to connect")
	if id := <-gotStreamID; id != "studio" {
		t.Fatalf("stream id = %q, want studio", id)
	}

	// Whole blocks in uneven pieces; a tail block only goes out on CloseStdin.
	pcm := testPCM(50 * pcmts.BlockFrames)
	for rest := pcm; len(rest) > 0; rest = rest[min(len(rest), 1000):] {
		if _, err := p.WriteStdin(rest[:min(len(rest), 1000)]); err != nil {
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
	p.CloseStdin()
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait() after CloseStdin = %v, want a clean end", err)
	}
}

func TestPCMCallerWhileConnecting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		end       func(*pcmProcess)
		wantErr   error // nil for a clean end
		wantCause error
	}{
		{"stop", func(p *pcmProcess) { p.Cancel(errStoppedByUser) }, errStoppedByUser, errStoppedByUser},
		{"close stdin", (*pcmProcess).CloseStdin, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The connection never completes; only the end of the run cancels it.
			dialing := make(chan struct{})
			p, err := startPCMProcess(context.Background(), func(ctx context.Context, _ func(error)) (io.WriteCloser, error) {
				close(dialing)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, dialing, "the connection attempt")
			wrote := make(chan struct{})
			go func() {
				defer close(wrote)
				for range 20 { // discarded, so writes must not wait for the connection
					if _, err := p.WriteStdin(make([]byte, pcmts.BlockBytes)); err != nil {
						t.Errorf("WriteStdin() while connecting = %v", err)
						return
					}
				}
			}()
			waitDone(t, wrote, "writes while connecting")
			tc.end(p)
			select {
			case <-p.done:
			case <-time.After(time.Second):
				t.Fatal("the run waited for the pending connection")
			}
			if err := p.Wait(); !errors.Is(err, tc.wantErr) { // errors.Is(x, nil) means x == nil
				t.Fatalf("Wait() = %v, want %v", err, tc.wantErr)
			}
			if cause := context.Cause(p.Context()); !errors.Is(cause, tc.wantCause) {
				t.Fatalf("context cause = %v, want %v", cause, tc.wantCause)
			}
			if _, err := p.WriteStdin([]byte{0, 0, 0, 0}); err == nil {
				t.Fatal("WriteStdin() after the end succeeded")
			}
		})
	}
}

func TestPCMListenerEncoderLifecycle(t *testing.T) {
	t.Parallel()
	t.Run("close stdin sends the tail and ends cleanly", func(t *testing.T) {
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
	for _, blocked := range []bool{false, true} {
		t.Run("kill reaches stdin and stdout, blocked="+strconv.FormatBool(blocked), func(t *testing.T) {
			t.Parallel()
			p, err := startPCMListenerEncoder(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			writeErr := make(chan error, 1)
			if blocked {
				// Nobody reads stdout, so the run and this write both block.
				go func() { _, err := p.WriteStdin(make([]byte, 3*pcmts.BlockBytes)); writeErr <- err }()
				time.Sleep(50 * time.Millisecond)
			}
			_ = p.Kill()
			if blocked {
				select {
				case err := <-writeErr:
					if !errors.Is(err, errPCMKilled) {
						t.Fatalf("blocked WriteStdin() = %v, want errPCMKilled", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("Kill left a stdin writer blocked")
				}
			}
			// The failure, not the EOF of a clean end.
			if _, err := io.ReadAll(p.Stdout()); !errors.Is(err, errPCMKilled) {
				t.Fatalf("stdout after Kill = %v, want errPCMKilled", err)
			}
			if err := p.Wait(); !errors.Is(err, errPCMKilled) {
				t.Fatalf("Wait() = %v, want errPCMKilled", err)
			}
		})
	}
}

// failingSink fails its third write.
type failingSink struct {
	writes int
	closed bool
}

func (s *failingSink) Write(p []byte) (int, error) {
	s.writes++
	if s.writes > 2 {
		return 0, errors.New("queue full")
	}
	return len(p), nil
}

func (s *failingSink) Close() error { s.closed = true; return nil }

func TestPCMEncoderSinkWriteFailureEndsTheRun(t *testing.T) {
	t.Parallel()
	sink := &failingSink{}
	p, err := startPCMProcess(context.Background(), func(context.Context, func(error)) (io.WriteCloser, error) { return sink, nil })
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, p.ready, "the sink")
	var writeErr error
	for i := 0; i < 10 && writeErr == nil; i++ {
		_, writeErr = p.WriteStdin(make([]byte, pcmts.BlockBytes))
	}
	if writeErr == nil {
		t.Fatal("WriteStdin() kept succeeding after the sink failed")
	}
	waitDone(t, p.done, "the failed run to end")
	if err := p.Wait(); err == nil || !strings.Contains(err.Error(), "write transport stream: queue full") {
		t.Fatalf("Wait() = %v, want the sink's error", err)
	}
	if context.Cause(p.Context()) != nil || !sink.closed {
		t.Fatalf("cause %v, sink closed %t; a failure is no stop, and the sink must close", context.Cause(p.Context()), sink.closed)
	}
}
