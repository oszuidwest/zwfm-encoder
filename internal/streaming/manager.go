package streaming

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// errStoppedByUser indicates the stream was intentionally stopped.
var errStoppedByUser = errors.New("stopped by user")

// audioBufferSize holds at least 500 ms of audio per stream in chunks of 10 ms or more.
const audioBufferSize = 50

// encoderStdoutBufferSize is three full SRT messages of whole TS packets, so
// reads of the in-process encoder's packet-aligned io.Pipe writes never end
// inside a packet.
const encoderStdoutBufferSize = 3 * srtfanout.PayloadSize

// idlePeriodBytes is a minute of audio. A listener without clients encodes the
// first second of it, or a broken encoder would stay unnoticed.
const idlePeriodBytes = 60 * audio.BytesPerSecond

// Variables so lifecycle tests can shorten escalation without changing production defaults.
var (
	encoderRunSignalTimeout = 5 * time.Second
	encoderRunKillTimeout   = 2 * time.Second
)

// StreamContext provides encoder state for monitoring and retry decisions.
type StreamContext interface {
	// Stream returns the stream configuration, or nil if removed.
	Stream(streamID string) *types.Stream
	// IsRunning reports whether the encoder is in running state.
	IsRunning() bool
}

// EventCallback handles stream event notifications.
type EventCallback func(
	streamID, streamName, mode string, event string, message string,
	err string, retryCount int,
)

// StartEncoderFunc starts a stream encoder with readable stdout and a lifetime bounded by ctx.
type StartEncoderFunc func(ctx context.Context, stream *types.Stream) (proc.Process, error)

// Manager orchestrates multiple streams.
type Manager struct {
	startEncoder StartEncoderFunc
	streams      map[string]*Stream
	mu           sync.RWMutex // Protects streams map
	onEvent      EventCallback
}

// Stream represents a managed SRT stream to a server.
type Stream struct {
	cancel     context.CancelCauseFunc // Stop owns cancellation, including a not-yet-published process.
	result     proc.Process
	state      types.ProcessState
	name       string           // launch-time name, for events after the stream left the config
	mode       types.StreamMode // snapshot of the launch-time mode, already defaulted via ModeOrDefault
	lastError  string
	startTime  time.Time
	stable     bool // set with stream_stable
	retryCount int
	backoff    *util.Backoff
	audioCh    chan []byte
	closeOnce  sync.Once
	writerWg   sync.WaitGroup
	inFlight   sync.WaitGroup // events on their way to the event log; Stop logs after them
	audioDrops atomic.Int64

	fanout         *srtfanout.Server
	encoderMu      sync.RWMutex
	encoder        *encoderRun
	encoderLastErr string
}

type encoderRun struct {
	result     proc.Process
	audioCh    chan []byte
	closeOnce  sync.Once
	wg         sync.WaitGroup
	stdoutDone chan struct{}
	startedAt  time.Time

	// Guarded by Stream.encoderMu.
	heard int // captured bytes modulo idlePeriodBytes
	fed   int // queued bytes modulo pcmts.OpusPESBytes, including dropped chunks
}

// closeAudioCh safely closes the audio channel exactly once.
// Nil-safe: placeholder entries have no audioCh.
func (s *Stream) closeAudioCh() {
	if s.audioCh == nil {
		return
	}
	s.closeOnce.Do(func() {
		close(s.audioCh)
	})
}

func (r *encoderRun) closeAudioCh() {
	if r == nil || r.audioCh == nil {
		return
	}
	r.closeOnce.Do(func() {
		close(r.audioCh)
	})
}

// NewManager creates a Manager that encodes in process.
func NewManager() *Manager {
	return NewManagerWith(func(ctx context.Context, stream *types.Stream) (proc.Process, error) {
		return proc.AsProcess(pcmts.StartEncoder(ctx, nil, stream.Codec, stream.Bitrate))
	})
}

// NewManagerWith creates a Manager that calls start for each encoder run.
func NewManagerWith(start StartEncoderFunc) *Manager {
	return &Manager{startEncoder: start, streams: make(map[string]*Stream)}
}

// SetEventCallback configures the event handler.
func (m *Manager) SetEventCallback(cb EventCallback) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onEvent = cb
}

func (m *Manager) emitEvent(streamID string, stream *Stream, event, message, errMsg string, retryCount int) {
	m.mu.RLock()
	cb := m.onEvent
	m.mu.RUnlock()
	if cb != nil {
		cb(streamID, stream.name, string(stream.mode), event, message, errMsg, retryCount)
	}
}

func (m *Manager) emitStarted(streamID string, stream *Stream) {
	prefix := "Connecting to "
	if stream.mode == types.StreamModeListener {
		prefix = "Listening on "
	}
	m.emitEvent(streamID, stream, "stream_started", prefix+stream.name, "", 0)
}

