package recording

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

const (
	fakeEncoderFinalizeEnv     = "ZWFM_RECORDING_FAKE_ENCODER_FINALIZE"
	fakeEncoderFailFinalizeEnv = "ZWFM_RECORDING_FAKE_ENCODER_FAIL_FINALIZE"
	fakeEncoderEmptyHeaderEnv  = "ZWFM_RECORDING_FAKE_ENCODER_EMPTY_HEADER"
	// fakeEncoderFailWriteEnv limits buffered input to 4096 bytes, or zero for "empty".
	fakeEncoderFailWriteEnv = "ZWFM_RECORDING_FAKE_ENCODER_FAIL_WRITE"
	// fakeEncoderBlockWriterEnv keeps the reader open after the buffered output is written.
	fakeEncoderBlockWriterEnv = "ZWFM_RECORDING_FAKE_ENCODER_BLOCK_WRITER"
	fakeEncoderFailStartEnv   = "ZWFM_RECORDING_FAKE_ENCODER_FAIL_START"
	// fakeEncoderFinalizeBarrierEnv delays the buffered write until the named file exists or ten seconds pass.
	fakeEncoderFinalizeBarrierEnv = "ZWFM_RECORDING_FAKE_ENCODER_FINALIZE_BARRIER"
	// fakeEncoderStreamEnv enables streaming so crash tests can recover an unfinished file.
	fakeEncoderStreamEnv = "ZWFM_RECORDING_FAKE_ENCODER_STREAM"

	fakeEncoderFinalize = 100 * time.Millisecond
)

var (
	errFakeStart  = errors.New("simulated start failure")
	errFakeWrite  = errors.New("simulated write failure")
	errFakeKilled = errors.New("fake encoder killed")
)

var realSegmentEncoder = startSegmentEncoder

func TestMain(m *testing.M) {
	startSegmentEncoder = func(cfg *types.Recorder, file *os.File) (proc.Process, error) {
		if cfg.Codec == types.CodecMP3 {
			return proc.AsProcess(startFakeEncoder(file))
		}
		return realSegmentEncoder(cfg, file)
	}
	ClockSynced = func() bool { return true }
	if name := os.Getenv(CorpusChildEnv); name != "" {
		child, ok := CorpusChildren[name]
		if !ok {
			_, _ = fmt.Fprintf(os.Stderr, "unknown corpus child scenario %q\n", name)
			os.Exit(2)
		}
		os.Exit(child())
	}
	os.Exit(m.Run())
}

// useRealEncoder replaces the package-wide encoder factory and requires a serial test.
func useRealEncoder(t *testing.T) {
	t.Helper()
	previous := startSegmentEncoder
	startSegmentEncoder = realSegmentEncoder
	t.Cleanup(func() { startSegmentEncoder = previous })
}

// fakeEncoder stores PCM bytes so tests can identify recordings by their contents.
type fakeEncoder struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	file   *os.File

	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdinClosed atomic.Bool
	written     atomic.Int64 // Bytes accepted by WriteStdin.

	stream, emptyHeader, blockWriter, failFinalize bool
	failWrite                                      bool
	limit                                          int64 // A negative limit allows unlimited buffered input.
	finalize                                       time.Duration
	barrier                                        string

	done chan struct{}
	err  error
}

var _ proc.Process = (*fakeEncoder)(nil)

