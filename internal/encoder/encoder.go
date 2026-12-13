// Package encoder captures PCM audio and distributes it to streams and recorders.
package encoder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/dante"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/notify"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/silencedump"
	"github.com/oszuidwest/zwfm-encoder/internal/streaming"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

const (
	// LevelUpdateSamples is the sample count between level updates.
	LevelUpdateSamples = 12000
	// distributorBufferSize holds ~100ms of PCM audio per read.
	distributorBufferSize = audio.BytesPerSecond / 10
	// inputCheckInterval is how often a running source is checked for audio.
	inputCheckInterval = 250 * time.Millisecond
	// inputAudioGap is the longest pause in PCM that still counts as steady
	// audio; a longer pause restarts the stable window of a source run.
	inputAudioGap = 2 * time.Second
	// inputStartupTimeout ends a source run that delivers no audio at all for this long.
	inputStartupTimeout = 30 * time.Second
	// inputStallTimeout ends a source run whose audio stops for this long.
	inputStallTimeout = 10 * time.Second
	// Leave headroom for source teardown and source-loop cleanup.
	sourceShutdownTimeout = types.ShutdownTimeout + 2*time.Second
	// restartTimeout bounds the wait for source teardown after Stop returns.
	restartTimeout = 30 * time.Second
)

// ErrNoAudioInput is returned when no audio input device is configured.
var ErrNoAudioInput = errors.New("no audio input configured")

// ErrAlreadyRunning is returned when the encoder is already running.
var ErrAlreadyRunning = errors.New("encoder already running")

// ErrNotRunning is returned when the encoder is not running.
var ErrNotRunning = errors.New("encoder not running")

// ErrStreamDisabled is returned when the stream is disabled.
var ErrStreamDisabled = errors.New("stream is disabled")

// ErrStreamNotFound is returned when the stream was not found.
var ErrStreamNotFound = errors.New("stream not found")

// ErrRecordingNotAvailable is returned when the recording manager is not initialized.
var ErrRecordingNotAvailable = errors.New("recording not available")

// Encoder is the audio capture and distribution engine.
type Encoder struct {
	config              *config.Config
	mp3Available        bool
	openDanteSource     func(context.Context, string) (source, error)
	openNativeCapture   func(context.Context, string) (audio.Source, error)
	abandonedOpen       chan struct{} // closed when an abandoned open and any source it returned have ended; source loop only
	streamRestartDelay  time.Duration
	inputStableDelay    time.Duration
	inputStartupTimeout time.Duration
	inputStallTimeout   time.Duration
	streamManager       *streaming.Manager
	recordingManager    *recording.Manager
	silenceDumpManager  *silencedump.Manager
	eventLogger         *eventlog.Logger
	sourceCancel        context.CancelFunc
	sourceStdout        io.Reader
	sourceRunID         uint64
	sourceLoopDone      chan struct{}
	stopDone            chan struct{}
	consumersStopped    chan struct{} // Closed once the current Stop has stopped streams and recorders.
	restartGate         chan struct{} // Serializes restarts; initialized under mu.
	lifecycleGeneration uint64        // Explicit Stop invalidates already pending restarts; protected by mu.
	operatorStopped     bool          // The last stop was an explicit Stop; protected by mu.
	recordingWanted     bool          // Recordings run: set by a successful start, cleared by an explicit Stop; protected by mu.
	recordingMu         sync.Mutex    // Serializes syncRecording.
	restarting          bool          // A background restart runs; protected by mu.
	restartAgain        bool          // Another background restart was requested meanwhile; protected by mu.
	restartAgainGen     uint64        // lifecycleGeneration of that request; protected by mu.
	state               types.EncoderState
	stopChan            chan struct{}
	// Never call a running stream, recording or dump manager while holding mu:
	// they evaluate consumerStartAllowed under their own locks.
	mu                  sync.RWMutex
	closeOnce           sync.Once
	closeErr            error
	lastError           string
	startTime           time.Time
	retryCount          int
	backoff             *util.Backoff
	streamStops         map[string]uint64                 // StopStream calls per stream ID; protected by mu
	inputLostAt         time.Time                         // start of the open outage; zero when no input_lost awaits its input_restored
	recorderEdits       sync.Map                          // recorder ID -> *sync.Mutex
	settingsEffectsMu   sync.Mutex                        // serializes ApplySettingsEffects
	audioMu             sync.Mutex                        // guards audioRunID, steadyAudioSince, lastAudioAt and audioEnded
	audioRunID          uint64                            // source run the audio times belong to
	steadyAudioSince    time.Time                         // start of audioRunID's PCM without pauses over inputAudioGap
	lastAudioAt         time.Time                         // latest PCM of audioRunID
	audioEnded          bool                              // audioRunID's distributor has stopped reading
	audioLevels         atomic.Pointer[audio.AudioLevels] // published lock-free; see AudioLevels
	waveform            audio.Waveform                    // last 10 seconds of audio; outages show as gaps
	silenceDetect       *audio.SilenceDetector
	imbalanceDetect     *audio.ImbalanceDetector
	alertOrchestrator   *notify.AlertOrchestrator
	peakHolder          *audio.PeakHolder
	secretExpiryChecker *notify.SecretExpiryChecker
}

// source provides S16LE stereo PCM and waits for input shutdown.
type source = audio.Source

