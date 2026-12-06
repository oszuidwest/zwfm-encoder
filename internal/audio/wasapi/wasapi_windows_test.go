package wasapi

import (
	"errors"
	"strings"
	"testing"
	"unsafe"
)

// TestABILayouts checks the layouts against the Windows headers; mmreg.h packs
// WAVEFORMATEXTENSIBLE to one byte.
func TestABILayouts(t *testing.T) {
	t.Parallel()
	var f waveFormatExt
	var v propVariant
	var k propertyKey
	tests := []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof(WAVEFORMATEXTENSIBLE)", unsafe.Sizeof(f), 40},
		{"WAVEFORMATEXTENSIBLE.nSamplesPerSec", unsafe.Offsetof(f.samplesPerSec), 4},
		{"WAVEFORMATEXTENSIBLE.nAvgBytesPerSec", unsafe.Offsetof(f.avgBytesPerSec), 8},
		{"WAVEFORMATEXTENSIBLE.nBlockAlign", unsafe.Offsetof(f.blockAlign), 12},
		{"WAVEFORMATEXTENSIBLE.wBitsPerSample", unsafe.Offsetof(f.bitsPerSample), 14},
		{"WAVEFORMATEXTENSIBLE.cbSize", unsafe.Offsetof(f.cbSize), 16},
		{"pcm16Stereo.cbSize", uintptr(pcm16Stereo.cbSize), 22},
		{"WAVEFORMATEXTENSIBLE.Samples", unsafe.Offsetof(f.validBits), 18},
		{"WAVEFORMATEXTENSIBLE.dwChannelMask", unsafe.Offsetof(f.channelMask), 20},
		{"WAVEFORMATEXTENSIBLE.SubFormat", unsafe.Offsetof(f.subFormat), 24},
		{"sizeof(PROPVARIANT)", unsafe.Sizeof(v), 24},
		{"PROPVARIANT.pwszVal", unsafe.Offsetof(v.val), 8},
		{"sizeof(PROPERTYKEY)", unsafe.Sizeof(k), 20},
		{"PROPERTYKEY.pid", unsafe.Offsetof(k.pid), 16},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %d, want %d", tt.name, tt.got, tt.want)
		}
	}
}

// skipWithoutAudioService skips where the Windows Audio service is stopped.
func skipWithoutAudioService(t *testing.T, err error) {
	t.Helper()
	var hr *hresultError
	if errors.As(err, &hr) && hr.hr == 0x88890010 { // AUDCLNT_E_SERVICE_NOT_RUNNING
		t.Skipf("Windows Audio service not running: %v", err)
	}
}

func TestDevicesListsCaptureEndpoints(t *testing.T) {
	devices, err := Devices()
	skipWithoutAudioService(t, err)
	if err != nil {
		t.Fatalf("Devices() error = %v", err)
	}
	for _, d := range devices {
		if d.ID == "" || d.Name == "" {
			t.Errorf("device %+v lacks an ID or a name", d)
		}
	}
	t.Logf("%d capture endpoints: %+v", len(devices), devices)
}

func TestOpenUnknownEndpointFails(t *testing.T) {
	_, err := Open(t.Context(), "{0.0.1.00000000}.{00000000-0000-0000-0000-000000000000}")
	if err == nil {
		t.Fatal("Open() of an unknown endpoint succeeded")
	}
	skipWithoutAudioService(t, err)
	if !strings.Contains(err.Error(), "IMMDeviceEnumerator::GetDevice") {
		t.Fatalf("Open() error = %v, want it to name GetDevice", err)
	}
}
