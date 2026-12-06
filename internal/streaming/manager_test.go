package streaming

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// validStream returns a caller stream that runs through FFmpeg; PCM streams
// run the in-process encoder instead.
func validStream() *types.Stream {
	return &types.Stream{
		ID:      "s1",
		Enabled: true,
		Host:    "localhost",
		Port:    9000,
		Codec:   types.CodecMP3,
	}
}

func TestStartWithExistingEntry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state types.ProcessState
		// shortcut: Start returns (false, nil) and keeps the entry; otherwise it
		// relaunches, which fails on the missing ffmpeg binary.
		shortcut bool
	}{
		{"running", types.ProcessRunning, true},
		{"starting", types.ProcessStarting, true},
		{"error", types.ProcessError, false},
		{"stopped", types.ProcessStopped, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager("/nonexistent/ffmpeg-binary-for-test")
			stream := validStream()
			existing := &Stream{state: tc.state}
			m.streams[stream.ID] = existing
			started, err := m.Start(stream)
			if started == tc.shortcut {
				t.Fatalf("Start reported started=%t for a %s entry; "+
					"the caller would spawn a duplicate monitor or miss a failed relaunch", started, tc.name)
			}
			if !tc.shortcut {
				if err == nil {
					t.Errorf("Start took the already-active shortcut for a %s entry; "+
						"it must fall through to a relaunch", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("Start returned error: %v", err)
			}
			if m.streams[stream.ID] != existing {
				t.Errorf("Start replaced the existing stream entry")
			}
		})
	}
}

func TestMaybeEmitStableOnlyForSameRunningInstance(t *testing.T) {
	const id = "s1"
	for _, tc := range []struct {
		name     string
		setup    func(m *Manager, started *Stream)
		wantEmit bool
	}{
		{
			name: "same running instance emits",
			setup: func(m *Manager, started *Stream) {
				m.streams[id] = started
			},
			wantEmit: true,
		},
		{
			name: "different running instance does not emit",
			setup: func(m *Manager, _ *Stream) {
				m.streams[id] = &Stream{state: types.ProcessRunning}
			},
			wantEmit: false,
		},
		{
			name: "same instance no longer running does not emit",
			setup: func(m *Manager, started *Stream) {
				started.state = types.ProcessStopped
				m.streams[id] = started
			},
			wantEmit: false,
		},
		{
			name: "id removed does not emit",
			setup: func(_ *Manager, _ *Stream) {
			},
			wantEmit: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager("ffmpeg")
			var events []string
			m.SetEventCallback(func(_, _, _, event, _, _ string, _, _ int) {
				events = append(events, event)
			}, nil)
			started := &Stream{state: types.ProcessRunning}
			tc.setup(m, started)
			m.maybeEmitStable(id, started)
			emitted := slices.Contains(events, "stream_stable")
			if emitted != tc.wantEmit {
				t.Errorf("maybeEmitStable emitted=%v, want %v (events=%v)",
					emitted, tc.wantEmit, events)
			}
		})
	}
}

func TestEmitEventIncludesRuntimeStreamMode(t *testing.T) {
	t.Parallel()

	const id = "listener-1"
	m := NewManager("ffmpeg")
	m.streams[id] = &Stream{
		state: types.ProcessRunning,
		mode:  types.StreamModeListener,
	}

	var gotMode string
	m.SetEventCallback(func(_, _, mode, _, _, _ string, _, _ int) {
		gotMode = mode
	}, nil)

	m.emitEventWithMode(id, "", "stream_error", "Listener encoder failed", "boom", 0, 0)
	if gotMode != string(types.StreamModeListener) {
		t.Fatalf("mode = %q, want %q", gotMode, types.StreamModeListener)
	}
}

