package encoder

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/notify"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/silencedump"
	"github.com/oszuidwest/zwfm-encoder/internal/streaming"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// clockSynced is the clock state recorders in these tests see: they must not
// wait for the host clock. See startRecordingWithoutClock.
var clockSynced atomic.Bool

func init() {
	clockSynced.Store(true)
	recording.ClockSynced, recording.ClockSyncPoll = clockSynced.Load, 10*time.Millisecond
}

const testStreamRestartDelay = 200 * time.Millisecond

func failingStreams() *streaming.Manager {
	return streaming.NewManagerWith(func(context.Context, *types.Stream) (proc.Process, error) {
		return nil, errors.New("start mp3 encoder: libmp3lame not found")
	})
}

func TestStopTimeoutPreventsOverlappingSourceLoops(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	e.config.Audio.Input = "dante://studio-tx/Left/Right"
	stuck, release := context.WithCancel(context.Background())
	t.Cleanup(release)
	var opens atomic.Int32
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		if opens.Add(1) == 1 {
			return pipeDanteSource(ctx, stuck.Done()), nil
		}
		return pipeDanteSource(ctx, ctx.Done()), nil
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, time.Second, "first source running", func() bool {
		return e.State() == types.StateRunning
	})
	if err := e.Stop(); err == nil || !strings.Contains(err.Error(), "shutdown timeout") {
		t.Fatalf("Stop() error = %v, want shutdown timeout", err)
	}
	if state := e.State(); state != types.StateStopping {
		t.Errorf("State after timeout = %q, want stopping", state)
	}
	if err := e.Start(); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("Start while old source is alive = %v, want ErrAlreadyRunning", err)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("sources opened while stopping = %d, want 1", got)
	}
	release()
	waitForCondition(t, time.Second, "late source shutdown completes", func() bool {
		return e.State() == types.StateStopped
	})
	if err := e.Start(); err != nil {
		t.Fatalf("Start after old loop finished: %v", err)
	}
	waitForCondition(t, time.Second, "new source running", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return opens.Load() == 2 && e.state == types.StateRunning && e.sourceCancel != nil && e.sourceStdout != nil
	})
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop new source: %v", err)
	}
}

func TestStopWaitsForDistributorAfterSourceExit(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	e.config.Audio.Input = "dante://studio-tx/Left/Right"
	reader, writer := io.Pipe()
	reading := make(chan struct{})
	t.Cleanup(func() { _ = writer.Close() })
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		// Wait returns on cancel, but reads stay blocked until the writer closes.
		return &readSignalingSource{fakeDanteSource: fakeDanteSource{reader, ctx.Done()}, reading: reading}, nil
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("distributor did not start reading")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- e.Stop() }()
	select {
	case err := <-stopped:
		t.Fatalf("Stop() = %v while the distributor was still reading", err)
	case <-time.After(200 * time.Millisecond):
	}
	if state := e.State(); state != types.StateStopping {
		t.Fatalf("State while the distributor reads = %q, want stopping", state)
	}
	_ = writer.Close()
	if err := <-stopped; err != nil {
		t.Fatalf("Stop() after the reader exited = %v", err)
	}
}

type readSignalingSource struct {
	fakeDanteSource
	reading chan struct{}
	once    sync.Once
}

func (r *readSignalingSource) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.reading) })
	return r.fakeDanteSource.Read(p)
}

