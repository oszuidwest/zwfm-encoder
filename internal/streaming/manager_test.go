package streaming

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

func validStream() *types.Stream {
	return &types.Stream{
		ID:      "s1",
		Enabled: true,
		Host:    "localhost",
		Port:    9000,
		Codec:   types.CodecMP3,
	}
}

func TestStartCallerWhoseEncoderCannotStart(t *testing.T) {
	const absent = "absent"
	for state, wantStart := range map[types.ProcessState]bool{
		absent:                true,
		types.ProcessRunning:  false,
		types.ProcessStarting: false,
		types.ProcessError:    true,
		types.ProcessStopped:  true,
	} {
		t.Run(string(state), func(t *testing.T) {
			m := NewManagerWith(failingStart)
			events := recordStreamEvents(m)
			stream := validStream()
			existing := &Stream{state: state}
			if state != absent {
				m.streams[stream.ID] = existing
			}
			started, err := m.Start(stream)
			if started != wantStart || (err != nil) != wantStart {
				t.Fatalf("Start() = (%t, %v), want started=%t and error present=%t", started, err, wantStart, wantStart)
			}
			if !wantStart {
				if m.current(stream.ID) != existing {
					t.Fatal("Start replaced the active entry")
				}
				return
			}

			if got := m.Statuses()[stream.ID]; got.State != types.ProcessError || got.Error != err.Error() || got.RetryCount != 1 {
				t.Fatalf("failed launch status = %+v, want first failure with %q", got, err)
			}
			if delay := m.current(stream.ID).backoff.Current(); delay < 2*types.InitialRetryDelay {
				t.Fatalf("backoff after failed launch = %s", delay)
			}
			if names := events.names(); !slices.Equal(names, []string{"stream_error"}) || events.last("stream_error").err != err.Error() {
				t.Fatalf("launch events = %+v, want one stream_error with %q", events.events, err)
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
			m := NewManager()
			var events []string
			m.SetEventCallback(func(_, _, _, event, _, _ string, _ int) {
				events = append(events, event)
			}, nil)
			started := &Stream{state: types.ProcessRunning}
			tc.setup(m, started)
			m.maybeEmitStable(id, started, t.Context())
			emitted := slices.Contains(events, "stream_stable")
			if emitted != tc.wantEmit {
				t.Errorf("maybeEmitStable emitted=%v, want %v (events=%v)",
					emitted, tc.wantEmit, events)
			}
		})
	}
}

func TestCallerIsStableOnlyWithItsConnection(t *testing.T) {
	for connect, want := range map[bool][]string{
		true:  {"stream_started", "stream_stable"},
		false: {"stream_started"},
	} {
		t.Run("connect="+strconv.FormatBool(connect), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				dial := gatedDial(newFakeConn(), release)
				if !connect {
					dial = func(context.Context) (srt.Conn, error) { <-release; return nil, errors.New("lookup timeout") }
				}
				m := NewManagerWith(fakeStart(longRunning))
				events := recordStreamEvents(m)
				cfg := validStream()
				placeholder, ctx, _ := m.claimStream(cfg, cfg.ModeOrDefault(), nil, nil)
				if _, err := m.startCaller(ctx, cfg, placeholder, dial); err != nil {
					t.Fatal(err)
				}
				defer m.Stop(cfg.ID)
				time.Sleep(2 * types.StableThreshold)
				if m.Statuses()[cfg.ID].Stable || len(events.names()) != 1 {
					t.Errorf("stable = true or events %v while the dial is held", events.names())
				}
				close(release)
				synctest.Wait()
				if stable := m.Statuses()[cfg.ID].Stable; stable != connect || !slices.Equal(events.names(), want) {
					t.Fatalf("stable = %t, events %v after the dial returned; want %t, %v", stable, events.names(), connect, want)
				}
			})
		})
	}
}

