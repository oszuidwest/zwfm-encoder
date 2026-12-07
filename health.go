package main

import (
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

const (
	// stopGrace covers the stopped state enabled outputs briefly report while
	// the encoder or the output starts.
	stopGrace = 10 * time.Second
	// dropWindow is the period the recent drop counts cover.
	dropWindow = time.Minute
)

type dropSample struct {
	at    time.Time
	total int64
}

// healthTracker gives every stream and recorder the health that /ready and
// the dashboard share. It remembers since when an output is stopped and its
// drop counters of the last minute. The server holds mu while it reads the
// statuses and judges them, so observations stay in order.
type healthTracker struct {
	mu           sync.Mutex
	stoppedSince map[string]time.Time
	drops        map[string][]dropSample // a sample per change, from the total a minute ago
}

// judge sets the health and the recent drops on the statuses of the
// configured outputs. encoderUp is how long the encoder has run, 0 when it
// does not run.
func (t *healthTracker) judge(
	now time.Time,
	encoderUp time.Duration,
	streams []types.Stream,
	streamStatuses map[string]types.ProcessStatus,
	recorders []types.Recorder,
	recorderStatuses map[string]types.ProcessStatus,
) {
	stoppedSince := map[string]time.Time{}
	drops := map[string][]dropSample{}

	// Outputs stop with the encoder, so the grace also counts from its start.
	stoppedLong := func(key string, state types.ProcessState) bool {
		if state != "" && state != types.ProcessStopped {
			return false
		}
		since, ok := t.stoppedSince[key]
		if !ok {
			since = now
		}
		stoppedSince[key] = since
		return now.Sub(since) >= stopGrace && encoderUp >= stopGrace
	}
	recent := func(key string, total int64) int64 {
		samples := t.drops[key]
		// Drop counters restart with their output.
		if len(samples) > 0 && total < samples[len(samples)-1].total {
			samples = nil
		}
		if len(samples) == 0 || total != samples[len(samples)-1].total {
			samples = append(samples, dropSample{at: now, total: total})
		}
		for len(samples) > 1 && now.Sub(samples[1].at) >= dropWindow {
			samples = samples[1:]
		}
		drops[key] = samples
		return total - samples[0].total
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
	case recorder.RecordingMode == types.RecordingOnDemand && st.State == types.ProcessStopped:
		return types.HealthIdle
	case stoppedLong:
		return types.HealthDegraded
	}
	return types.HealthPending
}

// outputStatuses returns the configuration and the stream and recorder
// statuses with their health, all read in order with other observations.
func (s *Server) outputStatuses() (cfg config.Snapshot, streamStatuses, recorderStatuses map[string]types.ProcessStatus) {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	cfg = s.config.Snapshot()
	streamStatuses = s.encoder.StreamStatuses(cfg.Streams)
	recorderStatuses = s.encoder.RecorderStatuses()
	encoderUp := time.Duration(s.encoder.Status().UptimeSeconds) * time.Second
	s.health.judge(time.Now(), encoderUp, cfg.Streams, streamStatuses, cfg.Recorders, recorderStatuses)
	return cfg, streamStatuses, recorderStatuses
}