func TestClassifyStreamExit(t *testing.T) {
	t.Parallel()
	errFailed := errors.New("ffmpeg failed")
	tests := []struct {
		name  string
		mode  types.StreamMode
		err   error
		cause error
		want  streamExitClass
	}{
		{
			name: "caller failure uses retry path",
			mode: types.StreamModeCaller,
			err:  errFailed,
			want: streamExitFailure,
		},
		{
			name: "listener failure uses retry path",
			mode: types.StreamModeListener,
			err:  errFailed,
			want: streamExitFailure,
		},
		{
			name: "listener clean exit is treated as encoder failure",
			mode: types.StreamModeListener,
			want: streamExitFailure,
		},
		{
			name:  "intentional stop wins",
			mode:  types.StreamModeListener,
			err:   errFailed,
			cause: errStoppedByUser,
			want:  streamExitIntentionalStop,
		},
		{
			name: "caller clean exit stops normally",
			mode: types.StreamModeCaller,
			want: streamExitNormalStop,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := classifyStreamExit(tt.mode, tt.err, tt.cause)
			if got != tt.want {
				t.Fatalf("classifyStreamExit() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStartReportsNotStartedOnValidationError(t *testing.T) {
	m := NewManager("ffmpeg")
	invalid := &types.Stream{ID: "s1"} // Missing host, codec, and port.
	started, err := m.Start(invalid)
	if err == nil {
		t.Fatal("Start accepted an invalid stream")
	}
	if started {
		t.Error("Start reported started=true on validation failure")
	}
}

func TestStartKeepsFailedCallerLaunchForRetry(t *testing.T) {
	m := NewManager("/nonexistent/ffmpeg-binary-for-test")
	var events []string
	m.SetEventCallback(func(_, _, _, event, _, errMsg string, _, _ int) { events = append(events, event+": "+errMsg) }, nil)
	stream := validStream()
	started, err := m.Start(stream)
	if err == nil || !started {
		t.Fatalf("Start() = (%t, %v), want true and an error", started, err)
	}
	s := m.streams[stream.ID]
	want := []string{"stream_error: " + err.Error()}
	if s.state != types.ProcessError || s.lastError != err.Error() || s.retryCount != 1 ||
		s.backoff.Current() == types.InitialRetryDelay || !slices.Equal(events, want) {
		t.Fatalf("entry = %s %q retry %d backoff %s, events %q; want a failed run with error %q",
			s.state, s.lastError, s.retryCount, s.backoff.Current(), events, want)
	}
}

func TestCallerRetriesEncoderThatFailsToStart(t *testing.T) {
	path := fakeLongRunningExecutable(t)
	m := NewManager(path)
	cfg := validStream()
	if ok, err := m.Start(cfg); err != nil || !ok {
		t.Fatalf("Start() = %v, %v", ok, err)
	}
	entry := m.current(cfg.ID)
	entry.backoff = util.NewBackoff(time.Millisecond, time.Millisecond)
	startMonitor(t, m, cfg)
	// FFmpeg is missing for a while, as during an upgrade.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := entry.result.Kill(); err != nil {
		t.Fatal(err)
	}
	status := func() types.ProcessStatus { return m.Statuses(func(string) *types.Stream { return cfg })[cfg.ID] }
	waitUntil(t, "a failed restart in error", func() bool { return strings.HasPrefix(status().Error, "start ffmpeg") })
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "a retry once FFmpeg is back", func() bool { return status().State == types.ProcessRunning })
}

func TestMonitorLeavesAnotherStartAlone(t *testing.T) {
	m := NewManager("")
	cfg := validStream()
	failed := &Stream{state: types.ProcessError, backoff: util.NewBackoff(time.Millisecond, time.Millisecond)}
	starting := &Stream{state: types.ProcessStarting, backoff: util.NewBackoff(time.Millisecond, time.Millisecond)}
	m.streams[cfg.ID] = starting
	m.MonitorAndRetry(cfg.ID, failed, staticStreamContext{stream: cfg}, make(chan struct{}))
	if m.current(cfg.ID) != starting {
		t.Fatal("a late monitor removed another start's placeholder")
	}
}

func TestListenerStartFailureRemovesPlaceholder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ffmpeg string
		// occupyPort: the test holds the UDP port so the fanout bind fails.
		// Otherwise the port is free, the encoder launch fails and the fanout
		// must release the port again.
		occupyPort bool
	}{
		{"encoder launch fails", "/nonexistent/ffmpeg-binary-for-test", false},
		{"fanout bind fails", "unused-ffmpeg", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var port int
			if tc.occupyPort {
				// Bind port 0 and keep the socket, so no other process can take
				// the port between choosing and occupying it.
				conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
				if err != nil {
					t.Fatalf("ListenUDP() error = %v", err)
				}
				defer func() {
					if err := conn.Close(); err != nil {
						t.Fatalf("UDP Close() error = %v", err)
					}
				}()
				port = conn.LocalAddr().(*net.UDPAddr).Port
			} else {
				port = testnet.FreeUDPPort(t)
			}
			m := NewManager(tc.ffmpeg)
			stream := &types.Stream{
				ID:      "listener-1",
				Enabled: true,
				Mode:    types.StreamModeListener,
				Host:    "127.0.0.1",
				Port:    port,
				Codec:   types.CodecMP3,
			}
			started, err := m.Start(stream)
			if err == nil {
				t.Fatal("Start(listener) succeeded")
			}
			if started {
				t.Fatal("Start(listener) reported started=true after a failed start")
			}
			if _, exists := m.streams[stream.ID]; exists {
				t.Fatal("Start left a placeholder after a failed listener start")
			}
			if !tc.occupyPort {
				assertUDPPortAvailable(t, port)
			}
		})
	}
}

