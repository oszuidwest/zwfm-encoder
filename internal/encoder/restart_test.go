package encoder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// startDanteEncoder starts an encoder in a synctest bubble. Its first source
// finishes teardown when firstDone closes; later sources finish on cancel.
func startDanteEncoder(t *testing.T, firstDone func(context.Context) <-chan struct{}) (*Encoder, *atomic.Int32) {
	t.Helper()
	e := newSourceLifecycleTestEncoder(t)
	e.config.Audio.Input = "dante://tx/Left/Right"
	opens := new(atomic.Int32)
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		done := ctx.Done()
		if opens.Add(1) == 1 {
			done = firstDone(ctx)
		}
		return pipeDanteSource(ctx, done), nil
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return e, opens
}

// slowTeardown finishes a source's teardown delay after its cancellation.
func slowTeardown(delay time.Duration) func(context.Context) <-chan struct{} {
	return func(ctx context.Context) <-chan struct{} {
		done := make(chan struct{})
		go func() { <-ctx.Done(); time.Sleep(delay); close(done) }()
		return done
	}
}

// heldTeardown finishes teardown only when release closes.
func heldTeardown(release chan struct{}) func(context.Context) <-chan struct{} {
	return func(context.Context) <-chan struct{} { return release }
}

func TestRestartWaitsForActualSourceTeardown(t *testing.T) {
	t.Parallel()
	for _, delay := range []time.Duration{sourceShutdownTimeout - 50*time.Millisecond, sourceShutdownTimeout + 50*time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, opens := startDanteEncoder(t, slowTeardown(delay))
				started := time.Now()
				if err := e.Restart(); err != nil {
					t.Fatalf("Restart after slow teardown: %v", err)
				}
				synctest.Wait()
				if e.State() != types.StateRunning || opens.Load() != 2 || time.Since(started) < delay {
					t.Fatalf("state=%s, opens=%d, elapsed=%s; want one replacement after teardown", e.State(), opens.Load(), time.Since(started))
				}
			})
		})
	}
}

// waitNoError waits for an operation that must succeed.
func waitNoError(t *testing.T, result <-chan error) {
	t.Helper()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestRestartWaitsForAnAlreadyRunningStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, opens := startDanteEncoder(t, slowTeardown(types.ShutdownTimeout+50*time.Millisecond))
		stopped := make(chan error, 1)
		go func() { stopped <- e.Stop() }()
		synctest.Wait()
		if err := e.Restart(); err != nil {
			t.Fatalf("Restart during Stop: %v", err)
		}
		waitNoError(t, stopped)
		synctest.Wait()
		if e.State() != types.StateRunning || opens.Load() != 2 {
			t.Fatalf("state=%s, opens=%d; want one replacement", e.State(), opens.Load())
		}
	})
}

func TestRestartFailureIsPublishedToStatus(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := newSourceLifecycleTestEncoder(t)
		e.config.Audio.Input = ""
		if err := e.Restart(); !errors.Is(err, ErrNoAudioInput) {
			t.Fatalf("Restart = %v, want no audio input", err)
		}
		if got := e.Status().LastError; !strings.Contains(got, "restart") || !strings.Contains(got, ErrNoAudioInput.Error()) {
			t.Fatalf("operator-visible error = %q, want failed restart reason", got)
		}
	})
}

func TestExplicitStopSupersedesRestartsWaitingForTeardown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e, opens := startDanteEncoder(t, heldTeardown(release))
		first, queued, stopped := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { first <- e.Restart() }()
		synctest.Wait()
		go func() { queued <- e.Restart() }()
		synctest.Wait()
		go func() { stopped <- e.Stop() }()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("Stop during a stop returned before the source finished its teardown: %v", err)
		default:
		}
		close(release)
		waitNoError(t, stopped)
		waitNoError(t, first)
		waitNoError(t, queued)
		synctest.Wait()
		if e.State() != types.StateStopped || opens.Load() != 1 {
			t.Fatalf("state=%s, opens=%d; explicit Stop must supersede both pending restarts", e.State(), opens.Load())
		}
	})
}

