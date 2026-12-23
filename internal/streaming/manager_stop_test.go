package streaming

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

type streamEventRecorder struct {
	mu     sync.Mutex
	events []streamEventForTest
}

func recordStreamEvents(m *Manager) *streamEventRecorder {
	r := &streamEventRecorder{}
	m.SetEventCallback(func(_, name, mode, event, message, errMsg string, _ int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, streamEventForTest{name: name, mode: mode, event: event, message: message, err: errMsg})
	})
	return r
}

func (r *streamEventRecorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, len(r.events))
	for i := range r.events {
		names[i] = r.events[i].event
	}
	return names
}

// last returns the latest event named eventName, or a zero event.
func (r *streamEventRecorder) last(eventName string) streamEventForTest {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range slices.Backward(r.events) {
		if event.event == eventName {
			return event
		}
	}
	return streamEventForTest{}
}

func (r *streamEventRecorder) waitFor(t *testing.T, eventName string, want int) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("%d %q events", want, eventName), func() bool {
		count := 0
		for _, name := range r.names() {
			if name == eventName {
				count++
			}
		}
		return count >= want
	})
}

func waitMonitorDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("MonitorAndRetry did not return after Stop")
	}
}

func TestStopEmitsOneStoppedEventForIdleStates(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		state types.ProcessState
		mode  types.StreamMode
	}{
		{types.ProcessStarting, types.StreamModeCaller},
		{types.ProcessStopped, types.StreamModeCaller},
		{types.ProcessError, types.StreamModeCaller},
		{types.ProcessStarting, types.StreamModeListener},
		{types.ProcessError, types.StreamModeListener},
	} {
		t.Run(fmt.Sprintf("%s %s", tc.mode, tc.state), func(t *testing.T) {
			t.Parallel()

			m := NewManager()
			events := recordStreamEvents(m)
			m.streams["s1"] = &Stream{state: tc.state, mode: tc.mode}

			m.Stop("s1")
			m.Stop("s1")

			if got := events.events; len(got) != 1 || got[0].event != "stream_stopped" || got[0].mode != string(tc.mode) {
				t.Fatalf("events = %+v, want one stream_stopped in mode %q", got, tc.mode)
			}
			if m.current("s1") != nil {
				t.Fatal("Stop left the stream entry in the manager")
			}
		})
	}
}

func TestStopSkipsStreamAlreadyStopping(t *testing.T) {
	t.Parallel()

	m := NewManager()
	events := recordStreamEvents(m)
	entry := &Stream{state: types.ProcessStopping, mode: types.StreamModeCaller}
	m.streams["s1"] = entry

	m.Stop("s1")
	if got := events.names(); len(got) != 0 {
		t.Fatalf("events = %v, want none while another Stop owns shutdown", got)
	}
	if m.current("s1") != entry {
		t.Fatal("Stop removed an entry owned by a concurrent Stop")
	}
	if next, _ := m.start(validStream(), entry, nil); next != nil || m.current("s1") != entry {
		t.Fatal("a retry restarted an entry a concurrent Stop is shutting down")
	}
}

func TestStopRunningCallerEndsMonitorWithoutRetry(t *testing.T) {
	stream := validStream()
	m, events := startStreamWith(t, fakeStart(longRunning), stream)

	done := startMonitor(t, m, stream)

	m.Stop(stream.ID)
	waitMonitorDone(t, done)

	if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	if m.current(stream.ID) != nil {
		t.Fatal("stream was restarted after Stop")
	}
}

func TestStopDuringCallerRetryWaitCancelsRestart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rejectCodec types.Codec // The empty codec exercises an encoder exit without a rejecting server.
		start       StartEncoderFunc
	}{
		{"encoder exits", "", fakeStart(exitsAtOnce)},
		{"pcm connection rejected", types.CodecPCM, nil},
		{"mp3 connection rejected", types.CodecMP3, fakeStart(longRunning)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, wantErr := validStream(), "exit status 1"
			if tc.rejectCodec != "" {
				port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.REJECT }, nil)
				stream = pcmCallerStream(port)
				stream.Codec = tc.rejectCodec
				wantErr = "connect to " + stream.Endpoint()
			}
			m, events := startStreamWith(t, tc.start, stream)
			m.current(stream.ID).backoff = util.NewBackoff(300*time.Millisecond, 300*time.Millisecond)
			done := startMonitor(t, m, stream)

			events.waitFor(t, "stream_retry", 1)
			eventErr := events.last("stream_error").err
			statusErr := m.Statuses()[stream.ID].Error
			if !strings.Contains(eventErr, wantErr) || !strings.Contains(statusErr, wantErr) {
				t.Fatalf("stream_error = %q, status error = %q, want both to contain %q", eventErr, statusErr, wantErr)
			}
			m.Stop(stream.ID)
			waitMonitorDone(t, done)

			want := []string{"stream_started", "stream_error", "stream_retry", "stream_stopped"}
			if got := events.names(); !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			if m.current(stream.ID) != nil {
				t.Fatal("retry monitor restarted the stream after Stop")
			}
		})
	}
}