// New creates an Encoder with the given configuration and event log.
func New(cfg *config.Config, mp3Available bool, eventLogPath string) (*Encoder, error) {
	graphCfg := cfg.GraphConfig()
	snap := cfg.Snapshot()
	logger, err := eventlog.NewLogger(eventLogPath)
	if err != nil {
		return nil, fmt.Errorf("create event logger at %s: %w", eventLogPath, err)
	}
	// A missed input_restored is better than refusing to start the encoder.
	lostAt, err := logger.InputLostAt()
	if err != nil {
		slog.Warn("could not restore an open input outage from the event log", "path", eventLogPath, "error", err)
	}

	webhookCh := &notify.WebhookChannel{}
	emailCh := &notify.EmailChannel{}
	zabbixCh := &notify.ZabbixChannel{}
	dispatcher := notify.NewDispatcher(webhookCh, emailCh, zabbixCh)
	orchestrator := notify.NewAlertOrchestrator(cfg, dispatcher)

	dumpManager := silencedump.NewManager(
		mp3Available,
		snap.WebPort,
		snap.SilenceDumpEnabled,
		snap.SilenceDumpRetentionDays,
		orchestrator.OnDumpReady,
	)

	orchestrator.SetEventLogger(logger)

	streamMgr := streaming.NewManager()

	e := &Encoder{
		config:            cfg,
		mp3Available:      mp3Available,
		openNativeCapture: audio.OpenCapture,
		openDanteSource: func(ctx context.Context, input string) (source, error) {
			return dante.Open(ctx, input)
		},
		streamRestartDelay:  types.StreamRestartDelay,
		inputStableDelay:    types.StableThreshold,
		inputStartupTimeout: inputStartupTimeout,
		inputStallTimeout:   inputStallTimeout,
		streamManager:       streamMgr,
		silenceDumpManager:  dumpManager,
		eventLogger:         logger,
		inputLostAt:         lostAt,
		state:               types.StateStopped,
		backoff:             util.NewBackoff(types.InitialRetryDelay, types.SourceMaxRetryDelay),
		silenceDetect:       audio.NewSilenceDetector(),
		imbalanceDetect:     audio.NewImbalanceDetector(),
		alertOrchestrator:   orchestrator,
		peakHolder:          audio.NewPeakHolder(),
		secretExpiryChecker: notify.NewSecretExpiryChecker(&graphCfg),
	}

	streamMgr.SetEventCallback(e.onStreamEvent, e.getStreamName)

	return e, nil
}

func (e *Encoder) onStreamEvent(
	streamID, streamName, mode, eventType, message, errMsg string,
	retryCount int,
) {
	if e.eventLogger == nil {
		return
	}

	if err := e.eventLogger.LogStream(
		eventlog.EventType(eventType), streamID, streamName, mode, message, errMsg,
		retryCount,
	); err != nil {
		slog.Warn("failed to log stream event", "error", err)
	}
}

func (e *Encoder) getStreamName(streamID string) string {
	stream := e.config.Stream(streamID)
	if stream == nil {
		return ""
	}
	return stream.Endpoint()
}

// EventLogPath returns the path to the event log file.
func (e *Encoder) EventLogPath() string {
	if e.eventLogger == nil {
		return ""
	}
	return e.eventLogger.Path()
}

// EventSeq returns the event log's change counter, which increments on every
// logged event and is zero when no logger is configured. Live views compare
// successive values to detect new events without refetching on every status tick.
func (e *Encoder) EventSeq() uint64 {
	if e.eventLogger == nil {
		return 0
	}
	return e.eventLogger.Seq()
}

// InitRecording prepares the recording manager for use.
func (e *Encoder) InitRecording() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	snap := e.config.Snapshot()

	mgr, err := recording.NewManager(
		recording.DefaultSpoolDir(),
		snap.RecordingMaxDurationMinutes,
		e.eventLogger,
	)
	if err != nil {
		return fmt.Errorf("create recording manager: %w", err)
	}

	mgr.SetUploadsOverdueCallback(func(state recording.UploadsOverdue) {
		data := notify.UploadsOverdueData(state)
		e.alertOrchestrator.HandleUploadsOverdue(&data)
	})
	mgr.SetStorageChangeCallback(e.alertOrchestrator.HandleRecordingStorage)

	for i := range snap.Recorders {
		if err := mgr.AddRecorder(&snap.Recorders[i]); err != nil {
			slog.Warn("failed to add recorder", "id", snap.Recorders[i].ID, "error", err)
		}
	}
	// Deliver recordings from now on, whether or not the input is ready.
	mgr.StartUploads()

	e.recordingManager = mgr
	return nil
}

// RecordingAvailable reports whether the recording manager is initialized.
func (e *Encoder) RecordingAvailable() bool {
	return e.recordingManager != nil
}

// RecorderStatuses returns status for all configured recorders.
func (e *Encoder) RecorderStatuses() map[string]types.ProcessStatus {
	if e.recordingManager == nil {
		return map[string]types.ProcessStatus{}
	}
	return e.recordingManager.Statuses()
}

// UploadBacklog counts recordings that are not delivered to S3 yet.
func (e *Encoder) UploadBacklog() recording.UploadBacklog {
	if e.recordingManager == nil {
		return recording.UploadBacklog{}
	}
	return e.recordingManager.UploadBacklog()
}

// RecordingStorageStatuses returns cached disk observations, without filesystem I/O.
func (e *Encoder) RecordingStorageStatuses() []types.RecordingStorageStatus {
	if e.recordingManager == nil {
		return nil
	}
	return e.recordingManager.StorageStatuses()
}

// State returns the current encoder state.
func (e *Encoder) State() types.EncoderState {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state
}

