package audio

import (
	"errors"
	"testing"
	"time"
)

// withCachedDevices makes Devices return devices without a listing command.
func withCachedDevices(t *testing.T, devices []Device) {
	t.Helper()
	devicesMu.Lock()
	oldDevices, oldAt := devicesCached, devicesCachedAt
	devicesCached, devicesCachedAt = devices, time.Now()
	devicesMu.Unlock()
	t.Cleanup(func() {
		devicesMu.Lock()
		devicesCached, devicesCachedAt = oldDevices, oldAt
		devicesMu.Unlock()
	})
}

func TestResolveDevice(t *testing.T) {
	tests := []struct {
		name          string
		defaultDevice string
		listed        []Device
		device        string
		want          string
		wantErr       error
	}{
		{name: "configured device wins", defaultDevice: "default", listed: []Device{{ID: "listed"}}, device: "chosen", want: "chosen"},
		{name: "platform default", defaultDevice: "default", listed: []Device{{ID: "listed"}}, want: "default"},
		{name: "first listed device", listed: []Device{{ID: "first"}, {ID: "second"}}, want: "first"},
		{name: "nothing to capture", listed: []Device{}, wantErr: ErrNoAudioDevice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withCachedDevices(t, tt.listed)
			got, err := resolveDevice(&CaptureConfig{DefaultDevice: tt.defaultDevice}, tt.device)
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("resolveDevice() = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
