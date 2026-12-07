package main

import (
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

const (
	// stopGrace covers the stopped state enabled outputs briefly report during startup or a restart.
	stopGrace = 10 * time.Second
	// dropWindow is the period the recent drop counts cover.
	dropWindow = time.Minute
	// healthInterval keeps the history going while no dashboard or monitor asks.
	healthInterval = 3 * time.Second
)

type dropSample struct {
	at    time.Time
	total int64
}

// healthTracker gives every stream and recorder the health that /ready and
// the dashboard share. It remembers since when an output is stopped and its
// drop counters of the last minute.
type healthTracker struct {
	mu           sync.Mutex
	stoppedSince map[string]time.Time
	drops        map[string][]dropSample
}

// judge sets the health and the recent drops on the statuses of the
// configured outputs.
func (t *healthTracker) judge(
	now time.Time,
	encoderRunning bool,
	streams []types.Stream,
	streamStatuses map[string]types.ProcessStatus,
	recorders []types.Recorder,
	recorderStatuses map[string]types.ProcessStatus,
) {
	t.mu.Lock()
	defer t.mu.Unlock()
	stoppedSince := map[string]time.Time{}
	drops := map[string][]dropSample{}

	// Outputs stop with the encoder, so the grace starts when it runs again.
	stoppedLong := func(key string, state types.ProcessState) bool {
		if !encoderRunning || (state != "" && state != types.ProcessStopped) {
			return false
		}
		since, ok := t.stoppedSince[key]
		if !ok {
			since = now
		}
		stoppedSince[key] = since
		return now.Sub(since) >= stopGrace
	}
	recent := func(key string, total int64) int64 {
		var samples []dropSample
		for _, s := range t.drops[key] {
			if now.Sub(s.at) <= dropWindow {
				samples = append(samples, s)
			}
		}
		// Drop counters restart with their output.
		if len(samples) > 0 && total < samples[len(samples)-1].total {
			samples = nil
		}
		drops[key] = append(samples, dropSample{at: now, total: total})
		return total - drops[key][0].total
	}

	for i := range streams {
		stream := &streams[i]
		key := "stream:" + stream.ID
		st := streamStatuses[stream.ID]
		st.Health = streamHealth(stream, &st, stoppedLong(key, st.State))
		st.RecentAudioDrops = recent(key+":audio", st.AudioDrops)
		st.RecentListenerDrops = recent(key+":listener", st.ListenerDrops)
		streamStatuses[stream.ID] = st
	}
	for i := range recorders {
		recorder := &recorders[i]
		key := "recorder:" + recorder.ID
		st := recorderStatuses[recorder.ID]
		st.Health = recorderHealth(recorder, &st, stoppedLong(key, st.State))
		st.RecentAudioDrops = recent(key+":audio", st.AudioDrops)
		recorderStatuses[recorder.ID] = st
	}
	t.stoppedSince = stoppedSince
	t.drops = drops
}

func streamHealth(stream *types.Stream, st *types.ProcessStatus, stoppedLong bool) types.Health {
	switch {
	case !stream.Enabled || st.State == types.ProcessDisabled:
		return types.HealthOff
	case st.State == types.ProcessError:
		return types.HealthDown
	case st.State != types.ProcessRunning:
		if stoppedLong {
			return types.HealthDown
		}
	case stream.ModeOrDefault() != types.StreamModeListener:
		if st.Stable {
			return types.HealthUp
		}
	case st.EncoderRunning:
		return types.HealthUp
	// A listener can stay running with an encoder error and a zero retry count.
	case st.RetryCount > 0 || st.Error != "":
		return types.HealthDown
	}
	return types.HealthPending
}

func recorderHealth(recorder *types.Recorder, st *types.ProcessStatus, stoppedLong bool) types.Health {
	switch {
	case !recorder.Enabled || st.State == types.ProcessDisabled:
		return types.HealthOff
	case st.State == types.ProcessError:
		return types.HealthDown
	// Rotation can fail while recording continues, and finalization can fail during stop.
	case st.Error != "":
		return types.HealthDegraded
	case st.State == types.ProcessRunning:
		return types.HealthUp
	case recorder.RecordingMode == types.RecordingOnDemand:
		return types.HealthIdle
	case stoppedLong:
		return types.HealthDegraded
	}
	return types.HealthPending
}

// outputStatuses returns the stream and recorder statuses with their health.
func (s *Server) outputStatuses(streams []types.Stream, recorders []types.Recorder) (
	streamStatuses, recorderStatuses map[string]types.ProcessStatus,
) {
	streamStatuses = s.encoder.StreamStatuses(streams)
	recorderStatuses = s.encoder.RecorderStatuses()
	s.health.judge(time.Now(), s.encoder.IsRunning(), streams, streamStatuses, recorders, recorderStatuses)
	return streamStatuses, recorderStatuses
}

// trackHealth judges the outputs for the process lifetime, so the stop grace
// and the drop window do not start over when someone looks.
func (s *Server) trackHealth() {
	for range time.Tick(healthInterval) {
		cfg := s.config.Snapshot()
		s.outputStatuses(cfg.Streams, cfg.Recorders)
	}
}