// Stream returns the stream configuration for the given ID.
func (e *Encoder) Stream(streamID string) *types.Stream {
	return e.config.Stream(streamID)
}

// MP3Available reports whether libmp3lame was available at startup.
func (e *Encoder) MP3Available() bool {
	return e.mp3Available
}

// IsRunning reports whether the encoder is in running state.
func (e *Encoder) IsRunning() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state == types.StateRunning
}

// silentAudioLevels is reported before live metering is available.
// -60 dB is the meter floor.
var silentAudioLevels = audio.AudioLevels{Left: -60, Right: -60, PeakLeft: -60, PeakRight: -60}

// AudioLevels returns the most recently published audio levels.
//
// Reads use an atomic pointer so the UI cannot block distributor writes. A nil
// pointer reads as silence.
func (e *Encoder) AudioLevels() audio.AudioLevels {
	if levels := e.audioLevels.Load(); levels != nil {
		return *levels
	}
	return silentAudioLevels
}

// Waveform returns the sequence number after the newest waveform point and
// the points from sequence number from on; see audio.Waveform.Read.
func (e *Encoder) Waveform(from int) (end int, points []byte) {
	return e.waveform.Read(from)
}

// Status returns the current encoder status.
func (e *Encoder) Status() types.EncoderStatus {
	e.mu.RLock()
	defer e.mu.RUnlock()
	lastAudio, ended := e.runAudioAt(e.sourceRunID)
	audioFresh := !lastAudio.IsZero() && !ended && time.Since(lastAudio) <= inputAudioGap
	running := e.state == types.StateRunning

	input := types.InputOff
	switch {
	case running && audioFresh && e.inputLostAt.IsZero():
		input = types.InputReady
	// Recovered audio keeps the outage open until it has been steady long enough.
	case running && audioFresh:
		input = types.InputWaiting
	case !e.inputLostAt.IsZero() || e.lastError != "" || (e.retryCount > 0 && e.state != types.StateStopped):
		input = types.InputLost
	case running && lastAudio.IsZero():
		input = types.InputWaiting
	case running:
		input = types.InputLost
	}

	var uptime string
	var uptimeSeconds int64
	if e.state == types.StateRunning {
		d := time.Since(e.startTime).Truncate(time.Second)
		uptime = d.String()
		uptimeSeconds = int64(d.Seconds())
	}

	return types.EncoderStatus{
		State:            e.state,
		Uptime:           uptime,
		UptimeSeconds:    uptimeSeconds,
		LastError:        e.lastError,
		SourceRetryCount: e.retryCount,
		Input:            input,
	}
}

// StreamStatuses returns status for all configured streams.
func (e *Encoder) StreamStatuses(streams []types.Stream) map[string]types.ProcessStatus {
	processStatuses := e.streamManager.Statuses()

	result := make(map[string]types.ProcessStatus, len(streams))
	for i := range streams {
		stream := &streams[i]
		status, exists := processStatuses[stream.ID]
		switch {
		case exists:
			if !stream.Enabled {
				status.State = types.ProcessDisabled
			}
			result[stream.ID] = status
		case !stream.Enabled:
			result[stream.ID] = types.ProcessStatus{State: types.ProcessDisabled}
		default:
			result[stream.ID] = types.ProcessStatus{State: types.ProcessStopped}
		}
	}
	return result
}

// Start starts recording and launches capture. Enabled streams start once capture opens.
func (e *Encoder) Start() error {
	return errors.Join(e.start(nil), e.syncRecording())
}

func (e *Encoder) start(expectedGeneration *uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if expectedGeneration != nil && e.lifecycleGeneration != *expectedGeneration {
		return nil // Superseded by an explicit Stop.
	}
	if expectedGeneration == nil {
		e.operatorStopped = false
	}
	if e.config.AudioInput() == "" {
		return ErrNoAudioInput
	}

	if e.state == types.StateRunning || e.state == types.StateStarting || e.state == types.StateStopping {
		return ErrAlreadyRunning
	}

	e.operatorStopped = false
	e.recordingWanted = true
	e.state = types.StateStarting
	e.stopChan = make(chan struct{})
	e.sourceLoopDone = make(chan struct{})
	e.retryCount = 0
	e.backoff.Reset()
	// inputLostAt deliberately survives Stop/Start, including the Restart after
	// an audio input change: the outage stays open until an input is confirmed,
	// so it raises no second input_lost and the next input_restored closes it.
	// New also restores an open outage from the event log after a process restart.
	e.silenceDetect.Reset()
	e.imbalanceDetect.Reset()
	e.alertOrchestrator.Reset()
	e.peakHolder.Reset()

	go e.runSourceLoop(e.stopChan, e.sourceLoopDone)

	return nil
}

// Stop shuts down capture, streams and recordings.
func (e *Encoder) Stop() error {
	return e.stop(nil)
}

// syncRecording makes the recording manager follow recordingWanted, so
// recordings run from a successful start until an explicit Stop, across
// restarts and input changes (R1). It reads the wish under recordingMu, so the
// last call applies the latest one.
func (e *Encoder) syncRecording() error {
	if e.recordingManager == nil {
		return nil
	}
	e.recordingMu.Lock()
	e.mu.RLock()
	wanted := e.recordingWanted
	e.mu.RUnlock()
	if wanted {
		defer e.recordingMu.Unlock()
		return e.recordingManager.Start()
	}
	// The wait for finalization holds no lock, so a later Start is not held up.
	wait := e.recordingManager.BeginStop()
	e.recordingMu.Unlock()
	return wait()
}