// maybeEmitStable emits stream_stable only for the same running, unfailed stream instance.
// Pointer identity protects fast restarts that reuse the stream ID.
func (m *Manager) maybeEmitStable(id string, started *Stream, failed context.Context) {
	m.mu.Lock()
	stable := m.streams[id] == started && started.state == types.ProcessRunning && failed.Err() == nil
	started.stable = stable
	if stable {
		started.inFlight.Add(1)
		defer started.inFlight.Done()
	}
	m.mu.Unlock()
	if stable {
		m.emitEvent(id, started, "stream_stable", "Stream connected and stable", "", 0)
	}
}

// runWriter is the per-stream goroutine that drains audioCh into the encoder's stdin.
func (m *Manager) runWriter(streamID string, s *Stream) {
	defer s.writerWg.Done()

	for data := range s.audioCh {
		_, err := s.result.WriteStdin(data)
		if err == nil {
			continue
		}

		// ErrStdinClosed is expected during shutdown - not a real error
		if errors.Is(err, proc.ErrStdinClosed) {
			return
		}

		m.mu.Lock()
		if cur, exists := m.streams[streamID]; exists && cur == s && cur.state == types.ProcessRunning {
			slog.Warn("stream write failed, marking as error",
				"stream_id", streamID, "error", err)
			cur.state = types.ProcessError
			cur.lastError = err.Error()
			cur.result.CloseStdin()
		}
		m.mu.Unlock()
		return
	}
}

// Start launches a stream and reports whether it started an encoder, or an entry
// kept in error for retry because the stream failed to start; the latter comes
// with that error.
//
// The returned bool is false with a nil error when another path already owns the
// stream or removed it during startup. Callers use it to avoid duplicate retry
// monitors. Successful starts schedule stream_stable through maybeEmitStable.
//
// A ProcessStarting placeholder is inserted into the map while the lock is
// released for old-writer cleanup and process startup. This prevents
// concurrent Start calls from launching duplicate encoders while
// keeping the lock free for WriteAudio and Statuses on other streams.
func (m *Manager) Start(stream *types.Stream) (bool, error) {
	started, err := m.StartIfActive(stream, nil)
	return started != nil, err
}

// StartIfActive checks source ownership under the same map lock used by Stop.
// The predicate runs under that lock, so it must not take a lock that is held
// while calling into this manager. It returns the entry to pass to
// MonitorAndRetry, or nil as Start reports false.
func (m *Manager) StartIfActive(stream *types.Stream, active func() bool) (*Stream, error) {
	return m.start(stream, nil, active)
}

// start launches stream and returns the running entry, or the entry kept in
// error when it failed to start, or nil when it did not create one.
// A non-nil expected restricts the launch to replacing that exact entry, so a
// retry monitor cannot revive a stream that Stop already removed.
func (m *Manager) start(stream *types.Stream, expected *Stream, active func() bool) (*Stream, error) {
	placeholder, ctx, err := m.claimStream(stream, expected, active)
	if placeholder == nil {
		return nil, err
	}
	// Stop may cancel the claim while old resources are released. The caller
	// encoder then refuses to start, and the listener binds only while it owns
	// the claim.
	var started *Stream
	if placeholder.mode == types.StreamModeListener {
		started, err = m.startListenerFanout(ctx, stream, placeholder)
	} else {
		started, err = m.startCaller(ctx, stream, placeholder, dialSRT(stream, callerSRTConfig(stream)))
	}
	if err != nil && errors.Is(context.Cause(ctx), errStoppedByUser) {
		// Stop removed the claim mid-startup; as after a successful start, that
		// is not a failure.
		return nil, nil
	}
	return started, err
}

// claimStream validates the stream and inserts a ProcessStarting placeholder
// that carries over retry state from any existing entry, so concurrent
// starters see the correct backoff. It returns no placeholder when another
// path already runs or is starting this stream, or when expected is non-nil
// and no longer the current entry. Old-stream resources are stopped outside
// the lock: the writer's error path acquires m.mu, and waiting while holding
// the lock would deadlock.
func (m *Manager) claimStream(
	stream *types.Stream, expected *Stream, active func() bool,
) (placeholder *Stream, ctx context.Context, err error) {
	if err := stream.Validate(); err != nil {
		return nil, nil, err
	}

	m.mu.Lock()
	if active != nil && !active() {
		m.mu.Unlock()
		return nil, nil, nil
	}

	existing, exists := m.streams[stream.ID]
	if exists && (existing.state == types.ProcessRunning || existing.state == types.ProcessStarting) {
		m.mu.Unlock()
		return nil, nil, nil // Already running or being started
	}
	if expected != nil && !m.ownsLocked(stream.ID, expected) {
		m.mu.Unlock()
		return nil, nil, nil // Stopped or replaced since the caller observed it
	}

	// The placeholder has no result, audioCh, or writer - those are created
	// after the encoder or fanout starts successfully.
	ctx, cancel := context.WithCancelCause(context.Background())
	placeholder = &Stream{
		cancel: cancel,
		state:  types.ProcessStarting,
		name:   stream.Endpoint(),
		mode:   stream.ModeOrDefault(),
	}
	if exists && existing.backoff != nil {
		placeholder.retryCount = existing.retryCount
		placeholder.backoff = existing.backoff
	} else {
		placeholder.backoff = util.NewBackoff(types.InitialRetryDelay, types.MaxRetryDelay)
	}
	m.streams[stream.ID] = placeholder
	m.mu.Unlock()

	if exists {
		m.stopStreamResources(stream.ID, existing)
	}

	return placeholder, ctx, nil
}

