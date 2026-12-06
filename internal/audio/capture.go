package audio

import (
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

// Source is in-process capture; see [capture.Source] for its contract.
type Source = capture.Source

// OpenCapture opens the platform's in-process capture of device. It returns a
// non-nil Source or an error, releasing what it acquired, and it honours ctx,
// also in a Source it returns after ctx was cancelled.
func OpenCapture(ctx context.Context, device string) (Source, error) {
	return openPlatform(ctx, device)
}
