//go:build windows

package audio

import (
	"log/slog"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/wasapi"
)

func getPlatformConfig() CaptureConfig {
	return CaptureConfig{DefaultDevice: wasapi.DefaultDevice, Open: wasapi.Open}
}

// platformDevices lists active WASAPI capture endpoints, the default input first when known.
func platformDevices() []Device {
	devices, err := wasapi.Devices()
	if err != nil {
		slog.Error("failed to list audio devices", "error", err)
	}
	return devices
}