func startFakeEncoder(file *os.File) (*fakeEncoder, error) {
	if os.Getenv(fakeEncoderFailStartEnv) == "1" {
		return nil, errFakeStart
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	f := &fakeEncoder{
		ctx: ctx, cancel: cancel, file: file,
		stream:       os.Getenv(fakeEncoderStreamEnv) == "1",
		emptyHeader:  os.Getenv(fakeEncoderEmptyHeaderEnv) == "1",
		blockWriter:  os.Getenv(fakeEncoderBlockWriterEnv) == "1",
		failFinalize: os.Getenv(fakeEncoderFailFinalizeEnv) == "1",
		limit:        -1,
		finalize:     fakeEncoderFinalize,
		barrier:      os.Getenv(fakeEncoderFinalizeBarrierEnv),
		done:         make(chan struct{}),
	}
	switch os.Getenv(fakeEncoderFailWriteEnv) {
	case "":
	case "empty":
		f.failWrite, f.limit = true, 0
	default:
		f.failWrite, f.limit = true, 4096
	}
	if d, err := time.ParseDuration(os.Getenv(fakeEncoderFinalizeEnv)); err == nil {
		f.finalize = d
	}
	f.stdinR, f.stdinW = io.Pipe()
	stop := context.AfterFunc(ctx, func() { _ = f.stdinR.CloseWithError(context.Cause(ctx)) })
	go func() {
		f.err = f.run()
		stop()
		_ = f.stdinR.CloseWithError(f.err)
		close(f.done)
	}()
	return f, nil
}

func (f *fakeEncoder) run() error {
	if f.stream {
		_, err := io.Copy(io.NewOffsetWriter(f.file, 0), dropZeros{f.stdinR})
		if f.ctx.Err() != nil {
			return context.Cause(f.ctx)
		}
		return err
	}
	r := io.Reader(f.stdinR)
	if f.limit >= 0 {
		r = io.LimitReader(r, f.limit)
	}
	data, err := io.ReadAll(r)
	if f.ctx.Err() != nil {
		return context.Cause(f.ctx)
	}
	if err != nil {
		return err
	}
	if len(data) == 0 && f.emptyHeader {
		data = []byte("header without audio")
	}
	if !f.pause(f.finalize) || !f.awaitBarrier() {
		return context.Cause(f.ctx)
	}
	if err := f.file.Truncate(0); err != nil {
		return err
	}
	if _, err := f.file.WriteAt(data, 0); err != nil {
		return err
	}
	if f.blockWriter {
		<-f.ctx.Done()
		return context.Cause(f.ctx)
	}
	if f.failWrite {
		return errFakeWrite
	}
	if f.failFinalize {
		return fmt.Errorf("write trailer: %w", errDiskFull)
	}
	return nil
}

func (f *fakeEncoder) pause(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-f.ctx.Done():
		return false
	}
}

func (f *fakeEncoder) awaitBarrier() bool {
	if f.barrier == "" {
		return true
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(f.barrier); err == nil {
			return true
		}
		if !f.pause(5 * time.Millisecond) {
			return false
		}
	}
	return true
}

// WriteStdin feeds PCM and returns [proc.ErrStdinClosed] after CloseStdin.
func (f *fakeEncoder) WriteStdin(data []byte) (int, error) {
	n, err := f.stdinW.Write(data)
	f.written.Add(int64(n))
	if err != nil && f.stdinClosed.Load() {
		return n, proc.ErrStdinClosed
	}
	return n, err
}

// CloseStdin signals the end of input.
func (f *fakeEncoder) CloseStdin() {
	f.stdinClosed.Store(true)
	_ = f.stdinW.Close()
}

// Wait returns the result once the fake finishes.
func (f *fakeEncoder) Wait() error {
	<-f.done
	return f.err
}

// EscalateUntil waits for done, closing input at the first timeout and cancelling at the second.
func (f *fakeEncoder) EscalateUntil(done <-chan struct{}, signalTimeout, killTimeout time.Duration, onSignal, onKill func()) {
	proc.Escalate(done, signalTimeout, killTimeout,
		func() { onSignal(); _ = f.stdinW.Close() },
		func() { onKill(); _ = f.Kill() })
}

// Cancel cancels the fake with the given cause.
func (f *fakeEncoder) Cancel(cause error) { f.cancel(cause) }

// Kill cancels the fake with errFakeKilled.
func (f *fakeEncoder) Kill() error { f.cancel(errFakeKilled); return nil }

// Context returns the fake's cancellation context.
func (f *fakeEncoder) Context() context.Context { return f.ctx }

// Stdout returns nil because output goes to the reserved file.
func (f *fakeEncoder) Stdout() io.Reader { return nil }

func fakeEncoderOf(t *testing.T, seg *segment) *fakeEncoder {
	t.Helper()
	f, ok := seg.result.(*fakeEncoder)
	if !ok {
		t.Fatalf("segment encoder is %T, want the fake", seg.result)
	}
	return f
}

type dropZeros struct{ r io.Reader }

// Read omits zero bytes so injected silence cannot trigger multipart uploads.
func (d dropZeros) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	kept := 0
	for _, b := range p[:n] {
		if b != 0 {
			p[kept] = b
			kept++
		}
	}
	return kept, err
}
