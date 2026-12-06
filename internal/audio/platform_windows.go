//go:build windows

package audio

import (
	"context"
	"log/slog"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/wasapi"
)

func getPlatformConfig() CaptureConfig {
	return CaptureConfig{
		DefaultDevice: wasapi.DefaultDevice,
		Open:          openWASAPI,
	}
}

func openWASAPI(ctx context.Context, device string) (Source, error) {
	c, err := wasapi.Open(ctx, device, SampleRate, Channels)
	if err != nil {
		return nil, err // not a typed nil in the interface
	}
	return c, nil
}

// Devices lists active WASAPI capture endpoints, the default input first when known.
func (cfg *CaptureConfig) Devices() []Device {
	devices, err := wasapi.Devices()
	if err != nil {
		slog.Error("failed to list audio devices", "error", err)
		return nil
	}
	list := make([]Device, len(devices))
	for i, d := range devices {
		list[i] = Device{ID: d.ID, Name: d.Name}
	}
	return list
}
