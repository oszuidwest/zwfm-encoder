package audio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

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

func TestOpenCaptureOpensTheGivenDevice(t *testing.T) {
	old := openPlatform
	t.Cleanup(func() { openPlatform = old })
	var opened string
	openPlatform = func(_ context.Context, device string) (Source, error) {
		opened = device
		return nil, errors.New("no device")
	}
	_, _ = OpenCapture(t.Context(), "hw:1")
	if opened != "hw:1" {
		t.Fatalf("opened device %q, want hw:1", opened)
	}
}

func TestDevicesBoundsAHungList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		releaseList := sync.OnceFunc(func() { close(release) })
		defer releaseList() // also when a check fails, so the bubble can end
		var lists atomic.Int32
		old := listPlatformDevices
		listPlatformDevices = func() []Device {
			if lists.Add(1) == 1 {
				<-release
				return []Device{{ID: "before"}}
			}
			return []Device{{ID: "after"}}
		}
		t.Cleanup(func() { listPlatformDevices = old })
		withCachedDevices(t, []Device{{ID: "cached"}})

		for range 2 {
			if got, err := RefreshDevices(); got != nil || !errors.Is(err, ErrDeviceListTimeout) {
				t.Fatalf("RefreshDevices() = %+v, %v while the list hangs; want no list and the timeout", got, err)
			}
		}
		if n := lists.Load(); n != 1 {
			t.Fatalf("%d lists started, want one while it hangs", n)
		}
		if got := Devices(); len(got) != 1 || got[0].ID != "cached" {
			t.Fatalf("Devices() = %+v while the list hangs, want the cache", got)
		}
		// A refresh must not take the result of a list that started before it.
		got := make(chan []Device, 1)
		go func() { d, _ := RefreshDevices(); got <- d }()
		synctest.Wait()
		releaseList()
		if d := <-got; len(d) != 1 || d[0].ID != "after" {
			t.Fatalf("RefreshDevices() = %+v, want a list that started after the request", d)
		}
	})
}
