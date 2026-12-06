package audio

import (
	"context"
	"errors"
	"io"
)

// Audio format constants for PCM capture and encoding.
const (
	// SampleRate is the audio sample rate in Hz.
	SampleRate = 48000
	// Channels is the number of audio channels (stereo).
	Channels = 2
	// BytesPerSecond is the PCM byte rate for 16-bit samples (192000).
	BytesPerSecond = SampleRate * Channels * 2
)

// ErrNoAudioDevice is returned when no audio input device is available.
var ErrNoAudioDevice = errors.New("no audio input device found")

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

// Source is in-process capture of s16le stereo PCM at SampleRate.
//
// Read returns PCM or an error, never both: the encoder drops bytes that come
// with an error. Wait returns once the device is released and must not depend
// on Read, which runs concurrently. Cancelling Open's ctx unblocks Read and
// ends Wait; a failed capture ends Wait with the failure.
type Source interface {
	io.Reader
	Wait() error
}

// NativeCapture returns the platform's in-process capture, or nil when the
// platform captures with a command (see [BuildCaptureCommand]).
func NativeCapture() func(ctx context.Context, device string) (Source, error) {
	cfg := getPlatformConfig()
	if cfg.Open == nil {
		return nil
	}
	return func(ctx context.Context, device string) (Source, error) {
		device, err := resolveDevice(&cfg, device)
		if err != nil {
			return nil, err
		}
		return cfg.Open(ctx, device)
	}
}

// resolveDevice returns device, else the platform default, else the first
// listed device.
func resolveDevice(cfg *CaptureConfig, device string) (string, error) {
	if device == "" {
		device = cfg.DefaultDevice
	}
	// Auto-detect if still empty (Windows has no safe default).
	if device == "" {
		devices := Devices()
		if len(devices) == 0 {
			return "", ErrNoAudioDevice
		}
		device = devices[0].ID
	}
	return device, nil
}

// BuildCaptureCommand returns the command and arguments for audio capture.
func BuildCaptureCommand(device, ffmpegPath string) (cmd string, args []string, err error) {
	cfg := getPlatformConfig()
	device, err = resolveDevice(&cfg, device)
	if err != nil {
		return "", nil, err
	}

	// Use provided ffmpegPath on platforms that use FFmpeg for capture
	command := cfg.Command
	if cfg.UsesFFmpeg && ffmpegPath != "" {
		command = ffmpegPath
	}

	return command, cfg.BuildArgs(device), nil
}
