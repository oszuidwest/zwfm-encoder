package streaming

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// checkRetryDelays monitors the stream for one failed retry per base delay in
// want and checks the wait before each.
func checkRetryDelays(t *testing.T, m *Manager, stream *types.Stream, want ...time.Duration) {
	t.Helper()
	var waitStart time.Time
	stop := make(chan struct{})
	m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
		if event == "stream_retry" {
			waitStart = time.Now()
		}
		if event != "stream_error" || waitStart.IsZero() {
			return
		}
		if got, base := time.Since(waitStart), want[0]; got <= base || got >= base+base/2 {
			t.Errorf("wait = %s, want %s plus up to 50%% jitter", got, base)
		}
		if want = want[1:]; len(want) == 0 {
			close(stop)
		}
	})
	m.MonitorAndRetry(stream.ID, m.current(stream.ID), staticStreamContext{stream: stream}, stop)
	if len(want) > 0 {
		t.Fatalf("retrying stopped, want another try after %s", want[0])
	}
}

func TestCallerRetryDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := validStream()
		m := NewManagerWith(failingStart)
		if _, err := m.Start(stream); err == nil {
			t.Fatal("Start() succeeded, want a failed first try")
		}
		checkRetryDelays(t, m, stream, 6*time.Second)
		checkRetryDelays(t, m, stream, slices.Repeat([]time.Duration{10 * time.Second}, 59)...)
		checkRetryDelays(t, m, stream, time.Minute)

		failAfter := func(d time.Duration) {
			run := proctest.Start(t.Context(), longRunning)
			m.current(stream.ID).result = run
			time.AfterFunc(d, func() { _ = run.Kill() })
		}
		failAfter(30*time.Second - 1)
		checkRetryDelays(t, m, stream, time.Minute)
		failAfter(30 * time.Second)
		checkRetryDelays(t, m, stream, 3*time.Second, 6*time.Second, 10*time.Second, 10*time.Second)
	})
}

func TestListenerRetryDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := validStream()
		stream.Mode, stream.Host = types.StreamModeListener, "192.0.2.1" // a documentation address no host has, so the bind fails
		m := NewManagerWith(failingStart)
		if _, err := m.Start(stream); err == nil {
			t.Fatal("Start() succeeded, want a failed first try")
		}
		checkRetryDelays(t, m, stream, 6*time.Second, 12*time.Second, 24*time.Second, 48*time.Second, time.Minute)
	})
}
