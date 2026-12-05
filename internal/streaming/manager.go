package streaming

import (
	"bytes"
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

	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// errStoppedByUser indicates the stream was intentionally stopped.
var errStoppedByUser = errors.New("stopped by user")

// audioBufferSize is the number of audio chunks buffered per stream.
// At ~100ms per chunk, 5 chunks provides ~500ms of buffer.
const audioBufferSize = 5

const listenerStdoutBufferSize = 4 * 1024

// Variables so lifecycle tests can shorten escalation without changing production defaults.
var (
	encoderRunSignalTimeout = 5 * time.Second
	encoderRunKillTimeout   = 2 * time.Second
)

// encoderProcess is a running stream encoder: an FFmpeg subprocess, or the
// in-process encoder of a codec that streams in-process (see pcmProcess). The
// manager drives both through the same lifecycle.
type encoderProcess interface {
	WriteStdin(data []byte) (int, error)
	CloseStdin()
	Wait() error
	WaitEscalating(signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error
	EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func())
	Cancel(cause error)
	Context() context.Context
	Stderr() string
	Stdout() io.Reader
	Kill() error
}

var _ encoderProcess = (*ffmpeg.StartResult)(nil)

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
	err string, retryCount, maxRetries int,
)

// Manager orchestrates multiple streams.
type Manager struct {
	ffmpegPath    string
	streams       map[string]*Stream
	mu            sync.RWMutex // Protects streams map
	onEvent       EventCallback
	getStreamName func(string) string
}

// Stream represents a managed SRT stream to a server.
type Stream struct {
	cancel     context.CancelCauseFunc // Stop owns cancellation, including a not-yet-published process.
	result     encoderProcess
	state      types.ProcessState
	mode       types.StreamMode // snapshot of the launch-time mode, already defaulted via ModeOrDefault
	lastError  string
	startTime  time.Time
	retryCount int
	backoff    *util.Backoff
	audioCh    chan []byte
	closeOnce  sync.Once
	writerWg   sync.WaitGroup
	audioDrops atomic.Int64

	fanout         *srtfanout.Server
	encoderMu      sync.RWMutex
	encoder        *encoderRun
	encoderLastErr string
}

