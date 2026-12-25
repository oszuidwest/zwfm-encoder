package streaming

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// monitorFailures returns the time before each of the stream's next n failures.
func monitorFailures(m *Manager, stream *types.Stream, n int) []time.Duration {
	var waits []time.Duration
	last, stop := time.Now(), make(chan struct{})
	m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
		if event != "stream_error" {
			return
		}
		waits = append(waits, time.Since(last))
		last = time.Now()
		if len(waits) == n {
			close(stop)
		}
	})
	m.MonitorAndRetry(stream.ID, m.current(stream.ID), staticStreamContext{stream: stream}, stop)
	return waits
}

func checkRetryDelay(t *testing.T, got, base time.Duration) {
	t.Helper()
	if got < base || got >= base+base/2 {
		t.Errorf("wait = %s, want %s plus up to 50%% jitter", got, base)
	}
}

func TestRetryDelays(t *testing.T) {
	for _, mode := range []types.StreamMode{types.StreamModeCaller, types.StreamModeListener} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := validStream()
				stream.Mode, stream.Host = mode, "192.0.2.1" // reserved for documentation, so a listener cannot bind it
				m := NewManagerWith(failingStart)
				if _, err := m.Start(stream); err == nil {
					t.Fatal("Start() succeeded, want a failed first try")
				}

				waits := monitorFailures(m, stream, 65)
				for i, got := range waits {
					failedTries, limit := i+1, time.Minute
					if mode == types.StreamModeCaller && failedTries <= 60 {
						limit = 10 * time.Second
					}
					checkRetryDelay(t, got, min(3*time.Second<<min(failedTries, 5), limit))
				}
				if capped := waits[4:60]; slices.Min(capped) == slices.Max(capped) {
					t.Errorf("every capped wait is %s, want jitter", capped[0])
				}
			})
		})
	}
}

func TestCallerRetryDelayResetsAfterLongRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := validStream()
		m := NewManagerWith(failingStart)
		if _, err := m.Start(stream); err == nil {
			t.Fatal("Start() succeeded, want a failed first try")
		}
		monitorFailures(m, stream, 60)

		for _, tc := range []struct {
			run       time.Duration
			wantBases []time.Duration
		}{
			{30*time.Second - 1, []time.Duration{time.Minute}},
			{30 * time.Second, []time.Duration{3 * time.Second, 6 * time.Second, 10 * time.Second, 10 * time.Second}},
		} {
			run := proctest.Start(t.Context(), longRunning)
			m.current(stream.ID).result = run
			time.AfterFunc(tc.run, func() { _ = run.Kill() })
			waits := monitorFailures(m, stream, 1+len(tc.wantBases))[1:]
			for i, base := range tc.wantBases {
				checkRetryDelay(t, waits[i], base)
			}
		}
	})
}