func TestStartRejectsStateStopping(t *testing.T) {
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	if _, err := cfg.ApplySettings(&config.SettingsUpdate{
		AudioInput:                  "test-device",
		SilenceThreshold:            config.DefaultSilenceThreshold,
		SilenceDurationMs:           config.DefaultSilenceDurationMs,
		SilenceRecoveryMs:           config.DefaultSilenceRecoveryMs,
		PeakHoldMs:                  config.DefaultPeakHoldMs,
		ChannelImbalanceThreshold:   config.DefaultChannelImbalanceThreshold,
		ChannelImbalanceDurationMs:  config.DefaultChannelImbalanceDurationMs,
		ChannelImbalanceRecoveryMs:  config.DefaultChannelImbalanceRecoveryMs,
		RecordingMaxDurationMinutes: config.DefaultRecordingMaxDurationMinutes,
	}); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	e := &Encoder{
		config: cfg,
		state:  types.StateStopping,
	}
	if err := e.Start(); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("Start() in StateStopping = %v, want ErrAlreadyRunning", err)
	}
}
func TestDelayedStarterDoesNotStartManagersAfterQuickSourceExit(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	// Reaching retry within this budget proves the delayed starter is stale.
	const starterDelay = time.Second
	e.streamRestartDelay = starterDelay
	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, starterDelay/2, "source retry after quick exit", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.state == types.StateStarting && e.retryCount > 0
	})
	time.Sleep(starterDelay + testStreamRestartDelay)
	if e.silenceDumpManager.IsRunning() { // Recordings run since Start (R1).
		t.Fatal("stale delayed source starter ran after a quick source exit")
	}
}
func TestStaleStarterDoesNotStartManagersForNewRun(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	e.mu.Lock()
	e.state = types.StateRunning
	e.stopChan = make(chan struct{})
	e.sourceStdout = pr
	e.sourceRunID = 2
	e.mu.Unlock()
	e.startEnabledStreams(1)
	assertManagersStopped(t, e, "stale run-1 starter ran while run 2 was active")
}
func TestDelayedStarterReturnsWhenStopChanClosed(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	closedStopChan := make(chan struct{})
	close(closedStopChan)
	e.mu.Lock()
	e.state = types.StateRunning
	e.stopChan = make(chan struct{})
	e.sourceStdout = pr
	e.sourceRunID = 1
	e.mu.Unlock()
	done := make(chan struct{})
	go func() {
		e.startEnabledStreamsAfterDelay(1, closedStopChan, 500*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("delayed starter did not return after stopChan closed")
	}
	assertManagersStopped(t, e, "closed stopChan delayed starter ran")
}
func TestStopBeforeStreamDelayCancelsDelayedStarter(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	e.config.Audio.Input = "dante://studio-tx/Left/Right"
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		return pipeDanteSource(ctx, ctx.Done()), nil
	}
	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, time.Second, "source running", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.state == types.StateRunning && e.sourceCancel != nil && e.sourceStdout != nil && e.sourceRunID > 0
	})
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	time.Sleep(3 * testStreamRestartDelay)
	assertManagersStopped(t, e, "managers revived after Stop() canceled the delayed starter")
}

func TestNativeDanteSourceUsesEncoderLifecycle(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	e.config.Audio.Input = "dante://studio-tx/Left/Right"
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		return pipeDanteSource(ctx, ctx.Done()), nil
	}

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, time.Second, "native Dante source running", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.state == types.StateRunning && e.sourceCancel != nil && e.sourceStdout != nil
	})
	if got := e.Status().Input; got != types.InputWaiting {
		t.Fatalf("running input without PCM: Input = %q, want waiting", got)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if got := e.State(); got != types.StateStopped {
		t.Fatalf("State() = %q, want %q", got, types.StateStopped)
	}
}
func TestSourceKeepsRetryingAndReportsLossOnce(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	logPath := attachEventLog(t, e)
	e.backoff = util.NewBackoff(time.Millisecond, 2*time.Millisecond)

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	// More than 15 attempts: the source loop has no retry limit.
	waitForCondition(t, 20*time.Second, "source retries past 15 attempts", func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return e.retryCount > 15
	})
	status := e.Status()
	if status.State == types.StateStopped {
		t.Fatal("encoder stopped while the input was unavailable; want it to keep retrying")
	}
	if status.LastError == "" {
		t.Fatal("Status().LastError is empty while the input is unavailable")
	}

	if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
		t.Fatalf("input_lost events = %d, want exactly 1 for one outage", got)
	}
	if got := countEvents(t, e, logPath, eventlog.InputRestored); got != 0 {
		t.Fatalf("input_restored events = %d, want 0 while the input stays unavailable", got)
	}
}