// A run that fails before the check is never stable; one that fails during stream_stable yields to a Stop.
func TestCallerFailingAroundStableCheck(t *testing.T) {
	for failOn, want := range map[string][]string{"stream_started": {"stream_started", "stream_stopped"}, "stream_stable": {"stream_started", "stream_stable", "stream_stopped"}} {
		for range 20 { // a select picks at random
			synctest.Test(t, func(t *testing.T) {
				conn, cfg := newFakeConn(), validStream()
				m := NewManagerWith(fakeStart(longRunning))
				events := recordStreamEvents(m)
				record := m.onEvent
				m.onEvent = func(id, name, mode, event, message, errMsg string, retries int) {
					record(id, name, mode, event, message, errMsg, retries)
					if event == failOn {
						close(conn.hangup)
						time.Sleep(types.StableThreshold + time.Second)
						go m.Stop(id) // it waits for a stream_stable this callback is logging
						time.Sleep(time.Second)
					}
				}
				placeholder, ctx, _ := m.claimStream(cfg, cfg.ModeOrDefault(), nil, nil)
				_, _ = m.startCaller(ctx, cfg, placeholder, connectedDial(conn))
				startMonitor(t, m, cfg)
				time.Sleep(3 * types.StableThreshold)
				if !slices.Equal(events.names(), want) {
					t.Fatalf("failing on %s logged %v, want %v", failOn, events.names(), want)
				}
			})
		}
	}
}

// A Stop logs stream_stopped after an event already on its way to the event log.
func TestStopDuringEventLogsStoppedLast(t *testing.T) {
	for _, during := range []string{"stream_stable", "stream_error", "stream_retry"} {
		t.Run(during, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, cfg := newFakeConn(), validStream()
				m := NewManagerWith(fakeStart(longRunning))
				events := recordStreamEvents(m)
				record := m.onEvent
				m.onEvent = func(id, name, mode, event, message, errMsg string, retries int) {
					if event == "stream_started" && during != "stream_stable" {
						close(conn.hangup)
					}
					if event == during {
						go m.Stop(id)
						time.Sleep(time.Minute)
					}
					record(id, name, mode, event, message, errMsg, retries)
				}
				placeholder, ctx, _ := m.claimStream(cfg, cfg.ModeOrDefault(), nil, nil)
				_, _ = m.startCaller(ctx, cfg, placeholder, connectedDial(conn))
				startMonitor(t, m, cfg)
				time.Sleep(3 * time.Minute)
				want := []string{"stream_started", during, "stream_stopped"}
				if during == "stream_retry" {
					want = []string{"stream_started", "stream_error", during, "stream_stopped"}
				}
				if !slices.Equal(events.names(), want) {
					t.Fatalf("Stop during %s logged %v, want %v", during, events.names(), want)
				}
			})
		})
	}
}

func TestStopDuringFailedStartLogsStoppedLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManagerWith(failingStart)
		events := recordStreamEvents(m)
		record := m.onEvent
		m.onEvent = func(id, name, mode, event, message, errMsg string, retries int) {
			if event == "stream_error" {
				go m.Stop(id)
				time.Sleep(time.Minute)
			}
			record(id, name, mode, event, message, errMsg, retries)
		}
		_, _ = m.Start(validStream())
		time.Sleep(time.Minute)
		if want := []string{"stream_error", "stream_stopped"}; !slices.Equal(events.names(), want) {
			t.Fatalf("Stop during a failed start logged %v, want %v", events.names(), want)
		}
	})
}

func TestStopDuringListenerEventLogsStoppedLast(t *testing.T) {
	for _, want := range [][]string{
		{"stream_started", "stream_error", "stream_stopped"},
		{"stream_started", "stream_error", "stream_retry", "stream_stopped"},
	} {
		during := want[len(want)-2]
		t.Run(during, func(t *testing.T) {
			stream := validStream()
			stream.Mode, stream.Host, stream.Port = types.StreamModeListener, "127.0.0.1", testnet.FreeUDPPort(t)
			m := NewManagerWith(fakeStart(longRunning))
			events := recordStreamEvents(m)
			record := m.onEvent
			m.onEvent = func(id, name, mode, event, message, errMsg string, retries int) {
				if event == during {
					go m.Stop(id)
					time.Sleep(500 * time.Millisecond)
				}
				record(id, name, mode, event, message, errMsg, retries)
			}
			if started, err := m.Start(stream); err != nil || !started {
				t.Fatalf("Start() = %v, %v; want started", started, err)
			}
			done := startMonitor(t, m, stream)
			if err := waitListenerRun(t, m, stream.ID, nil).result.Kill(); err != nil {
				t.Fatalf("encoder Kill() error = %v", err)
			}
			waitMonitorDone(t, done)
			events.waitFor(t, "stream_stopped", 1)
			if got := events.names(); !slices.Equal(got, want) {
				t.Fatalf("Stop during %s logged %v, want %v", during, got, want)
			}
		})
	}
}

