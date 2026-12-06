package pcmts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// heldWriter holds its writes until release closes, like an unresponsive share.
type heldWriter struct {
	bytes.Buffer
	entered, release chan struct{}
	err              error // of each write after release
}

func (h *heldWriter) Write(p []byte) (int, error) {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.release
	if h.err != nil {
		return 0, h.err
	}
	return h.Buffer.Write(p)
}

func TestEncoderLifecycle(t *testing.T) {
	t.Parallel()
	pcm := make([]byte, 3*BlockBytes+7*inputFrameBytes)
	for i := range pcm {
		pcm[i] = byte(i*7 + i/3)
	}
	tail := pcm[:7*inputFrameBytes]
	errStop, errFull := errors.New("stopped"), errors.New("disk full")
	tests := []struct {
		name    string
		stdout  bool // write to Stdout instead of a heldWriter
		run     func(t *testing.T, e *Encoder, out *heldWriter)
		wantErr error  // of Wait
		cause   error  // of Context; nil when the run's own end leaves it alone
		wantOut []byte // to the heldWriter
	}{
		{"close stdin writes the tail and ends cleanly", false, func(t *testing.T, e *Encoder, out *heldWriter) {
			close(out.release)
			_, _ = e.WriteStdin(pcm[:5000]) // a partial block carries over
			_, _ = e.WriteStdin(pcm[5000:])
			e.CloseStdin()
			if _, err := e.WriteStdin(tail); !errors.Is(err, ffmpeg.ErrStdinClosed) {
				t.Fatalf("WriteStdin() after CloseStdin = %v, want ErrStdinClosed", err)
			}
		}, nil, nil, NewMuxer().AppendBlock(nil, pcm)},
		{"close stdin writes the tail to stdout", true, func(t *testing.T, e *Encoder, _ *heldWriter) {
			got := make(chan []byte, 1)
			go func() { b, _ := io.ReadAll(e.Stdout()); got <- b }()
			_, _ = e.WriteStdin(tail)
			e.CloseStdin()
			if b := <-got; !bytes.Equal(b, NewMuxer().AppendBlock(nil, tail)) {
				t.Fatalf("stdout = %d bytes, want the muxed tail", len(b))
			}
		}, nil, nil, nil},
		{"cancel ends a pending WriteStdin and an unread stdout", true, func(t *testing.T, e *Encoder, _ *heldWriter) {
			written := make(chan error, 1)
			go func() { _, err := e.WriteStdin(make([]byte, 2*readBytes)); written <- err }()
			// The run holds a write to stdout; WriteStdin waits for the rest.
			if _, err := io.ReadFull(e.Stdout(), make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			e.Cancel(errStop)
			if err := <-written; !errors.Is(err, errStop) {
				t.Fatalf("pending WriteStdin() = %v, want %v", err, errStop)
			}
		}, errStop, errStop, nil},
		{"kill during the tail write fails the run", false, func(t *testing.T, e *Encoder, out *heldWriter) {
			_, _ = e.WriteStdin(tail)
			e.CloseStdin()
			<-out.entered
			_ = e.Kill()
			close(out.release)
		}, ErrKilled, ErrKilled, NewMuxer().AppendBlock(nil, tail)},
		{"a write failing after Cancel keeps its error", false, func(_ *testing.T, e *Encoder, out *heldWriter) {
			out.err = errFull
			_, _ = e.WriteStdin(pcm[:BlockBytes])
			<-out.entered
			e.Cancel(errStop)
			close(out.release)
		}, errFull, errStop, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := &heldWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
			var w io.Writer = out
			if tt.stdout {
				w = nil
			}
			e, _ := StartEncoder(context.Background(), w, types.CodecPCM, 0)
			tt.run(t, e, out)
			if err := e.Wait(); !errors.Is(err, tt.wantErr) || !errors.Is(context.Cause(e.Context()), tt.cause) {
				t.Fatalf("Wait() = %v, Context cause %v; want %v, %v", err, context.Cause(e.Context()), tt.wantErr, tt.cause)
			}
			if tt.stdout {
				if _, err := io.ReadAll(e.Stdout()); !errors.Is(err, tt.wantErr) {
					t.Fatalf("stdout ended with %v, want %v", err, tt.wantErr)
				}
			} else if !bytes.Equal(out.Bytes(), tt.wantOut) {
				t.Fatalf("output = %d bytes, want the %d-byte muxer output", out.Len(), len(tt.wantOut))
			}
		})
	}
}

type failingMuxer struct{ panics bool }

var errCodec = errors.New("codec failed")

func (m *failingMuxer) AppendPCM(dst, _ []byte, end bool) ([]byte, error) {
	if !end {
		return append(dst, "first"...), nil
	}
	if m.panics {
		panic(errCodec)
	}
	return append(dst, "done"...), errCodec
}

// A codec failure fails only its own run, like a crashed FFmpeg, after the
// output it finished.
func TestEncoderCodecFailureFailsTheRun(t *testing.T) {
	t.Parallel()
	for _, panics := range []bool{false, true} {
		e := start(context.Background(), nil, &failingMuxer{panics: panics})
		_, _ = e.WriteStdin(make([]byte, BlockBytes))
		e.CloseStdin()
		got, readErr := io.ReadAll(e.Stdout())
		if err := e.Wait(); err == nil || !errors.Is(readErr, err) || !strings.Contains(err.Error(), errCodec.Error()) {
			t.Fatalf("panics=%t: Wait() = %v, want the codec failure", panics, err)
		}
		if want := map[bool]string{false: "firstdone", true: "first"}[panics]; string(got) != want {
			t.Fatalf("panics=%t: stdout lacks the finished output %q", panics, want)
		}
	}
}
