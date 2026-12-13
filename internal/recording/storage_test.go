package recording

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// storageTestManager enables explicit synchronous checks without schedulers.
func storageTestManager(t *testing.T, spool string) *Manager {
	t.Helper()
	m, err := NewManager(spool, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.running, m.cleanupStopCh = true, make(chan struct{})
	m.diskSpace = func(string) (uint64, uint64, error) { return 10 << 30, 20 << 30, nil }
	return m
}

func TestStorageWarningsThresholdsDedupAndRecovery(t *testing.T) {
	t.Parallel()
	m, cfg, logPath := localStorageManager(t)
	other := *cfg
	other.ID, other.Name = "shared", "shared"
	if err := m.AddRecorder(&other); err != nil {
		t.Fatal(err)
	}
	disabled := *cfg
	disabled.ID, disabled.Name, disabled.LocalPath, disabled.Enabled = "disabled", "disabled", "/unused", false
	if err := m.AddRecorder(&disabled); err != nil {
		t.Fatal(err)
	}
	var callbacks int
	m.SetStorageChangeCallback(func(paths []types.RecordingStorageStatus) {
		callbacks++
		// Both accessors must be callable while an alert is being emitted.
		_ = m.StorageStatuses()
		_ = m.Statuses()
		paths[0].Path = "mutated by callback"
	})
	tests := []struct {
		name             string
		available, total uint64
		err              error
		low              bool
		callbacks        int
	}{
		{"threshold inclusive", 1 << 30, 10 << 30, nil, false, 0},
		{"absolute threshold", (1 << 30) - 1, 10 << 30, nil, true, 1},
		{"still low", 0, 10 << 30, nil, true, 1},
		{"low until recovery margin", (2 << 30) - 1, 10 << 30, nil, true, 1},
		{"recovery margin inclusive", 2 << 30, 10 << 30, nil, false, 2},
		{"relative threshold", 2 << 30, 100 << 30, nil, true, 3},
		{"relative recovery margin", 7 << 30, 100 << 30, nil, true, 3},
		// Low to unavailable and back alert; neither is a recovery (#511).
		{"probe error during low", 0, 0, errors.New("disk offline"), false, 4},
		{"unavailable holds until recovery margin", 6 << 30, 100 << 30, nil, true, 5},
		{"healthy again", 15 << 29, 100 << 30, nil, false, 6},
		// Small volumes recover halfway between the threshold and their size.
		{"small volume", (1 << 30) - 1, 3 << 29, nil, true, 7},
		{"small volume recovery attainable", 5 << 28, 3 << 29, nil, false, 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			m.diskSpace = func(string) (uint64, uint64, error) { calls.Add(1); return tt.available, tt.total, tt.err }
			m.checkStorage(m.cleanupStopCh)
			paths := m.StorageStatuses()
			if calls.Load() != 2 || len(paths) != 2 || callbacks != tt.callbacks {
				t.Fatalf("probe calls=%d paths=%+v callbacks=%d", calls.Load(), paths, callbacks)
			}
			for _, p := range paths {
				if p.Low != tt.low || (p.Error != "") != (tt.err != nil) || p.Path == "mutated by callback" || p.CheckedAt.IsZero() {
					t.Fatalf("unexpected observation: %+v", p)
				}
			}
			paths[0].Path = "mutated by reader"
			if m.StorageStatuses()[0].Path == "mutated by reader" {
				t.Fatal("status accessor returned mutable manager state")
			}
		})
	}
	events, _, err := eventlog.ReadLast(logPath, 100, 0, eventlog.FilterRecorder)
	if err != nil || len(events) != 16 {
		t.Fatalf("events=%+v err=%v; want two paths with eight transitions each", events, err)
	}
}