func TestInputOutageSpansStopAndStart(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	logPath := attachEventLog(t, e)
	e.backoff = util.NewBackoff(time.Millisecond, 2*time.Millisecond)
	e.inputStableDelay = 300 * time.Millisecond
	var healthy atomic.Bool
	e.openNativeCapture = func(ctx context.Context, device string) (audio.Source, error) {
		mode := "exit"
		if healthy.Load() {
			mode = "pcm"
		}
		return fakeOpen(mode)(ctx, device)
	}

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 10*time.Second, "input_lost logged", func() bool {
		return countEvents(t, e, logPath, eventlog.InputLost) == 1
	})
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	// Restarted with a working input: the outage reported before the stop
	// must still be closed, or its incident and Zabbix problem stay open.
	healthy.Store(true)
	if err := e.Start(); err != nil {
		t.Fatalf("second Start() error = %v", err)
	}
	waitForCondition(t, 10*time.Second, "input_restored logged after restart", func() bool {
		return countEvents(t, e, logPath, eventlog.InputRestored) == 1
	})
	if got := countEvents(t, e, logPath, eventlog.InputLost); got != 1 {
		t.Fatalf("input_lost events = %d, want 1 for the single outage", got)
	}
}

func TestCloseIdempotent(t *testing.T) {
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	logger, err := eventlog.NewLogger(filepath.Join(t.TempDir(), "encoder.jsonl"))
	if err != nil {
		t.Fatalf("create logger: %v", err)
	}
	e := &Encoder{
		eventLogger:       logger,
		alertOrchestrator: notify.NewAlertOrchestrator(cfg, notify.NewDispatcher()),
	}
	if err := e.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
}

func TestApplySettingsEffectsKeepsOpenIncidents(t *testing.T) {
	t.Parallel()

	silenceCfg := audio.SilenceConfig{Threshold: -40}
	imbalanceCfg := audio.ImbalanceConfig{ThresholdDB: 6, PresenceFloorDB: -40}
	tests := []struct {
		name   string
		update func(e *Encoder) (justEntered bool, id audio.IncidentID)
	}{
		{name: "silence", update: func(e *Encoder) (bool, audio.IncidentID) {
			ev := e.silenceDetect.Update(-90, -90, silenceCfg, time.Now())
			return ev.JustEntered, ev.IncidentID
		}},
		{name: "channel imbalance", update: func(e *Encoder) (bool, audio.IncidentID) {
			ev := e.imbalanceDetect.Update(-10, -90, imbalanceCfg, time.Now())
			return ev.JustEntered, ev.IncidentID
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := &Encoder{
				config:          config.New(""),
				silenceDetect:   audio.NewSilenceDetector(),
				imbalanceDetect: audio.NewImbalanceDetector(),
			}
			entered, firstID := tt.update(e)
			if !entered {
				t.Fatal("first update did not open an incident")
			}

			e.ApplySettingsEffects()

			// A second start without an end would leave receivers with two open incidents.
			if entered, id := tt.update(e); entered || id != firstID {
				t.Fatalf("after settings save: JustEntered = %v, IncidentID = %d; want false, %d", entered, id, firstID)
			}
		})
	}
}

func newSourceLifecycleTestEncoder(t *testing.T) *Encoder {
	t.Helper()
	return newTestEncoderAt(t, filepath.Join(t.TempDir(), "config.json"), t.TempDir())
}

// newTestEncoderAt is newSourceLifecycleTestEncoder with its config file at
// configPath and the recording manager's spool directory at spool.
func newTestEncoderAt(t *testing.T, configPath, spool string) *Encoder {
	t.Helper()
	cfg := config.New(configPath)
	cfg.Audio.Input = "test-device"
	cfg.Streaming.Streams = []types.Stream{}
	cfg.Recording.Recorders = []types.Recorder{}
	cfg.Recording.MaxDurationMinutes = config.DefaultRecordingMaxDurationMinutes
	recordingManager, err := recording.NewManager(spool, config.DefaultRecordingMaxDurationMinutes, nil)
	if err != nil {
		t.Fatalf("recording.NewManager() error = %v", err)
	}
	e := &Encoder{
		config:              cfg,
		openNativeCapture:   fakeOpen("exit"),
		streamRestartDelay:  testStreamRestartDelay,
		inputStableDelay:    types.StableThreshold,
		inputStartupTimeout: inputStartupTimeout,
		inputStallTimeout:   inputStallTimeout,
		streamManager:       streaming.NewManager(),
		recordingManager:    recordingManager,
		silenceDumpManager:  silencedump.NewManager(false, 0, false, 0, nil),
		state:               types.StateStopped,
		backoff:             util.NewBackoff(types.InitialRetryDelay, types.SourceMaxRetryDelay),
		silenceDetect:       audio.NewSilenceDetector(),
		imbalanceDetect:     audio.NewImbalanceDetector(),
		alertOrchestrator:   notify.NewAlertOrchestrator(cfg, notify.NewDispatcher()),
	}
	t.Cleanup(func() {
		_ = e.Stop()
		if e.recordingManager != nil {
			_ = e.recordingManager.Stop()
			e.recordingManager.Close()
		}
		if e.silenceDumpManager != nil {
			e.silenceDumpManager.Stop()
		}
	})
	return e
}