func newRunningStream(placeholder *Stream) *Stream {
	return &Stream{
		cancel:     placeholder.cancel,
		state:      types.ProcessRunning,
		name:       placeholder.name,
		mode:       placeholder.mode,
		startTime:  time.Now(),
		retryCount: placeholder.retryCount,
		backoff:    placeholder.backoff,
	}
}

func (m *Manager) startCaller(ctx context.Context, stream *types.Stream, placeholder *Stream, dial dialFunc) (*Stream, error) {
	slog.Info("starting stream", "stream_id", stream.ID, "host", stream.Host, "port", stream.Port, "codec", stream.Codec)

	result, err := startSRTCaller(ctx, stream, dial, m.startEncoder)
	if err != nil {
		return m.keepFailedStart(stream.ID, placeholder, err)
	}

	s := newRunningStream(placeholder)
	s.result = result
	s.audioCh = make(chan []byte, audioBufferSize)
	s.writerWg.Add(1)

	m.mu.Lock()
	if m.streams[stream.ID] != placeholder {
		// Placeholder was removed by Stop/Remove during startup.
		// Stop the encoder we just started and bail out.
		m.mu.Unlock()
		result.Cancel(errStoppedByUser)
		result.CloseStdin()
		_ = result.Wait()
		return nil, nil
	}
	m.streams[stream.ID] = s
	m.mu.Unlock()

	go m.runWriter(stream.ID, s)
	// Start the wait before the stream_started callback, which can block.
	go func(id string) {
		time.Sleep(time.Until(s.startTime.Add(types.StableThreshold)))
		select {
		case <-result.connected:
			m.maybeEmitStable(id, s, result.failed)
		case <-result.done:
		}
	}(stream.ID)

	m.emitStarted(stream.ID, s)

	return s, nil
}

// keepFailedStart keeps the claim as a failed run, so the retry monitor backs
// off and retries it. It returns no entry when Stop already took the claim.
func (m *Manager) keepFailedStart(streamID string, placeholder *Stream, err error) (*Stream, error) {
	m.mu.Lock()
	owned := m.streams[streamID] == placeholder
	if owned {
		placeholder.state, placeholder.lastError = types.ProcessError, err.Error()
		placeholder.retryCount++
		placeholder.backoff.Next()
		placeholder.inFlight.Add(1)
	}
	m.mu.Unlock()
	if !owned {
		return nil, err
	}
	defer placeholder.inFlight.Done()
	m.emitEvent(streamID, placeholder, "stream_error", "Stream failed", err.Error(), 0)
	return placeholder, err
}

func (m *Manager) startListenerFanout(ctx context.Context, stream *types.Stream, placeholder *Stream) (*Stream, error) {
	// This looks up a host name, which can take many seconds. Never do that
	// under m.mu: the audio of every stream and recorder waits for it.
	fanout, err := srtfanout.NewServer(listenerFanoutConfig(stream))
	if err != nil {
		return m.keepFailedStart(stream.ID, placeholder, err)
	}
	// Bind under the lock Stop takes: Stop either removes the claim before the
	// port is bound, or finds the listener on the placeholder and closes it.
	m.mu.Lock()
	owned := m.streams[stream.ID] == placeholder
	if owned {
		if err = fanout.Start(); err == nil {
			placeholder.fanout = fanout
		}
	}
	m.mu.Unlock()
	if !owned {
		return nil, nil
	}
	if err != nil {
		return m.keepFailedStart(stream.ID, placeholder, err)
	}

	s := newRunningStream(placeholder)
	s.fanout = fanout

	if err := m.startListenerEncoderRun(ctx, stream.ID, s, stream); err != nil {
		fanout.Shutdown()
		if waitErr := fanout.Wait(); waitErr != nil {
			slog.Warn("srt fanout shutdown after encoder start failure returned error",
				"stream_id", stream.ID, "error", waitErr)
		}
		return m.keepFailedStart(stream.ID, placeholder, err)
	}

	m.mu.Lock()
	if m.streams[stream.ID] != placeholder {
		m.mu.Unlock()
		m.stopStreamResources(stream.ID, s)
		return nil, nil
	}
	m.streams[stream.ID] = s
	m.mu.Unlock()

	m.emitStarted(stream.ID, s)
	return s, nil
}

