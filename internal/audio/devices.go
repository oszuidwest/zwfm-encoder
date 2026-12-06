package audio

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

// devicesCacheTTL avoids a device list on every config fetch.
const devicesCacheTTL = 30 * time.Second

// listTimeout keeps a platform list that hangs from holding up the settings page.
const listTimeout = 5 * time.Second

var (
	devicesMu       sync.Mutex
	devicesCached   []Device
	devicesCachedAt time.Time
	// listing is the list in progress, so a platform call that hangs strands
	// one goroutine instead of one per request.
	listing *flight
	// flights counts the lists started, to order them against refreshes.
	flights uint64
)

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

// flight is one platform list; devices is set before done closes.
type flight struct {
	seq     uint64
	done    chan struct{}
	devices []Device
}

// devices waits up to listTimeout for a list. A refresh only takes a list that
// started after it was asked for, so a list that was already running cannot
// approve a device that has since gone.
func devices(refresh bool) ([]Device, error) {
	timeout := time.After(listTimeout)
	devicesMu.Lock()
	defer devicesMu.Unlock()
	asked := flights
	if !refresh && devicesCached != nil && time.Since(devicesCachedAt) < devicesCacheTTL {
		return devicesCached, nil
	}
	for {
		if listing == nil {
			flights++
			listing = &flight{seq: flights, done: make(chan struct{})}
			go list(listing)
		}
		f := listing
		devicesMu.Unlock()
		select {
		case <-f.done:
			devicesMu.Lock()
			if !refresh || f.seq > asked {
				return f.devices, nil
			}
		case <-timeout:
			devicesMu.Lock()
			slog.Warn("listing audio devices did not finish in time", "timeout", listTimeout)
			if refresh {
				return nil, ErrDeviceListTimeout
			}
			return devicesCached, nil
		}
	}
}

func list(f *flight) {
	f.devices = listPlatformDevices()
	devicesMu.Lock()
	devicesCached, devicesCachedAt, listing = f.devices, time.Now(), nil
	devicesMu.Unlock()
	close(f.done)
}

// listPlatformDevices is a variable so tests can hold a list.
var listPlatformDevices = platformDevices
