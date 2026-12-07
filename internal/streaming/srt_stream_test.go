package streaming

import (
	"bytes"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

func pcmCallerStream(port int) *types.Stream {
	return &types.Stream{ID: "pcm", Enabled: true, Host: "127.0.0.1", Port: port, StreamID: "studio", Codec: types.CodecPCM}
}

const callerPassword = "caller-secret"

var callerCodecs = []struct {
	name   string
	codec  types.Codec
	ffmpeg func(t *testing.T) string
}{
	{"pcm", types.CodecPCM, func(*testing.T) string { return noFFmpeg }},
	{"mp3", types.CodecMP3, func(t *testing.T) string { return writeFakeFFmpeg(t, "#!/bin/sh\nexec cat\n") }},
}

func acceptEncrypted(req srt.ConnRequest) srt.ConnType {
	if req.StreamId() != "studio" || !req.IsEncrypted() || req.SetPassphrase(callerPassword) != nil {
		return srt.REJECT
	}
	return srt.PUBLISH
}

// Match the capture loop's 10 ms cadence.
func feedAudio(t *testing.T, m *Manager) {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(pcmts.BlockDuration)
		defer ticker.Stop()
		for block := testPCM(pcmts.BlockFrames); ; {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.WriteAudioFanOut(block)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

func startPCMStream(t *testing.T, stream *types.Stream) (*Manager, *streamEventRecorder) {
	t.Helper()
	return startStreamWith(t, noFFmpeg, stream)
}

func startStreamWith(t *testing.T, ffmpegPath string, stream *types.Stream) (*Manager, *streamEventRecorder) {
	t.Helper()
	m := NewManager(ffmpegPath)
	events := recordStreamEvents(m)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}
	return m, events
}

func TestCallerStreamLifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range callerCodecs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var server atomic.Pointer[srt.Conn]
			connClosed := make(chan struct{})
			port := startTestSRTServer(t, acceptEncrypted, func(conn srt.Conn) {
				defer close(connClosed)
				server.Store(&conn)
				_, _ = io.Copy(io.Discard, conn)
			})
			stream := pcmCallerStream(port)
			stream.Codec, stream.Password = tc.codec, callerPassword
			m, events := startStreamWith(t, tc.ffmpeg(t), stream)
			monitorDone := startMonitor(t, m, stream)
			feedAudio(t, m)

			// Stats counts packets on arrival; Read waits for the caller's 2 s latency.
			waitUntil(t, "the stream at the listener", func() bool {
				var stats srt.Statistics
				if conn := server.Load(); conn != nil {
					(*conn).Stats(&stats)
				}
				return stats.Accumulated.PktRecv > 0
			})
			status := m.Statuses()[stream.ID]
			if status.State != types.ProcessRunning || status.Error != "" || status.RetryCount != 0 {
				t.Fatalf("status = %+v, want running without error or retries", status)
			}
			if started := events.last("stream_started"); started.mode != "caller" || started.message != "Connecting to "+stream.Endpoint() {
				t.Fatalf("stream_started = %+v", started)
			}
			if err := m.Stop(stream.ID); err != nil {
				t.Fatal(err)
			}
			waitMonitorDone(t, monitorDone)
			waitDone(t, connClosed, "the SRT connection to close after Stop")
			if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) || m.current(stream.ID) != nil {
				t.Fatalf("events = %v, entry left = %t; want started, stopped and no entry", got, m.current(stream.ID) != nil)
			}
		})
	}
}

func TestCallerRetriesAfterPeerClosesAndReconnects(t *testing.T) {
	t.Parallel()
	for _, tc := range callerCodecs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var connections atomic.Int32
			port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH }, func(conn srt.Conn) {
				if connections.Add(1) == 1 {
					// Closing immediately after the handshake can lose shutdown and incur a 5 s idle timeout.
					time.Sleep(200 * time.Millisecond)
					_ = conn.Close()
					return
				}
				_, _ = io.Copy(io.Discard, conn)
			})
			stream := pcmCallerStream(port)
			stream.Codec = tc.codec
			m, events := startStreamWith(t, tc.ffmpeg(t), stream)
			m.mu.Lock()
			m.streams[stream.ID].backoff = util.NewBackoff(100*time.Millisecond, 100*time.Millisecond)
			m.mu.Unlock()
			startMonitor(t, m, stream)

			// Dialing is concurrent, so the second connection can precede its event.
			waitUntil(t, "a reconnect", func() bool { return connections.Load() == 2 && len(events.names()) >= 4 })
			if got := events.names(); !slices.Equal(got[:4], []string{"stream_started", "stream_error", "stream_retry", "stream_started"}) {
				t.Fatalf("events = %v, want started, error, retry, started", got)
			}
			if err := events.last("stream_error").err; !strings.Contains(err, "srt connection to "+stream.Endpoint()+" closed") {
				t.Fatalf("stream_error = %q, want the closed connection", err)
			}
			if status := m.Statuses()[stream.ID]; status.State != types.ProcessRunning || status.RetryCount != 1 {
				t.Fatalf("status after reconnect = %+v, want running with 1 retry", status)
			}
		})
	}
}

