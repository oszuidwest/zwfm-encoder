// Package wasapi captures audio from Windows WASAPI endpoints without cgo.
package wasapi

import (
	"bytes"
	"context"
	"runtime"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// Device is an active capture endpoint.
type Device struct {
	ID   string
	Name string
}

// session is one capture stream. All methods but wake run on the locked
// thread that opened it.
type session interface {
	// next returns captured PCM, or nothing after a timeout or wake. The
	// slice is valid until the next call.
	next() ([]byte, error)
	// wake makes a pending next return. It may be called from any goroutine.
	wake()
	close()
}

// start opens, runs and closes a session on one goroutine locked to its OS
// thread, as COM requires. A session that opens after ctx was cancelled is
// closed at once and its source ends.
func start(ctx context.Context, open func() (session, error)) (capture.Source, error) {
	q := capture.NewQueue()
	opened := make(chan error)
	go func() {
		// Never unlocked, so the thread and its COM state exit with the goroutine.
		runtime.LockOSThread()
		s, err := open()
		opened <- err
		if err == nil {
			q.End(run(ctx, s, q))
		}
	}()
	if err := <-opened; err != nil {
		return nil, err
	}
	return q, nil
}

// run queues PCM until ctx is cancelled or s fails, then closes s. It returns
// nil after a cancel.
func run(ctx context.Context, s session, q *capture.Queue) error {
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		s.wake()
		close(woken)
	})
	var err error
	for err == nil && ctx.Err() == nil {
		var pcm []byte
		if pcm, err = s.next(); len(pcm) > 0 {
			q.Push(bytes.Clone(pcm))
		}
	}
	// The handles wake uses must outlive a wake that already started.
	if !stop() {
		<-woken
	}
	s.close()
	if ctx.Err() != nil {
		err = nil // a stop, not a failure
	}
	return err
}
