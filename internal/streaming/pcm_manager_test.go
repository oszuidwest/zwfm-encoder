package streaming

import (
	"io"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

func pcmCallerStream(port int) *types.Stream {
	return &types.Stream{ID: "pcm", Enabled: true, Host: "127.0.0.1", Port: port, StreamID: "studio", Codec: types.CodecPCM}
}

// feedAudio writes a 10 ms block through the manager every 10 ms, as the
// capture loop does, until the test ends.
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
	m := NewManager(noFFmpeg)
	events := recordStreamEvents(m)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}
	return m, events
}

func TestPCMCallerStreamLifecycle(t *testing.T) {
	t.Parallel()
	var server atomic.Pointer[srt.Conn]
	connClosed := make(chan struct{})
	port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH }, func(conn srt.Conn) {
		defer close(connClosed)
		server.Store(&conn)
		_, _ = io.Copy(io.Discard, conn)
	})
	stream := pcmCallerStream(port)
	m, events := startPCMStream(t, stream)
	monitorDone := startMonitor(t, m, stream)
	feedAudio(t, m)

	// Count packets on arrival; delivery would wait out the 2 s latency.
	waitUntil(t, "transport stream at the listener", func() bool {
		var stats srt.Statistics
		if conn := server.Load(); conn != nil {
			(*conn).Stats(&stats)
		}
		return stats.Accumulated.PktRecv > 0
	})
	status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]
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
}

func TestPCMCallerRetriesAfterPeerClosesAndReconnects(t *testing.T) {
	t.Parallel()
	var connections atomic.Int32
	port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH }, func(conn srt.Conn) {
		if connections.Add(1) == 1 {
			time.Sleep(200 * time.Millisecond) // after the handshake, or the shutdown gets lost
			_ = conn.Close()                   // the server drops the first connection, idle
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	})
	stream := pcmCallerStream(port)
	m, events := startPCMStream(t, stream)
	m.mu.Lock()
	m.streams[stream.ID].backoff = util.NewBackoff(100*time.Millisecond, 100*time.Millisecond)
	m.mu.Unlock()
	startMonitor(t, m, stream)

	// The dial runs concurrently with stream_started, as FFmpeg's connect does.
	waitUntil(t, "a reconnect", func() bool { return connections.Load() == 2 && len(events.names()) >= 4 })
	if got := events.names(); !slices.Equal(got[:4], []string{"stream_started", "stream_error", "stream_retry", "stream_started"}) {
		t.Fatalf("events = %v, want started, error, retry, started", got)
	}
	if status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]; status.State != types.ProcessRunning || status.RetryCount != 1 {
		t.Fatalf("status after reconnect = %+v, want running with 1 retry", status)
	}
}

func TestPCMListenerStreamServesWholeMPEGTSPackets(t *testing.T) {
	t.Parallel()
	port := freeUDPPort(t)
	stream := &types.Stream{ID: "pcm-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecPCM}
	m, events := startPCMStream(t, stream)
	feedAudio(t, m)

	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	defer time.AfterFunc(10*time.Second, func() { _ = conn.Close() }).Stop()
	// A subscriber starts on a fan-out chunk of whole blocks, so it reads TS
	// packets from its first byte, though the fan-out's 1456-byte SRT
	// payloads do not end on packet boundaries.
	var ts []byte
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
	if status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]; !sawPAT || status.State != types.ProcessRunning || !status.EncoderRunning {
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
