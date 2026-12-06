//go:build linux

package alsa

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestParseDevice(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    pcmAddress
		wantErr bool
	}{
		{name: "default:CARD=sndrpihifiberry", want: pcmAddress{card: "sndrpihifiberry", device: 0, subdevice: -1}},
		{name: "default:1", want: pcmAddress{card: "1", subdevice: -1}},
		{name: "sysdefault:CARD=Device", want: pcmAddress{card: "Device", subdevice: -1}},
		{name: "default", want: pcmAddress{card: "0", subdevice: -1}},
		{name: "default", env: map[string]string{"ALSA_CARD": "Mic"}, want: pcmAddress{card: "Mic", subdevice: -1}},
		{name: "default", env: map[string]string{"ALSA_CARD": "Mic", "ALSA_PCM_CARD": "2"}, want: pcmAddress{card: "2", subdevice: -1}},
		{name: "hw:1,0", want: pcmAddress{card: "1", subdevice: -1}},
		{name: "hw:1,2,3", want: pcmAddress{card: "1", device: 2, subdevice: 3}},
		{name: "hw:CARD=Device,DEV=1", want: pcmAddress{card: "Device", device: 1, subdevice: -1}},
		{name: `plughw:CARD="Device",DEV=1`, want: pcmAddress{card: "Device", device: 1, subdevice: -1}},
		{name: "plughw:DEV=1,CARD=x", want: pcmAddress{card: "x", device: 1, subdevice: -1}},
		{name: "hw:x", env: map[string]string{"ALSA_PCM_DEVICE": "3"}, want: pcmAddress{card: "x", device: 3, subdevice: -1}},
		{name: "hw", want: pcmAddress{card: "0", subdevice: -1}},
		{name: "plughw:CARD=x,DEV=2", env: map[string]string{"ALSA_PCM_DEVICE": "3"}, want: pcmAddress{card: "x", device: 2, subdevice: -1}},
		{name: "dsnoop:CARD=x", wantErr: true},
		{name: "pulse", wantErr: true},
		{name: "mymic", wantErr: true},
		{name: "hw:1,x", wantErr: true},
		{name: "hw:1,-1", wantErr: true},
		{name: "hw:1,0,-2", wantErr: true},
		{name: "hw:1,0,0,0", wantErr: true},
		{name: "default:CARD=x,DEV=1", wantErr: true},
		{name: "hw:FOO=1", wantErr: true},
		{name: "hw:x", env: map[string]string{"ALSA_PCM_DEVICE": "a"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, key := range []string{"ALSA_CARD", "ALSA_PCM_CARD", "ALSA_PCM_DEVICE"} {
				t.Setenv(key, tt.env[key])
			}
			got, err := parseDevice(tt.name)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseDevice(%q) = %+v, want an error", tt.name, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("parseDevice(%q) = %+v, %v; want %+v", tt.name, got, err, tt.want)
			}
		})
	}
}

func TestDeviceIDRoundTrips(t *testing.T) {
	t.Parallel()
	for _, dev := range []int{0, 2} {
		id := deviceID("sndrpihifiberry", dev)
		got, err := parseDevice(id)
		if err != nil || got.card != "sndrpihifiberry" || got.device != dev {
			t.Errorf("parseDevice(deviceID(card, %d) = %q) = %+v, %v", dev, id, got, err)
		}
	}
	if got := deviceID("sndrpihifiberry", 0); got != DefaultDevice {
		t.Errorf("device 0 lists as %q, want the stored default %q", got, DefaultDevice)
	}
}

func TestConvert(t *testing.T) {
	t.Parallel()
	le16 := func(v int16) []byte { return binary.LittleEndian.AppendUint16(nil, uint16(v)) } //nolint:gosec // G115: two's complement bytes of a sample
	stereo := func(l, r int16) []byte { return append(le16(l), le16(r)...) }
	tests := []struct {
		name     string
		format   sampleFormat
		channels int
		in, want []byte
	}{
		{
			name: "S16_LE stereo passes through", format: captureFormats[0], channels: 2,
			in:   append(stereo(-32768, 32767), 9), // a trailing partial frame is dropped
			want: stereo(-32768, 32767),
		},
		{
			name: "S32_LE keeps the top 16 bits", format: captureFormats[1], channels: 2,
			in: []byte{
				0xFF, 0xFF, 0xFF, 0x7F, 0x00, 0x00, 0x00, 0x80, // max, min
				0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0x00, 0x01, 0x00, // -1 LSB, +1 at bit 16
			},
			want: append(stereo(32767, -32768), stereo(-1, 1)...),
		},
		{
			name: "S24_LE keeps bits 8-23 of the low three bytes", format: captureFormats[2], channels: 2,
			in:   []byte{0xFF, 0xFF, 0x7F, 0x00, 0x00, 0x00, 0x80, 0xFF},
			want: stereo(32767, -32768),
		},
		{
			name: "S24_3LE keeps the top two bytes", format: captureFormats[3], channels: 2,
			in:   []byte{0x12, 0x34, 0x56, 0xAB, 0xCD, 0xEF},
			want: []byte{0x34, 0x56, 0xCD, 0xEF},
		},
		{
			name: "mono is duplicated", format: captureFormats[0], channels: 1,
			in:   append(le16(-2), le16(3)...),
			want: append(stereo(-2, -2), stereo(3, 3)...),
		},
		{
			name: "four channels keep the first two", format: captureFormats[1], channels: 4,
			in:   []byte{0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4, 0},
			want: stereo(1, 2),
		},
	}
	for _, tt := range tests {
		c := converter{format: tt.format, channels: tt.channels}
		if got := c.convert(nil, tt.in); !bytes.Equal(got, tt.want) {
			t.Errorf("%s: convert = % x, want % x", tt.name, got, tt.want)
		}
	}
}
