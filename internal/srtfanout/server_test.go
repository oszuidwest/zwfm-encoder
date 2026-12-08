package srtfanout

import (
	"bytes"
	"errors"
	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/packet"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
func TestHandleConnect(t *testing.T) {
	t.Parallel()
	const password = "1234567890"
	tests := []struct {
		name           string
		password       string
		maxClients     int
		clients        int64
		req            *fakeRequest
		want           srt.ConnType
		wantPassphrase string
		wantPassCalls  int
	}{
		// Every stream ID subscribes; none is treated as a publisher.
		{name: "empty stream id", req: &fakeRequest{streamID: ""}, want: srt.SUBSCRIBE},
		{name: "read stream id", req: &fakeRequest{streamID: "read:studio"}, want: srt.SUBSCRIBE},
		{name: "plain stream id", req: &fakeRequest{streamID: "studio"}, want: srt.SUBSCRIBE},
		{name: "publish stream id", req: &fakeRequest{streamID: "publish:ignored"}, want: srt.SUBSCRIBE},
		{
			name:     "password requires encryption",
			password: password,
			req:      &fakeRequest{encrypted: false},
			want:     srt.REJECT,
		},
		{
			name:           "password accepts encrypted request",
			password:       password,
			req:            &fakeRequest{encrypted: true},
			want:           srt.SUBSCRIBE,
			wantPassphrase: password,
			wantPassCalls:  1,
		},
		{
			name:           "passphrase error rejects",
			password:       password,
			req:            &fakeRequest{encrypted: true, passphraseErr: errors.New("bad secret")},
			want:           srt.REJECT,
			wantPassphrase: password,
			wantPassCalls:  1,
		},
		{
			name:       "max clients rejects",
			maxClients: 1,
			clients:    1,
			req:        &fakeRequest{},
			want:       srt.REJECT,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server, err := NewServer(Config{
				Port:       9000,
				Password:   tt.password,
				MaxClients: tt.maxClients,
				Logger:     testLogger(),
			})
			if err != nil {
				t.Fatalf("NewServer() error = %v", err)
			}
			server.clientCount.Store(tt.clients)
			if got := server.handleConnect(tt.req); got != tt.want {
				t.Fatalf("handleConnect() = %s, want %s", got, tt.want)
			}
			if tt.req.passphraseCalls != tt.wantPassCalls {
				t.Fatalf("SetPassphrase calls = %d, want %d", tt.req.passphraseCalls, tt.wantPassCalls)
			}
			if tt.req.passphrase != tt.wantPassphrase {
				t.Fatalf("SetPassphrase argument = %q, want %q", tt.req.passphrase, tt.wantPassphrase)
			}
		})
	}
}
func TestWriteDropsOldestAndKeepsNewest(t *testing.T) {
	t.Parallel()
	server := newQueueTestServer(t)
	sub := server.addQueueOnlySubscriber(t)
	server.Write([]byte("one"))
	server.Write([]byte("two"))
	server.Write([]byte("three"))
	if got := len(sub.ch); got != defaultQueueChunks {
		t.Fatalf("queue len = %d, want %d", got, defaultQueueChunks)
	}
	if got := string(<-sub.ch); got != "two" {
		t.Fatalf("first queued chunk = %q, want two", got)
	}
	if got := string(<-sub.ch); got != "three" {
		t.Fatalf("second queued chunk = %q, want three", got)
	}
	if got := sub.drops.Load(); got != 1 {
		t.Fatalf("drops = %d, want 1", got)
	}
	if got := server.DropCount(); got != 1 {
		t.Fatalf("DropCount() = %d, want 1", got)
	}
}
func TestWriteToleratesBurstWithinQueueDepth(t *testing.T) {
	t.Parallel()
	const depth = 32
	server, err := NewServer(Config{Port: 9000, QueueChunks: depth, Logger: testLogger()})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	sub := server.addQueueOnlySubscriber(t)
	// Filling the codec-sized queue must not drop.
	for i := range depth {
		server.Write([]byte{byte(i)})
	}
	if got := server.DropCount(); got != 0 {
		t.Fatalf("DropCount() after burst of %d into depth %d = %d, want 0", depth, depth, got)
	}
	// One chunk past depth drops exactly one.
	server.Write([]byte{0xff})
	if got := server.DropCount(); got != 1 {
		t.Fatalf("DropCount() after overflow = %d, want 1", got)
	}
	if got := len(sub.ch); got != depth {
		t.Fatalf("queue len = %d, want %d", got, depth)
	}
}
func TestWriteCopiesChunkBeforeEnqueue(t *testing.T) {
	t.Parallel()
	server := newQueueTestServer(t)
	sub := server.addQueueOnlySubscriber(t)
	chunk := []byte("live")
	server.Write(chunk)
	chunk[0] = 'x'
	if got := string(<-sub.ch); got != "live" {
		t.Fatalf("queued chunk = %q, want immutable copy", got)
	}
}
func TestWriteDoesNotBlockOnFullSubscriberQueue(t *testing.T) {
	t.Parallel()
	server := newQueueTestServer(t)
	server.addQueueOnlySubscriber(t)
	server.Write([]byte("one"))
	server.Write([]byte("two"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Write([]byte("three"))
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Write blocked on a full subscriber queue")
	}
}
func TestHandleSubscribeIncrementsDecrementsAndShutdownWaits(t *testing.T) {
	t.Parallel()
	server := newQueueTestServer(t)
	var logs bytes.Buffer
	server.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	conn := newFakeConn()
	conn.beforeWrite = server.Shutdown // Shutdown closes the connection mid-write.
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.handleSubscribe(conn)
	}()
	eventually(t, func() bool {
		return server.ClientCount() == 1
	}, "subscriber count to reach 1")
	server.Write([]byte("in flight"))
	if err := server.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handleSubscribe did not return after Shutdown")
	}
	if !conn.isClosed() {
		t.Fatal("subscriber connection was not closed")
	}
	if bytes.Contains(logs.Bytes(), []byte("srt subscriber write failed")) {
		t.Fatalf("logs = %q", logs.String())
	}
	if got := server.ClientCount(); got != 0 {
		t.Fatalf("ClientCount() = %d, want 0", got)
	}
}
func TestHandleSubscribeDecrementsAfterClientWriteFailure(t *testing.T) {
	t.Parallel()
	server := newQueueTestServer(t)
	var logs bytes.Buffer
	server.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	conn := newFakeConn()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.handleSubscribe(conn)
	}()
	eventually(t, func() bool {
		return server.ClientCount() == 1
	}, "subscriber count to reach 1")
	if err := conn.Close(); err != nil {
		t.Fatalf("fake connection Close() error = %v", err)
	}
	server.Write([]byte("after-disconnect"))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handleSubscribe did not return after client write failure")
	}
	if !bytes.Contains(logs.Bytes(), []byte("srt subscriber write failed")) {
		t.Fatalf("logs = %q", logs.String())
	}
	if got := server.ClientCount(); got != 0 {
		t.Fatalf("ClientCount() = %d, want 0", got)
	}
}
func TestAddSubscriberEnforcesMaxClients(t *testing.T) {
	t.Parallel()
	server, err := NewServer(Config{Port: 9000, MaxClients: 1, Logger: testLogger()})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	for i, want := range []bool{true, false} {
		if got := server.addSubscriber(&subscriber{conn: newFakeConn()}); got != want {
			t.Fatalf("addSubscriber() #%d = %t, want %t", i+1, got, want)
		}
	}
}
func TestIntegrationTwoSubscribersReceiveBytes(t *testing.T) {
	port := testnet.FreeUDPPort(t)
	server, err := NewServer(Config{
		StreamID:   "stream-1",
		BindHost:   "127.0.0.1",
		Port:       port,
		Latency:    50 * time.Millisecond,
		MaxClients: 2,
		Logger:     testLogger(),
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() {
		server.Shutdown()
		if err := server.Wait(); err != nil {
			t.Fatalf("Wait() error = %v", err)
		}
	}()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn1 := dialSubscriber(t, addr, "read:stream-1")
	defer func() {
		if err := conn1.Close(); err != nil {
			t.Fatalf("conn1 Close() error = %v", err)
		}
	}()
	conn2 := dialSubscriber(t, addr, "other-stream-id")
	defer func() {
		if err := conn2.Close(); err != nil {
			t.Fatalf("conn2 Close() error = %v", err)
		}
	}()
	eventually(t, func() bool {
		return server.ClientCount() == 2
	}, "subscriber count to reach 2")
	server.Write([]byte("hello subscribers"))
	if got := readSRT(t, conn1); got != "hello subscribers" {
		t.Fatalf("conn1 read = %q, want hello subscribers", got)
	}
	if got := readSRT(t, conn2); got != "hello subscribers" {
		t.Fatalf("conn2 read = %q, want hello subscribers", got)
	}
}
func TestIntegrationCapsMessagesAtPayloadSize(t *testing.T) {
	port := testnet.FreeUDPPort(t)
	server, err := NewServer(Config{BindHost: "127.0.0.1", Port: port, Latency: 50 * time.Millisecond, Logger: testLogger()})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { server.Shutdown(); _ = server.Wait() }()
	conn := dialSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), "")
	defer func() { _ = conn.Close() }()
	eventually(t, func() bool { return server.ClientCount() == 1 }, "subscriber count to reach 1")

	chunk := bytes.Repeat([]byte{0x47}, 4136)
	server.Write(chunk)
	timer := time.AfterFunc(2*time.Second, func() { _ = conn.Close() })
	defer timer.Stop()
	buf := make([]byte, 2048)
	for got := 0; got < len(chunk); {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("Read() after %d bytes error = %v", got, err)
		}
		if n > 1316 { // libsrt's default pkt_size
			t.Fatalf("message has %d bytes, want at most 1316", n)
		}
		got += n
	}
}
func TestIntegrationRejectsSubscriberOverMaxClients(t *testing.T) {
	port := testnet.FreeUDPPort(t)
	server, err := NewServer(Config{
		StreamID:   "stream-1",
		BindHost:   "127.0.0.1",
		Port:       port,
		Latency:    50 * time.Millisecond,
		MaxClients: 1,
		Logger:     testLogger(),
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() {
		server.Shutdown()
		if err := server.Wait(); err != nil {
			t.Fatalf("Wait() error = %v", err)
		}
	}()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn1 := dialSubscriber(t, addr, "read:stream-1")
	defer func() {
		if err := conn1.Close(); err != nil {
			t.Fatalf("conn1 Close() error = %v", err)
		}
	}()
	eventually(t, func() bool {
		return server.ClientCount() == 1
	}, "subscriber count to reach 1")
	if conn2, err := dialSubscriberErr(addr, "read:stream-1"); err == nil {
		defer func() {
			if closeErr := conn2.Close(); closeErr != nil {
				t.Fatalf("conn2 Close() error = %v", closeErr)
			}
		}()
		t.Fatal("second subscriber connected despite MaxClients=1")
	}
}
func newQueueTestServer(t *testing.T) *Server {
	t.Helper()
	server, err := NewServer(Config{
		Port:   9000,
		Logger: testLogger(),
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	return server
}
func (s *Server) addQueueOnlySubscriber(t *testing.T) *subscriber {
	t.Helper()
	sub := &subscriber{
		conn: newFakeConn(),
		ch:   make(chan []byte, s.cfg.QueueChunks),
		done: make(chan struct{}),
	}
	s.mu.Lock()
	s.subscribers[sub] = struct{}{}
	s.mu.Unlock()
	return sub
}
func dialSubscriber(t *testing.T, addr, streamID string) srt.Conn {
	t.Helper()
	conn, err := dialSubscriberErr(addr, streamID)
	if err != nil {
		t.Fatalf("Dial(%s) error = %v", addr, err)
	}
	return conn
}
func dialSubscriberErr(addr, streamID string) (srt.Conn, error) {
	cfg := srt.DefaultConfig()
	cfg.ConnectionTimeout = time.Second
	cfg.Latency = 50 * time.Millisecond
	cfg.StreamId = streamID
	return srt.Dial("srt", addr, cfg)
}
func readSRT(t *testing.T, conn srt.Conn) string {
	t.Helper()
	// gosrt ignores read deadlines; closing the conn ends a blocked Read with io.EOF.
	timer := time.AfterFunc(2*time.Second, func() { _ = conn.Close() })
	defer timer.Stop()
	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	return string(buf[:n])
}

func eventually(t *testing.T, fn func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type fakeRequest struct {
	streamID        string
	encrypted       bool
	passphrase      string
	passphraseErr   error
	passphraseCalls int
}

func (r *fakeRequest) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234}
}
func (r *fakeRequest) Version() uint32      { return 5 }
func (r *fakeRequest) StreamId() string     { return r.streamID }
func (r *fakeRequest) SocketId() uint32     { return 1 }
func (r *fakeRequest) PeerSocketId() uint32 { return 2 }
func (r *fakeRequest) IsEncrypted() bool    { return r.encrypted }
func (r *fakeRequest) SetPassphrase(passphrase string) error {
	r.passphraseCalls++
	r.passphrase = passphrase
	return r.passphraseErr
}
func (r *fakeRequest) SetRejectionReason(srt.RejectionReason) {}
func (r *fakeRequest) Accept() (srt.Conn, error)              { return newFakeConn(), nil }
func (r *fakeRequest) Reject(srt.RejectionReason)             {}

type fakeConn struct {
	beforeWrite func()
	mu          sync.Mutex
	closeOnce   sync.Once
	closed      atomic.Bool
	writes      [][]byte
}

func newFakeConn() *fakeConn {
	return &fakeConn{}
}
func (c *fakeConn) Read([]byte) (int, error)           { return 0, io.EOF }
func (c *fakeConn) ReadPacket() (packet.Packet, error) { return nil, io.EOF }
func (c *fakeConn) Write(p []byte) (int, error) {
	if c.beforeWrite != nil {
		c.beforeWrite()
	}
	if c.closed.Load() {
		return 0, io.EOF
	}
	buf := bytes.Clone(p)
	c.mu.Lock()
	c.writes = append(c.writes, buf)
	c.mu.Unlock()
	return len(p), nil
}
func (c *fakeConn) WritePacket(packet.Packet) error { return nil }
func (c *fakeConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
	})
	return nil
}
func (c *fakeConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9000}
}
func (c *fakeConn) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234}
}
func (c *fakeConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }
func (c *fakeConn) SocketId() uint32                 { return 1 }
func (c *fakeConn) PeerSocketId() uint32             { return 2 }
func (c *fakeConn) StreamId() string                 { return "" }
func (c *fakeConn) Stats(*srt.Statistics)            {}
func (c *fakeConn) Version() uint32                  { return 5 }
func (c *fakeConn) isClosed() bool {
	return c.closed.Load()
}
