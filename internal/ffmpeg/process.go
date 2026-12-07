// Package ffmpeg provides shared FFmpeg process management utilities.
package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// ErrStdinClosed is returned when writing to a closed stdin pipe.
var ErrStdinClosed = errors.New("stdin closed")

// StartResult contains a started FFmpeg subprocess with thread-safe access.
type StartResult struct {
	cmd    *exec.Cmd
	ctx    context.Context
	cancel context.CancelCauseFunc
	stderr *bytes.Buffer
	stdout io.ReadCloser

	stdin        io.WriteCloser
	stdinMu      sync.Mutex // protects stdin field
	bytesWritten atomic.Int64

	waitOnce sync.Once
	waitErr  error
	waitDone chan struct{}
}

// Process is a [StartResult], or a run with the same lifecycle semantics.
type Process interface {
	WriteStdin(data []byte) (int, error)
	CloseStdin()
	Wait() error
	EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func())
	Cancel(cause error)
	Context() context.Context
	Stderr() string
	Stdout() io.Reader
	Kill() error
}

// AsProcess returns a nil interface on error, not one holding a typed nil.
func AsProcess[P Process](p P, err error) (Process, error) {
	if err != nil {
		return nil, err
	}
	return p, nil
}

// BaseInputArgs returns FFmpeg arguments for PCM audio input.
func BaseInputArgs() []string {
	return []string{
		"-f", "s16le",
		"-ar", strconv.Itoa(audio.SampleRate),
		"-ac", strconv.Itoa(audio.Channels),
		"-probesize", "32", // The options above describe the input, so skip FFmpeg's wait for more of it.
		"-i", "pipe:0",
	}
}

// StartProcess launches an FFmpeg subprocess.
func StartProcess(ffmpegPath string, args []string) (*StartResult, error) {
	return startProcess(context.Background(), ffmpegPath, args, false)
}

// StartProcessWithStdoutContext ties process startup and lifetime to ctx and
// gives the process a readable stdout pipe.
func StartProcessWithStdoutContext(ctx context.Context, ffmpegPath string, args []string) (*StartResult, error) {
	return startProcess(ctx, ffmpegPath, args, true)
}

func startProcess(ctx context.Context, ffmpegPath string, args []string, captureStdout bool) (*StartResult, error) {
	if ffmpegPath == "" {
		return nil, errors.New("ffmpeg not found; MP3 needs FFmpeg")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	cmd := util.CommandContext(ctx, ffmpegPath, args...)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel(fmt.Errorf("create stdin pipe: %w", err))
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}

	var stdoutPipe io.ReadCloser
	if captureStdout {
		stdoutPipe, err = cmd.StdoutPipe()
		if err != nil {
			cancel(fmt.Errorf("create stdout pipe: %w", err))
			if closeErr := stdinPipe.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
				slog.Warn("failed to close stdin pipe", "error", closeErr)
			}
			return nil, fmt.Errorf("create stdout pipe: %w", err)
		}
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		cancel(fmt.Errorf("start ffmpeg: %w", err))
		// exec closes the parent's pipe ends when Start fails.
		if closeErr := stdinPipe.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			slog.Warn("failed to close stdin pipe", "error", closeErr)
		}
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	return &StartResult{
		cmd:      cmd,
		ctx:      ctx,
		cancel:   cancel,
		stderr:   &stderr,
		stdout:   stdoutPipe,
		stdin:    stdinPipe,
		waitDone: make(chan struct{}),
	}, nil
}

// WriteStdin writes data to the process stdin in a thread-safe manner.
// Returns ErrStdinClosed if stdin has been closed.
func (r *StartResult) WriteStdin(data []byte) (int, error) {
	r.stdinMu.Lock()
	defer r.stdinMu.Unlock()

	if r.stdin == nil {
		return 0, ErrStdinClosed
	}

	n, err := r.stdin.Write(data)
	r.bytesWritten.Add(int64(n))
	return n, err
}

// BytesWritten returns the number of bytes accepted by the process stdin, including partial writes.
func (r *StartResult) BytesWritten() int64 {
	return r.bytesWritten.Load()
}

// CloseStdin closes stdin in a thread-safe manner.
// Safe to call multiple times - subsequent calls are no-ops.
func (r *StartResult) CloseStdin() {
	r.stdinMu.Lock()
	stdin := r.stdin
	r.stdin = nil
	r.stdinMu.Unlock()

	if stdin == nil {
		return
	}

	// Wait may close stdin first; late CloseStdin calls are harmless.
	if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		slog.Warn("failed to close stdin", "error", err)
	}
}

// Wait blocks until the FFmpeg process exits and returns any error.
// Safe for concurrent calls: the first caller runs cmd.Wait(), subsequent
// callers receive the cached result.
func (r *StartResult) Wait() error {
	r.waitOnce.Do(func() {
		r.waitErr = r.cmd.Wait()
		close(r.waitDone)
	})
	<-r.waitDone
	return r.waitErr
}

// EscalateUntil waits for done to close, escalating shutdown when it lingers:
// after signalTimeout it sends a graceful signal, after another killTimeout it
// kills the process, then waits for done unconditionally. The onSignal and
// onKill callbacks run in the caller's goroutine just before each escalation
// so call sites can log their own context.
func (r *StartResult) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); _ = r.Signal() },
		func() { onKill(); _ = r.Kill() })
}

// Escalate calls signal and then kill after their timeouts while done stays open, then waits for done.
func Escalate(done <-chan struct{}, signalTimeout, killTimeout time.Duration, signal, kill func()) {
	select {
	case <-done:
		return
	case <-time.After(signalTimeout):
		signal()
	}
	select {
	case <-done:
		return
	case <-time.After(killTimeout):
		kill()
	}
	<-done
}

// WaitEscalating returns p's Wait error, escalating with p.EscalateUntil while p runs.
func WaitEscalating(p Process, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) error {
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	p.EscalateUntil(done, signalTimeout, killTimeout, onSignal, onKill)
	return p.Wait()
}

// Signal requests graceful shutdown where supported. On Windows it returns
// util.ErrGracefulNotSupported so callers can wait before escalating to Kill.
func (r *StartResult) Signal() error {
	if r.cmd.Process == nil {
		return nil
	}
	return util.GracefulSignal(r.cmd.Process)
}

// Kill forcefully terminates the process.
func (r *StartResult) Kill() error {
	if r.cmd.Process == nil {
		return nil
	}
	return r.cmd.Process.Kill()
}

// Cancel cancels the process context with the given cause.
// This triggers exec.CommandContext to terminate the process.
func (r *StartResult) Cancel(cause error) {
	if r.cancel != nil {
		r.cancel(cause)
	}
}

// Context returns the process context for cause inspection.
func (r *StartResult) Context() context.Context {
	return r.ctx
}

// Stderr returns the captured stderr output.
// Should only be called after Wait() returns to avoid data races.
func (r *StartResult) Stderr() string {
	if r.stderr == nil {
		return ""
	}
	return r.stderr.String()
}

// Stdout returns the process stdout reader, or nil when stdout was not captured.
func (r *StartResult) Stdout() io.Reader {
	if r == nil {
		return nil
	}
	return r.stdout
}
