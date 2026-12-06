package audio

import (
	"cmp"
	"context"
	"errors"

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

// ErrNoAudioDevice is returned when no audio input device is available.
var ErrNoAudioDevice = errors.New("no audio input device found")

// ErrNoCaptureCommand is returned by BuildCaptureCommand on platforms that
// only capture in-process.
var ErrNoCaptureCommand = errors.New("platform has no capture command")

// CaptureConfig defines platform-specific audio capture configuration.
type CaptureConfig struct {
	// Command is the executable name (e.g., "arecord", "ffmpeg").
	Command string

	// DefaultDevice is used when no device is configured.
	DefaultDevice string

	// UsesFFmpeg indicates if this platform uses FFmpeg for capture.
	UsesFFmpeg bool

	// BuildArgs returns the command arguments for audio capture.
	// The device parameter is the audio input device identifier.
	BuildArgs func(device string) []string

	// Open, when set, captures in-process instead of running Command. It
	// returns a non-nil Source or an error, releasing what it acquired. It must
	// honour ctx, also in a Source it returns after ctx was cancelled.
	Open func(ctx context.Context, device string) (Source, error)
}

// Source is in-process capture; see [capture.Source] for its contract.
type Source = capture.Source

// NativeCapture returns the platform's in-process capture, or nil when the
// platform captures with a command (see [BuildCaptureCommand]).
func NativeCapture() func(ctx context.Context, device string) (Source, error) {
	cfg := getPlatformConfig()
	if cfg.Open == nil {
		return nil
	}
	return func(ctx context.Context, device string) (Source, error) {
		return cfg.Open(ctx, cmp.Or(device, cfg.DefaultDevice))
	}
}

// BuildCaptureCommand returns the command and arguments for audio capture.
func BuildCaptureCommand(device, ffmpegPath string) (cmd string, args []string, err error) {
	cfg := getPlatformConfig()
	if cfg.BuildArgs == nil {
		return "", nil, ErrNoCaptureCommand
	}

	if device == "" {
		device = cfg.DefaultDevice
	}

	// Auto-detect if still empty (Windows has no safe default).
	if device == "" {
		devices := Devices()
		if len(devices) == 0 {
			return "", nil, ErrNoAudioDevice
		}
		device = devices[0].ID
	}

	// Use provided ffmpegPath on platforms that use FFmpeg for capture
	command := cfg.Command
	if cfg.UsesFFmpeg && ffmpegPath != "" {
		command = ffmpegPath
	}

	return command, cfg.BuildArgs(device), nil
}
