package wasapi

import (
	"fmt"
	"strings"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// DefaultDevice selects the Windows default capture endpoint (console role)
// when capture opens; a running capture keeps its endpoint.
const DefaultDevice = "default"

// LegacyPrefix marks a DirectShow device name stored as audio=<name>.
const LegacyPrefix = "audio="

// directShowNameUnits is MAXPNAMELEN minus the NUL: waveIn-based DirectShow
// devices take their name from WAVEINCAPS.szPname (mmsystem.h).
const directShowNameUnits = 31

// FindByDirectShowName returns the one device whose name, or its waveIn
// truncation with spaces trimmed, equals name. No match or several fail.
func FindByDirectShowName(devices []capture.Device, name string) (_ capture.Device, truncated bool, _ error) {
	var found []capture.Device
	for _, d := range devices {
		if d.Name == name || strings.TrimSpace(truncateUTF16(d.Name, directShowNameUnits)) == name {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 1:
		return found[0], found[0].Name != name, nil
	case 0:
		return capture.Device{}, false, fmt.Errorf("audio input %q not found; select the input again", name)
	default:
		return capture.Device{}, false, fmt.Errorf("audio input %q matches %d devices; select the input again", name, len(found))
	}
}

// truncateUTF16 cuts s to at most n UTF-16 units without splitting a surrogate pair.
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
