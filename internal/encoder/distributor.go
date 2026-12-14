package encoder

import (
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
)

// processSamples meters whole stereo frames using this capture run's accumulator.
func (e *Encoder) processSamples(buf []byte, window *audio.LevelData) {
	// Buffer samples before processing detector transitions for the same block.
	if e.silenceDumpManager != nil {
		e.silenceDumpManager.WriteAudio(buf)
	}

	audio.ProcessSamples(buf, window)

	if window.SampleCount < LevelUpdateSamples {
		return
	}
	levels := audio.CalculateLevels(window)

	now := time.Now()

	// Refresh settings each metering window so edits apply during capture.
	cfg := e.config.DetectorSettings()

	silenceCfg := audio.SilenceConfig{
		Threshold:  cfg.SilenceThreshold,
		DurationMs: cfg.SilenceDurationMs,
		RecoveryMs: cfg.SilenceRecoveryMs,
	}
	silenceEvent := e.silenceDetect.Update(levels.RMSLeft, levels.RMSRight, silenceCfg, now)

	// Use the silence threshold as a presence floor so all-silent audio stays
	// a silence condition, not an imbalance.
	imbalanceCfg := audio.ImbalanceConfig{
		ThresholdDB:     cfg.ChannelImbalanceThreshold,
		DurationMs:      cfg.ChannelImbalanceDurationMs,
		RecoveryMs:      cfg.ChannelImbalanceRecoveryMs,
		PresenceFloorDB: cfg.SilenceThreshold,
	}
	imbalanceEvent := e.imbalanceDetect.Update(levels.RMSLeft, levels.RMSRight, imbalanceCfg, now)

	e.alertOrchestrator.HandleSilenceEvent(silenceEvent)
	e.alertOrchestrator.HandleChannelImbalanceEvent(&imbalanceEvent)

	if e.silenceDumpManager != nil {
		e.silenceDumpManager.HandleSilenceEvent(silenceEvent)
		e.silenceDumpManager.HandleChannelImbalanceEvent(&imbalanceEvent)
	}

	e.audioLevels.Store(&audio.AudioLevels{
		Left:                       levels.RMSLeft,
		Right:                      levels.RMSRight,
		PeakLeft:                   levels.PeakLeft,
		PeakRight:                  levels.PeakRight,
		Silence:                    silenceEvent.InSilence,
		SilenceDurationMs:          silenceEvent.DurationMs,
		SilenceLevel:               silenceEvent.Level,
		ChannelImbalance:           imbalanceEvent.InImbalance,
		ChannelImbalanceDurationMs: imbalanceEvent.DurationMs,
		ChannelImbalanceLevel:      imbalanceEvent.Level,
		BalanceDB:                  imbalanceEvent.BalanceDB,
		ImbalanceDB:                imbalanceEvent.ImbalanceDB,
		ClipLeft:                   levels.ClipLeft,
		ClipRight:                  levels.ClipRight,
	})

	window.Reset()
}