func TestStopDuringListenerRetryWaitCancelsRestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codec types.Codec
		start StartEncoderFunc
	}{
		{"fake encoder", types.CodecMP3, fakeStart(longRunning)},
		{"pcm", types.CodecPCM, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := testnet.FreeUDPPort(t)
			stream := &types.Stream{
				ID:      "listener-stop",
				Enabled: true,
				Mode:    types.StreamModeListener,
				Host:    "127.0.0.1",
				Port:    port,
				Codec:   tc.codec,
			}
			m, events := startStreamWith(t, tc.start, stream)
			m.current(stream.ID).backoff = util.NewBackoff(time.Hour, time.Hour)
			done := startMonitor(t, m, stream)

			run := waitListenerRun(t, m, stream.ID, nil)
			if err := run.result.Kill(); err != nil {
				t.Fatalf("encoder Kill() error = %v", err)
			}
			events.waitFor(t, "stream_retry", 1)
			m.Stop(stream.ID)
			waitMonitorDone(t, done)

			want := []string{"stream_started", "stream_error", "stream_retry", "stream_stopped"}
			if got := events.names(); !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			if m.current(stream.ID) != nil {
				t.Fatal("listener entry remains after Stop")
			}
			assertUDPPortAvailable(t, port)
		})
	}
}

func TestListenerStatusPrefersStreamError(t *testing.T) {
	m := NewManager()
	m.streams["l"] = &Stream{mode: types.StreamModeListener, state: types.ProcessError, lastError: "listener failed", encoderLastErr: "encoder failed"}
	if got := m.Statuses()["l"].Error; got != "listener failed" {
		t.Fatalf("status error = %q, want the listener error", got)
	}
}

func TestStopAndStartBeforeRetryLeaveNewEntryAlone(t *testing.T) {
	stream := validStream()
	m, _ := startStreamWith(t, fakeStart(exitsAtOnce), stream)
	m.current(stream.ID).backoff = util.NewBackoff(200*time.Millisecond, 200*time.Millisecond)
	var replaced atomic.Bool
	var restarted bool
	var restartErr error
	restartDone := make(chan struct{})
	m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
		// Replace the entry while the old monitor waits to retry. Stop waits
		// for this event to be logged, so it runs on its own goroutine.
		if event == "stream_retry" && replaced.CompareAndSwap(false, true) {
			go func() {
				defer close(restartDone)
				m.Stop(stream.ID)
				restarted, restartErr = m.Start(stream)
			}()
		}
	})
	waitMonitorDone(t, startMonitor(t, m, stream))
	waitDone(t, restartDone, "Stop and Start")

	if !restarted || restartErr != nil {
		t.Fatalf("restart = %v, %v; want started", restarted, restartErr)
	}
	if got, ok := m.Statuses()[stream.ID]; !ok || got.RetryCount != 0 || got.Error != "" {
		t.Fatalf("new entry status = %+v (present %v), want no retries and no error", got, ok)
	}
}

func TestRemovedListenerClosesBeforeStoppedEvent(t *testing.T) {
	stream := validStream()
	stream.Mode, stream.Host, stream.Port = types.StreamModeListener, "127.0.0.1", testnet.FreeUDPPort(t)
	m, _ := startStreamWith(t, fakeStart(exitsAtOnce), stream)
	entry := m.current(stream.ID)
	t.Cleanup(entry.fanout.Shutdown)
	stopped := false
	m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
		if event == "stream_stopped" {
			stopped = true
			// DELETE can reach Stop while the monitor is logging this event.
			m.Stop(stream.ID)
			assertUDPPortAvailable(t, stream.Port)
		}
	})
	m.MonitorAndRetry(stream.ID, entry, staticStreamContext{}, t.Context().Done())
	if !stopped || m.current(stream.ID) != nil {
		t.Fatal("listener removal did not finish")
	}
}