func TestEmitEventIncludesRuntimeStreamMode(t *testing.T) {
	t.Parallel()

	const id = "listener-1"
	m := NewManager()
	m.streams[id] = &Stream{
		state: types.ProcessRunning,
		mode:  types.StreamModeListener,
	}

	var gotMode string
	m.SetEventCallback(func(_, _, mode, _, _, _ string, _ int) {
		gotMode = mode
	}, nil)

	m.emitEventWithMode(id, "", "stream_error", "Listener encoder failed", "boom", 0)
	if gotMode != string(types.StreamModeListener) {
		t.Fatalf("mode = %q, want %q", gotMode, types.StreamModeListener)
	}
}

func TestFanOutSkipsListenerBetweenEncoderRuns(t *testing.T) {
	m := NewManager()
	m.streams["listener-1"] = &Stream{state: types.ProcessRunning, mode: types.StreamModeListener}
	m.WriteAudioFanOutShared(func() []byte { t.Error("copied a chunk for a listener without an encoder run"); return nil })
}

func TestClassifyStreamExit(t *testing.T) {
	t.Parallel()
	errFailed := errors.New("encoder failed")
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
	m := NewManager()
	invalid := &types.Stream{ID: "s1"} // Missing host, codec, and port.
	started, err := m.Start(invalid)
	if err == nil {
		t.Fatal("Start accepted an invalid stream")
	}
	if started {
		t.Error("Start reported started=true on validation failure")
	}
}

func TestListenerStartFailureIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start StartEncoderFunc
		// occupyPort: the test holds the UDP port so the fanout bind fails.
		// Otherwise the port is free, the encoder launch fails and the fanout
		// must release the port again.
		occupyPort bool
	}{
		{"encoder launch fails", failingStart, false},
		{"fanout bind fails", fakeStart(longRunning), true},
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
			m := NewManagerWith(tc.start)
			events := recordStreamEvents(m)
			stream := &types.Stream{
				ID:      "listener-1",
				Enabled: true,
				Mode:    types.StreamModeListener,
				Host:    "127.0.0.1",
				Port:    port,
				Codec:   types.CodecMP3,
			}
			if started, err := m.Start(stream); err == nil || !started || m.Statuses()[stream.ID].State != types.ProcessError {
				t.Fatalf("Start(listener) = %t, %v; want the failed start kept in error", started, err)
			}
			if !tc.occupyPort {
				assertUDPPortAvailable(t, port)
			}
			m.current(stream.ID).backoff = util.NewBackoff(10*time.Millisecond, 10*time.Millisecond)
			startMonitor(t, m, stream)
			events.waitFor(t, "stream_error", 2) // The monitor retries the failed start.
		})
	}
}

func TestStatusesSurfacesListenerDropsFromFanout(t *testing.T) {
	const id = "listener-1"
	port := testnet.FreeUDPPort(t) // Keep this test serial.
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

	m := NewManager()
	stream := &Stream{
		state:   types.ProcessRunning,
		mode:    types.StreamModeListener,
		fanout:  fanout,
		encoder: &encoderRun{},
	}
	// A distinct audioDrops value catches ListenerDrops wired to the wrong counter.
	stream.audioDrops.Store(7)
	m.streams[id] = stream

	status := m.Statuses()[id]

	if status.ListenerDrops != wantDrops {
		t.Fatalf("ListenerDrops = %d, want %d (from fanout.DropCount())", status.ListenerDrops, wantDrops)
	}
	if status.AudioDrops != 7 {
		t.Fatalf("AudioDrops = %d, want 7 (must stay distinct from ListenerDrops)", status.AudioDrops)
	}
}

