package wasapi

import (
	"fmt"
	"strings"
)

// DefaultDevice selects the Windows default capture endpoint (console role)
// when capture opens; a running capture keeps its endpoint.
const DefaultDevice = "default"

// LegacyPrefix marks a device stored by the FFmpeg DirectShow capture this
// package replaced: "audio=<DirectShow device name>".
const LegacyPrefix = "audio="

// directShowNameUnits is the longest name of a waveIn-based DirectShow audio
// capture device in UTF-16 units: WAVEINCAPS.szPname holds MAXPNAMELEN (32)
// units including the NUL, so longer endpoint names arrive truncated.
const directShowNameUnits = 31

// FindByDirectShowName returns the device a stored DirectShow device name
// refers to: the device whose name, truncated to the waveIn length and
// trimmed like the old FFmpeg device list did, equals name, or whose full
// name does. It fails when no device or several devices match, for example a
// DirectShow filter that wraps no endpoint, so the input gets selected again.
func FindByDirectShowName(devices []Device, name string) (_ Device, truncated bool, _ error) {
	var found []Device
	for _, d := range devices {
		if d.Name == name || strings.TrimSpace(truncateUTF16(d.Name, directShowNameUnits)) == name {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 1:
		return found[0], found[0].Name != name, nil
	case 0:
		return Device{}, false, fmt.Errorf("audio input %q not found; select the input again", name)
	default:
		return Device{}, false, fmt.Errorf("audio input %q matches %d devices; select the input again", name, len(found))
	}
}

// truncateUTF16 returns the longest prefix of s of at most n UTF-16 units
// that does not split a character.
func truncateUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