func TestRestartDeadlineDoesNotStartOverAnUnfinishedSource(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e, _ := startDanteEncoder(t, heldTeardown(release))
		started := time.Now()
		err := e.Restart()
		close(release)
		if err == nil || time.Since(started) != sourceShutdownTimeout+restartTimeout {
			t.Fatalf("Restart = %v after %s, want teardown deadline", err, time.Since(started))
		}
		if !strings.Contains(e.Status().LastError, "restart") {
			t.Fatal("restart timeout was not published to operator status")
		}
		synctest.Wait()
		if e.State() != types.StateStopped || e.sourceRunID != 1 {
			t.Fatal("restart deadline overlapped source runs")
		}
	})
}

func TestConcurrentRestartsBothSucceed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(time.Second))
		results := make(chan error, 2)
		go func() { results <- e.Restart() }()
		go func() { results <- e.Restart() }()
		err := errors.Join(<-results, <-results)
		synctest.Wait()
		if err != nil || e.State() != types.StateRunning {
			t.Fatalf("err=%v state=%s; want two serialized restarts", err, e.State())
		}
	})
}

// holdRestartGate keeps background requests queued until the caller releases them.
func holdRestartGate(e *Encoder) func() {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	e.restartGate = gate
	return func() { <-gate }
}

func TestStopAfterBackgroundRestartRequestWins(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, opens := startDanteEncoder(t, slowTeardown(0))
		release := holdRestartGate(e)
		e.RestartInBackground()
		err := e.Stop()
		release()
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if e.State() != types.StateStopped || opens.Load() != 1 {
			t.Fatalf("state=%s, opens=%d; a Stop after the restart request must win", e.State(), opens.Load())
		}
	})
}

// countingLog counts records with one message.
type countingLog struct {
	slog.Handler
	message string
	count   atomic.Int32
}

//nolint:gocritic // slog.Handler requires the record to be passed by value.
func (h *countingLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.message {
		h.count.Add(1)
	}
	return h.Handler.Handle(ctx, record)
}

func TestBackgroundRestartRequestsCollapseIntoOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(0))
		stops := &countingLog{Handler: slog.NewTextHandler(io.Discard, nil), message: "source capture stopped gracefully"}
		setLogHandler(t, stops)
		release := holdRestartGate(e)
		for range 5 {
			e.RestartInBackground()
		}
		release()
		synctest.Wait()
		// The first restart and one more for the requests queued behind it.
		if e.State() != types.StateRunning || stops.count.Load() != 2 {
			t.Fatalf("state=%s, stop cycles=%d; want queued requests to collapse into one restart", e.State(), stops.count.Load())
		}
	})
}

func TestRestartOfDisabledStreamLogsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(0))
		failures := &countingLog{Handler: slog.NewTextHandler(io.Discard, nil), message: "failed to restart stream"}
		setLogHandler(t, failures)
		stream := types.Stream{Host: "127.0.0.1", Port: 9000, Codec: types.CodecMP3}
		if err := e.config.AddStream(&stream); err != nil {
			t.Fatal(err)
		}
		stream.Enabled = false
		if err := e.config.UpdateStream(&stream, false); err != nil {
			t.Fatal(err)
		}
		e.RestartStream(stream.ID)
		time.Sleep(testStreamRestartDelay)
		synctest.Wait()
		if failures.count.Load() != 0 {
			t.Fatalf("restart of a disabled stream logged %d failures", failures.count.Load())
		}
	})
}

