package streaming

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/lame"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

var errEncoderStart = errors.New("start mp3 encoder: libmp3lame not found")

func failingStart(context.Context, *types.Stream) (proc.Process, error) {
	return nil, errEncoderStart
}

func fakeStart(b proctest.Behavior) StartEncoderFunc {
	return func(ctx context.Context, _ *types.Stream) (proc.Process, error) {
		return proctest.Start(ctx, b), nil
	}
}

var (
	longRunning = proctest.Behavior{IgnoreStdinEnd: true, TrapSignal: true}
	exitsAtOnce = proctest.Behavior{ExitErr: errors.New("exit status 1")}
)

func requireLAME(t *testing.T) {
	t.Helper()
	if err := lame.Available(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
}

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
	go func(owned *Stream) {
		defer close(done)
		m.MonitorAndRetry(stream.ID, owned, staticStreamContext{stream: stream}, stop)
	}(m.current(stream.ID))
	t.Cleanup(func() { _ = m.Stop(stream.ID); close(stop); waitMonitorDone(t, done) })
	return done
}

func dialTestSubscriber(t *testing.T, addr string) srt.Conn {
	t.Helper()
	cfg := srt.DefaultConfig()
	cfg.ConnectionTimeout = time.Second
	cfg.Latency = 50 * time.Millisecond
	cfg.StreamId = "read:test"
	conn, err := srt.Dial("srt", addr, cfg)
	if err != nil {
		t.Fatalf("Dial(%s) error = %v", addr, err)
	}
	return conn
}

func ffmpegHasEncoder(t *testing.T, ffmpegPath, encoder string) bool {
	t.Helper()
	out, err := exec.Command(ffmpegPath, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatalf("ffmpeg -encoders failed: %v", err)
	}
	return bytes.Contains(out, []byte(" "+encoder+" "))
}
