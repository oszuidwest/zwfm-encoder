//go:build amd64 || arm64

package wasapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// The ABI checks pin the layouts the COM calls depend on to the header
// definitions (mmreg.h packs WAVEFORMATEXTENSIBLE to 1 byte).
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

func TestGUIDsMatchHeaders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"CLSID_MMDeviceEnumerator", clsidMMDeviceEnumerator.String(), "{BCDE0395-E52F-467C-8E3D-C4579291692E}"},
		{"IID_IMMDeviceEnumerator", iidIMMDeviceEnumerator.String(), "{A95664D2-9614-4F35-A746-DE8DB63617E6}"},
		{"IID_IAudioClient", iidIAudioClient.String(), "{1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}"},
		{"IID_IAudioCaptureClient", iidIAudioCaptureClient.String(), "{C8ADBD64-E71E-48A0-A4DE-185C395CD317}"},
		{"KSDATAFORMAT_SUBTYPE_PCM", ksDataFormatSubtypePCM.String(), "{00000001-0000-0010-8000-00AA00389B71}"},
		{"PKEY_Device_FriendlyName", pkeyDeviceFriendlyName.fmtid.String(), "{A45C254E-DF1C-4EFD-8020-67D146A850E0}"},
	}
	for _, tt := range tests {
		if !strings.EqualFold(tt.got, tt.want) {
			t.Errorf("%s = %s, want %s", tt.name, tt.got, tt.want)
		}
	}
}

func TestPCM16Format(t *testing.T) {
	t.Parallel()
	f := pcm16Format(48000, 2)
	want := waveFormatExt{
		formatTag: 0xFFFE, channels: 2, samplesPerSec: 48000, avgBytesPerSec: 192000,
		blockAlign: 4, bitsPerSample: 16, cbSize: 22, validBits: 16, channelMask: 3,
		subFormat: ksDataFormatSubtypePCM,
	}
	if f != want {
		t.Fatalf("pcm16Format(48000, 2) = %+v, want %+v", f, want)
	}
}

// skipWithoutAudioService skips on a machine whose Windows Audio service is
// stopped, as on some CI images: the COM calls cannot work there.
func skipWithoutAudioService(t *testing.T, err error) {
	t.Helper()
	var hr *hresultError
	if errors.As(err, &hr) && hr.hr == 0x88890010 { // AUDCLNT_E_SERVICE_NOT_RUNNING
		t.Skipf("Windows Audio service not running: %v", err)
	}
}

// Runners may have no audio endpoints; listing must still work.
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := Open(ctx, "{0.0.1.00000000}.{00000000-0000-0000-0000-000000000000}", 48000, 2)
	if err == nil {
		_ = c.Close()
		t.Fatal("Open() of an unknown endpoint succeeded")
	}
	skipWithoutAudioService(t, err)
	if !strings.Contains(err.Error(), "IMMDeviceEnumerator::GetDevice") {
		t.Fatalf("Open() error = %v, want it to name GetDevice", err)
	}
}
