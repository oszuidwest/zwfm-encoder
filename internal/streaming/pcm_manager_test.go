package streaming

import (
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// pcmCallerStream returns an enabled PCM caller stream for a local port.
func pcmCallerStream(port int) *types.Stream {
	return &types.Stream{ID: "pcm", Enabled: true, Host: "127.0.0.1", Port: port, StreamID: "studio", Codec: types.CodecPCM}
}

// feedAudio writes one 10 ms block through the manager every 10 ms until
// stop closes, as the capture loop does.
func feedAudio(m *Manager, stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(pcmts.BlockDuration)
		defer ticker.Stop()
		block := testPCM(pcmts.BlockFrames)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.WriteAudioFanOut(block)
			}
		}
	}()
	return done
}

func TestPCMCallerStreamLifecycle(t *testing.T) {
	var received atomic.Int64
	connClosed := make(chan struct{})
	port := startTestSRTServer(t,
		func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH },
		func(conn srt.Conn) {
			defer close(connClosed)
			buf := make([]byte, 2048)
			for {
				n, err := conn.Read(buf)
				received.Add(int64(n))
				if err != nil {
					return
				}
			}
		})

	m := NewManager("/nonexistent/ffmpeg-not-needed-for-pcm")
	events := recordStreamEvents(m)
	stream := pcmCallerStream(port)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}
	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stopChan)
	}()
	stopFeed := make(chan struct{})
	fed := feedAudio(m, stopFeed)
	defer func() { close(stopFeed); <-fed }()

	// SRT plays out after the caller's 2 s latency.
	deadline := time.Now().Add(10 * time.Second)
	for received.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the SRT listener received no transport stream")
		}
		time.Sleep(20 * time.Millisecond)
	}
	status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]
	if status.State != types.ProcessRunning || status.Error != "" || status.RetryCount != 0 {
		t.Fatalf("status = %+v, want running without error or retries", status)
	}
	events.mu.Lock()
	started := lastStreamEvent(events.events, "stream_started")
	events.mu.Unlock()
	if started.mode != "caller" || started.message != "Connecting to "+stream.Endpoint() {
		t.Fatalf("stream_started = %+v", started)
	}

	if err := m.Stop(stream.ID); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	waitMonitorDone(t, monitorDone)
	waitDone(t, connClosed, "the SRT connection to close after Stop")
	if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	if m.current(stream.ID) != nil {
		t.Fatal("stream entry remains after Stop")
	}
}

