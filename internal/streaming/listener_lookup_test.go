package streaming

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// Not parallel: it replaces the resolver of the process.
func TestListenerHostLookupLeavesTheManagerUnlocked(t *testing.T) {
	looking, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	resolver := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = resolver })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		once.Do(func() { close(looking) })
		<-answer
		return nil, errors.New("no DNS server")
	}}

	m := NewManagerWith(fakeStart(longRunning))
	events := recordStreamEvents(m)
	cfg := validStream()
	cfg.Mode, cfg.Host, cfg.Port = types.StreamModeListener, "encoder.example.com", testnet.FreeUDPPort(t)
	done := make(chan error, 1)
	go func() { _, err := m.Start(cfg); done <- err }()
	<-looking

	if !m.mu.TryLock() {
		close(answer)
		t.Fatal("the lookup of a listener's host name holds the lock that all audio needs")
	}
	m.mu.Unlock()

	// A changed bind host stops the stream and starts it again.
	m.Stop(cfg.ID)
	changed := *cfg
	changed.Host = "127.0.0.1"
	if started, err := m.Start(&changed); err != nil || !started {
		t.Fatalf("start with another host during the lookup = %t, %v", started, err)
	}
	t.Cleanup(func() { m.Stop(cfg.ID) })
	close(answer)
	if err := <-done; err != nil {
		t.Errorf("start that was stopped during the lookup = %v, want no error", err)
	}
	if state := m.Statuses()[cfg.ID].State; state != types.ProcessRunning {
		t.Errorf("state after the old lookup ended = %q, want the new listener to keep running", state)
	}
	if names := events.names(); !slices.Equal(names, []string{"stream_stopped", "stream_started"}) {
		t.Errorf("events = %q, want one stop and one start", names)
	}
}
