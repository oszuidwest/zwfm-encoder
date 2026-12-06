// Package wasapi captures audio from Windows WASAPI endpoints without cgo.
package wasapi

import (
	"context"
	"runtime"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// start opens a session and pumps it on one goroutine locked to its OS
// thread, as COM requires. A session that opens after ctx was cancelled is
// closed at once and its source ends.
func start(ctx context.Context, open func() (capture.Session, error)) (capture.Source, error) {
	q := capture.NewQueue()
	opened := make(chan error)
	go func() {
		// Never unlocked, so the thread and its COM state exit with the goroutine.
		runtime.LockOSThread()
		s, err := open()
		opened <- err
		if err == nil {
			capture.Pump(ctx, q, s)
		}
	}()
	if err := <-opened; err != nil {
		return nil, err
	}
	return q, nil
}
