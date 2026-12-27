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

func TestListenerHostLookupLeavesTheManagerUnlocked(t *testing.T) {
	m := NewManagerWith(fakeStart(longRunning))
	events := recordStreamEvents(m)
	cfg := validStream()
	cfg.Mode, cfg.Host, cfg.Port = types.StreamModeListener, "encoder.example.com", testnet.FreeUDPPort(t)
	t.Cleanup(func() { m.Stop(cfg.ID) })

	restart := sync.OnceFunc(func() {
		if !m.mu.TryLock() {
			t.Error("listener lookup holds the audio lock")
			return
		}
		m.mu.Unlock()
		m.Stop(cfg.ID)
		changed := *cfg
		changed.Host = "127.0.0.1"
		if started, err := m.Start(&changed); err != nil || !started {
			t.Errorf("start with another host during the lookup = %t, %v", started, err)
		}
	})

	// Keep this test sequential because it replaces net.DefaultResolver.
	resolver := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = resolver })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		restart()
		return nil, errors.New("no DNS server")
	}}

	if started, err := m.Start(cfg); started || err != nil {
		t.Errorf("start stopped during lookup = %t, %v, want false, nil", started, err)
	}
	if state := m.Statuses()[cfg.ID].State; state != types.ProcessRunning {
		t.Errorf("state after the old lookup ended = %q, want the new listener to keep running", state)
	}
	if names := events.names(); !slices.Equal(names, []string{"stream_stopped", "stream_started"}) {
		t.Errorf("events = %q, want one stop and one start", names)
	}
}
