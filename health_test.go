package main

import (
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestHealthRules(t *testing.T) {
	t.Parallel()
	push := types.Stream{ID: "s", Enabled: true}
	listener := types.Stream{ID: "s", Enabled: true, Mode: types.StreamModeListener}
	hourly := types.Recorder{ID: "r", Enabled: true, RecordingMode: types.RecordingHourly}
	onDemand := types.Recorder{ID: "r", Enabled: true, RecordingMode: types.RecordingOnDemand}
	running := types.ProcessStatus{State: types.ProcessRunning}
	stopped := types.ProcessStatus{State: types.ProcessStopped}

	streamTests := []struct {
		name        string
		stream      types.Stream
		status      types.ProcessStatus
		stoppedLong bool
		want        types.Health
	}{
		{"disabled", types.Stream{ID: "s"}, running, false, types.HealthOff},
		{"disabled state", push, types.ProcessStatus{State: types.ProcessDisabled}, false, types.HealthOff},
		{"error", push, types.ProcessStatus{State: types.ProcessError}, false, types.HealthDown},
		{"push stable", push, types.ProcessStatus{State: types.ProcessRunning, Stable: true}, false, types.HealthUp},
		{"push connecting", push, running, false, types.HealthPending},
		{"push stopped", push, stopped, false, types.HealthPending},
		{"push stopped too long", push, stopped, true, types.HealthDown},
		{"listener encoding", listener, types.ProcessStatus{State: types.ProcessRunning, EncoderRunning: true}, false, types.HealthUp},
		{"listener waiting", listener, running, false, types.HealthPending},
		{"listener retrying", listener, types.ProcessStatus{State: types.ProcessRunning, RetryCount: 1}, false, types.HealthDown},
		// A long listener encoder run resets retry_count to zero on failure.
		{"listener encoder error", listener, types.ProcessStatus{State: types.ProcessRunning, Error: "broken pipe"}, false, types.HealthDown},
	}
	for _, tt := range streamTests {
		if got := streamHealth(&tt.stream, &tt.status, tt.stoppedLong); got != tt.want {
			t.Errorf("stream %s: health = %q, want %q", tt.name, got, tt.want)
		}
	}

	recorderTests := []struct {
		name        string
		recorder    types.Recorder
		status      types.ProcessStatus
		stoppedLong bool
		want        types.Health
	}{
		{"disabled", types.Recorder{ID: "r"}, running, false, types.HealthOff},
		{"error", hourly, types.ProcessStatus{State: types.ProcessError}, false, types.HealthDown},
		{"recording with an error", hourly, types.ProcessStatus{State: types.ProcessRunning, Error: "rotate: i/o error"}, false, types.HealthDegraded},
		{"stopped with a finalize error", onDemand, types.ProcessStatus{State: types.ProcessStopped, Error: "finalize: disk full"}, true, types.HealthDegraded},
		{"recording", hourly, running, false, types.HealthUp},
		{"on-demand between recordings", onDemand, stopped, true, types.HealthIdle},
		{"on-demand starting", onDemand, types.ProcessStatus{State: types.ProcessStarting}, false, types.HealthPending},
		{"hourly stopped too long", hourly, stopped, true, types.HealthDegraded},
	}
	for _, tt := range recorderTests {
		if got := recorderHealth(&tt.recorder, &tt.status, tt.stoppedLong); got != tt.want {
			t.Errorf("recorder %s: health = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestHealthHistory feeds one tracker a series of observations, as the
// server does.
func TestHealthHistory(t *testing.T) {
	t.Parallel()
	streams := []types.Stream{{ID: "s", Enabled: true}}
	recorders := []types.Recorder{{ID: "r", Enabled: true, RecordingMode: types.RecordingHourly}}
	var tracker healthTracker
	start := time.Now()
	observe := func(at, encoderUp time.Duration, stream, recorder types.ProcessStatus) (types.ProcessStatus, types.ProcessStatus) {
		t.Helper()
		ss := map[string]types.ProcessStatus{"s": stream}
		rs := map[string]types.ProcessStatus{"r": recorder}
		tracker.judge(start.Add(at), encoderUp, streams, ss, recorders, rs)
		return ss["s"], rs["r"]
	}
	stopped := types.ProcessStatus{State: types.ProcessStopped}
	up := func(audio, listener int64) types.ProcessStatus {
		return types.ProcessStatus{State: types.ProcessRunning, Stable: true, AudioDrops: audio, ListenerDrops: listener}
	}
	check := func(what string, got, want any) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}

	// Outputs stop with the encoder; the grace also counts from its start.
	observe(0, 0, stopped, stopped)
	s, r := observe(30*time.Second, 5*time.Second, stopped, stopped)
	check("stream soon after the encoder started", s.Health, types.HealthPending)
	check("recorder soon after the encoder started", r.Health, types.HealthPending)
	s, r = observe(40*time.Second, 15*time.Second, stopped, stopped)
	check("stream stopped past the grace", s.Health, types.HealthDown)
	check("recorder stopped past the grace", r.Health, types.HealthDegraded)

	// Running ends the stop; a new stop gets a new grace.
	observe(41*time.Second, time.Minute, up(0, 0), types.ProcessStatus{State: types.ProcessRunning})
	s, _ = observe(42*time.Second, time.Minute, stopped, stopped)
	check("stream stopped again", s.Health, types.HealthPending)

	// Drops count for a minute after they happen, and a restarted counter starts over.
	tracker = healthTracker{}
	recording := func(drops int64) types.ProcessStatus {
		return types.ProcessStatus{State: types.ProcessRunning, AudioDrops: drops}
	}
	observe(0, time.Minute, up(40, 7), recording(3))
	s, r = observe(10*time.Second, time.Minute, up(52, 16), recording(8))
	check("recent audio drops", s.RecentAudioDrops, int64(12))
	check("recent listener drops", s.RecentListenerDrops, int64(9))
	check("recent recorder drops", r.RecentAudioDrops, int64(5))
	s, _ = observe(69*time.Second, time.Minute, up(52, 16), recording(8))
	check("drops within the minute", s.RecentAudioDrops, int64(12))
	s, _ = observe(70*time.Second, time.Minute, up(52, 16), recording(8))
	check("drops a minute old", s.RecentAudioDrops, int64(0))
	s, _ = observe(71*time.Second, time.Minute, up(2, 0), recording(8))
	check("drops after a counter restart", s.RecentAudioDrops, int64(0))
	s, _ = observe(72*time.Second, time.Minute, up(14, 0), recording(8))
	check("drops after the restart", s.RecentAudioDrops, int64(12))
}
