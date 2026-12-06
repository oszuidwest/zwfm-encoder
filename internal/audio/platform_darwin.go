//go:build darwin

package audio

import (
	"log/slog"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/coreaudio"
)

func getPlatformConfig() CaptureConfig {
	return CaptureConfig{
		DefaultDevice: coreaudio.DefaultInput,
		Open:          coreaudio.Open,
	}
}

// Devices lists CoreAudio inputs, the system default first when known.
func (cfg *CaptureConfig) Devices() []Device {
	devices, err := coreaudio.Devices()
	if err != nil {
		slog.Error("failed to list audio devices", "error", err)
	}
	return devices
}