func TestStatusesSurfacesListenerDropsFromFanout(t *testing.T) {
	t.Parallel()
	const id = "listener-1"
	port := testnet.FreeUDPPort(t)
	fanout, err := srtfanout.NewServer(srtfanout.Config{
		StreamID:    id,
		BindHost:    "127.0.0.1",
		Port:        port,
		Latency:     50 * time.Millisecond,
		QueueChunks: 1,
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if err := fanout.Start(); err != nil {
		t.Fatalf("fanout Start() error = %v", err)
	}
	defer func() {
		fanout.Shutdown()
		if err := fanout.Wait(); err != nil {
			t.Fatalf("fanout Wait() error = %v", err)
		}
	}()
	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	defer func() {
		if err := conn.Close(); err != nil {
			t.Fatalf("subscriber Close() error = %v", err)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for fanout.ClientCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("subscriber never registered with the fanout")
		}
		time.Sleep(time.Millisecond)
	}
	// A one-chunk queue overflows when Write outpaces the subscriber's sender.
	chunk := make([]byte, 1316)
	for range 100000 {
		fanout.Write(chunk)
		if fanout.DropCount() > 0 {
			break
		}
	}
	wantDrops := fanout.DropCount()
	if wantDrops == 0 {
		t.Fatal("fanout dropped no chunks after 100000 writes to a one-chunk queue")
	}

	m := NewManager("ffmpeg")
	stream := &Stream{
		state:   types.ProcessRunning,
		mode:    types.StreamModeListener,
		fanout:  fanout,
		encoder: &encoderRun{},
	}
	// A distinct audioDrops value catches ListenerDrops wired to the wrong counter.
	stream.audioDrops.Store(7)
	m.streams[id] = stream

	status := m.Statuses(func(string) *types.Stream {
		return &types.Stream{ID: id, Mode: types.StreamModeListener, MaxRetries: 3}
	})[id]

	if status.ListenerDrops != wantDrops {
		t.Fatalf("ListenerDrops = %d, want %d (from fanout.DropCount())", status.ListenerDrops, wantDrops)
	}
	if status.AudioDrops != 7 {
		t.Fatalf("AudioDrops = %d, want 7 (must stay distinct from ListenerDrops)", status.AudioDrops)
	}
}

func TestWriteAudioFanOutListenerUsesBoundedEncoderQueue(t *testing.T) {
	t.Parallel()
	m := NewManager("ffmpeg")
	run := &encoderRun{audioCh: make(chan []byte, audioBufferSize)}
	stream := &Stream{
		state: types.ProcessRunning,
		mode:  types.StreamModeListener,
	}
	stream.encoder = run
	m.streams["listener-1"] = stream
	for _, chunk := range [][]byte{
		[]byte("one"),
		[]byte("two"),
		[]byte("three"),
		[]byte("four"),
		[]byte("five"),
		[]byte("six"),
	} {
		m.WriteAudioFanOut(chunk)
	}
	if got := len(run.audioCh); got != audioBufferSize {
		t.Fatalf("listener encoder queue len = %d, want %d", got, audioBufferSize)
	}
	if got := string(<-run.audioCh); got != "two" {
		t.Fatalf("oldest queued chunk = %q, want two", got)
	}
	if got := stream.audioDrops.Load(); got != 1 {
		t.Fatalf("audio drops = %d, want 1", got)
	}
}

func TestWriteAudioFanOutSharesOneCopyAcrossStreams(t *testing.T) {
	t.Parallel()
	m := NewManager("ffmpeg")
	add := func(id string, state types.ProcessState) chan []byte {
		ch := make(chan []byte, audioBufferSize)
		m.streams[id] = &Stream{state: state, mode: types.StreamModeCaller, audioCh: ch}
		return ch
	}
	chA := add("a", types.ProcessRunning)
	chB := add("b", types.ProcessRunning)
	chStopped := add("c", types.ProcessStopped)

	src := []byte{1, 2, 3, 4}
	m.WriteAudioFanOut(src)
	src[0] = 99 // Simulate distributor buffer reuse after enqueue.

	gotA := <-chA
	gotB := <-chB
	if !bytes.Equal(gotA, []byte{1, 2, 3, 4}) || !bytes.Equal(gotB, []byte{1, 2, 3, 4}) {
		t.Fatalf("streams saw mutated source: a=%v b=%v, want original bytes", gotA, gotB)
	}
	if &gotA[0] != &gotB[0] {
		t.Fatal("running streams did not share one copied slice")
	}
	if got := len(chStopped); got != 0 {
		t.Fatalf("stopped stream received %d chunks, want 0", got)
	}
}

func TestWriteAudioFanOutSharesOneCopyAcrossCallerAndListener(t *testing.T) {
	t.Parallel()
	m := NewManager("ffmpeg")
	callerCh := make(chan []byte, audioBufferSize)
	m.streams["caller"] = &Stream{
		state:   types.ProcessRunning,
		mode:    types.StreamModeCaller,
		audioCh: callerCh,
	}
	listenerRun := &encoderRun{audioCh: make(chan []byte, audioBufferSize)}
	listener := &Stream{
		state: types.ProcessRunning,
		mode:  types.StreamModeListener,
	}
	listener.encoder = listenerRun
	m.streams["listener"] = listener

	src := []byte{1, 2, 3, 4}
	m.WriteAudioFanOut(src)
	src[0] = 99 // Simulate distributor buffer reuse after enqueue.

	callerChunk := <-callerCh
	listenerChunk := <-listenerRun.audioCh
	if !bytes.Equal(callerChunk, []byte{1, 2, 3, 4}) ||
		!bytes.Equal(listenerChunk, []byte{1, 2, 3, 4}) {
		t.Fatalf("streams saw mutated source: caller=%v listener=%v, want original bytes",
			callerChunk, listenerChunk)
	}
	if &callerChunk[0] != &listenerChunk[0] {
		t.Fatal("caller and listener did not share one copied slice")
	}
}

func TestWriteAudioFanOutAllocationContract(t *testing.T) {
	for _, count := range []int{0, 16} {
		m := NewManager("ffmpeg")
		channels := make([]chan []byte, count)
		for i := range channels {
			channels[i] = make(chan []byte, audioBufferSize)
			m.streams[strconv.Itoa(i)] = &Stream{state: types.ProcessRunning, mode: types.StreamModeCaller, audioCh: channels[i]}
		}
		pcm := make([]byte, 20*1024)
		allocs := testing.AllocsPerRun(50, func() {
			m.WriteAudioFanOut(pcm)
			for _, ch := range channels {
				<-ch
			}
		})
		want := min(float64(count), 1)
		if allocs != want {
			t.Fatalf("WriteAudioFanOut(%d streams) allocations = %.1f, want %.1f", count, allocs, want)
		}
	}
}

func TestMonitorListenerEncoderRetriesAndStopsFanoutOnExhaustion(t *testing.T) {
	ffmpegPath := fakeLongRunningExecutable(t)
	port := testnet.FreeUDPPort(t)
	m := NewManager(ffmpegPath)
	stream := &types.Stream{
		ID:         "listener-retry",
		Enabled:    true,
		Mode:       types.StreamModeListener,
		Host:       "127.0.0.1",
		Port:       port,
		Codec:      types.CodecMP3,
		MaxRetries: 1,
	}
	started, err := m.Start(stream)
	if err != nil {
		t.Fatalf("Start(listener) error = %v", err)
	}
	if !started {
		t.Fatal("Start(listener) reported started=false")
	}
	assertUDPPortUnavailable(t, port)
	m.mu.Lock()
	managed := m.streams[stream.ID]
	managed.backoff = util.NewBackoff(500*time.Millisecond, 500*time.Millisecond)
	m.mu.Unlock()
	stopChan := make(chan struct{})
	t.Cleanup(func() {
		close(stopChan)
		if err := m.Stop(stream.ID); err != nil {
			t.Fatalf("Stop(listener) cleanup error = %v", err)
		}
	})
	ctx := staticStreamContext{stream: stream}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.MonitorAndRetry(stream.ID, m.current(stream.ID), ctx, stopChan)
	}()
	firstRun := waitListenerRun(t, m, stream.ID, nil)
	if err := firstRun.result.Kill(); err != nil {
		t.Fatalf("first encoder Kill() error = %v", err)
	}
	waitStatus(t, m, stream.ID, func(status types.ProcessStatus) bool {
		return status.State == types.ProcessRunning && !status.EncoderRunning
	}, "listener encoder to stop while fanout remains running")
	assertUDPPortUnavailable(t, port)
	secondRun := waitListenerRun(t, m, stream.ID, firstRun)
	if err := secondRun.result.Kill(); err != nil {
		t.Fatalf("second encoder Kill() error = %v", err)
	}
	waitStatus(t, m, stream.ID, func(status types.ProcessStatus) bool {
		return status.State == types.ProcessError && !status.EncoderRunning
	}, "listener retry exhaustion to mark the stream errored")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MonitorAndRetry did not return after listener retry exhaustion")
	}
	assertUDPPortAvailable(t, port)
}
func TestMonitorListenerEncoderReleasesBlockedWriterAfterStdoutEnds(t *testing.T) {
	origSignalTimeout := encoderRunSignalTimeout
	origKillTimeout := encoderRunKillTimeout
	encoderRunSignalTimeout = 50 * time.Millisecond
	encoderRunKillTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		encoderRunSignalTimeout = origSignalTimeout
		encoderRunKillTimeout = origKillTimeout
	})
	ffmpegPath, closeStdoutPath := fakeBlockedListenerEncoderExecutable(t)
	port := testnet.FreeUDPPort(t)
	m := NewManager(ffmpegPath)
	var eventMu sync.Mutex
	var events []streamEventForTest
	m.SetEventCallback(func(_, _, mode, event, message, _ string, _, _ int) {
		eventMu.Lock()
		defer eventMu.Unlock()
		events = append(events, streamEventForTest{
			mode:    mode,
			event:   event,
			message: message,
		})
	}, nil)
	stream := &types.Stream{
		ID:         "listener-blocked-writer",
		Enabled:    true,
		Mode:       types.StreamModeListener,
		Host:       "127.0.0.1",
		Port:       port,
		Codec:      types.CodecMP3,
		MaxRetries: 1,
	}
	started, err := m.Start(stream)
	if err != nil {
		t.Fatalf("Start(listener) error = %v", err)
	}
	if !started {
		t.Fatal("Start(listener) reported started=false")
	}
	assertUDPPortUnavailable(t, port)
	m.mu.Lock()
	managed := m.streams[stream.ID]
	managed.backoff = util.NewBackoff(10*time.Millisecond, 10*time.Millisecond)
	m.mu.Unlock()
	stopChan := make(chan struct{})
	t.Cleanup(func() {
		close(stopChan)
		if err := m.Stop(stream.ID); err != nil {
			t.Fatalf("Stop(listener) cleanup error = %v", err)
		}
	})
	ctx := staticStreamContext{stream: stream}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.MonitorAndRetry(stream.ID, m.current(stream.ID), ctx, stopChan)
	}()
	run := waitListenerRun(t, m, stream.ID, nil)
	m.WriteAudioFanOut(bytes.Repeat([]byte{1}, 8*1024*1024))
	waitForListenerWriterToTakeAudio(t, run)
	if err := os.WriteFile(closeStdoutPath, []byte("close"), 0o600); err != nil {
		t.Fatalf("WriteFile(close stdout marker) error = %v", err)
	}
	secondRun := waitListenerRun(t, m, stream.ID, run)
	if secondRun == run {
		t.Fatal("listener retry reused the failed encoder run")
	}
	waitForStreamEventCount(t, &eventMu, &events, "stream_started", 2)
	eventMu.Lock()
	lastStarted := lastStreamEvent(events, "stream_started")
	eventMu.Unlock()
	if lastStarted.mode != string(types.StreamModeListener) {
		t.Fatalf("restart event mode = %q, want %q", lastStarted.mode, types.StreamModeListener)
	}
	if lastStarted.message != "Listening on "+stream.Endpoint() {
		t.Fatalf("restart event message = %q, want listener endpoint", lastStarted.message)
	}
	statuses := m.Statuses(func(string) *types.Stream {
		return stream
	})
	status := statuses[stream.ID]
	if status.State != types.ProcessRunning {
		t.Fatalf("listener state = %q, want %q", status.State, types.ProcessRunning)
	}
	if !status.EncoderRunning {
		t.Fatal("listener encoder is not running after retry")
	}
	if status.RetryCount != 1 {
		t.Fatalf("listener retry count = %d, want 1", status.RetryCount)
	}
	select {
	case <-done:
		t.Fatal("MonitorAndRetry returned while listener retry should keep monitoring")
	default:
	}
	assertUDPPortUnavailable(t, port)
}

