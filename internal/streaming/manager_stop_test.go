package streaming

import (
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
	m.SetEventCallback(func(_, _, mode, event, message, errMsg string, _ int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, streamEventForTest{mode: mode, event: event, message: message, err: errMsg})
	}, nil)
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
	return lastStreamEvent(r.events, eventName)
}

func (r *streamEventRecorder) waitFor(t *testing.T, eventName string, want int) {
	t.Helper()
	waitForStreamEventCount(t, &r.mu, &r.events, eventName, want)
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
		name  string
		state types.ProcessState
		mode  types.StreamMode
	}{
		{"caller starting", types.ProcessStarting, types.StreamModeCaller},
		{"caller stopped", types.ProcessStopped, types.StreamModeCaller},
		{"caller error", types.ProcessError, types.StreamModeCaller},
		{"listener starting", types.ProcessStarting, types.StreamModeListener},
		{"listener error", types.ProcessError, types.StreamModeListener},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m := NewManager("ffmpeg")
			events := recordStreamEvents(m)
			m.streams["s1"] = &Stream{state: tc.state, mode: tc.mode}

			for range 2 {
				if err := m.Stop("s1"); err != nil {
					t.Fatalf("Stop() error = %v", err)
				}
			}

			if got := events.names(); len(got) != 1 || got[0] != "stream_stopped" {
				t.Fatalf("events = %v, want exactly one stream_stopped", got)
			}
			if got := events.events[0].mode; got != string(tc.mode) {
				t.Fatalf("stream_stopped mode = %q, want %q", got, tc.mode)
			}
			if m.current("s1") != nil {
				t.Fatal("Stop left the stream entry in the manager")
			}
		})
	}
}

func TestStopSkipsStreamAlreadyStopping(t *testing.T) {
	t.Parallel()

	m := NewManager("ffmpeg")
	events := recordStreamEvents(m)
	entry := &Stream{state: types.ProcessStopping, mode: types.StreamModeCaller}
	m.streams["s1"] = entry

	if err := m.Stop("s1"); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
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
	m := NewManager(fakeLongRunningExecutable(t))
	events := recordStreamEvents(m)
	stream := validStream()
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}

	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The config stays present, as it does while a delete stops the stream.
		m.MonitorAndRetry(stream.ID, m.current(stream.ID), staticStreamContext{stream: stream}, stopChan)
	}()

	if err := m.Stop(stream.ID); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	waitMonitorDone(t, done)

	if got := events.names(); len(got) != 2 || got[0] != "stream_started" || got[1] != "stream_stopped" {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	if m.current(stream.ID) != nil {
		t.Fatal("stream was restarted after Stop")
	}
}

func TestStopDuringCallerRetryWaitCancelsRestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Manager, *types.Stream)
		// wantErr is text the error event and status must contain.
		wantErr func(stream *types.Stream) string
	}{
		{"ffmpeg exits", func(t *testing.T) (*Manager, *types.Stream) {
			return NewManager(writeFakeFFmpeg(t, "#!/bin/sh\nexit 1\n")), validStream()
		}, func(*types.Stream) string { return "exit status 1" }},
		{"pcm connection rejected", func(t *testing.T) (*Manager, *types.Stream) {
			port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.REJECT }, nil)
			return NewManager(noFFmpeg), pcmCallerStream(port)
		}, func(stream *types.Stream) string { return "connect to " + stream.Endpoint() }},
		{"ffmpeg connection rejected", func(t *testing.T) (*Manager, *types.Stream) {
			port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.REJECT }, nil)
			stream := pcmCallerStream(port)
			stream.Codec = types.CodecMP3
			return NewManager(fakeLongRunningExecutable(t)), stream
		}, func(stream *types.Stream) string { return "connect to " + stream.Endpoint() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, stream := tc.setup(t)
			events := recordStreamEvents(m)
			if started, err := m.Start(stream); err != nil || !started {
				t.Fatalf("Start() = %v, %v; want started", started, err)
			}
			m.mu.Lock()
			m.streams[stream.ID].backoff = util.NewBackoff(300*time.Millisecond, 300*time.Millisecond)
			m.mu.Unlock()
			done := startMonitor(t, m, stream)

			events.waitFor(t, "stream_retry", 1)
			wantErr := tc.wantErr(stream)
			if got := events.last("stream_error").err; !strings.Contains(got, wantErr) {
				t.Fatalf("stream_error = %q, want it to contain %q", got, wantErr)
			}
			if got := m.Statuses()[stream.ID].Error; !strings.Contains(got, wantErr) {
				t.Fatalf("status error = %q, want it to contain %q", got, wantErr)
			}
			if err := m.Stop(stream.ID); err != nil {
				t.Fatalf("Stop() error = %v", err)
			}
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
		name   string
		codec  types.Codec
		ffmpeg func(t *testing.T) string
	}{
		{"ffmpeg", types.CodecMP3, fakeLongRunningExecutable},
		{"pcm", types.CodecPCM, func(*testing.T) string { return noFFmpeg }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := testnet.FreeUDPPort(t)
			m := NewManager(tc.ffmpeg(t))
			events := recordStreamEvents(m)
			stream := &types.Stream{
				ID:      "listener-stop",
				Enabled: true,
				Mode:    types.StreamModeListener,
				Host:    "127.0.0.1",
				Port:    port,
				Codec:   tc.codec,
			}
			if started, err := m.Start(stream); err != nil || !started {
				t.Fatalf("Start(listener) = %v, %v; want started", started, err)
			}
			m.mu.Lock()
			m.streams[stream.ID].backoff = util.NewBackoff(time.Hour, time.Hour)
			m.mu.Unlock()
			done := startMonitor(t, m, stream)

			run := waitListenerRun(t, m, stream.ID, nil)
			if err := run.result.Kill(); err != nil {
				t.Fatalf("encoder Kill() error = %v", err)
			}
			events.waitFor(t, "stream_retry", 1)
			if err := m.Stop(stream.ID); err != nil {
				t.Fatalf("Stop(listener) error = %v", err)
			}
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
	m := NewManager(noFFmpeg)
	m.streams["l"] = &Stream{mode: types.StreamModeListener, state: types.ProcessError, lastError: "listener failed", encoderLastErr: "encoder failed"}
	if got := m.Statuses()["l"].Error; got != "listener failed" {
		t.Fatalf("status error = %q, want the listener error", got)
	}
}

func TestStopAndStartDuringExitLeaveNewEntryAlone(t *testing.T) {
	m := NewManager(writeFakeFFmpeg(t, "#!/bin/sh\nexit 1\n"))
	stream := validStream()
	var replaced atomic.Bool
	var restarted bool
	var restartErr error
	m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
		// Replace the entry while the old run's exit is being handled.
		if event == "stream_error" && replaced.CompareAndSwap(false, true) {
			_ = m.Stop(stream.ID)
			restarted, restartErr = m.Start(stream)
		}
	}, nil)
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start() = %v, %v; want started", started, err)
	}
	waitMonitorDone(t, startMonitor(t, m, stream))

	if !restarted || restartErr != nil {
		t.Fatalf("restart = %v, %v; want started", restarted, restartErr)
	}
	if got, ok := m.Statuses()[stream.ID]; !ok || got.RetryCount != 0 || got.Error != "" {
		t.Fatalf("new entry status = %+v (present %v), want no retries and no error", got, ok)
	}
}