func (m *Manager) startListenerEncoderRun(
	ctx context.Context, streamID string, s *Stream, cfg *types.Stream,
) error {
	slog.Info("starting listener encoder", "stream_id", streamID, "host", cfg.ListenerBindHost(), "port", cfg.Port, "codec", cfg.Codec)

	result, err := m.startEncoder(ctx, cfg)
	if err != nil {
		return err
	}
	run := &encoderRun{
		result:     result,
		audioCh:    make(chan []byte, audioBufferSize),
		stdoutDone: make(chan struct{}),
		startedAt:  time.Now(),
	}
	run.wg.Add(2)

	s.encoderMu.Lock()
	s.encoder = run
	s.encoderLastErr = ""
	s.encoderMu.Unlock()

	go m.runListenerWriter(streamID, run)
	go m.runListenerStdoutReader(streamID, s, run)

	return nil
}

func (m *Manager) runListenerWriter(streamID string, run *encoderRun) {
	defer run.wg.Done()

	for data := range run.audioCh {
		if _, err := run.result.WriteStdin(data); err != nil {
			if !errors.Is(err, proc.ErrStdinClosed) && !errors.Is(context.Cause(run.result.Context()), errStoppedByUser) {
				slog.Warn("listener encoder stdin write failed", "stream_id", streamID, "error", err)
				run.result.CloseStdin()
			}
			return
		}
	}
}

func (m *Manager) runListenerStdoutReader(streamID string, s *Stream, run *encoderRun) {
	defer run.wg.Done()
	defer close(run.stdoutDone)

	stdout := run.result.Stdout()
	if stdout == nil {
		return
	}

	buf := make([]byte, encoderStdoutBufferSize)
	for {
		n, err := stdout.Read(buf)
		if n > 0 && s.fanout != nil {
			s.fanout.Write(buf[:n])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(context.Cause(run.result.Context()), errStoppedByUser) {
				slog.Debug("listener encoder stdout read ended", "stream_id", streamID, "error", err)
			}
			return
		}
	}
}

func (m *Manager) stopStreamResources(streamID string, stream *Stream) {
	if stream == nil {
		return
	}
	if stream.cancel != nil {
		stream.cancel(errStoppedByUser)
	}
	if stream.mode == types.StreamModeListener {
		m.stopListenerResources(streamID, stream)
		return
	}
	stream.closeAudioCh()
	if stream.result != nil {
		stream.result.Cancel(errStoppedByUser)
		_ = stream.result.Wait()
	}
	stream.writerWg.Wait()
}

func (m *Manager) stopListenerResources(streamID string, stream *Stream) {
	run := stream.detachEncoderRun(nil)
	m.stopEncoderRun(streamID, run)

	if stream.fanout != nil {
		stream.fanout.Shutdown()
		if err := stream.fanout.Wait(); err != nil {
			slog.Warn("srt fanout shutdown returned error", "stream_id", streamID, "error", err)
		}
	}
}

func (s *Stream) detachEncoderRun(expected *encoderRun) *encoderRun {
	s.encoderMu.Lock()
	defer s.encoderMu.Unlock()

	run := s.encoder
	if expected != nil && run != expected {
		return nil
	}
	if run != nil {
		run.closeAudioCh()
	}
	s.encoder = nil
	return run
}

func (m *Manager) stopEncoderRun(streamID string, run *encoderRun) {
	if run == nil {
		return
	}
	run.closeAudioCh()
	if run.result != nil {
		run.result.Cancel(errStoppedByUser)
		m.waitEncoderRunGoroutines(streamID, run)
		_ = run.result.Wait()
		run.result.CloseStdin()
		return
	}
	run.wg.Wait()
}

func (m *Manager) waitEncoderRunGoroutines(streamID string, run *encoderRun) {
	done := make(chan struct{})
	go func() {
		run.wg.Wait()
		close(done)
	}()

	run.result.EscalateUntil(done, encoderRunSignalTimeout, encoderRunKillTimeout,
		func() { slog.Warn("listener encoder did not stop in time, sending signal", "stream_id", streamID) },
		func() { slog.Error("listener encoder force killed", "stream_id", streamID) })
}

