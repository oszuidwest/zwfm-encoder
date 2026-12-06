package encoder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// startDanteEncoder starts an encoder in a synctest bubble. Its first source
// finishes teardown when firstDone closes; later sources finish on cancel.
func startDanteEncoder(t *testing.T, firstDone func(context.Context) <-chan struct{}) (*Encoder, *atomic.Int32) {
	t.Helper()
	e := newSourceLifecycleTestEncoder(t, "exit")
	t.Cleanup(e.alertOrchestrator.Close)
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

func TestStopWaitsOutCaptureForcedKill(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t, "ignore-stop")
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, "capture installed its signal handler", func() bool {
		_, last := e.audioTimes(1)
		return !last.IsZero()
	})
	started := time.Now()
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop during forced kill: %v", err)
	}
	if time.Since(started) < types.ShutdownTimeout {
		t.Fatal("test capture exited without exercising the full forced-kill delay")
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
	synctest.Test(t, func(t *testing.T) {
		e := newSourceLifecycleTestEncoder(t, "exit")
		t.Cleanup(e.alertOrchestrator.Close)
		e.ffmpegPath = ""
		if err := e.Restart(); !errors.Is(err, ErrFFmpegNotAvailable) {
			t.Fatalf("Restart = %v, want missing FFmpeg", err)
		}
		if got := e.Status().LastError; !strings.Contains(got, "restart") || !strings.Contains(got, "ffmpeg") {
			t.Fatalf("operator-visible error = %q, want failed restart reason", got)
		}
	})
}

func TestExplicitStopSupersedesRestartsWaitingForTeardown(t *testing.T) {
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

func TestStopAfterBackgroundRestartRequestWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, opens := startDanteEncoder(t, slowTeardown(0))
		// The restart goroutine has not run yet when the operator stops.
		e.RestartInBackground()
		if err := e.Stop(); err != nil {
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

// silenceLog adds up the frames of the recorder's logged silence fills.
type silenceLog struct {
	slog.Handler
	frames atomic.Int64
}

//nolint:gocritic // slog.Handler requires the record to be passed by value.
func (h *silenceLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "filled an input gap with silence" {
		record.Attrs(func(a slog.Attr) bool {
			if a.Key == "duration" {
				h.frames.Add(int64(math.Round(a.Value.Duration().Seconds() * audio.SampleRate)))
			}
			return true
		})
	}
	return h.Handler.Handle(ctx, record)
}

func TestBackgroundRestartRequestsCollapseIntoOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e, _ := startDanteEncoder(t, heldTeardown(release))
		stops := &countingLog{Handler: slog.NewTextHandler(io.Discard, nil), message: "source capture stopped gracefully"}
		previous, previousOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
		slog.SetDefault(slog.New(stops))
		defer func() {
			slog.SetDefault(previous)
			log.SetOutput(previousOutput)
			log.SetFlags(previousFlags)
		}()
		// Hold the gate, so all requests arrive before the first restart stops it.
		e.mu.Lock()
		if e.restartGate == nil {
			e.restartGate = make(chan struct{}, 1)
		}
		gate := e.restartGate
		e.mu.Unlock()
		gate <- struct{}{}
		for range 5 {
			e.RestartInBackground()
		}
		<-gate
		close(release)
		time.Sleep(time.Minute) // Fake time: lets every background restart finish.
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
		previous, previousOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
		slog.SetDefault(slog.New(failures))
		defer func() {
			slog.SetDefault(previous)
			log.SetOutput(previousOutput)
			log.SetFlags(previousFlags)
		}()
		stream := types.Stream{Host: "127.0.0.1", Port: 9000, Codec: types.CodecMP3}
		if err := e.config.AddStream(&stream); err != nil {
			t.Fatal(err)
		}
		stream.Enabled = false
		if err := e.config.UpdateStream(&stream); err != nil {
			t.Fatal(err)
		}
		e.RestartStream(stream.ID)
		time.Sleep(types.StreamRestartDelay)
		synctest.Wait()
		if failures.count.Load() != 0 {
			t.Fatalf("restart of a disabled stream logged %d failures", failures.count.Load())
		}
	})
}

func TestSlowRestartIsReportedWhileItWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e, _ := startDanteEncoder(t, heldTeardown(release))
		done := make(chan error, 1)
		go func() { done <- e.Restart() }()
		time.Sleep(restartTimeout + time.Millisecond)
		synctest.Wait()
		if got := e.Status().LastError; !strings.Contains(got, "still waiting for the previous input") {
			t.Fatalf("last error while the restart waits = %q, want it to say so", got)
		}
		close(release)
		waitNoError(t, done)
	})
}