// attachEventLog routes the encoder's alert events to a temporary event log.
func attachEventLog(t *testing.T, e *Encoder) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "encoder.jsonl")
	logger, err := eventlog.NewLogger(logPath)
	if err != nil {
		t.Fatalf("eventlog.NewLogger() error = %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	e.alertOrchestrator.SetEventLogger(logger)
	return logPath
}

func countEvents(t *testing.T, e *Encoder, logPath string, eventType eventlog.EventType) int {
	t.Helper()
	e.alertOrchestrator.DrainLogs()
	events, _, err := eventlog.ReadLast(logPath, eventlog.MaxReadLimit, 0, eventlog.FilterAll)
	if err != nil {
		t.Fatalf("ReadLast() error = %v", err)
	}
	count := 0
	for i := range events {
		if events[i].Type == eventType {
			count++
		}
	}
	return count
}

type fakeDanteSource struct {
	*io.PipeReader
	done <-chan struct{}
}

func (s fakeDanteSource) Wait() error {
	<-s.done
	return nil
}

// pipeDanteSource returns a fake source whose Wait returns when done closes.
func pipeDanteSource(ctx context.Context, done <-chan struct{}) fakeDanteSource {
	reader, writer := io.Pipe()
	context.AfterFunc(ctx, func() { _ = writer.Close() }) // Cancellation must unblock reads.
	return fakeDanteSource{reader, done}
}
func waitForCondition(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}
func assertManagersStopped(t *testing.T, e *Encoder, reason string) {
	t.Helper()
	probe := &types.Recorder{
		ID: "manager-state-probe", Name: "Manager state probe", Codec: types.CodecPCM,
		RecordingMode: types.RecordingOnDemand,
		StorageMode:   types.StorageLocal, LocalPath: t.TempDir(),
	}
	if err := e.recordingManager.AddRecorder(probe); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := e.recordingManager.RemoveRecorder(probe.ID); err != nil {
			t.Error(err)
		}
	}()
	if err := e.recordingManager.StartRecorder(probe.ID); !errors.Is(err, recording.ErrManagerNotRunning) {
		t.Fatalf("recording manager stop guard (%s): got %v, want ErrManagerNotRunning", reason, err)
	}
	if e.silenceDumpManager.IsRunning() {
		t.Fatalf("silence dump manager is running: %s", reason)
	}
}

func TestSourceThatStopsDeliveringIsReopenedAndNeverRestored(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	logPath := attachEventLog(t, e)
	e.backoff = util.NewBackoff(time.Millisecond, 2*time.Millisecond)
	e.inputStableDelay = 3 * time.Second
	e.inputStallTimeout = 3 * time.Second
	var attempts atomic.Int32
	e.openNativeCapture = func(ctx context.Context, device string) (audio.Source, error) {
		mode := "burst"
		if attempts.Add(1) == 1 {
			mode = "exit"
		}
		return fakeOpen(mode)(ctx, device)
	}

	if err := e.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitForCondition(t, 15*time.Second, "stalled source reopened", func() bool {
		return e.Status().LastError == "no audio from input for 3s" && attempts.Load() > 2
	})
	if got := countEvents(t, e, logPath, eventlog.InputRestored); got != 0 {
		t.Fatalf("input_restored events = %d, want 0 for bursts that never stay steady", got)
	}
}