// stop ends the source and streams. An explicit Stop (nil expectedGeneration)
// also ends recordings, alongside them: finalizing a recording does not wait
// for the source or streams to go.
func (e *Encoder) stop(expectedGeneration *uint64) (err error) {
	e.mu.Lock()
	if expectedGeneration == nil {
		e.lifecycleGeneration++
		e.operatorStopped, e.recordingWanted = true, false
		// Started after the wish is set; it reads the wish once e.mu is released.
		recordingsStopped := make(chan error, 1)
		go func() { recordingsStopped <- e.syncRecording() }()
		defer func() { err = errors.Join(err, <-recordingsStopped) }()
	} else if e.lifecycleGeneration != *expectedGeneration {
		e.mu.Unlock()
		return nil
	}

	if e.state == types.StateStopped {
		e.mu.Unlock()
		return nil
	}
	if e.state == types.StateStopping {
		// Like the first Stop, wait for streams before timing the source.
		consumers, done := e.consumersStopped, e.stopDone
		e.mu.Unlock()
		<-consumers
		return waitForSourceStop(done)
	}

	e.state = types.StateStopping
	e.stopDone = make(chan struct{})
	e.consumersStopped = make(chan struct{})
	stopped, consumersStopped := e.stopDone, e.consumersStopped

	if e.stopChan != nil {
		close(e.stopChan)
	}

	sourceCancel := e.sourceCancel
	loopDone := e.sourceLoopDone
	e.mu.Unlock()

	// Cancellation closes the input.
	if sourceCancel != nil {
		sourceCancel()
	}
	e.streamManager.StopAll()
	close(consumersStopped)

	// A timed-out Stop must keep Start out until the old loop and cleanup finish.
	go func() {
		if loopDone != nil {
			<-loopDone
		}
		e.resetDetection()
		e.mu.Lock()
		e.state = types.StateStopped
		e.mu.Unlock()
		close(stopped)
	}()

	return waitForSourceStop(stopped)
}

func waitForSourceStop(stopped <-chan struct{}) error {
	select {
	case <-stopped:
		slog.Info("source capture stopped gracefully")
		return nil
	case <-time.After(sourceShutdownTimeout):
		slog.Warn("source capture did not stop in time")
		return errors.New("source shutdown timeout")
	}
}

// resetDetection clears detector, notification, dump, and alert-log state.
func (e *Encoder) resetDetection() {
	e.silenceDetect.Reset()
	e.imbalanceDetect.Reset()
	e.alertOrchestrator.Reset()

	if e.silenceDumpManager != nil {
		e.silenceDumpManager.Stop()
	}

	e.alertOrchestrator.DrainLogs()
}

// Restart stops and restarts the encoder. It waits for the old source to
// finish its teardown, up to restartTimeout after Stop returns, and publishes
// a failure in the status shown on the dashboard.
func (e *Encoder) Restart() error {
	e.mu.RLock()
	generation := e.lifecycleGeneration
	e.mu.RUnlock()
	return e.restart(generation)
}

// RestartInBackground restarts the encoder without waiting, unless an explicit
// Stop left it stopped; one stopped by a failed start or restart starts again.
// An explicit Stop after this call supersedes the restart. Requests made while
// a restart runs collapse into one more restart, which picks up the newest
// settings.
func (e *Encoder) RestartInBackground() {
	e.mu.Lock()
	defer e.mu.Unlock()
	failedStop := e.state == types.StateStopped && !e.operatorStopped
	if e.state != types.StateRunning && e.state != types.StateStarting && !failedStop {
		return
	}
	if e.restarting {
		e.restartAgain, e.restartAgainGen = true, e.lifecycleGeneration
		return
	}
	e.restarting = true
	go e.restartUntilSettled(e.lifecycleGeneration)
}

func (e *Encoder) restartUntilSettled(generation uint64) {
	for {
		if err := e.restart(generation); err != nil {
			slog.Error("failed to restart encoder", "error", err)
		}
		e.mu.Lock()
		if !e.restartAgain {
			e.restarting = false
			e.mu.Unlock()
			return
		}
		generation, e.restartAgain = e.restartAgainGen, false
		e.mu.Unlock()
	}
}

func (e *Encoder) restart(generation uint64) (err error) {
	e.mu.Lock()
	if e.restartGate == nil {
		e.restartGate = make(chan struct{}, 1)
	}
	gate := e.restartGate
	e.mu.Unlock()
	// Unbounded: a restart ahead of this one may wait long for consumers to
	// stop, and this one must not report a failure that is not its own. A
	// channel, unlike sync.Mutex, blocks durably under synctest.
	gate <- struct{}{}
	defer func() { <-gate }()
	defer func() {
		if err != nil {
			e.mu.Lock()
			if e.lifecycleGeneration == generation {
				e.lastError = fmt.Sprintf("audio input restart failed: %v", err)
			}
			e.mu.Unlock()
		}
	}()

	// Not bounded either: stopping streams and the source can take long, and
	// giving up would leave the encoder stopped for good. Say so if it takes
	// that long.
	const stallMessage = "audio input restart is still waiting for the previous input and streams to stop"
	finished := false // protected by e.mu
	stalled := time.AfterFunc(restartTimeout, func() {
		e.mu.Lock()
		if !finished && e.lifecycleGeneration == generation {
			e.lastError = stallMessage
		}
		e.mu.Unlock()
	})
	// Runs before the failure defer above, so a failure still replaces it.
	defer func() {
		stalled.Stop()
		e.mu.Lock()
		finished = true
		if e.lastError == stallMessage {
			e.lastError = ""
		}
		e.mu.Unlock()
	}()
	if stopErr := e.stop(&generation); stopErr != nil {
		slog.Warn("stop reported an error before restart", "error", stopErr)
	}
	e.mu.RLock()
	done := e.stopDone
	e.mu.RUnlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(restartTimeout):
			return fmt.Errorf("source teardown did not finish within %s", restartTimeout)
		}
	}
	// A Start from the tray may already have brought the encoder up.
	if err := e.start(&generation); !errors.Is(err, ErrAlreadyRunning) {
		return errors.Join(err, e.syncRecording())
	}
	return nil
}