// R1: restarts, also a failed one, leave recordings alone; Stop ends them.
func TestRestartsKeepRecordingsRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := startDanteEncoder(t, slowTeardown(0))
		probe := &types.Recorder{
			ID: "probe", Name: "probe", Enabled: true, Codec: types.CodecMP3, // MP3 needs FFmpeg; PCM does not.
			RecordingMode: types.RecordingOnDemand, StorageMode: types.StorageLocal, LocalPath: t.TempDir(),
		}
		if err := e.recordingManager.AddRecorder(probe); err != nil {
			t.Fatal(err)
		}
		if err := e.recordingManager.StartRecorder(probe.ID); err != nil {
			t.Fatal(err)
		}
		state := func() types.ProcessState { synctest.Wait(); return e.recordingManager.Statuses()[probe.ID].State }
		// Without FFmpeg the run fails, and stays failed until something stops it.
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

// R1 with audio flowing: restarts, a failed one included, and an input change
// keep writing the same file.
func TestRestartsKeepActiveRecordingInOneFile(t *testing.T) {
	for _, codec := range []types.Codec{types.CodecMP3, types.CodecPCM} {
		t.Run(string(codec), func(t *testing.T) { testRestartsKeepActiveRecordingInOneFile(t, codec) })
	}
}

func testRestartsKeepActiveRecordingInOneFile(t *testing.T, codec types.Codec) {
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	holds := func(data []byte, fed [][]byte) bool {
		return !slices.ContainsFunc(fed, func(pcm []byte) bool { return !bytes.Contains(data, pcm) })
	}
	if codec == types.CodecPCM {
		// A pause past the recorder's silence gap fills silence. The writer logs
		// the fill when PCM returns, before that PCM reaches the file, so the
		// expected stream gets the same zeros in front of the chunk that ended it.
		fills := &silenceLog{Handler: slog.NewTextHandler(io.Discard, nil)}
		previous := slog.Default()
		slog.SetDefault(slog.New(fills))
		t.Cleanup(func() { slog.SetDefault(previous) })
		var before []int // silent frames ahead of each fed chunk
		holds = func(data []byte, fed [][]byte) bool {
			before = append(before, make([]int, len(fed)-len(before))...)
			before[len(fed)-1] += int(fills.frames.Swap(0))
			var pcm []byte
			for i, chunk := range fed {
				pcm = append(append(pcm, make([]byte, before[i]*audio.Channels*2)...), chunk...)
			}
			return bytes.Equal(data, pcmts.NewMuxer().AppendBlock(nil, pcm[:len(pcm)-len(pcm)%pcmts.BlockBytes]))
		}
	} else {
		if runtime.GOOS == "windows" {
			t.Skip("the FFmpeg stand-in is a shell script")
		}
		if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nfor out do :; done\ncat > \"$out\"\n"), 0o700); err != nil { //nolint:gosec // Executable test stand-in.
			t.Fatal(err)
		}
	}
	e := newSourceLifecycleTestEncoder(t, "exit")
	t.Cleanup(e.alertOrchestrator.Close)
	e.recordingManager.Close()
	var err error
	if e.recordingManager, err = recording.NewManager(ffmpeg, t.TempDir(), 0, nil); err != nil {
		t.Fatal(err)
	}
	e.config.Audio.Input = "dante://tx/Left/Right"
	sources := make(chan *io.PipeWriter, 1)
	e.openDanteSource = func(ctx context.Context, _ string) (source, error) {
		reader, writer := io.Pipe()
		context.AfterFunc(ctx, func() { _ = writer.Close() })
		sources <- writer
		return fakeDanteSource{reader, ctx.Done()}, nil
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	cfg := &types.Recorder{
		ID: "live", Name: "live", Enabled: true, Codec: codec,
		RecordingMode: types.RecordingOnDemand, StorageMode: types.StorageLocal, LocalPath: t.TempDir(),
	}
	if err := e.recordingManager.AddRecorder(cfg); err != nil {
		t.Fatal(err)
	}
	if err := e.recordingManager.StartRecorder(cfg.ID); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, "the recording to run", func() bool {
		status := e.recordingManager.Statuses()[cfg.ID]
		if status.State == types.ProcessStarting && status.Error == "waiting for system clock synchronization" {
			t.Skip(status.Error)
		}
		return status.State == types.ProcessRunning
	})
	var fed [][]byte
	feed := func(tag byte) {
		t.Helper()
		// A block and a part, so PCM carries a partial block across restarts.
		pcm := bytes.Repeat([]byte{tag, 1, 2, 3}, pcmts.BlockFrames+200)
		select {
		case writer := <-sources:
			stuck := time.AfterFunc(5*time.Second, func() { _ = writer.Close() }) // A source that never reads.
			_, err := writer.Write(pcm)
			stuck.Stop()
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no source after restart")
		}
		fed = append(fed, pcm)
		waitForCondition(t, 5*time.Second, "the recording to hold all audio so far", func() bool {
			files, _ := filepath.Glob(filepath.Join(cfg.LocalPath, "*"))
			if len(files) != 1 {
				return false
			}
			data, _ := os.ReadFile(files[0]) //nolint:gosec // Test temp dir.
			return holds(data, fed)
		})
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
}

func TestInputChangeStartsEncoderLeftStoppedByAFailure(t *testing.T) {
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