type encoderRun struct {
	result     encoderProcess
	audioCh    chan []byte
	closeOnce  sync.Once
	wg         sync.WaitGroup
	stdoutDone chan struct{}
	startedAt  time.Time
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

// NewManager creates a Manager with the given FFmpeg path.
func NewManager(ffmpegPath string) *Manager {
	return &Manager{
		ffmpegPath: ffmpegPath,
		streams:    make(map[string]*Stream),
	}
}

// SetEventCallback configures the event handler and stream name resolver.
func (m *Manager) SetEventCallback(cb EventCallback, getStreamName func(string) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onEvent = cb
	m.getStreamName = getStreamName
}

func (m *Manager) emitEventWithMode(
	streamID string,
	mode types.StreamMode,
	event string,
	message string,
	errMsg string,
	retryCount int,
	maxRetries int,
) {
	m.mu.RLock()
	cb := m.onEvent
	getName := m.getStreamName
	modeText := ""
	if mode != "" {
		modeText = string(mode.OrDefault())
	} else if stream, exists := m.streams[streamID]; exists && stream.mode != "" {
		modeText = string(stream.mode.OrDefault())
	}
	m.mu.RUnlock()

	if cb == nil {
		return
	}

	var name string
	if getName != nil {
		name = getName(streamID)
	}
	cb(streamID, name, modeText, event, message, errMsg, retryCount, maxRetries)
}

// maybeEmitStable emits stream_stable only for the same running stream instance.
// Pointer identity protects fast restarts that reuse the stream ID.
func (m *Manager) maybeEmitStable(id string, started *Stream) {
	m.mu.RLock()
	cur, exists := m.streams[id]
	stable := exists && cur == started && cur.state == types.ProcessRunning
	mode := started.mode
	m.mu.RUnlock()
	if stable {
		m.emitEventWithMode(id, mode, "stream_stable", "Stream connected and stable", "", 0, 0)
	}
}

// runWriter is the per-stream goroutine that drains audioCh and writes to FFmpeg stdin.
func (m *Manager) runWriter(streamID string, s *Stream) {
	defer s.writerWg.Done()

	for data := range s.audioCh {
		_, err := s.result.WriteStdin(data)
		if err == nil {
			continue
		}

		// ErrStdinClosed is expected during shutdown - not a real error
		if errors.Is(err, ffmpeg.ErrStdinClosed) {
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

// Start launches a stream and reports whether it created a process.
//
// The returned bool is false with a nil error when another path already owns the
// stream or removed it during startup. Callers use it to avoid duplicate retry
// monitors. Successful starts schedule stream_stable through maybeEmitStable.
//
// A ProcessStarting placeholder is inserted into the map while the lock is
// released for old-writer cleanup and process startup. This prevents
// concurrent Start calls from launching duplicate FFmpeg processes while
// keeping the lock free for WriteAudio and Statuses on other streams.
func (m *Manager) Start(stream *types.Stream) (bool, error) {
	return m.StartIfActive(stream, nil)
}

// StartIfActive checks source ownership under the same map lock used by Stop.
// The predicate runs under that lock, so it must not take a lock that is held
// while calling into this manager.
func (m *Manager) StartIfActive(stream *types.Stream, active func() bool) (bool, error) {
	started, err := m.start(stream, nil, active)
	return started != nil, err
}

// start launches stream and returns the running entry, or nil when it did not
// create one. A non-nil expected restricts the launch to replacing that exact
// entry, so a retry monitor cannot revive a stream that Stop already removed.
func (m *Manager) start(stream *types.Stream, expected *Stream, active func() bool) (*Stream, error) {
	placeholder, ctx, err := m.claimStream(stream, stream.ModeOrDefault(), expected, active)
	if placeholder == nil {
		return nil, err
	}
	// Stop may cancel the claim while old resources are released. The caller
	// exec then refuses to start, and the listener binds only while it owns
	// the claim.
	var started *Stream
	if stream.ModeOrDefault() == types.StreamModeListener {
		started, err = m.startListenerFanout(ctx, stream, placeholder)
	} else {
		started, err = m.startCaller(ctx, stream, placeholder)
	}
	if err != nil && errors.Is(context.Cause(ctx), errStoppedByUser) {
		// Stop removed the claim mid-startup; as after a successful exec, that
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
	stream *types.Stream, mode types.StreamMode, expected *Stream, active func() bool,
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
	if expected != nil && existing != expected {
		m.mu.Unlock()
		return nil, nil, nil // Stopped or replaced since the caller observed it
	}

	// Preserve retry state and capture old stream for writer cleanup
	var oldStream *Stream
	retryCount := 0
	backoff := util.NewBackoff(types.InitialRetryDelay, types.MaxRetryDelay)
	if exists {
		oldStream = existing
		if existing.backoff != nil {
			retryCount = existing.retryCount
			backoff = existing.backoff
		}
	}

	// The placeholder has no result, audioCh, or writer - those are created
	// after the process or fanout starts successfully.
	ctx, cancel := context.WithCancelCause(context.Background())
	placeholder = &Stream{
		cancel:     cancel,
		state:      types.ProcessStarting,
		mode:       mode,
		retryCount: retryCount,
		backoff:    backoff,
	}
	m.streams[stream.ID] = placeholder
	m.mu.Unlock()

	if oldStream != nil {
		m.stopStreamResources(stream.ID, oldStream)
	}

	return placeholder, ctx, nil
}

func (m *Manager) startCaller(ctx context.Context, stream *types.Stream, placeholder *Stream) (*Stream, error) {
	retryCount, backoff := placeholder.retryCount, placeholder.backoff

	slog.Info("starting stream", "stream_id", stream.ID, "host", stream.Host, "port", stream.Port, "codec", stream.Codec)

	result, err := m.startCallerProcess(ctx, stream)
	if err != nil {
		m.mu.Lock()
		if m.streams[stream.ID] == placeholder {
			delete(m.streams, stream.ID)
		}
		m.mu.Unlock()
		return nil, err
	}

	s := &Stream{
		cancel:     placeholder.cancel,
		result:     result,
		state:      types.ProcessRunning,
		mode:       stream.ModeOrDefault(),
		startTime:  time.Now(),
		retryCount: retryCount,
		backoff:    backoff,
		audioCh:    make(chan []byte, audioBufferSize),
	}
	s.writerWg.Add(1)

	m.mu.Lock()
	if m.streams[stream.ID] != placeholder {
		// Placeholder was removed by Stop/Remove during startup.
		// Kill the process we just spawned and bail out.
		m.mu.Unlock()
		result.Cancel(errStoppedByUser)
		result.CloseStdin()
		_ = result.Wait()
		return nil, nil
	}
	m.streams[stream.ID] = s
	m.mu.Unlock()

	go m.runWriter(stream.ID, s)

	m.emitEventWithMode(
		stream.ID,
		stream.ModeOrDefault(),
		"stream_started",
		fmt.Sprintf("Connecting to %s", stream.Endpoint()),
		"",
		0,
		0,
	)

	// Guard the stable event against restarts during the stability window.
	go func() {
		time.Sleep(types.StableThreshold)
		m.maybeEmitStable(stream.ID, s)
	}()

	return s, nil
}

// startCallerProcess starts the encoder for a caller stream: the in-process
// PCM encoder, which sends over gosrt itself, or FFmpeg for other codecs.
func (m *Manager) startCallerProcess(ctx context.Context, stream *types.Stream) (encoderProcess, error) {
	if stream.Codec.StreamsInProcess() {
		return asProcess(startPCMCaller(ctx, stream, callerSRTConfig(stream)))
	}
	return asProcess(ffmpeg.StartProcessContext(ctx, m.ffmpegPath, BuildCallerArgs(stream)))
}

// startListenerProcess starts the encoder whose stdout feeds a listener's
// fan-out: the in-process PCM encoder, or FFmpeg for other codecs.
func (m *Manager) startListenerProcess(ctx context.Context, stream *types.Stream) (encoderProcess, error) {
	if stream.Codec.StreamsInProcess() {
		return asProcess(startPCMListenerEncoder(ctx))
	}
	return asProcess(ffmpeg.StartProcessWithStdoutContext(ctx, m.ffmpegPath, BuildListenerPipeArgs(stream)))
}

// asProcess converts a start result to encoderProcess, returning a nil
// interface on error rather than one holding a typed nil.
func asProcess[P encoderProcess](p P, err error) (encoderProcess, error) {
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (m *Manager) startListenerFanout(ctx context.Context, stream *types.Stream, placeholder *Stream) (*Stream, error) {
	retryCount, backoff := placeholder.retryCount, placeholder.backoff

	fanout, err := srtfanout.NewServer(listenerFanoutConfig(stream))
	if err != nil {
		m.removePlaceholder(stream.ID, placeholder)
		return nil, err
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
		m.removePlaceholder(stream.ID, placeholder)
		return nil, err
	}

	s := &Stream{
		cancel:     placeholder.cancel,
		state:      types.ProcessRunning,
		mode:       types.StreamModeListener,
		startTime:  time.Now(),
		retryCount: retryCount,
		backoff:    backoff,
		fanout:     fanout,
	}

	if err := m.startListenerEncoderRun(ctx, stream.ID, s, stream); err != nil {
		fanout.Shutdown()
		if waitErr := fanout.Wait(); waitErr != nil {
			slog.Warn("srt fanout shutdown after encoder start failure returned error",
				"stream_id", stream.ID, "error", waitErr)
		}
		m.removePlaceholder(stream.ID, placeholder)
		return nil, err
	}

	m.mu.Lock()
	if m.streams[stream.ID] != placeholder {
		m.mu.Unlock()
		m.stopStreamResources(stream.ID, s)
		return nil, nil
	}
	m.streams[stream.ID] = s
	m.mu.Unlock()

	m.emitEventWithMode(
		stream.ID,
		types.StreamModeListener,
		"stream_started",
		fmt.Sprintf("Listening on %s", stream.Endpoint()),
		"",
		0,
		0,
	)
	return s, nil
}

func (m *Manager) removePlaceholder(streamID string, placeholder *Stream) {
	m.mu.Lock()
	if m.streams[streamID] == placeholder {
		delete(m.streams, streamID)
	}
	m.mu.Unlock()
}

func (m *Manager) startListenerEncoderRun(
	ctx context.Context, streamID string, s *Stream, cfg *types.Stream,
) error {
	slog.Info("starting listener encoder", "stream_id", streamID, "host", cfg.ListenerBindHost(), "port", cfg.Port, "codec", cfg.Codec)

	result, err := m.startListenerProcess(ctx, cfg)
	if err != nil {
		return err
	}
	if result.Stdout() == nil {
		result.Cancel(errStoppedByUser)
		result.CloseStdin()
		_ = result.Wait()
		return fmt.Errorf("listener encoder stdout pipe unavailable")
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
		_, err := run.result.WriteStdin(data)
		if err == nil {
			continue
		}
		if errors.Is(err, ffmpeg.ErrStdinClosed) {
			return
		}
		slog.Warn("listener encoder stdin write failed", "stream_id", streamID, "error", err)
		run.result.CloseStdin()
		return
	}
}

func (m *Manager) runListenerStdoutReader(streamID string, s *Stream, run *encoderRun) {
	defer run.wg.Done()
	defer close(run.stdoutDone)

	stdout := run.result.Stdout()
	if stdout == nil {
		return
	}

	buf := make([]byte, listenerStdoutBufferSize)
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

// Stop terminates a stream with proper graceful shutdown.
//
// Every managed entry, whether running, starting, errored, or waiting to
// retry, emits exactly one stream_stopped event before Stop returns. Retry
// monitors observe the removal and exit without restarting the stream.
func (m *Manager) Stop(streamID string) error {
	m.mu.Lock()
	stream, exists := m.streams[streamID]
	if !exists || stream.state == types.ProcessStopping {
		// Nothing to stop, or a concurrent Stop owns shutdown and its event.
		m.mu.Unlock()
		return nil
	}
	if stream.cancel != nil {
		stream.cancel(errStoppedByUser)
	}

	// Cancel before removal: startup may own a listener or be about to exec.
	if stream.state == types.ProcessStarting {
		delete(m.streams, streamID)
		m.mu.Unlock()
		m.stopStreamResources(streamID, stream)
		m.emitStopped(streamID, stream.mode)
		return nil
	}

	if stream.mode == types.StreamModeListener {
		stream.state = types.ProcessStopping
		m.mu.Unlock()

		slog.Info("stopping listener stream", "stream_id", streamID)
		m.stopListenerResources(streamID, stream)
		m.emitStopped(streamID, stream.mode)

		m.mu.Lock()
		if m.streams[streamID] == stream {
			delete(m.streams, streamID)
		}
		m.mu.Unlock()

		return nil
	}

	if stream.state != types.ProcessRunning {
		delete(m.streams, streamID)
		m.mu.Unlock()

		// Clean up writer goroutine. This path is hit when MonitorAndRetry
		// sets ProcessStopped/ProcessError after a failure, including while
		// the stream waits for its next retry.
		m.stopStreamResources(streamID, stream)
		m.emitStopped(streamID, stream.mode)

		return nil
	}

	stream.state = types.ProcessStopping
	result := stream.result
	m.mu.Unlock()

	slog.Info("stopping stream", "stream_id", streamID)

	// 1. Close audio channel - no more data from distributor.
	//    Writer's for-range will exit after draining remaining items.
	stream.closeAudioCh()

	// 2. Cancel the process. The stream's own cancel above already did, as
	//    the parent of the process context; this keeps the cause explicit.
	//    For stream processes (no cmd.Cancel set), exec.CommandContext sends
	//    SIGKILL, breaking the pipe and unblocking a writer in stdin.Write().
	result.Cancel(errStoppedByUser)

	// 3. Wait for process exit with timeout escalation.
	//    Must complete before writerWg.Wait - guarantees the process is
	//    dead and the pipe is broken, so the writer can exit.
	_ = result.WaitEscalating(5*time.Second, 2*time.Second,
		func() { slog.Warn("stream did not stop in time, sending signal", "stream_id", streamID) },
		func() { slog.Error("stream force killed", "stream_id", streamID) })

	// 4. Writer goroutine - process is dead, pipe is broken,
	//    any blocked Write() has returned. This returns quickly.
	stream.writerWg.Wait()

	// 5. CloseStdin - best-effort cleanup. Writer released stdinMu,
	//    so this won't block. May be a no-op if writer already closed it.
	result.CloseStdin()

	// 6. Stop owns the terminal event: the retry monitor exits on a
	//    ProcessStopping entry without emitting anything.
	m.emitStopped(streamID, stream.mode)

	m.mu.Lock()
	if m.streams[streamID] == stream {
		delete(m.streams, streamID)
	}
	m.mu.Unlock()

	return nil
}

func (m *Manager) emitStopped(streamID string, mode types.StreamMode) {
	m.emitEventWithMode(streamID, mode, "stream_stopped", "Stream stopped by user", "", 0, 0)
}

// StopAll terminates all streams and returns any errors joined together.
// Streams stop concurrently so one hung FFmpeg process (up to 7s of
// signal/kill escalation) cannot stall shutdown of the others.
func (m *Manager) StopAll() error {
	m.mu.RLock()
	ids := slices.Collect(maps.Keys(m.streams))
	m.mu.RUnlock()

	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		errs  []error
	)
	for _, id := range ids {
		wg.Go(func() {
			if err := m.Stop(id); err != nil {
				slog.Error("failed to stop stream", "stream_id", id, "error", err)
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		})
	}
	wg.Wait()

	m.mu.Lock()
	clear(m.streams)
	m.mu.Unlock()

	return errors.Join(errs...)
}

// WriteAudioFanOut queues PCM audio for every running stream that can accept it.
//
// The caller may reuse data after the call returns. The manager clones the chunk
// lazily on the first live destination, then shares that copied slice across all
// queues for this fan-out pass. Stream writers must treat queued chunks as
// read-only.
func (m *Manager) WriteAudioFanOut(data []byte) {
	var shared []byte
	m.WriteAudioFanOutShared(func() []byte {
		if shared == nil {
			shared = bytes.Clone(data)
		}
		return shared
	})
}

// WriteAudioFanOutShared queues one immutable chunk for every running stream,
// obtaining it from copyChunk only when a live destination exists. The caller
// may share the same copyChunk across consumers (streams and recorders) so one
// clone serves the whole fan-out pass.
func (m *Manager) WriteAudioFanOutShared(copyChunk func() []byte) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for id, stream := range m.streams {
		if stream.state != types.ProcessRunning {
			continue
		}
		stream.offerAudioLazy(id, copyChunk)
	}
}

// offerAudioLazy sends a fan-out chunk to the caller queue or active listener
// encoder. It invokes copyChunk only after confirming a live destination, so the
// fan-out path can share one cloned slice and skip cloning when no stream can
// receive audio.
func (s *Stream) offerAudioLazy(streamID string, copyChunk func() []byte) {
	if s.mode == types.StreamModeListener {
		s.encoderMu.RLock()
		run := s.encoder
		if run != nil && run.audioCh != nil {
			s.offerAudio(streamID, run.audioCh, copyChunk(), "listener encoder audio buffer full, dropping chunk")
		}
		s.encoderMu.RUnlock()
		return
	}
	s.offerAudio(streamID, s.audioCh, copyChunk(), "audio buffer full, dropping chunk")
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
func (m *Manager) Statuses(getStreamConfig func(string) *types.Stream) map[string]types.ProcessStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	statuses := make(map[string]types.ProcessStatus)
	for id, stream := range m.streams {
		cfg := getStreamConfig(id)
		maxRetries := types.DefaultMaxRetries
		if cfg != nil {
			maxRetries = cfg.MaxRetriesOrDefault()
		}
		isRunning := stream.state == types.ProcessRunning
		runDuration := time.Since(stream.startTime)
		isListener := stream.mode == types.StreamModeListener
		encoderRunning := false
		clientCount := int64(0)
		listenerDrops := int64(0)
		errMsg := stream.lastError
		if isListener {
			stream.encoderMu.RLock()
			encoderRunning = stream.encoder != nil
			if stream.encoderLastErr != "" {
				errMsg = stream.encoderLastErr
			}
			stream.encoderMu.RUnlock()
			if stream.fanout != nil {
				clientCount = stream.fanout.ClientCount()
				listenerDrops = stream.fanout.DropCount()
			}
		}

		var uptime string
		if isRunning {
			uptime = util.FormatDuration(runDuration.Milliseconds())
		}

		statuses[id] = types.ProcessStatus{
			State:          stream.state,
			Stable:         isRunning && !isListener && runDuration >= types.StableThreshold,
			Exhausted:      stream.retryCount > maxRetries,
			RetryCount:     stream.retryCount,
			MaxRetries:     maxRetries,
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

// SetError records an error message and sets the stream state to error.
func (m *Manager) SetError(streamID, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if stream, exists := m.streams[streamID]; exists {
		stream.lastError = errMsg
		stream.state = types.ProcessError
	}
}

// IncrementRetry advances the retry counter for a stream.
func (m *Manager) IncrementRetry(streamID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if stream, exists := m.streams[streamID]; exists {
		stream.retryCount++
	}
}

// ResetRetry clears the retry counter and backoff delay for a stream.
func (m *Manager) ResetRetry(streamID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if stream, exists := m.streams[streamID]; exists {
		stream.retryCount = 0
		if stream.backoff != nil {
			stream.backoff.Reset()
		}
	}
}

// markExited records that the owned caller process exited. It returns false
// when the entry was stopped or replaced, in which case Stop or the new owner
// handles the lifecycle and the monitor must not act on the exit.
func (m *Manager) markExited(streamID string, owned *Stream) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ownsLocked(streamID, owned) {
		return false
	}
	owned.state = types.ProcessStopped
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

func resolveExitError(result encoderProcess, err error) string {
	if err == nil {
		return ""
	}
	if result != nil {
		if errMsg := util.ExtractLastError(result.Stderr()); errMsg != "" {
			return errMsg
		}
	}
	return err.Error()
}

// handleStreamExit logs the exit of a caller process and updates retry state.
// Intentional stops are reported by Stop.
func (m *Manager) handleStreamExit(
	streamID string, result encoderProcess, backoff *util.Backoff, mode types.StreamMode,
	err error, runDuration time.Duration,
) {
	cause := context.Cause(result.Context())

	switch classifyStreamExit(mode, err, cause) {
	case streamExitIntentionalStop:
		return
	case streamExitNormalStop:
		m.ResetRetry(streamID)
		m.emitEventWithMode(streamID, mode, "stream_stopped", eventlog.StreamEndedNormallyMessage, "", 0, 0)
		return
	case streamExitFailure:
		// Handled by the shared error path below.
	}

	if err != nil {
		errMsg := resolveExitError(result, err)
		if cause != nil {
			slog.Error("stream error", "stream_id", streamID, "error", errMsg, "cause", cause)
		} else {
			slog.Error("stream error", "stream_id", streamID, "error", errMsg)
		}
		m.SetError(streamID, errMsg)
		m.emitEventWithMode(streamID, mode, "stream_error", "Stream failed", errMsg, 0, 0)

		if runDuration >= types.SuccessThreshold {
			m.ResetRetry(streamID)
		} else {
			m.IncrementRetry(streamID)
			backoff.Next()
		}
	}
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
	if m.RetryCount(streamID) > cfg.MaxRetriesOrDefault() {
		return nil, "max retries exceeded"
	}
	return cfg, ""
}

// MonitorAndRetry watches a stream and restarts it on failure. This method
// blocks until the stream is stopped or retry limits are exceeded.
//
// The monitor owns the entry that was current when it started, and each entry
// it restarts. Once Stop removes or begins stopping that entry, the monitor
// exits without emitting events or restarting the stream.
func (m *Manager) MonitorAndRetry(streamID string, ctx StreamContext, stopChan <-chan struct{}) {
	owned := m.current(streamID)
	for owned != nil {
		select {
		case <-stopChan:
			return
		default:
		}

		if owned.mode == types.StreamModeListener {
			m.monitorListenerEncoder(streamID, owned, ctx, stopChan)
			return
		}
		if owned.result == nil || owned.backoff == nil {
			return
		}
		result, backoff, mode := owned.result, owned.backoff, owned.mode

		startTime := time.Now()
		err := result.Wait()
		runDuration := time.Since(startTime)

		if !m.markExited(streamID, owned) {
			return
		}
		m.handleStreamExit(streamID, result, backoff, mode, err, runDuration)

		cfg, reason := m.shouldContinueRetry(streamID, owned, ctx)
		if cfg == nil {
			slog.Info("stream monitoring stopped", "stream_id", streamID, "reason", reason)
			if reason != "max retries exceeded" {
				m.removeIfOwned(streamID, owned)
			}
			return
		}

		retryDelay := backoff.Current()
		retryCount := m.RetryCount(streamID)
		maxRetries := cfg.MaxRetriesOrDefault()
		slog.Info("stream stopped, waiting before retry",
			"stream_id", streamID, "delay", retryDelay, "retry", retryCount, "max_retries", maxRetries)
		m.emitEventWithMode(streamID, mode, "stream_retry",
			fmt.Sprintf("Retrying in %s", retryDelay.Round(time.Second)),
			"", retryCount, maxRetries)

		select {
		case <-stopChan:
			return
		case <-time.After(retryDelay):
		}

		// Re-check conditions after wait
		cfg, reason = m.shouldContinueRetry(streamID, owned, ctx)
		if cfg == nil {
			slog.Info("stream not restarting", "stream_id", streamID, "reason", reason)
			if reason != "max retries exceeded" {
				m.removeIfOwned(streamID, owned)
			}
			return
		}

		next, err := m.start(cfg, owned, ctx.IsRunning)
		if err != nil {
			slog.Error("failed to restart stream", "stream_id", streamID, "error", err)
			m.removeIfOwned(streamID, owned)
			return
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
) {
	backoff := stream.backoff
	if backoff == nil {
		return
	}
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
			return
		}

		select {
		case <-stopChan:
			return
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

		errMsg := resolveExitError(run.result, err)
		if errMsg == "" {
			errMsg = "listener encoder exited"
		}
		m.recordListenerEncoderFailure(streamID, stream, backoff, errMsg, runDuration)

		for {
			cfg, ok := m.prepareListenerRetry(streamID, stream, ctx, errMsg)
			if !ok {
				return
			}

			retryDelay := backoff.Current()
			retryCount := m.RetryCount(streamID)
			maxRetries := cfg.MaxRetriesOrDefault()
			slog.Info("listener encoder stopped, waiting before retry",
				"stream_id", streamID, "delay", retryDelay, "retry", retryCount, "max_retries", maxRetries)
			m.emitEventWithMode(streamID, types.StreamModeListener, "stream_retry",
				fmt.Sprintf("Retrying encoder in %s", retryDelay.Round(time.Second)),
				"", retryCount, maxRetries)

			select {
			case <-stopChan:
				return
			case <-time.After(retryDelay):
			}

			cfg, ok = m.prepareListenerRetry(streamID, stream, ctx, errMsg)
			if !ok {
				return
			}
			ended, err := m.retryListenerEncoder(streamID, stream, cfg, ctx.IsRunning, errMsg)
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
			m.emitEventWithMode(
				streamID,
				types.StreamModeListener,
				"stream_started",
				fmt.Sprintf("Listening on %s", cfg.Endpoint()),
				"",
				0,
				0,
			)
			break
		}
	}
}

// retryListenerEncoder starts a reserved listener encoder run. ended reports
// that Stop or the end of the source run took over the stream.
func (m *Manager) retryListenerEncoder(
	streamID string, stream *Stream, cfg *types.Stream, active func() bool, errMsg string,
) (ended bool, err error) {
	retryCtx, cancel := m.reserveListenerEncoderStart(streamID, stream, active)
	if retryCtx == nil {
		m.stopListenerAfterRetryEnd(streamID, stream, "stopped or encoder no longer running", errMsg)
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
	streamID string, stream *Stream, ctx StreamContext, errMsg string,
) (cfg *types.Stream, ok bool) {
	cfg, reason := m.shouldContinueRetry(streamID, stream, ctx)
	if cfg == nil {
		m.stopListenerAfterRetryEnd(streamID, stream, reason, errMsg)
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
	m.emitEventWithMode(streamID, stream.mode, "stream_error", "Listener encoder failed", errMsg, 0, 0)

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

func (m *Manager) stopListenerAfterRetryEnd(streamID string, stream *Stream, reason, errMsg string) {
	slog.Info("listener encoder monitoring stopped", "stream_id", streamID, "reason", reason)

	if reason == "max retries exceeded" {
		m.mu.Lock()
		if cur, exists := m.streams[streamID]; exists && cur == stream {
			cur.state = types.ProcessError
			cur.lastError = errMsg
		}
		m.mu.Unlock()

		if stream.fanout != nil {
			stream.fanout.Shutdown()
			if err := stream.fanout.Wait(); err != nil {
				slog.Warn("srt fanout shutdown after retry exhaustion returned error",
					"stream_id", streamID, "error", err)
			}
		}
		return
	}

	m.removeIfOwned(streamID, stream)
}