// Stop shuts down a stream, whether running, starting, errored, or waiting to
// retry, and emits one stream_stopped event. It returns at once when the stream
// is absent or another Stop is already shutting it down. Retry monitors observe
// the removal and exit without restarting the stream.
func (m *Manager) Stop(streamID string) {
	m.mu.Lock()
	stream, exists := m.streams[streamID]
	if !exists || stream.state == types.ProcessStopping {
		m.mu.Unlock()
		return
	}
	if stream.cancel != nil {
		stream.cancel(errStoppedByUser)
	}

	// Cancel before removal: startup may own a listener or be about to start the encoder.
	idleCaller := stream.mode != types.StreamModeListener && stream.state != types.ProcessRunning
	if stream.state == types.ProcessStarting || idleCaller {
		delete(m.streams, streamID)
		m.mu.Unlock()
		m.stopStreamResources(streamID, stream)
		m.emitStopped(streamID, stream)
		return
	}

	stream.state = types.ProcessStopping
	result := stream.result
	m.mu.Unlock()

	if stream.mode == types.StreamModeListener {
		slog.Info("stopping listener stream", "stream_id", streamID)
		m.stopListenerResources(streamID, stream)
	} else {
		slog.Info("stopping stream", "stream_id", streamID)
		stream.closeAudioCh()
		// The run must end before writerWg.Wait: that unblocks a writer stuck in WriteStdin.
		_ = proc.WaitEscalating(result, 5*time.Second, 2*time.Second,
			func() { slog.Warn("stream did not stop in time, sending signal", "stream_id", streamID) },
			func() { slog.Error("stream force killed", "stream_id", streamID) })
		stream.writerWg.Wait()
		result.CloseStdin()
	}

	// Stop owns the terminal event: the retry monitor exits on a
	// ProcessStopping entry without emitting anything.
	m.emitStopped(streamID, stream)

	m.mu.Lock()
	if m.streams[streamID] == stream {
		delete(m.streams, streamID)
	}
	m.mu.Unlock()
}

func (m *Manager) emitStopped(streamID string, stream *Stream) {
	stream.inFlight.Wait()
	m.emitEvent(streamID, stream, "stream_stopped", "Stream stopped by user", "", 0)
}

// StopAll stops streams concurrently so a stalled encoder cannot delay the others.
func (m *Manager) StopAll() {
	m.mu.RLock()
	ids := slices.Collect(maps.Keys(m.streams))
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { m.Stop(id) })
	}
	wg.Wait()

	m.mu.Lock()
	clear(m.streams)
	m.mu.Unlock()
}

// WriteAudioFanOut queues PCM audio for every running stream that can accept it.
//
// The caller may reuse data after the call returns. The manager clones the chunk
// lazily on the first live destination, then shares that copied slice across all
// queues for this fan-out pass. Stream writers must treat queued chunks as
// read-only.
func (m *Manager) WriteAudioFanOut(data []byte) {
	var shared []byte
	m.WriteAudioFanOutShared(len(data), func() []byte {
		if shared == nil {
			shared = bytes.Clone(data)
		}
		return shared
	})
}

// WriteAudioFanOutShared queues one immutable chunk of size bytes for the
// running streams, obtaining it from copyChunk only when one takes audio. The
// caller may share the same copyChunk across consumers (streams and recorders)
// so one clone serves the whole fan-out pass.
func (m *Manager) WriteAudioFanOutShared(size int, copyChunk func() []byte) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for id, stream := range m.streams {
		if stream.state != types.ProcessRunning {
			continue
		}
		stream.offerAudioLazy(id, size, copyChunk)
	}
}

// offerAudioLazy sends a fan-out chunk to the caller queue or active listener
// encoder, which without clients takes only part of the audio. It invokes
// copyChunk only when audio is taken, so the fan-out path can share one cloned
// slice and skip cloning when no stream takes any.
func (s *Stream) offerAudioLazy(streamID string, size int, copyChunk func() []byte) {
	if s.mode == types.StreamModeListener {
		s.encoderMu.Lock()
		defer s.encoderMu.Unlock()
		run := s.encoder
		if run == nil || run.audioCh == nil {
			return
		}
		idle := s.fanout != nil && s.fanout.ClientCount() == 0
		if n := run.takeAudio(size, idle); n > 0 {
			s.offerAudio(streamID, run.audioCh, copyChunk()[:n], "listener encoder audio buffer full, dropping chunk")
		}
		return
	}
	s.offerAudio(streamID, s.audioCh, copyChunk(), "audio buffer full, dropping chunk")
}

// takeAudio returns how many of the next n captured bytes to encode.
func (r *encoderRun) takeAudio(n int, idle bool) int {
	inTest := r.heard < audio.BytesPerSecond
	r.heard = (r.heard + n) % idlePeriodBytes
	if idle && !inTest {
		// A partly filled Opus packet would give the next client old audio.
		n = min(n, (pcmts.OpusPESBytes-r.fed)%pcmts.OpusPESBytes)
	}
	r.fed = (r.fed + n) % pcmts.OpusPESBytes
	return n
}

func (s *Stream) offerAudio(streamID string, ch chan []byte, buf []byte, logMessage string) {
	if util.OfferDropOldest(ch, buf, nil) {
		drops := s.audioDrops.Add(1)
		if drops == 1 || drops%100 == 0 {
			slog.Warn(logMessage,
				"stream_id", streamID, "total_drops", drops)
		}
	}
}

