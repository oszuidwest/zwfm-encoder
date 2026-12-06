package audio

import (
	"cmp"
	"context"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// Audio format constants for PCM capture and encoding.
const (
	// SampleRate is the audio sample rate in Hz.
	SampleRate = capture.SampleRate
	// Channels is the number of audio channels (stereo).
	Channels = capture.Channels
	// BytesPerSecond is the PCM byte rate for 16-bit samples (192000).
	BytesPerSecond = SampleRate * Channels * 2
)

// CaptureConfig defines platform-specific audio capture configuration.
type CaptureConfig struct {
	// DefaultDevice is used when no device is configured.
	DefaultDevice string

	// Open captures in-process. It returns a non-nil Source or an error,
	// releasing what it acquired. It must honour ctx, also in a Source it
	// returns after ctx was cancelled.
	Open func(ctx context.Context, device string) (Source, error)
}

// Source is in-process capture; see [capture.Source] for its contract.
type Source = capture.Source

// OpenCapture opens the platform's in-process capture of device, or of the
// platform's default device when device is empty.
func OpenCapture(ctx context.Context, device string) (Source, error) {
	cfg := getPlatformConfig()
	return cfg.Open(ctx, cmp.Or(device, cfg.DefaultDevice))
}
