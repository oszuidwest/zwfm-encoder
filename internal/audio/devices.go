package audio

import (
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// devicesCacheTTL avoids a device-listing subprocess on every config fetch.
const devicesCacheTTL = 30 * time.Second

// listTimeout keeps a platform list that hangs from holding up the settings page.
const listTimeout = 5 * time.Second

var (
	devicesMu       sync.Mutex
	devicesCached   []Device
	devicesCachedAt time.Time
	// listing is closed when the list in progress returns, so a platform call
	// that hangs strands one goroutine instead of one per request.
	listing chan struct{}
	// listFFmpegPath is the resolved FFmpeg binary, so the list runs the same
	// binary as capture instead of the first ffmpeg on PATH.
	listFFmpegPath string
)

// SetFFmpegPath sets the FFmpeg binary that lists devices on macOS and Windows.
func SetFFmpegPath(path string) {
	devicesMu.Lock()
	defer devicesMu.Unlock()
	listFFmpegPath = path
}

// ErrDeviceListTimeout means the platform device list did not finish within
// listTimeout, so a refresh has no current list to offer.
var ErrDeviceListTimeout = errors.New("listing audio devices did not finish in time; try again")

// Devices returns available audio inputs, cached for devicesCacheTTL; after a
// list timeout it returns the cache.
func Devices() []Device {
	d, _ := devices(false)
	return d
}

// RefreshDevices bypasses and refills the device cache. It never returns the
// old cache: a caller that decides from the list needs a current one.
func RefreshDevices() ([]Device, error) { return devices(true) }

// devices waits up to listTimeout for a list and returns the cache.
func devices(refresh bool) ([]Device, error) {
	devicesMu.Lock()
	if !refresh && devicesCached != nil && time.Since(devicesCachedAt) < devicesCacheTTL {
		defer devicesMu.Unlock()
		return devicesCached, nil
	}
	if listing == nil {
		listing = make(chan struct{})
		go list(listing, listFFmpegPath)
	}
	done := listing
	devicesMu.Unlock()
	select {
	case <-done:
	case <-time.After(listTimeout):
		slog.Warn("listing audio devices did not finish in time", "timeout", listTimeout)
		if refresh {
			return nil, ErrDeviceListTimeout
		}
	}
	devicesMu.Lock()
	defer devicesMu.Unlock()
	return devicesCached, nil
}

func list(done chan struct{}, ffmpegPath string) {
	found := listPlatformDevices(ffmpegPath)
	devicesMu.Lock()
	devicesCached, devicesCachedAt, listing = found, time.Now(), nil
	devicesMu.Unlock()
	close(done)
}

// listPlatformDevices is a variable so tests can hold a list.
var listPlatformDevices = func(ffmpegPath string) []Device {
	cfg := getPlatformConfig()
	if cfg.UsesFFmpeg && ffmpegPath != "" {
		cfg.Command = ffmpegPath
	}
	return cfg.Devices()
}

// DeviceListConfig defines how to list audio devices for a platform.
type DeviceListConfig struct {
	// Command and args to list devices.
	Command []string

	// AudioStartMarker indicates the start of audio devices section.
	AudioStartMarker string

	// AudioStopMarker indicates the end of audio devices section (optional).
	AudioStopMarker string

	// DevicePattern is the regex to extract device info.
	DevicePattern *regexp.Regexp

	// ParseDevice converts regex matches to a Device.
	ParseDevice func(matches []string) *Device

	// FallbackDevices are returned if detection fails.
	FallbackDevices []Device
}

// parseDeviceList parses command output to extract audio device information.
//
//nolint:gocritic // hugeParam: 96 bytes is acceptable, no performance impact
func parseDeviceList(cfg DeviceListConfig) []Device {
	if len(cfg.Command) == 0 {
		return cfg.FallbackDevices
	}

	cmd := util.Command(cfg.Command[0], cfg.Command[1:]...)
	output, err := cmd.CombinedOutput()
	if err != nil && len(output) == 0 {
		slog.Error("failed to list audio devices", "error", err)
		return cfg.FallbackDevices
	}

	var devices []Device
	inAudioSection := cfg.AudioStartMarker == "" // If no marker, always in section

	for line := range strings.SplitSeq(string(output), "\n") {
		if cfg.AudioStartMarker != "" && strings.Contains(line, cfg.AudioStartMarker) {
			inAudioSection = true
			continue
		}
		if cfg.AudioStopMarker != "" && strings.Contains(line, cfg.AudioStopMarker) {
			inAudioSection = false
			continue
		}

		if !inAudioSection {
			continue
		}

		// Skip alternative name lines (Windows DirectShow).
		if strings.Contains(line, "Alternative name") {
			continue
		}

		if cfg.DevicePattern == nil {
			continue
		}

		matches := cfg.DevicePattern.FindStringSubmatch(line)
		if len(matches) > 0 && cfg.ParseDevice != nil {
			if dev := cfg.ParseDevice(matches); dev != nil {
				devices = append(devices, *dev)
			}
		}
	}

	if len(devices) == 0 {
		return cfg.FallbackDevices
	}

	return devices
}
