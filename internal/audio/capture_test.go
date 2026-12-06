package audio

import (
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

func TestDevicesBoundsAHungList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		releaseList := sync.OnceFunc(func() { close(release) })
		defer releaseList() // also when a check fails, so the bubble can end
		var lists atomic.Int32
		old := listPlatformDevices
		listPlatformDevices = func(string) []Device {
			lists.Add(1)
			<-release
			return []Device{{ID: "listed"}}
		}
		t.Cleanup(func() { listPlatformDevices = old })
		withCachedDevices(t, []Device{{ID: "cached"}})

		for range 2 {
			if got := RefreshDevices(); len(got) != 1 || got[0].ID != "cached" {
				t.Fatalf("RefreshDevices() = %+v while the list hangs, want the cache", got)
			}
		}
		if n := lists.Load(); n != 1 {
			t.Fatalf("%d lists started, want one while it hangs", n)
		}
		releaseList()
		if got := RefreshDevices(); len(got) != 1 || got[0].ID != "listed" {
			t.Fatalf("RefreshDevices() = %+v, want the finished list", got)
		}
	})
}