func TestWriteAudioFanOutListenerUsesBoundedEncoderQueue(t *testing.T) {
	t.Parallel()
	m := NewManager()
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

func TestListenerWriterWarnsOnlyWhenNotStopped(t *testing.T) {
	defer log.SetOutput(log.Writer()) // Uses the standard logger, so keep this test serial.
	for _, cause := range []error{errStoppedByUser, proctest.ErrKilled} {
		var logs bytes.Buffer
		log.SetOutput(&logs)
		run := &encoderRun{result: proctest.Start(t.Context(), proctest.Behavior{RejectStdin: true}), audioCh: make(chan []byte, 1)}
		run.result.Cancel(cause)
		run.audioCh <- []byte{1}
		close(run.audioCh)
		run.wg.Add(1)
		new(Manager).runListenerWriter("pcm-listener", run)
		if warned := bytes.Contains(logs.Bytes(), []byte("WARN listener encoder stdin write failed")); warned != errors.Is(cause, proctest.ErrKilled) {
			t.Errorf("cause %v: logs = %q", cause, logs.String())
		}
	}
}

func TestWriteAudioFanOutSharesOneCopyAcrossStreams(t *testing.T) {
	t.Parallel()
	m := NewManager()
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
	m := NewManager()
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
		m := NewManager()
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

func TestCallerKeepsRetryingPastOldLimit(t *testing.T) {
	var phase atomic.Int32
	starts := [...]StartEncoderFunc{fakeStart(exitsAtOnce), failingStart, fakeStart(longRunning)}
	start := func(ctx context.Context, stream *types.Stream) (proc.Process, error) {
		return starts[phase.Load()](ctx, stream)
	}
	stream := validStream()
	m, _ := startStreamWith(t, start, stream)
	m.mu.Lock()
	m.streams[stream.ID].retryCount = 99 // The limit retrying used to stop at.
	m.streams[stream.ID].backoff = util.NewBackoff(time.Millisecond, time.Millisecond)
	m.mu.Unlock()
	startMonitor(t, m, stream)
	waitUntil(t, "a restart past the old limit", func() bool { return m.RetryCount(stream.ID) > 100 })

	phase.Store(1)
	waitStatus(t, m, stream.ID, func(status types.ProcessStatus) bool {
		return status.Error == errEncoderStart.Error()
	}, "a restart while the encoder cannot start")
	phase.Store(2)
	waitUntil(t, "recovery once the encoder starts", func() bool { return m.Statuses()[stream.ID].State == types.ProcessRunning })
}

func TestMonitorListenerEncoderRetriesWhileFanoutKeepsPort(t *testing.T) {
	port := testnet.FreeUDPPort(t)
	m := NewManagerWith(fakeStart(longRunning))
	stream := &types.Stream{
		ID:      "listener-retry",
		Enabled: true,
		Mode:    types.StreamModeListener,
		Host:    "127.0.0.1",
		Port:    port,
		Codec:   types.CodecMP3,
	}
	if started, err := m.Start(stream); err != nil || !started {
		t.Fatalf("Start(listener) = %t, %v; want started", started, err)
	}
	assertUDPPortUnavailable(t, port)
	m.current(stream.ID).backoff = util.NewBackoff(500*time.Millisecond, 500*time.Millisecond)
	startMonitor(t, m, stream)
	firstRun := waitListenerRun(t, m, stream.ID, nil)
	if err := firstRun.result.Kill(); err != nil {
		t.Fatalf("first encoder Kill() error = %v", err)
	}
	waitStatus(t, m, stream.ID, func(status types.ProcessStatus) bool {
		return status.State == types.ProcessRunning && !status.EncoderRunning
	}, "listener encoder to stop while fanout remains running")
	assertUDPPortUnavailable(t, port)
	waitListenerRun(t, m, stream.ID, firstRun)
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
	port := testnet.FreeUDPPort(t)
	stream := &types.Stream{
		ID:      "listener-blocked-writer",
		Enabled: true,
		Mode:    types.StreamModeListener,
		Host:    "127.0.0.1",
		Port:    port,
		Codec:   types.CodecMP3,
	}
	m, events := startStreamWith(t, fakeStart(proctest.Behavior{IgnoreStdinEnd: true, TrapSignal: true, BlockStdin: true}), stream)
	assertUDPPortUnavailable(t, port)
	m.current(stream.ID).backoff = util.NewBackoff(10*time.Millisecond, 10*time.Millisecond)
	done := startMonitor(t, m, stream)
	run := waitListenerRun(t, m, stream.ID, nil)
	m.WriteAudioFanOut([]byte{1})
	waitForListenerWriterToTakeAudio(t, run)
	run.result.(*proctest.Fake).CloseStdout()
	waitListenerRun(t, m, stream.ID, run)
	events.waitFor(t, "stream_started", 2)
	wantMessage := "Listening on " + stream.Endpoint()
	if got := events.last("stream_started"); got.mode != string(types.StreamModeListener) || got.message != wantMessage {
		t.Fatalf("restart event = %+v, want listener mode and message %q", got, wantMessage)
	}
	status := m.Statuses()[stream.ID]
	if status.State != types.ProcessRunning || !status.EncoderRunning || status.RetryCount != 1 {
		t.Fatalf("listener status after retry = %+v, want running with an active encoder and one retry", status)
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
		statuses := m.Statuses()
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