// Close releases process-lifetime resources. Callers should stop the encoder first.
func (e *Encoder) Close() error {
	e.closeOnce.Do(func() {
		// Uploads may still log or alert while they stop.
		if e.recordingManager != nil {
			e.recordingManager.Close()
		}
		if e.alertOrchestrator != nil {
			e.alertOrchestrator.Close()
		}
		if e.eventLogger != nil {
			e.closeErr = e.eventLogger.Close()
		}
	})
	return e.closeErr
}

// StartStream initiates a streaming process.
func (e *Encoder) StartStream(streamID string) error {
	return e.startStream(streamID, 0)
}

// RestartStream restarts a stream only if its current source run remains active.
// While the input is being reopened it only stops the stream, so the old
// process cannot outlive the edit; the next source run starts it again.
func (e *Encoder) RestartStream(streamID string) {
	if state := e.State(); state != types.StateRunning && state != types.StateStarting {
		return
	}

	e.StopStream(streamID)

	// Bind the restart to the run after the stop: a run published before it
	// skipped the stream while the old process still ran.
	e.mu.RLock()
	runID := e.sourceRunID
	stopChan := e.stopChan
	e.mu.RUnlock()

	go func() {
		select {
		case <-time.After(types.StreamRestartDelay):
		case <-stopChan:
			return
		}
		err := e.startStream(streamID, runID)
		// A save that disables a stream comes through here too.
		if err != nil && !errors.Is(err, ErrNotRunning) && !errors.Is(err, ErrStreamDisabled) {
			slog.Warn("failed to restart stream", "stream_id", streamID, "error", err)
		}
	}()
}

// ApplySettingsEffects synchronizes runtime services with saved settings.
// Detectors are not reset: they read their settings every metering window, and
// a reset would open a second incident without ending the one in progress.
func (e *Encoder) ApplySettingsEffects() {
	// Each step reads config, then applies it; overlapping saves must not
	// leave an older read applied last.
	e.settingsEffectsMu.Lock()
	defer e.settingsEffectsMu.Unlock()
	e.UpdateSilenceDumpConfig()
	e.UpdateRecordingMaxDuration()
	e.InvalidateGraphSecretExpiryCache()
}

// startStream uses runID zero for manual starts and otherwise requires that run.
func (e *Encoder) startStream(streamID string, runID uint64) error {
	e.mu.RLock()
	stopChan := e.stopChan
	stops := e.streamStops[streamID]
	e.mu.RUnlock()
	if !e.consumerStartAllowed(runID, stopChan) {
		return ErrNotRunning
	}

	stream := e.config.Stream(streamID)
	if stream == nil {
		return ErrStreamNotFound
	}
	if !stream.Enabled {
		return ErrStreamDisabled
	}

	// A later stop may mean we read old stream settings.
	started, err := e.streamManager.StartIfActive(stream, func() bool {
		e.mu.RLock()
		same := e.streamStops[streamID] == stops
		e.mu.RUnlock()
		return same && e.consumerStartAllowed(runID, stopChan)
	})
	if started != nil {
		go e.streamManager.MonitorAndRetry(streamID, started, e, stopChan)
	}
	if err != nil {
		return fmt.Errorf("failed to start stream: %w", err)
	}

	return nil
}

// StopStream terminates the stream with the given ID.
func (e *Encoder) StopStream(streamID string) {
	e.mu.Lock()
	if e.streamStops == nil {
		e.streamStops = make(map[string]uint64)
	}
	e.streamStops[streamID]++
	e.mu.Unlock()
	e.streamManager.Stop(streamID)
}

// GraphSecretExpiry returns the current Graph API client secret expiry info.
func (e *Encoder) GraphSecretExpiry() types.SecretExpiryInfo {
	if e.secretExpiryChecker == nil {
		return types.SecretExpiryInfo{}
	}
	return e.secretExpiryChecker.Info()
}

// InvalidateGraphSecretExpiryCache clears the cached secret expiry info.
func (e *Encoder) InvalidateGraphSecretExpiryCache() {
	if e.secretExpiryChecker != nil {
		graphCfg := e.config.GraphConfig()
		e.secretExpiryChecker.UpdateConfig(&graphCfg)
	}
}

// UpdateRecordingMaxDuration applies the current max duration setting to the recording manager.
func (e *Encoder) UpdateRecordingMaxDuration() {
	if e.recordingManager == nil {
		return
	}
	snap := e.config.Snapshot()
	e.recordingManager.SetMaxDurationMinutes(snap.RecordingMaxDurationMinutes)
}

// UpdateSilenceDumpConfig applies the current silence dump configuration.
func (e *Encoder) UpdateSilenceDumpConfig() {
	if e.silenceDumpManager != nil {
		snap := e.config.Snapshot()
		e.silenceDumpManager.SetEnabled(snap.SilenceDumpEnabled)
		e.silenceDumpManager.SetRetentionDays(snap.SilenceDumpRetentionDays)
	}
}