// Statuses returns status information for all managed streams.
func (m *Manager) Statuses() map[string]types.ProcessStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	statuses := make(map[string]types.ProcessStatus)
	for id, stream := range m.streams {
		isRunning := stream.state == types.ProcessRunning
		isListener := stream.mode == types.StreamModeListener
		encoderRunning := false
		clientCount := int64(0)
		listenerDrops := int64(0)
		errMsg := stream.lastError
		if isListener {
			stream.encoderMu.RLock()
			encoderRunning = stream.encoder != nil
			errMsg = cmp.Or(errMsg, stream.encoderLastErr)
			stream.encoderMu.RUnlock()
			if stream.fanout != nil {
				clientCount = stream.fanout.ClientCount()
				listenerDrops = stream.fanout.DropCount()
			}
		}

		var uptime string
		if isRunning {
			uptime = util.FormatDuration(time.Since(stream.startTime).Milliseconds())
		}

		statuses[id] = types.ProcessStatus{
			State:          stream.state,
			Stable:         isRunning && stream.stable,
			RetryCount:     stream.retryCount,
			Error:          errMsg,
			Uptime:         uptime,
			AudioDrops:     stream.audioDrops.Load(),
			EncoderRunning: isListener && encoderRunning,
			ClientCount:    clientCount,
			ListenerDrops:  listenerDrops,
		}
	}
	return statuses
}

// current returns the managed entry for streamID, or nil if there is none.
func (m *Manager) current(streamID string) *Stream {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.streams[streamID]
}

// owns reports whether stream is still the managed entry for streamID and no
// Stop is in progress. Retry monitors check it before acting so that a stop,
// delete, or restart through another path ends their ownership.
func (m *Manager) owns(streamID string, stream *Stream) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ownsLocked(streamID, stream)
}

func (m *Manager) ownsLocked(streamID string, stream *Stream) bool {
	cur, exists := m.streams[streamID]
	return exists && cur == stream && cur.state != types.ProcessStopping
}

// emitIfOwned logs event and reports true while stream owns streamID. Once a
// Stop began it reports false and Stop logs the end; a later Stop logs it after event.
func (m *Manager) emitIfOwned(streamID string, stream *Stream, event, message, errMsg string, retries int) bool {
	m.mu.Lock()
	if !m.ownsLocked(streamID, stream) {
		m.mu.Unlock()
		return false
	}
	stream.inFlight.Add(1)
	m.mu.Unlock()
	defer stream.inFlight.Done()
	m.emitEvent(streamID, stream, event, message, errMsg, retries)
	return true
}

// removeIfOwned deletes stream from the manager and cleans up its resources,
// unless it was replaced or a Stop already owns its shutdown.
func (m *Manager) removeIfOwned(streamID string, stream *Stream) {
	m.mu.Lock()
	removed := m.ownsLocked(streamID, stream)
	if removed {
		delete(m.streams, streamID)
	}
	m.mu.Unlock()

	// Close channel and wait for writer AFTER releasing m.mu.
	// The writer's error path acquires m.mu - waiting while holding
	// the lock would deadlock.
	if removed {
		m.emitEvent(streamID, stream, "stream_stopped", "Stream stopped", "", 0)
		m.stopStreamResources(streamID, stream)
	}
}

// RetryCount returns the number of retry attempts for a stream, or 0 if not found.
func (m *Manager) RetryCount(streamID string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if stream, exists := m.streams[streamID]; exists {
		return stream.retryCount
	}
	return 0
}

type streamExitClass int

const (
	streamExitNormalStop streamExitClass = iota
	streamExitIntentionalStop
	streamExitFailure
)

func classifyStreamExit(
	mode types.StreamMode, err error, cause error,
) streamExitClass {
	if errors.Is(cause, errStoppedByUser) {
		return streamExitIntentionalStop
	}
	if mode.OrDefault() == types.StreamModeListener {
		return streamExitFailure
	}
	if err != nil {
		return streamExitFailure
	}
	return streamExitNormalStop
}

func resolveExitError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// handleStreamExit records the exit of the owned caller process or SRT listener and updates
// its retry state. It returns false when the entry was stopped or replaced, in
// which case Stop or the new owner handles the lifecycle and the monitor must
// not act on the exit. Intentional stops are reported by Stop.
func (m *Manager) handleStreamExit(
	streamID string, owned *Stream, cause, err error, runDuration time.Duration,
) bool {
	class := classifyStreamExit(owned.mode, err, cause)
	failed := class == streamExitFailure && err != nil
	errMsg := resolveExitError(err)

	m.mu.Lock()
	if !m.ownsLocked(streamID, owned) {
		m.mu.Unlock()
		return false
	}
	owned.state = types.ProcessStopped
	if failed {
		owned.state, owned.lastError = types.ProcessError, errMsg
	}
	switch {
	case class == streamExitNormalStop, failed && runDuration >= types.SuccessThreshold:
		owned.retryCount = 0
		owned.backoff.Reset()
	case failed:
		owned.retryCount++
		owned.backoff.Next()
	}
	m.mu.Unlock()
	if failed && cause != nil {
		slog.Error("stream error", "stream_id", streamID, "error", errMsg, "cause", cause)
	} else if failed {
		slog.Error("stream error", "stream_id", streamID, "error", errMsg)
	}
	owned.inFlight.Wait() // a stream_stable admitted before the exit is logged first
	switch {
	case class == streamExitNormalStop:
		return m.emitIfOwned(streamID, owned, "stream_stopped", eventlog.StreamEndedNormallyMessage, "", 0)
	case failed:
		return m.emitIfOwned(streamID, owned, "stream_error", "Stream failed", errMsg, 0)
	}
	return m.owns(streamID, owned) // false when stopped during the wait
}

