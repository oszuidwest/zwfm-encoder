package wasapi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// busySession always has audio, so only a cancel stops it.
type busySession struct{ closes atomic.Int32 }

func (s *busySession) Next() ([]byte, error) { return []byte{0, 0, 0, 0}, nil }
func (s *busySession) Wake()                 {}
func (s *busySession) Close()                { s.closes.Add(1) }

func TestStart(t *testing.T) {
	t.Run("open fails", func(t *testing.T) {
		errDenied := errors.New("access denied")
		src, err := start(t.Context(), func() (capture.Session, error) { return nil, errDenied })
		if src != nil || !errors.Is(err, errDenied) {
			t.Fatalf("start() = %v, %v; want nil, %v", src, err, errDenied)
		}
	})
	for name, cancelInOpen := range map[string]bool{"cancelled while opening": true, "cancel stops a busy session": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &busySession{}
				ctx, cancel := context.WithCancel(t.Context())
				src, err := start(ctx, func() (capture.Session, error) {
					if cancelInOpen {
						cancel()
					}
					return s, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				if err := src.Wait(); err != nil || s.closes.Load() != 1 {
					t.Fatalf("Wait() = %v with %d closes, want nil and 1", err, s.closes.Load())
				}
			})
		})
	}
}
