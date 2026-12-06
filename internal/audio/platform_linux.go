//go:build linux

package audio

import (
	"context"
	"log/slog"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/alsa"
)

func getPlatformConfig() CaptureConfig {
	return CaptureConfig{
		DefaultDevice: alsa.DefaultDevice,
		Open:          openALSA,
	}
}

func openALSA(ctx context.Context, device string) (Source, error) {
	c, err := alsa.Open(ctx, device)
	if err != nil {
		return nil, err // not a typed nil in the interface
	}
	return c, nil
}

// Devices lists ALSA capture devices without using the device cache.
func (cfg *CaptureConfig) Devices() []Device {
	listed, err := alsa.Devices()
	if len(listed) == 0 {
		slog.Warn("no ALSA capture device found", "error", err)
		return []Device{{ID: alsa.DefaultDevice, Name: "HiFiBerry (default)"}}
	}
	if err != nil {
		slog.Debug("some ALSA devices could not be read", "error", err)
	}
	devices := make([]Device, len(listed))
	for i, d := range listed {
		devices[i] = Device{ID: d.ID, Name: d.Name}
	}
	return devices
}
