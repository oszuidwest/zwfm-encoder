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

	streamTests := []struct {
		name   string
		stream types.Stream
		status types.ProcessStatus
		want   types.Health
	}{
		{"disabled", types.Stream{ID: "s"}, running, types.HealthOff},
		{"disabled state", push, types.ProcessStatus{State: types.ProcessDisabled}, types.HealthOff},
		{"error", push, types.ProcessStatus{State: types.ProcessError}, types.HealthDown},
		{"push stable", push, types.ProcessStatus{State: types.ProcessRunning, Stable: true}, types.HealthUp},
		{"push connecting", push, running, types.HealthPending},
		{"push starting", push, types.ProcessStatus{State: types.ProcessStarting}, types.HealthPending},
		{"listener encoding", listener, types.ProcessStatus{State: types.ProcessRunning, EncoderRunning: true}, types.HealthUp},
		{"listener waiting", listener, running, types.HealthPending},
		{"listener retrying", listener, types.ProcessStatus{State: types.ProcessRunning, RetryCount: 1}, types.HealthDown},
		// A long listener encoder run resets retry_count to zero on failure.
		{"listener encoder error", listener, types.ProcessStatus{State: types.ProcessRunning, Error: "broken pipe"}, types.HealthDown},
	}
	for _, tt := range streamTests {
		statuses := map[string]types.ProcessStatus{"s": tt.status}
		var tracker healthTracker
		tracker.judge(time.Now(), true, []types.Stream{tt.stream}, statuses, nil, nil)
		if got := statuses["s"].Health; got != tt.want {
			t.Errorf("stream %s: health = %q, want %q", tt.name, got, tt.want)
		}
	}

	recorderTests := []struct {
		name           string
		recorder       types.Recorder
		status         types.ProcessStatus
		encoderRunning bool
		want           types.Health
	}{
		{"disabled", types.Recorder{ID: "r"}, running, true, types.HealthOff},
		{"error", hourly, types.ProcessStatus{State: types.ProcessError}, true, types.HealthDown},
		{"recording with an error", hourly, types.ProcessStatus{State: types.ProcessRunning, Error: "rotate: i/o error"}, true, types.HealthDegraded},
		{"stopped with a finalize error", onDemand, types.ProcessStatus{State: types.ProcessStopped, Error: "finalize: disk full"}, true, types.HealthDegraded},
		{"recording", hourly, running, true, types.HealthUp},
		{"on-demand between recordings", onDemand, types.ProcessStatus{State: types.ProcessStopped}, true, types.HealthIdle},
		{"hourly just stopped", hourly, types.ProcessStatus{State: types.ProcessStopped}, true, types.HealthPending},
		{"hourly without status", hourly, types.ProcessStatus{}, false, types.HealthPending},
	}
	for _, tt := range recorderTests {
		statuses := map[string]types.ProcessStatus{"r": tt.status}
		var tracker healthTracker
		tracker.judge(time.Now(), tt.encoderRunning, nil, nil, []types.Recorder{tt.recorder}, statuses)
		if got := statuses["r"].Health; got != tt.want {
			t.Errorf("recorder %s: health = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestHealthHistory feeds one tracker a series of observations, as the
// server's ticker does.
func TestHealthHistory(t *testing.T) {
	t.Parallel()
	streams := []types.Stream{{ID: "s", Enabled: true}}
	recorders := []types.Recorder{{ID: "r", Enabled: true, RecordingMode: types.RecordingHourly}}
	var tracker healthTracker
	start := time.Now()
	observe := func(after time.Duration, encoderRunning bool, stream, recorder types.ProcessStatus) (types.ProcessStatus, types.ProcessStatus) {
		t.Helper()
		ss := map[string]types.ProcessStatus{"s": stream}
		rs := map[string]types.ProcessStatus{"r": recorder}
		tracker.judge(start.Add(after), encoderRunning, streams, ss, recorders, rs)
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

	// Outputs stop with the encoder; the grace starts only once it runs.
	s, _ := observe(0, false, stopped, stopped)
	check("stream while the encoder is stopped", s.Health, types.HealthPending)
	s, r := observe(30*time.Second, true, stopped, stopped)
	check("stream after the encoder started", s.Health, types.HealthPending)
	check("recorder after the encoder started", r.Health, types.HealthPending)
	s, r = observe(40*time.Second, true, stopped, stopped)
	check("stream stopped past the grace", s.Health, types.HealthDown)
	check("recorder stopped past the grace", r.Health, types.HealthDegraded)

	// Running ends the stop; a new stop gets a new grace.
	observe(41*time.Second, true, up(0, 0), types.ProcessStatus{State: types.ProcessRunning})
	s, _ = observe(42*time.Second, true, stopped, stopped)
	check("stream stopped again", s.Health, types.HealthPending)

	// Drops count within the last minute, and a restarted counter starts over.
	tracker = healthTracker{}
	recording := func(drops int64) types.ProcessStatus {
		return types.ProcessStatus{State: types.ProcessRunning, AudioDrops: drops}
	}
	observe(0, true, up(40, 7), recording(3))
	s, r = observe(10*time.Second, true, up(52, 19), recording(8))
	check("recent audio drops", s.RecentAudioDrops, int64(12))
	check("recent listener drops", s.RecentListenerDrops, int64(12))
	check("recent recorder drops", r.RecentAudioDrops, int64(5))
	s, _ = observe(71*time.Second, true, up(52, 19), recording(8))
	check("drops older than a minute", s.RecentAudioDrops, int64(0))
	s, _ = observe(72*time.Second, true, up(2, 0), recording(8))
	check("drops after a counter restart", s.RecentAudioDrops, int64(0))
	s, _ = observe(73*time.Second, true, up(14, 0), recording(8))
	check("drops after the restart", s.RecentAudioDrops, int64(12))
}