// shouldContinueRetry returns the stream config to retry with, or nil and the
// reason retrying must stop.
func (m *Manager) shouldContinueRetry(
	streamID string, owned *Stream, ctx StreamContext,
) (cfg *types.Stream, reason string) {
	if !m.owns(streamID, owned) {
		return nil, "stream stopped"
	}
	if !ctx.IsRunning() {
		return nil, "encoder stopped"
	}
	cfg = ctx.Stream(streamID)
	if cfg == nil {
		return nil, "stream removed"
	}
	if !cfg.Enabled {
		return nil, "stream disabled"
	}
	return cfg, ""
}

// MonitorAndRetry watches a stream and restarts it on failure. This method
// blocks until the stream is stopped, disabled or removed.
//
// The monitor owns the entry its start returned, and each entry it restarts.
// Once Stop removes, replaces or begins stopping that entry, the monitor exits
// without emitting events or restarting the stream.
func (m *Manager) MonitorAndRetry(streamID string, owned *Stream, ctx StreamContext, stopChan <-chan struct{}) {
	for owned != nil {
		select {
		case <-stopChan:
			return
		default:
		}

		if owned.mode == types.StreamModeListener && !m.monitorListenerEncoder(streamID, owned, ctx, stopChan) {
			return
		}
		if owned.backoff == nil {
			return
		}
		backoff := owned.backoff

		// An entry without a process failed to start and is already in error.
		if result := owned.result; result != nil {
			startTime := time.Now()
			err := result.Wait()
			if !m.handleStreamExit(streamID, owned, context.Cause(result.Context()), err, time.Since(startTime)) {
				return
			}
		}

		cfg, reason := m.shouldContinueRetry(streamID, owned, ctx)
		if cfg == nil {
			slog.Info("stream monitoring stopped", "stream_id", streamID, "reason", reason)
			m.removeIfOwned(streamID, owned)
			return
		}

		retryDelay := backoff.Current()
		retryCount := m.RetryCount(streamID)
		// Only for a caller: its receiver can come back at any moment.
		if owned.mode != types.StreamModeListener && retryCount <= types.CallerFastRetries {
			retryDelay = backoff.CurrentUpTo(types.CallerMaxRetryDelay)
		}
		slog.Info("stream stopped, waiting before retry",
			"stream_id", streamID, "delay", retryDelay, "retry", retryCount)
		m.emitIfOwned(streamID, owned, "stream_retry",
			fmt.Sprintf("Retrying in %s", retryDelay.Round(time.Second)),
			"", retryCount)

		select {
		case <-stopChan:
			return
		case <-time.After(retryDelay):
		}

		// Re-check conditions after wait
		cfg, reason = m.shouldContinueRetry(streamID, owned, ctx)
		if cfg == nil {
			slog.Info("stream not restarting", "stream_id", streamID, "reason", reason)
			m.removeIfOwned(streamID, owned)
			return
		}

		next, err := m.start(cfg, owned, ctx.IsRunning)
		if err != nil {
			slog.Error("failed to restart stream", "stream_id", streamID, "error", err)
		}
		if next == nil {
			// Stopped during restart, the source ended, or the new owner
			// already has a monitor; only the first two leave this entry behind.
			slog.Info("stream not restarting", "stream_id", streamID, "reason", "stopped or restarted by another path")
			m.removeIfOwned(streamID, owned)
			return
		}
		owned = next
	}
}