func TestPCMCallerRetriesAfterPeerClosesAndReconnects(t *testing.T) {
	var connections atomic.Int32
	port := startTestSRTServer(t,
		func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH },
		func(conn srt.Conn) {
			if connections.Add(1) == 1 {
				time.Sleep(200 * time.Millisecond)
				_ = conn.Close() // the server drops the first connection
				return
			}
			_, _ = io.Copy(io.Discard, conn)
		})

	m := NewManager("/nonexistent/ffmpeg-not-needed-for-pcm")
	events := recordStreamEvents(m)
	stream := pcmCallerStream(port)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}
	m.mu.Lock()
	m.streams[stream.ID].backoff = util.NewBackoff(100*time.Millisecond, 100*time.Millisecond)
	m.mu.Unlock()
	stopChan := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stopChan)
	}()
	defer func() {
		_ = m.Stop(stream.ID)
		close(stopChan)
		waitMonitorDone(t, monitorDone)
	}()

	// Allow for gosrt's 5 s peer idle timeout should the shutdown get lost.
	deadline := time.Now().Add(15 * time.Second)
	for slices.Index(events.names()[1:], "stream_started") < 0 {
		if time.Now().After(deadline) {
			t.Fatalf("events = %v, want a second stream_started", events.names())
		}
		time.Sleep(20 * time.Millisecond)
	}
	events.mu.Lock()
	failure := lastStreamEvent(events.events, "stream_error")
	events.mu.Unlock()
	if failure.event == "" {
		t.Fatal("no stream_error before the reconnect")
	}
	if got := events.names(); !slices.Equal(got[:4], []string{"stream_started", "stream_error", "stream_retry", "stream_started"}) {
		t.Fatalf("events = %v, want started, error, retry, started", got)
	}
	status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]
	if status.State != types.ProcessRunning || status.RetryCount != 1 {
		t.Fatalf("status after reconnect = %+v, want running with 1 retry", status)
	}
	// stream_started precedes the connection, as it precedes FFmpeg's.
	deadline = time.Now().Add(5 * time.Second)
	for connections.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("server saw %d connections, want 2", connections.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPCMCallerErrorEventCarriesTheCause(t *testing.T) {
	port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.REJECT }, nil)
	m := NewManager("/nonexistent/ffmpeg-not-needed-for-pcm")
	var errMsg atomic.Value
	m.SetEventCallback(func(_, _, _, event, _, err string, _, _ int) {
		if event == "stream_error" {
			errMsg.Store(err)
		}
	}, nil)
	stream := pcmCallerStream(port)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v", started, err)
	}
	stopChan := make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); m.MonitorAndRetry(stream.ID, staticStreamContext{stream: stream}, stopChan) }()
	defer func() { _ = m.Stop(stream.ID); close(stopChan); waitMonitorDone(t, done) }()

	deadline := time.Now().Add(5 * time.Second)
	for errMsg.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("no stream_error for a rejected connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
	want := "connect to " + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if got := errMsg.Load().(string); !strings.Contains(got, want) {
		t.Fatalf("stream_error = %q, want it to name %q", got, want)
	}
	if status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]; !strings.Contains(status.Error, want) {
		t.Fatalf("status error = %q, want it to name %q", status.Error, want)
	}
}

func TestPCMListenerStreamServesWholeMPEGTSPackets(t *testing.T) {
	port := freeUDPPort(t)
	m := NewManager("/nonexistent/ffmpeg-not-needed-for-pcm")
	events := recordStreamEvents(m)
	stream := &types.Stream{
		ID: "pcm-listener", Enabled: true, Mode: types.StreamModeListener,
		Host: "127.0.0.1", Port: port, Codec: types.CodecPCM,
	}
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start(listener) = %v, %v", started, err)
	}
	stopFeed := make(chan struct{})
	fed := feedAudio(m, stopFeed)

	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	timer := time.AfterFunc(10*time.Second, func() { _ = conn.Close() })
	// A new subscriber starts on a fan-out chunk, which holds whole blocks,
	// so the bytes it reads are TS packets from the first byte on. (The
	// fan-out's SRT payloads are gosrt's default 1456 bytes, so single
	// payloads need not end on a packet boundary.)
	var ts []byte
	buf := make([]byte, 2048)
	for len(ts) < 20*14*pcmts.PacketSize {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("subscriber Read() error = %v", err)
		}
		ts = append(ts, buf[:n]...)
	}
	timer.Stop()
	sawPAT := false
	for off := 0; off+pcmts.PacketSize <= len(ts); off += pcmts.PacketSize {
		if ts[off] != 0x47 {
			t.Fatalf("TS packet at %d starts with %#x", off, ts[off])
		}
		sawPAT = sawPAT || (ts[off+1]&0x1F == 0 && ts[off+2] == 0)
	}
	_ = conn.Close()
	close(stopFeed)
	<-fed
	if !sawPAT {
		t.Fatal("no PAT in 200 ms of stream; it repeats every 100 ms")
	}

	status := m.Statuses(func(string) *types.Stream { return stream })[stream.ID]
	if status.State != types.ProcessRunning || !status.EncoderRunning {
		t.Fatalf("status = %+v, want a running listener with its encoder", status)
	}
	if err := m.Stop(stream.ID); err != nil {
		t.Fatal(err)
	}
	if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	assertUDPPortAvailable(t, port)
}