// isStopping reports whether shutdown has begun. The caller must hold e.mu.
func (e *Encoder) isStopping() bool {
	return e.state == types.StateStopping || e.state == types.StateStopped
}

// runSourceLoop keeps the audio source running for as long as the encoder runs.
// It never gives up: a missing input is reopened with capped backoff, so the
// encoder resumes by itself when the input returns. Streams and recorders keep
// running meanwhile and resume when audio flows again.
func (e *Encoder) runSourceLoop(stopChan <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		e.mu.Lock()
		if e.isStopping() {
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()

		err := e.runSource()

		e.mu.Lock()
		if e.isStopping() {
			e.mu.Unlock()
			return
		}

		errMsg := "audio capture stopped"
		if err != nil {
			errMsg = err.Error()
		}
		e.lastError = errMsg
		e.retryCount++
		e.state = types.StateStarting
		attempt := e.retryCount
		retryDelay := e.backoff.Next()
		e.mu.Unlock()

		slog.Warn("audio input failed, reopening", "error", errMsg, "delay", retryDelay, "attempt", attempt)
		e.noteInputLost(errMsg)

		select {
		case <-stopChan:
			return
		case <-time.After(retryDelay):
		}
	}
}

// runSource starts the configured audio source and blocks until it exits.
func (e *Encoder) runSource() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Register first so Stop can cancel discovery and flow setup.
	if !e.reserveSource(cancel) {
		return context.Canceled
	}
	defer e.finishSource()

	src, err := e.openSource(ctx, e.config.Snapshot().AudioInput)
	if err != nil {
		return err
	}
	runID, stopChan, published := e.publishSource(src)
	if !published {
		cancel()
		return src.Wait()
	}

	e.resetAudioLevels()
	distributorDone := make(chan struct{})
	go func() {
		defer close(distributorDone)
		e.runDistributor(runID)
	}()
	go e.startEnabledStreamsAfterDelay(runID, stopChan, e.streamRestartDelay)

	err = e.superviseSource(runID, src, cancel)
	cancel()
	<-distributorDone
	return err
}

// superviseSource waits for src to exit. Meanwhile it confirms the input once
// it has delivered steady audio for the stable delay, and ends a run that
// delivers no audio (within the startup timeout) or stops delivering it (for
// the stall timeout), so it is reopened like a failed capture. Running here,
// in the source loop's goroutine, keeps every input_restored ordered before
// the input_lost of a later failure.
//
// After a timeout it waits for src to exit, which cancellation brings about.
func (e *Encoder) superviseSource(runID uint64, src source, cancel context.CancelFunc) error {
	exited := make(chan error, 1)
	go func() { exited <- src.Wait() }()

	ticker := time.NewTicker(inputCheckInterval)
	defer ticker.Stop()
	startedAt := time.Now()
	confirmed := false

	for {
		select {
		case err := <-exited:
			return err
		case <-ticker.C:
		}

		now := time.Now()
		steadySince, lastAudio := e.audioTimes(runID)
		var stallErr error
		switch {
		case lastAudio.IsZero() && now.Sub(startedAt) >= e.inputStartupTimeout:
			stallErr = fmt.Errorf("no audio from input within %s", e.inputStartupTimeout)
		case !lastAudio.IsZero() && now.Sub(lastAudio) >= e.inputStallTimeout:
			stallErr = fmt.Errorf("no audio from input for %s", e.inputStallTimeout)
		}
		if stallErr != nil {
			// Alert now: a source stuck in a driver call may never exit.
			e.noteInputLost(stallErr.Error())
			cancel()
			// The exit error often names the device problem.
			if err := <-exited; err != nil {
				slog.Warn("stalled audio capture exited", "error", err)
			}
			return stallErr
		}
		// Confirm once the steady audio received spans inputStableDelay.
		if !confirmed && !lastAudio.IsZero() && lastAudio.Sub(steadySince) >= e.inputStableDelay {
			confirmed = true
			e.confirmInput(runID, steadySince)
		}
	}
}

// noteInputLost starts an outage and sends its one input_lost alert, unless
// one is already open or the encoder is stopping.
func (e *Encoder) noteInputLost(errMsg string) {
	e.mu.Lock()
	newlyLost := e.inputLostAt.IsZero() && !e.isStopping()
	if newlyLost {
		e.inputLostAt = time.Now()
	}
	e.mu.Unlock()
	if newlyLost {
		e.alertOrchestrator.HandleInputLost(notify.InputData{Input: e.config.AudioInput(), Error: errMsg})
	}
}

// openSource opens Dante or in-process platform capture.
func (e *Encoder) openSource(ctx context.Context, audioInput string) (source, error) {
	if dante.IsInput(audioInput) {
		slog.Info("starting native Dante audio capture", "input", audioInput)
		return e.openDanteSource(ctx, audioInput)
	}
	slog.Info("starting native audio capture", "input", audioInput)
	return e.openNative(ctx, audioInput)
}