func TestSlowRestartIsReportedWhileItWaits(t *testing.T) {
	t.Parallel()
	for _, generation := range []uint64{0, 1} { // 1 as after an operator Stop and Start.
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			e, _ := startDanteEncoder(t, heldTeardown(release))
			e.mu.Lock()
			e.lifecycleGeneration = generation
			e.mu.Unlock()
			done := make(chan error, 1)
			go func() { done <- e.Restart() }()
			time.Sleep(restartTimeout + time.Millisecond)
			synctest.Wait()
			if got := e.Status().LastError; !strings.Contains(got, "still waiting for the previous input") {
				t.Fatalf("generation %d: last error while the restart waits = %q, want it to say so", generation, got)
			}
			close(release)
			waitNoError(t, done)
			if got := e.Status().LastError; got != "" {
				t.Fatalf("generation %d: last error after the restart = %q, want the notice gone", generation, got)
			}
		})
	}
}

// R1: restarts, also a failed one, leave recordings alone; Stop ends them.
func TestRestartsKeepRecordingsRunning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(0))
		probe := &types.Recorder{
			ID: "probe", Name: "probe", Enabled: true, Codec: types.CodecPCM,
			RecordingMode: types.RecordingOnDemand, StorageMode: types.StorageLocal, LocalPath: os.DevNull,
		}
		if err := e.recordingManager.AddRecorder(probe); err != nil {
			t.Fatal(err)
		}
		if err := e.recordingManager.StartRecorder(probe.ID); err != nil {
			t.Fatal(err)
		}
		state := func() types.ProcessState { synctest.Wait(); return e.recordingManager.Statuses()[probe.ID].State }
		if got := state(); got != types.ProcessError {
			t.Fatalf("probe state = %s, want error", got)
		}
		if err := e.Restart(); err != nil {
			t.Fatal(err)
		}
		// The replacement source reads the input as it opens; change it after.
		synctest.Wait()
		e.config.Audio.Input = ""
		if err := e.Restart(); !errors.Is(err, ErrNoAudioInput) {
			t.Fatalf("Restart without input = %v, want ErrNoAudioInput", err)
		}
		if got := state(); got != types.ProcessError {
			t.Fatalf("probe state after restarts = %s; a restart stopped the recordings", got)
		}
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != types.ProcessStopped {
			t.Fatalf("probe state after Stop = %s, want stopped", got)
		}
	})
}

// TestRestartsKeepActiveRecordingInOneFile checks recording continuity across
// successful and failed source restarts by comparing PCM output byte for byte.
func TestRestartsKeepActiveRecordingInOneFile(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := newSourceLifecycleTestEncoder(t)
		e.recordingManager.SetMaxDurationMinutes(0)
		e.config.Audio.Input = "dante://tx/Left/Right"
		sources := make(chan *fakeCapture, 1)
		e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
			c := openFakeCapture(ctx)
			sources <- c
			return c, nil
		}
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		cfg := &types.Recorder{
			ID: "live", Name: "live", Enabled: true, Codec: types.CodecPCM,
			RecordingMode: types.RecordingOnDemand, StorageMode: types.StorageLocal, LocalPath: t.TempDir(),
		}
		if err := e.recordingManager.AddRecorder(cfg); err != nil {
			t.Fatal(err)
		}
		if err := e.recordingManager.StartRecorder(cfg.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := e.recordingManager.Statuses()[cfg.ID].State; got != types.ProcessRunning {
			t.Fatalf("recording state = %s, want running", got)
		}
		var fed []byte
		feed := func(tag byte) {
			t.Helper()
			// Each restart carries a partial block. The third feed completes the fourth block.
			pcm := bytes.Repeat([]byte{tag, 1, 2, 3}, pcmts.BlockFrames+pcmts.BlockFrames/3)
			select {
			case c := <-sources:
				c.Push(pcm)
			case <-time.After(5 * time.Second):
				t.Fatal("no source after restart")
			}
			synctest.Wait()
			files, err := filepath.Glob(filepath.Join(cfg.LocalPath, "*"))
			if err != nil || len(files) != 1 {
				t.Fatalf("recordings after feed %d = %v, %v, want one", tag, files, err)
			}
			fed = append(fed, pcm...)
			whole := fed[:len(fed)-len(fed)%pcmts.BlockBytes]
			want := pcmts.NewMuxer().AppendBlock(nil, whole)
			data, err := os.ReadFile(files[0]) //nolint:gosec // Test temp dir.
			if err != nil || !bytes.Equal(data, want) {
				t.Fatalf("recording after feed %d = %d bytes, %v, want %d matching bytes", tag, len(data), err, len(want))
			}
		}
		feed(4)
		if err := e.Restart(); err != nil {
			t.Fatal(err)
		}
		feed(5)
		e.config.Audio.Input = ""
		if err := e.Restart(); !errors.Is(err, ErrNoAudioInput) {
			t.Fatalf("Restart without input = %v, want ErrNoAudioInput", err)
		}
		e.config.Audio.Input = "dante://tx/New/Right"
		e.RestartInBackground()
		feed(6)
	})
}