func TestPCMListenerStreamServesWholeMPEGTSPackets(t *testing.T) {
	port := testnet.FreeUDPPort(t) // Before t.Parallel, so no FFmpeg forked by a sibling inherits the probe.
	t.Parallel()
	stream := &types.Stream{ID: "pcm-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecPCM}
	m, events := startPCMStream(t, stream)
	feedAudio(t, m)

	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	defer time.AfterFunc(10*time.Second, func() { _ = conn.Close() }).Stop() // unblocks a stalled Read
	// Subscribers start on whole blocks even though 1456-byte SRT payloads split TS packets.
	var ts []byte
	// About 200 ms at 14 packets per block, so two PAT periods.
	for buf := make([]byte, 2048); len(ts) < 20*14*pcmts.PacketSize; {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("subscriber Read() error = %v", err)
		}
		ts = append(ts, buf[:n]...)
	}
	_ = conn.Close()
	sawPAT := false
	for off := 0; off+pcmts.PacketSize <= len(ts); off += pcmts.PacketSize {
		if ts[off] != 0x47 {
			t.Fatalf("TS packet at %d starts with %#x", off, ts[off])
		}
		sawPAT = sawPAT || ts[off+1]&0x1F == 0 && ts[off+2] == 0
	}
	if status := m.Statuses()[stream.ID]; !sawPAT || status.State != types.ProcessRunning || !status.EncoderRunning {
		t.Fatalf("PAT seen = %t, status = %+v; want a PAT within 200 ms and a running encoder", sawPAT, status)
	}
	if err := m.Stop(stream.ID); err != nil {
		t.Fatal(err)
	}
	if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	assertUDPPortAvailable(t, port)
}

func TestListenerRebindsAfterSRTListenerStops(t *testing.T) {
	t.Parallel()
	port := testnet.FreeUDPPort(t)
	stream := &types.Stream{ID: "pcm-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecPCM}
	m, events := startPCMStream(t, stream)
	old := m.current(stream.ID)
	old.backoff = util.NewBackoff(10*time.Millisecond, 10*time.Millisecond)
	startMonitor(t, m, stream)
	// Serve ends while the manager still owns the stream, as when Accept2 fails.
	old.fanout.Shutdown()
	events.waitFor(t, "stream_started", 2)
	_ = dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port))).Close()
}

func TestStopEndsEncoderBehindLauncher(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mode   types.StreamMode
		reject bool
	}{
		{"caller", types.StreamModeCaller, false},
		{"caller rejected", types.StreamModeCaller, true},
		{"listener", types.StreamModeListener, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Like a Chocolatey shim: killing the launcher leaves its child with the pipes.
			launcher := writeFakeFFmpeg(t, "#!/bin/sh\ncat <&0 &\necho $! > \"$0.child\"\nwait\n")
			child := func() int {
				b, _ := os.ReadFile(launcher + ".child") //nolint:gosec // Test temp dir.
				pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
				return pid
			}
			port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType {
				// No t here: a retry can arrive after the subtest; the test checks the child.
				for deadline := time.Now().Add(15 * time.Second); child() == 0 && time.Now().Before(deadline); {
					time.Sleep(10 * time.Millisecond)
				}
				if tc.reject {
					return srt.REJECT
				}
				return srt.PUBLISH
			}, func(conn srt.Conn) { _, _ = io.Copy(io.Discard, conn) })
			stream := pcmCallerStream(port)
			if stream.Codec, stream.Mode = types.CodecMP3, tc.mode; tc.mode == types.StreamModeListener {
				stream.Port, stream.StreamID = testnet.FreeUDPPort(t), ""
			}
			m, events := startStreamWith(t, launcher, stream)
			feedAudio(t, m)
			if tc.reject {
				startMonitor(t, m, stream)
			}
			waitUntil(t, "the launcher's child", func() bool { return child() != 0 })
			// Runs first, so a hung Stop fails the test instead of hanging the run.
			t.Cleanup(func() {
				if p, err := os.FindProcess(child()); err == nil {
					_ = p.Kill()
				}
			})
			if tc.reject {
				events.waitFor(t, "stream_retry", 1)
			}
			stopped := make(chan struct{})
			go func() { _ = m.Stop(stream.ID); close(stopped) }()
			waitDone(t, stopped, "Stop")
		})
	}
}

func TestOpusStreamEncoderUsesStreamBitrate(t *testing.T) {
	t.Parallel()
	pcm := testPCM(30 * pcmts.BlockFrames)
	p, err := NewManager(noFFmpeg).startEncoder(t.Context(), &types.Stream{Codec: types.CodecOpus, Bitrate: 64})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(p.Stdout()); got <- b }()
	for chunk := range slices.Chunk(pcm, 3001) {
		if _, err := p.WriteStdin(chunk); err != nil {
			t.Fatal(err)
		}
	}
	p.CloseStdin()
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	m, err := pcmts.NewOpusMuxer(64)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := m.AppendPCM(nil, pcm, true); !bytes.Equal(<-got, want) {
		t.Fatal("stream encoder output differs from a 64 kbit/s OpusMuxer")
	}
}
