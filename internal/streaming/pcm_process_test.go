package streaming

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"strconv"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

const noFFmpeg = "/nonexistent/ffmpeg-not-needed-for-pcm"

// Deterministic noise exercises every bit position.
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

func startTestSRTServer(t *testing.T, connect func(srt.ConnRequest) srt.ConnType, publish func(srt.Conn)) int {
	t.Helper()
	ln, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	t.Cleanup(ln.Close)
	go func() {
		for {
			req, err := ln.Accept2()
			if err != nil {
				return
			}
			if connect(req) == srt.REJECT {
				req.Reject(srt.REJ_PEER)
				continue
			}
			if conn, err := req.Accept(); err == nil {
				go func() { publish(conn); _ = conn.Close() }()
			}
		}
	}()
	return ln.Addr().(*net.UDPAddr).Port
}

// Allow for gosrt's 5 s peer idle timeout.
func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Allow for 2 s SRT latency and gosrt's 5 s idle timeout on lost shutdown.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func startMonitor(t *testing.T, m *Manager, stream *types.Stream) <-chan struct{} {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stop) }()
	t.Cleanup(func() { _ = m.Stop(stream.ID); close(stop); waitMonitorDone(t, done) })
	return done
}

func encodeWithPCMEncoder(t *testing.T, pcm []byte) ([]byte, *pcmProcess) {
	t.Helper()
	p, err := startPCMEncoder(context.Background())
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

func TestPCMEncoderLifecycle(t *testing.T) {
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
			p, err := startPCMEncoder(context.Background())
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
			if _, err := io.ReadAll(p.Stdout()); !errors.Is(err, errPCMKilled) {
				t.Fatalf("stdout after Kill = %v, want errPCMKilled", err)
			}
			if err := p.Wait(); !errors.Is(err, errPCMKilled) {
				t.Fatalf("Wait() = %v, want errPCMKilled", err)
			}
		})
	}
}