func (m *Manager) monitorListenerEncoder(
	streamID string, stream *Stream, ctx StreamContext, stopChan <-chan struct{},
) (retryStream bool) {
	backoff := stream.backoff
monitor:
	for {
		select {
		case <-stopChan:
			return
		default:
		}

		if !m.owns(streamID, stream) {
			return
		}
		stream.encoderMu.RLock()
		run := stream.encoder
		stream.encoderMu.RUnlock()
		if run == nil {
			return true // The listener failed to start; retry it.
		}

		select {
		case <-stopChan:
			return
		case <-stream.fanout.ServeDone():
			break monitor
		case <-run.stdoutDone:
		}

		if detached := stream.detachEncoderRun(run); detached == nil {
			return
		}
		m.waitEncoderRunGoroutines(streamID, run)
		run.result.CloseStdin()
		err := run.result.Wait()
		runDuration := time.Since(run.startedAt)
		cause := context.Cause(run.result.Context())

		if errors.Is(cause, errStoppedByUser) || !m.owns(streamID, stream) {
			return
		}

		errMsg := cmp.Or(resolveExitError(err), "listener encoder exited")
		m.recordListenerEncoderFailure(streamID, stream, backoff, errMsg, runDuration)

		for {
			if _, ok := m.prepareListenerRetry(streamID, stream, ctx); !ok {
				return
			}

			retryDelay := backoff.Current()
			retryCount := m.RetryCount(streamID)
			slog.Info("listener encoder stopped, waiting before retry",
				"stream_id", streamID, "delay", retryDelay, "retry", retryCount)
			m.emitIfOwned(streamID, stream, "stream_retry",
				fmt.Sprintf("Retrying encoder in %s", retryDelay.Round(time.Second)),
				"", retryCount)

			select {
			case <-stopChan:
				return
			case <-stream.fanout.ServeDone():
				break monitor
			case <-time.After(retryDelay):
			}

			cfg, ok := m.prepareListenerRetry(streamID, stream, ctx)
			if !ok {
				return
			}
			ended, err := m.retryListenerEncoder(streamID, stream, cfg, ctx.IsRunning)
			if ended {
				return
			}
			if err != nil {
				errMsg = err.Error()
				slog.Error("failed to restart listener encoder", "stream_id", streamID, "error", err)
				m.recordListenerEncoderFailure(streamID, stream, backoff, errMsg, 0)
				continue
			}
			if !m.owns(streamID, stream) {
				// Stop began while the encoder was starting and may have
				// missed the new run; release it here.
				m.stopEncoderRun(streamID, stream.detachEncoderRun(nil))
				return
			}
			m.emitStarted(streamID, stream)
			break
		}
	}
	m.stopEncoderRun(streamID, stream.detachEncoderRun(nil)) // Nothing to serve until the rebind.
	stream.fanout.Shutdown()
	return m.handleStreamExit(streamID, stream, nil, stream.fanout.Wait(), time.Since(stream.startTime))
}

// retryListenerEncoder starts a reserved listener encoder run. ended reports
// that Stop or the end of the source run took over the stream.
func (m *Manager) retryListenerEncoder(
	streamID string, stream *Stream, cfg *types.Stream, active func() bool,
) (ended bool, err error) {
	retryCtx, cancel := m.reserveListenerEncoderStart(streamID, stream, active)
	if retryCtx == nil {
		m.stopListenerAfterRetryEnd(streamID, stream, "stopped or encoder no longer running")
		return true, nil
	}
	if err := m.startListenerEncoderRun(retryCtx, streamID, stream, cfg); err != nil {
		if errors.Is(context.Cause(retryCtx), errStoppedByUser) {
			return true, nil // Stop owns the cleanup and the stopped event.
		}
		cancel(err)
		return false, err
	}
	return false, nil
}

// reserveListenerEncoderStart registers cancellation before releasing Stop's lock.
func (m *Manager) reserveListenerEncoderStart(streamID string, stream *Stream, active func() bool) (context.Context, context.CancelCauseFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.streams[streamID] != stream || stream.state != types.ProcessRunning || !active() {
		return nil, nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	if stream.cancel != nil {
		stream.cancel(errStoppedByUser)
	}
	stream.cancel = cancel
	return ctx, cancel
}

// prepareListenerRetry returns the current config or finalizes listener shutdown.
func (m *Manager) prepareListenerRetry(
	streamID string, stream *Stream, ctx StreamContext,
) (cfg *types.Stream, ok bool) {
	cfg, reason := m.shouldContinueRetry(streamID, stream, ctx)
	if cfg == nil {
		m.stopListenerAfterRetryEnd(streamID, stream, reason)
		return nil, false
	}
	return cfg, true
}

func (m *Manager) recordListenerEncoderFailure(
	streamID string, stream *Stream, backoff *util.Backoff, errMsg string, runDuration time.Duration,
) {
	stream.encoderMu.Lock()
	stream.encoderLastErr = errMsg
	stream.encoderMu.Unlock()

	slog.Error("listener encoder error", "stream_id", streamID, "error", errMsg)
	m.emitIfOwned(streamID, stream, "stream_error", "Listener encoder failed", errMsg, 0)

	m.mu.Lock()
	if cur, exists := m.streams[streamID]; exists && cur == stream {
		if runDuration >= types.SuccessThreshold {
			cur.retryCount = 0
			if backoff != nil {
				backoff.Reset()
			}
		} else {
			cur.retryCount++
			if backoff != nil {
				backoff.Next()
			}
		}
	}
	m.mu.Unlock()
}

func (m *Manager) stopListenerAfterRetryEnd(streamID string, stream *Stream, reason string) {
	slog.Info("listener encoder monitoring stopped", "stream_id", streamID, "reason", reason)
	// Keep the entry visible to Stop until the listener has released its port.
	stream.fanout.Shutdown()
	m.removeIfOwned(streamID, stream)
}