// localStorageManager returns a manager with one enabled local recorder that
// logs to the returned event log path.
func localStorageManager(t *testing.T) (m *Manager, cfg *types.Recorder, logPath string) {
	t.Helper()
	m = storageTestManager(t, t.TempDir())
	cfg = localOnDemandRecorder(t, "local")
	if err := m.AddRecorder(cfg); err != nil {
		t.Fatal(err)
	}
	logPath = filepath.Join(t.TempDir(), "events.jsonl")
	logger, err := eventlog.NewLogger(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	m.eventLogger = logger
	return m, cfg, logPath
}

// countStorageEvents counts the logged storage low and restored events.
func countStorageEvents(t *testing.T, logPath string) (low, restored int) {
	t.Helper()
	events, hasMore, err := eventlog.ReadLast(logPath, eventlog.MaxReadLimit, 0, eventlog.FilterStorage)
	if err != nil || hasMore {
		t.Fatalf("read storage events: hasMore=%v err=%v", hasMore, err)
	}
	for _, e := range events {
		switch e.Type {
		case eventlog.RecordingStorageLow:
			low++
		case eventlog.RecordingStorageRestored:
			restored++
		}
	}
	return low, restored
}

// runStorageSamples feeds available-byte samples for one local recorder path
// (the spool stays healthy) and counts alert callbacks and logged events.
func runStorageSamples(t *testing.T, total uint64, samples []uint64) (callbacks, low, restored int) {
	t.Helper()
	m, cfg, logPath := localStorageManager(t)
	m.SetStorageChangeCallback(func([]types.RecordingStorageStatus) { callbacks++ })
	local := filepath.Clean(cfg.LocalPath)
	var available uint64
	m.diskSpace = func(p string) (uint64, uint64, error) {
		if p == local {
			return available, total, nil
		}
		return 10 << 30, 20 << 30, nil
	}
	for _, available = range samples {
		m.checkStorage(m.cleanupStopCh)
	}
	low, restored = countStorageEvents(t, logPath)
	return callbacks, low, restored
}

// sawtoothSamples returns six hours of per-minute samples on a 32 GB card
// (threshold 1.6 GB) where each hour straddles the threshold: retention frees
// the oldest file while PCM stored as S302M in MPEG-TS fills ~0.9 GB per hour.
func sawtoothSamples() []uint64 {
	const perMin = uint64(15_000_000)
	top := uint64(1_600_000_000) + 30*perMin
	var samples []uint64
	for range 6 {
		for minute := range uint64(60) {
			samples = append(samples, top-minute*perMin)
		}
	}
	return samples
}

// The recovery margin keeps a path from alerting again on every sample that
// crosses the threshold (#500).
func TestStorageSampleSequences(t *testing.T) {
	t.Parallel()
	var oscillating []uint64
	for i := range 10 { // 4 MiB either side of the 1 GiB threshold.
		oscillating = append(oscillating, 1<<30-4<<20+uint64(i%2)*8<<20)
	}
	for _, tc := range []struct {
		name                     string
		total                    uint64
		samples                  []uint64
		callbacks, low, restored int
	}{
		{"oscillating around threshold alerts once", 16 << 30, oscillating, 1, 1, 0},
		// 100 GiB: a 5 GiB threshold plus a 2.5 GiB margin; recovery at exactly 7.5 GiB.
		{"just below relative recovery margin", 100 << 30, []uint64{0, 15<<29 - 1}, 1, 1, 0},
		{"relative recovery margin inclusive", 100 << 30, []uint64{0, 15 << 29}, 2, 1, 1},
		// See recoveryMargin for the hourly sawtooth.
		{"retention sawtooth alerts once", 32_000_000_000, sawtoothSamples(), 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callbacks, low, restored := runStorageSamples(t, tc.total, tc.samples)
			if callbacks != tc.callbacks || low != tc.low || restored != tc.restored {
				t.Fatalf("callbacks=%d low=%d restored=%d, want %d/%d/%d", callbacks, low, restored, tc.callbacks, tc.low, tc.restored)
			}
		})
	}
}

func TestBlockedStorageProbeDoesNotBlockCaptureStatusOrRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testBlockedStorageProbe)
}