func TestInputChangeStartsEncoderLeftStoppedByAFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(0))
		e.config.Audio.Input = ""
		if err := e.Restart(); !errors.Is(err, ErrNoAudioInput) {
			t.Fatalf("Restart without input = %v, want ErrNoAudioInput", err)
		}
		e.config.Audio.Input = "dante://tx/Left/Right"
		e.RestartInBackground()
		time.Sleep(time.Minute)
		synctest.Wait()
		if e.State() != types.StateRunning {
			t.Fatalf("state=%s; a working input must start an encoder a failure stopped", e.State())
		}
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		e.RestartInBackground()
		time.Sleep(time.Minute)
		synctest.Wait()
		if e.State() != types.StateStopped {
			t.Fatal("an input change started an encoder the operator stopped")
		}
	})
}

func TestInputChangeRecoversAfterExplicitStopAndRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, opens := startDanteEncoder(t, slowTeardown(0))
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := e.Restart(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if e.State() != types.StateRunning || opens.Load() != 2 {
			t.Fatalf("state=%s, opens=%d; want a running replacement", e.State(), opens.Load())
		}

		e.config.Audio.Input = ""
		if err := e.Restart(); !errors.Is(err, ErrNoAudioInput) {
			t.Fatalf("Restart without input = %v, want ErrNoAudioInput", err)
		}
		e.config.Audio.Input = "dante://tx/Left/Right"
		e.RestartInBackground()
		synctest.Wait()
		if e.State() != types.StateRunning || opens.Load() != 3 {
			t.Fatalf("state=%s, opens=%d; a working input must recover after the failed restart", e.State(), opens.Load())
		}
	})
}

func TestStaleRestartLeavesOperatorRunAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e, opens := startDanteEncoder(t, slowTeardown(0))
		e.mu.RLock()
		stale := e.lifecycleGeneration
		e.mu.RUnlock()
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := e.restart(stale); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if e.State() != types.StateRunning || opens.Load() != 2 {
			t.Fatalf("state=%s, opens=%d; a stale restart must not stop the operator's run", e.State(), opens.Load())
		}
	})
}

func TestStallNoticeEndsWithTheRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e, opens := startDanteEncoder(t, heldTeardown(release))
		done := make(chan error, 1)
		go func() { done <- e.Restart() }()
		time.Sleep(restartTimeout + time.Millisecond)
		synctest.Wait()
		// An explicit Stop supersedes the restart; its notice must not stay behind.
		stopped := make(chan error, 1)
		go func() { stopped <- e.Stop() }()
		synctest.Wait() // Stop has invalidated the restart before teardown ends.
		close(release)
		waitNoError(t, done)
		waitNoError(t, stopped)
		synctest.Wait()
		if got := e.Status().LastError; got != "" || opens.Load() != 1 {
			t.Fatalf("after a superseded restart: last error %q, source opens %d; want none and 1", got, opens.Load())
		}
	})
}