// openNative bounds Open by the startup timeout, also when Open ignores ctx,
// and refuses another open until an abandoned one and any source it returned
// have ended, so calls do not pile up on a hung device.
func (e *Encoder) openNative(ctx context.Context, audioInput string) (_ source, err error) {
	if e.abandonedOpen != nil {
		select {
		case <-e.abandonedOpen:
			e.abandonedOpen = nil
		default:
			return nil, errors.New("audio input is still opening from an earlier attempt")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		if err != nil {
			cancel() // On success the source keeps ctx until the run ends.
		}
	}()
	type opened struct {
		src audio.Source
		err error
	}
	result := make(chan opened, 1)
	go func() {
		src, err := e.openNativeCapture(ctx, audioInput)
		result <- opened{src, err}
	}()
	timer := time.NewTimer(e.inputStartupTimeout)
	defer timer.Stop()
	select {
	case r := <-result:
		if r.err != nil {
			return nil, r.err // not a typed nil in the interface
		}
		return r.src, nil
	case <-timer.C:
		err = fmt.Errorf("audio input did not open within %s", e.inputStartupTimeout)
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	abandoned := make(chan struct{})
	e.abandonedOpen = abandoned
	go func() {
		defer close(abandoned)
		if r := <-result; r.err == nil && r.src != nil {
			_ = r.src.Wait()
		}
	}()
	return nil, err
}

// reserveSource makes setup cancellable unless shutdown has begun.
func (e *Encoder) reserveSource(cancel context.CancelFunc) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isStopping() {
		return false
	}
	e.sourceCancel = cancel
	return true
}

func (e *Encoder) finishSource() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sourceCancel = nil
	e.sourceStdout = nil
}

// publishSource installs src unless shutdown has begun.
func (e *Encoder) publishSource(src io.Reader) (runID uint64, stopChan <-chan struct{}, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isStopping() {
		return 0, nil, false
	}
	e.sourceRunID++
	e.sourceStdout = src
	e.state = types.StateRunning
	e.startTime = time.Now()
	return e.sourceRunID, e.stopChan, true
}

func (e *Encoder) startEnabledStreamsAfterDelay(runID uint64, stopChan <-chan struct{}, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		e.startEnabledStreams(runID)
	case <-stopChan:
	}
}

// confirmInput clears the retry state of a source run that delivers audio
// steadily and reports the end of an input loss.
func (e *Encoder) confirmInput(runID uint64, audioSince time.Time) {
	e.mu.Lock()
	if e.sourceRunID != runID || e.state != types.StateRunning {
		e.mu.Unlock()
		return
	}
	e.retryCount = 0
	e.backoff.Reset()
	e.lastError = ""
	lostAt := e.inputLostAt
	e.inputLostAt = time.Time{}
	e.mu.Unlock()

	if lostAt.IsZero() {
		return
	}
	// A restored lostAt is wall-clock time, which can jump before NTP syncs.
	unavailable := max(audioSince.Sub(lostAt), 0)
	slog.Info("audio input restored", "unavailable", unavailable.Round(time.Second))
	e.alertOrchestrator.HandleInputRestored(notify.InputData{
		Input:      e.config.AudioInput(),
		DurationMs: unavailable.Milliseconds(),
	})
}

// noteAudio records that the distributor of runID received PCM.
func (e *Encoder) noteAudio(runID uint64) {
	now := time.Now()
	e.audioMu.Lock()
	defer e.audioMu.Unlock()
	if e.audioRunID != runID || now.Sub(e.lastAudioAt) > inputAudioGap {
		e.audioRunID = runID
		e.steadyAudioSince = now
		e.audioEnded = false
	}
	e.lastAudioAt = now
}

// endAudio marks runID's PCM as ended once its distributor stops reading, so
// readiness drops with the last PCM instead of after source teardown. The
// audio times stay, so supervision can still tell a teardown from a stall.
func (e *Encoder) endAudio(runID uint64) {
	e.audioMu.Lock()
	defer e.audioMu.Unlock()
	if e.audioRunID == runID {
		e.audioEnded = true
	}
}

// runAudioAt returns when runID last delivered PCM, zero before it did, and
// whether that PCM has ended.
func (e *Encoder) runAudioAt(runID uint64) (last time.Time, ended bool) {
	e.audioMu.Lock()
	defer e.audioMu.Unlock()
	if e.audioRunID != runID {
		return time.Time{}, false
	}
	return e.lastAudioAt, e.audioEnded
}

// audioTimes returns since when runID has delivered PCM without long pauses
// and when it last did; zero times mean no PCM yet.
func (e *Encoder) audioTimes(runID uint64) (steadySince, last time.Time) {
	e.audioMu.Lock()
	defer e.audioMu.Unlock()
	if e.audioRunID != runID {
		return time.Time{}, time.Time{}
	}
	return e.steadyAudioSince, e.lastAudioAt
}

func (e *Encoder) consumerStartAllowed(runID uint64, stopChan <-chan struct{}) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state == types.StateRunning && e.stopChan == stopChan &&
		(runID == 0 || (e.sourceRunID == runID && e.sourceStdout != nil))
}

func (e *Encoder) startEnabledStreams(runID uint64) {
	e.mu.RLock()
	stopChan := e.stopChan
	e.mu.RUnlock()
	active := func() bool { return e.consumerStartAllowed(runID, stopChan) }
	if !active() {
		return
	}

	if e.silenceDumpManager != nil {
		e.silenceDumpManager.StartIfActive(active)
	}

	streams := e.config.ConfiguredStreams()
	for i := range streams {
		// Also stops the loop from logging start failures for an ended run.
		if !active() {
			return
		}
		stream := &streams[i]
		if !stream.Enabled {
			slog.Info("skipping disabled stream", "stream_id", stream.ID)
			continue
		}
		if err := e.startStream(stream.ID, runID); err != nil {
			slog.Error("failed to start stream", "stream_id", stream.ID, "error", err)
		}
	}
}