func testBlockedStorageProbe(t *testing.T) {
	m, err := NewManager(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testS3Recorder()
	cfg.RecordingMode = types.RecordingOnDemand // Prevent auto-start from clearing the planted capture.
	if err := m.AddRecorder(cfg); err != nil {
		t.Fatal(err)
	}
	recorder := m.recorders[cfg.ID]
	recorder.audioCh = make(chan []byte, 1)
	captured := recorder.audioCh
	recorder.recording.Store(true)
	ctx, releaseProbe := context.WithCancel(t.Context())
	defer releaseProbe()
	var probes atomic.Int32
	m.diskSpace = func(string) (uint64, uint64, error) {
		if probes.Add(1) == 1 {
			<-ctx.Done()
		}
		return 0, 10 << 30, nil
	}
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	if probes.Load() != 1 {
		t.Fatal("probe did not start")
	}
	done := make(chan error, 1)
	go func() {
		m.WriteAudio([]byte{0, 0})
		_ = m.Statuses()
		_ = m.StorageStatuses()
		_ = m.UploadBacklog()
		if err := m.Stop(); err != nil {
			done <- err
			return
		}
		done <- m.Start()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked probe blocked capture/status/stop/restart")
	}
	if len(captured) == 0 {
		t.Fatal("capture was not delivered while the probe was blocked")
	}
	if pcm := <-captured; len(pcm) != 2 {
		t.Fatalf("unexpected captured PCM: %v", pcm)
	}
	// A new run reports the hanging path at once, without another OS probe.
	synctest.Wait()
	if paths := m.StorageStatuses(); probes.Load() != 1 || paths[0].Error != "storage does not answer" {
		t.Fatalf("probes=%d paths=%+v", probes.Load(), paths)
	}
	releaseProbe()
	synctest.Wait() // The probe has released its path.
	if paths := m.StorageStatuses(); paths[0].Low {
		t.Fatal("obsolete run published results")
	}
	m.checkStorage(m.cleanupStopCh)
	if paths := m.StorageStatuses(); len(paths) != 1 || !paths[0].Low {
		t.Fatalf("new run failed to recover monitoring: %+v", paths)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	m.Close()
}

func TestHangingPathDoesNotHoldBackOtherPaths(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, cfg, _ := localStorageManager(t)
		defer m.Close()
		m.diskSpace = func(p string) (uint64, uint64, error) {
			time.Sleep(time.Second) // Serial probes would take 11 seconds.
			if p == cfg.LocalPath {
				<-t.Context().Done()
			}
			return 0, 20 << 30, nil
		}
		start := time.Now()
		m.checkStorage(m.cleanupStopCh)
		paths := m.StorageStatuses()
		if time.Since(start) != storageProbeTimeout || len(paths) != 2 || paths[0].Path != m.spoolDir || !paths[0].Low || paths[1].Path != cfg.LocalPath || paths[1].Error != "storage does not answer" {
			t.Fatalf("paths=%+v", paths)
		}
	})
}

