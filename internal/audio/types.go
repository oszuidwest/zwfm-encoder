package audio

import "github.com/oszuidwest/zwfm-encoder/internal/audio/capture"

// SilenceLevel represents the silence detection state.
type SilenceLevel string

// SilenceLevelActive indicates silence is confirmed.
const SilenceLevelActive SilenceLevel = "active"

// ImbalanceLevel names channel imbalance detector states.
type ImbalanceLevel string

// ImbalanceLevelActive indicates confirmed channel imbalance.
const ImbalanceLevelActive ImbalanceLevel = "active"

// AudioLevels is the current audio level measurements for VU meters.
type AudioLevels struct {
	Left              float64      `json:"left"`       // dB
	Right             float64      `json:"right"`      // dB
	PeakLeft          float64      `json:"peak_left"`  // dB
	PeakRight         float64      `json:"peak_right"` // dB
	Silence           bool         `json:"silence,omitzero"`
	SilenceDurationMs int64        `json:"silence_duration_ms,omitzero"`
	SilenceLevel      SilenceLevel `json:"silence_level,omitzero"`
	SilenceRecovering bool         `json:"silence_recovering,omitzero"`

	ChannelImbalance           bool           `json:"channel_imbalance,omitzero"`
	ChannelImbalanceDurationMs int64          `json:"channel_imbalance_duration_ms,omitzero"`
	ChannelImbalanceLevel      ImbalanceLevel `json:"channel_imbalance_level,omitzero"`
	ChannelImbalanceRecovering bool           `json:"channel_imbalance_recovering,omitzero"`
	// BalanceDB and ImbalanceDB are always emitted: 0 dB is a valid meter
	// reading, not an absent value.
	BalanceDB   float64 `json:"balance_db"`   // dB; signed L-R
	ImbalanceDB float64 `json:"imbalance_db"` // dB; abs(L-R)

	ClipLeft  int `json:"clip_left,omitzero"`
	ClipRight int `json:"clip_right,omitzero"`
}

// Device represents an available audio input device.
type Device = capture.Device