// runDistributor reads PCM audio and fans it out to meters, alerts, streams, and recorders.
func (e *Encoder) runDistributor(runID uint64) {
	buf := make([]byte, distributorBufferSize)

	distributor := NewDistributor(DistributorConfig{
		SilenceDetect:      e.silenceDetect,
		ImbalanceDetect:    e.imbalanceDetect,
		AlertOrchestrator:  e.alertOrchestrator,
		SilenceDumpManager: e.silenceDumpManager,
		PeakHolder:         e.peakHolder,
		Config:             e.config,
		Callback:           e.updateAudioLevels,
	})

	// Publish silence from this goroutine so it wins after the last live level.
	defer e.resetAudioLevels()
	defer e.endAudio(runID)
	// Consumers get whole frames only. A pipe read can end inside one; its
	// start waits for the next read, and is dropped with this run's source.
	held := 0

	for {
		e.mu.RLock()
		state := e.state
		reader := e.sourceStdout
		stopChan := e.stopChan
		activeRun := e.sourceRunID == runID
		e.mu.RUnlock()

		if !activeRun || state != types.StateRunning || reader == nil {
			return
		}

		select {
		case <-stopChan:
			return
		default:
		}

		n, err := reader.Read(buf[held:])
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		e.noteAudio(runID)
		n += held
		held = n % (audio.Channels * 2)
		if n == held {
			continue // Not one whole frame yet; it stays at the start of buf.
		}
		chunk := buf[:n-held]

		distributor.ProcessSamples(chunk)
		e.waveform.Write(chunk)

		// Queue consumers share one immutable clone of the reused capture buffer.
		var shared []byte
		copyChunk := func() []byte {
			if shared == nil {
				shared = bytes.Clone(chunk)
			}
			return shared
		}
		e.streamManager.WriteAudioFanOutShared(copyChunk)

		// Recording fan-out stays non-blocking; recorders own their queues.
		if e.recordingManager != nil {
			e.recordingManager.WriteAudioShared(copyChunk)
		}
		copy(buf, buf[n-held:n])
	}
}

func (e *Encoder) updateAudioLevels(levels *audio.AudioLevels) {
	e.audioLevels.Store(levels)
}

func (e *Encoder) resetAudioLevels() {
	levels := silentAudioLevels
	e.audioLevels.Store(&levels)
}

// lockRecorder serializes the config change and runtime update of one
// recorder without holding up other recorders.
func (e *Encoder) lockRecorder(id string) (unlock func()) {
	mu, _ := e.recorderEdits.LoadOrStore(id, new(sync.Mutex))
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// AddRecorder creates a new recorder.
func (e *Encoder) AddRecorder(cfg *types.Recorder) error {
	if e.recordingManager == nil {
		return ErrRecordingNotAvailable
	}
	id, err := config.NewRecorderID()
	if err != nil {
		return err
	}
	cfg.ID = id
	// Taken before the save, so an edit of the new recorder reaches the manager
	// only after the recorder does.
	defer e.lockRecorder(id)()
	// A change in the file but not confirmed by storage is still a change.
	err = e.config.AddRecorder(cfg)
	if !config.Committed(err) {
		e.recorderEdits.Delete(id)
		return err
	}
	if addErr := e.recordingManager.AddRecorder(cfg); addErr != nil {
		return errors.Join(err, fmt.Errorf("%w: create recorder %s: %w", config.ErrSaveCommitted, id, addErr))
	}
	return err
}

// RemoveRecorder deletes a recorder.
func (e *Encoder) RemoveRecorder(id string) error {
	if e.recordingManager == nil {
		return ErrRecordingNotAvailable
	}
	defer e.lockRecorder(id)()
	// A deletion in the file but not confirmed by storage is still a deletion:
	// the recorder must stop, or it keeps recording with no way to reach it.
	err := e.config.RemoveRecorder(id)
	if !config.Committed(err) {
		return err
	}
	// Later edits of id fail on the config before they reach the manager, so
	// they need no lock; one waiting on this lock is harmless.
	e.recorderEdits.Delete(id)
	// Only fails for a recorder the runtime never had, which is the wanted state.
	if rmErr := e.recordingManager.RemoveRecorder(id); rmErr != nil {
		slog.Warn("error removing recorder from manager", "id", id, "error", rmErr)
	}
	return err
}

// UpdateRecorder saves a recorder edit like [config.Config.UpdateRecorder] and
// applies the saved recorder to the recording manager.
func (e *Encoder) UpdateRecorder(cfg *types.Recorder, clearS3Secret bool) error {
	if e.recordingManager == nil {
		return ErrRecordingNotAvailable
	}
	defer e.lockRecorder(cfg.ID)()
	err := e.config.UpdateRecorder(cfg, clearS3Secret)
	if !config.Committed(err) {
		return err
	}
	if updateErr := e.recordingManager.UpdateRecorder(cfg); updateErr != nil {
		return errors.Join(err, fmt.Errorf("%w: update recorder %s: %w", config.ErrSaveCommitted, cfg.ID, updateErr))
	}
	return err
}

// StartRecorder initiates a recorder.
func (e *Encoder) StartRecorder(id string) error {
	if e.recordingManager == nil {
		return ErrRecordingNotAvailable
	}
	return e.recordingManager.StartRecorder(id)
}

// StopRecorder terminates a recorder.
func (e *Encoder) StopRecorder(id string) error {
	if e.recordingManager == nil {
		return ErrRecordingNotAvailable
	}
	return e.recordingManager.StopRecorder(id)
}