func TestStorageAlertsKeepOrderAcrossRestart(t *testing.T) {
	t.Parallel()
	m, err := NewManager(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.AddRecorder(localOnDemandRecorder(t, "r")); err != nil {
		t.Fatal(err)
	}
	var available atomic.Uint64
	m.diskSpace = func(string) (uint64, uint64, error) {
		return available.Load(), 20 << 30, nil
	}
	held, release, alerts := make(chan struct{}), make(chan struct{}), make(chan bool, 2)
	m.SetStorageChangeCallback(func(paths []types.RecordingStorageStatus) {
		if paths[0].Low {
			close(held)
			<-release
		}
		alerts <- paths[0].Low
	})
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	<-held // The old run delivers its low alert late.
	available.Store(10 << 30)
	if err := errors.Join(m.Stop(), m.Start()); err != nil {
		t.Fatal(err)
	}
	if m.storageAlertMu.TryLock() {
		t.Fatal("the new run can alert while the old run's alert is pending")
	}
	close(release)
	if first, second := <-alerts, <-alerts; !first || second {
		t.Fatalf("alerts low=%v then low=%v, want the recovery last", first, second)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestRemovedLowPathClosesIncident(t *testing.T) {
	t.Parallel()
	m, cfg, logPath := localStorageManager(t)
	m.diskSpace = func(p string) (uint64, uint64, error) {
		if p == filepath.Clean(cfg.LocalPath) {
			return 0, 10 << 30, nil
		}
		return 10 << 30, 20 << 30, nil
	}
	m.checkStorage(m.cleanupStopCh)
	if err := m.RemoveRecorder(cfg.ID); err != nil {
		t.Fatal(err)
	}
	m.checkStorage(m.cleanupStopCh)
	if low, restored := countStorageEvents(t, logPath); low != 1 || restored != 1 {
		t.Fatalf("removed low path incident: low=%d restored=%d, want 1 and 1", low, restored)
	}
}

func TestSpoolIsNotMonitoredWithoutRecorders(t *testing.T) {
	t.Parallel()
	m := storageTestManager(t, t.TempDir())
	m.diskSpace = func(string) (uint64, uint64, error) { return 0, 10 << 30, nil }
	m.checkStorage(m.cleanupStopCh)
	if got := m.StorageStatuses(); len(got) != 0 {
		t.Fatalf("an encoder without recorders reported recording storage: %+v", got)
	}
}

func TestRestartClosesStorageIncidentLeftOpen(t *testing.T) {
	type probe func(string) (uint64, uint64, error)
	space := func(available uint64) probe {
		return func(string) (uint64, uint64, error) { return available, 20 << 30, nil }
	}
	var (
		low     = space(0)
		margin  = space(3 << 29) // Above the 1 GiB threshold, below the 2 GiB recovery level.
		healthy = space(10 << 30)
		offline = probe(func(string) (uint64, uint64, error) { return 0, 0, errors.New("disk offline") })
	)
	for _, tt := range []struct {
		name    string
		history []probe // Observations before the restart; the incident stays open.
		buried  bool    // More unrelated events follow than one ReadLast page holds.
		flapped bool    // Another path then changes kind more often than one page holds.
		after   probe
		want    int // Callbacks on the first check after the restart.
	}{
		{"recovered", []probe{low}, false, false, healthy, 1},
		{"still low", []probe{low}, false, false, low, 0}, // No duplicate low.
		{"buried", []probe{low}, true, false, healthy, 1},
		{"low within recovery margin", []probe{low}, false, false, margin, 0},
		{"low behind another path's history", []probe{low}, false, true, margin, 0},
		{"unavailable within recovery margin", []probe{offline}, false, false, margin, 1},
		// The latest kind of problem decides, not the one that opened the incident.
		{"low then unavailable", []probe{low, offline}, false, false, margin, 1},
		{"unavailable then low", []probe{offline, low}, false, false, margin, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spool, logPath := t.TempDir(), filepath.Join(t.TempDir(), "events.jsonl")
			cfg := localOnDemandRecorder(t, "local")
			logger, err := eventlog.NewLogger(logPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = logger.Close() }()
			old := storageTestManager(t, spool)
			old.eventLogger = logger
			if err := old.AddRecorder(cfg); err != nil {
				t.Fatal(err)
			}
			alerts := 0
			old.SetStorageChangeCallback(func([]types.RecordingStorageStatus) { alerts++ })
			for _, p := range tt.history {
				old.diskSpace = p
				old.checkStorage(old.cleanupStopCh)
			}
			if alerts != len(tt.history) {
				t.Fatalf("alerts before restart = %d, want one per kind of problem", alerts)
			}
			if tt.buried {
				for range 600 { // More than ReadLast's limit of unrelated events.
					_ = logger.Log(&eventlog.Event{Type: eventlog.RecorderStarted, Message: "unrelated"})
				}
			}
			if tt.flapped {
				for i := range eventlog.MaxReadLimit + 1 {
					other := types.RecordingStorageStatus{Path: "/other", Low: i%2 == 0}
					if !other.Low {
						other.Error = "offline"
					}
					_ = logger.Log(&eventlog.Event{Type: eventlog.RecordingStorageLow, Details: other})
				}
				_ = logger.Log(&eventlog.Event{Type: eventlog.RecordingStorageRestored, Details: types.RecordingStorageStatus{Path: "/other"}})
			}
			fresh, err := NewManager(spool, 0, logger)
			if err != nil {
				t.Fatal(err)
			}
			fresh.running, fresh.cleanupStopCh = true, make(chan struct{})
			fresh.diskSpace = tt.after
			if err := fresh.AddRecorder(cfg); err != nil {
				t.Fatal(err)
			}
			callbacks := 0
			fresh.SetStorageChangeCallback(func([]types.RecordingStorageStatus) { callbacks++ })
			fresh.checkStorage(fresh.cleanupStopCh)
			if callbacks != tt.want {
				t.Fatalf("callbacks after restart = %d, want %d", callbacks, tt.want)
			}
			if tt.want == 0 {
				for _, p := range fresh.StorageStatuses() {
					if !p.Unhealthy() {
						t.Fatalf("open incident not restored: %+v", p)
					}
				}
				fresh.diskSpace = space(2 << 30)
				fresh.checkStorage(fresh.cleanupStopCh)
				if callbacks != 1 {
					t.Fatalf("callbacks after reaching the recovery level = %d, want one recovery", callbacks)
				}
			}
		})
	}
}

// A spool that cannot be opened is logged as an incident the next start restores.
func TestSpoolUnavailableLogsAnIncidentTheNextStartRestores(t *testing.T) {
	logger, err := eventlog.NewLogger(filepath.Join(t.TempDir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	spool, cause := t.TempDir(), errors.New("permission denied")
	want := types.RecordingStorageStatus{Path: spool, Error: cause.Error()}
	alert := SpoolUnavailable(spool, cause, logger)[0]
	alert.CheckedAt = time.Time{}
	m, err := NewManager(spool, 60, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if restored := m.StorageStatuses(); alert != want || len(restored) != 1 || restored[0] != want {
		t.Fatalf("alert %+v, restored %+v; want both to be %+v", alert, restored, want)
	}
}