type streamEventForTest struct {
	mode    string
	event   string
	message string
	err     string
}

func waitForStreamEventCount(
	t *testing.T,
	mu *sync.Mutex,
	events *[]streamEventForTest,
	eventName string,
	want int,
) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := 0
		for i := range *events {
			if (*events)[i].event == eventName {
				count++
			}
		}
		mu.Unlock()
		if count >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d %q events", want, eventName)
}

func lastStreamEvent(events []streamEventForTest, eventName string) streamEventForTest {
	for _, event := range slices.Backward(events) {
		if event.event == eventName {
			return event
		}
	}
	return streamEventForTest{}
}

func fakeLongRunningExecutable(t *testing.T) string {
	t.Helper()
	return writeFakeFFmpeg(t, "#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 1; done\n")
}

func writeFakeFFmpeg(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-ffmpeg")
	//nolint:gosec // Test helper must be executable and lives in t.TempDir().
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake ffmpeg) error = %v", err)
	}
	return path
}
func fakeBlockedListenerEncoderExecutable(t *testing.T) (path, closeStdoutPath string) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "fake-ffmpeg")
	closeStdoutPath = filepath.Join(dir, "close-stdout")
	t.Setenv("FAKE_FFMPEG_CLOSE_STDOUT", closeStdoutPath)
	script := `#!/bin/sh
trap 'exit 0' TERM INT
while [ ! -f "$FAKE_FFMPEG_CLOSE_STDOUT" ]; do
	sleep 0.01
done
rm -f "$FAKE_FFMPEG_CLOSE_STDOUT"
exec 1>&-
while :; do
	sleep 1
done
`
	//nolint:gosec // Test helper must be executable and lives in t.TempDir().
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake ffmpeg) error = %v", err)
	}
	return path, closeStdoutPath
}
func assertUDPPortAvailable(t *testing.T, port int) {
	t.Helper()
	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		t.Fatalf("UDP port %d is not available after cleanup: %v", port, err)
	}
	_ = conn.Close()
}
func assertUDPPortUnavailable(t *testing.T, port int) {
	t.Helper()
	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	conn, err := net.ListenUDP("udp", addr)
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Fatalf("UDP Close() error = %v", closeErr)
		}
		t.Fatalf("UDP port %d is available while fanout should own it", port)
	}
}
func waitListenerRun(t *testing.T, m *Manager, streamID string, previous *encoderRun) *encoderRun {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		stream := m.streams[streamID]
		m.mu.RUnlock()
		if stream != nil {
			stream.encoderMu.RLock()
			run := stream.encoder
			stream.encoderMu.RUnlock()
			if run != nil && run != previous {
				return run
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for listener encoder run after %p", previous)
	return nil
}
func waitForListenerWriterToTakeAudio(t *testing.T, run *encoderRun) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(run.audioCh) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for listener writer to take queued audio")
}
func waitStatus(
	t *testing.T,
	m *Manager,
	streamID string,
	match func(types.ProcessStatus) bool,
	desc string,
) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		statuses := m.Statuses(func(string) *types.Stream {
			return &types.Stream{ID: streamID, Mode: types.StreamModeListener, MaxRetries: 1}
		})
		status, ok := statuses[streamID]
		if ok && match(status) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type staticStreamContext struct {
	stream *types.Stream
}

func (c staticStreamContext) Stream(streamID string) *types.Stream {
	if c.stream != nil && c.stream.ID == streamID {
		return c.stream
	}
	return nil
}
func (c staticStreamContext) IsRunning() bool {
	return true
}
