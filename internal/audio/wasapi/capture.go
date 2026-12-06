// Package wasapi captures audio from Windows WASAPI endpoints without cgo.
package wasapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"time"
)

// Device is an active capture endpoint.
type Device struct {
	ID   string
	Name string
}

// setupTimeout is a variable so tests can shorten it.
var setupTimeout = 10 * time.Second

// setupSlot limits a COM setup that never returns to one locked thread.
var setupSlot = make(chan struct{}, 1)

// maxQueuedBytes is one second of 48 kHz stereo s16le.
const maxQueuedBytes = 48000 * 4

const dropLogInterval = 10 * time.Second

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

// Capture is a running capture. Read must not be called concurrently.
type Capture struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error

	mu      sync.Mutex
	queue   [][]byte
	queued  int
	ended   bool
	ready   chan struct{}
	pending []byte // owned by Read

	wakeMu sync.Mutex
	closed bool

	drops       int
	lastDropLog time.Time
}

// start runs open on a goroutine locked to its OS thread. A session that
// opens after start gave up is closed on that thread.
func start(ctx context.Context, open func() (session, error)) (*Capture, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timer := time.NewTimer(setupTimeout)
	defer timer.Stop()
	select {
	case setupSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("an earlier audio device setup has not returned")
	}

	type result struct {
		s   session
		err error
	}
	results := make(chan result) // unbuffered: either start takes it or abandon is closed
	abandon := make(chan struct{})
	runCtx, cancel := context.WithCancel(ctx)
	c := &Capture{cancel: cancel, done: make(chan struct{}), ready: make(chan struct{}, 1)}

	go func() {
		// Never unlocked, so the thread and its COM state exit with the goroutine.
		runtime.LockOSThread()
		s, err := open()
		<-setupSlot
		select {
		case results <- result{s, err}:
		case <-abandon:
			if err == nil {
				s.close()
			}
			return
		}
		if err == nil {
			c.run(runCtx, s)
		}
	}()

	var r result
	select {
	case r = <-results:
	case <-ctx.Done():
		r.err = ctx.Err()
	case <-timer.C:
		r.err = fmt.Errorf("audio device setup did not finish within %s", setupTimeout)
	}
	if r.s == nil {
		close(abandon)
		cancel()
		if r.err == nil {
			r.err = errors.New("audio device setup returned no stream")
		}
		return nil, r.err
	}
	return c, nil
}

func (c *Capture) run(ctx context.Context, s session) {
	stop := context.AfterFunc(ctx, func() {
		c.wakeMu.Lock()
		defer c.wakeMu.Unlock()
		if !c.closed {
			s.wake()
		}
	})
	var err error
	for ctx.Err() == nil {
		var pcm []byte
		if pcm, err = s.next(); err != nil {
			break
		}
		if len(pcm) > 0 {
			c.push(bytes.Clone(pcm))
		}
	}
	if ctx.Err() != nil {
		err = nil
	}
	c.end(err) // before the release below, which can be slow
	stop()
	// The handles s.wake uses must outlive any wake still running.
	c.wakeMu.Lock()
	c.closed = true
	c.wakeMu.Unlock()
	s.close()
	close(c.done)
	c.cancel()
}

// push drops the oldest chunks beyond maxQueuedBytes but keeps the newest.
func (c *Capture) push(chunk []byte) {
	c.mu.Lock()
	c.queue = append(c.queue, chunk)
	c.queued += len(chunk)
	dropped := 0
	for c.queued > maxQueuedBytes && len(c.queue) > 1 {
		c.queued -= len(c.queue[0])
		c.queue[0] = nil
		c.queue = c.queue[1:]
		dropped++
	}
	c.mu.Unlock()
	c.signal()
	if dropped > 0 {
		c.drops += dropped
		if now := time.Now(); now.Sub(c.lastDropLog) >= dropLogInterval {
			c.lastDropLog = now
			slog.Warn("audio capture reader fell behind, dropping audio", "dropped_chunks", c.drops)
		}
	}
}

func (c *Capture) end(err error) {
	c.mu.Lock()
	c.err = err
	c.ended = true
	c.mu.Unlock()
	c.signal()
}

func (c *Capture) signal() {
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

// Read returns interleaved s16le PCM, then io.EOF after a stop or the error
// that ended capture.
func (c *Capture) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(c.pending) == 0 {
		c.mu.Lock()
		switch {
		case len(c.queue) > 0:
			c.pending = c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
			c.queued -= len(c.pending)
		case c.ended:
			err := c.err
			c.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return 0, err
		}
		c.mu.Unlock()
		if len(c.pending) == 0 {
			<-c.ready
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// Wait returns once capture has released the device, with the error that
// ended it; nil after a stop.
func (c *Capture) Wait() error {
	<-c.done
	return c.err
}

// Close stops capture and waits for it to end.
func (c *Capture) Close() error {
	c.cancel()
	return c.Wait()
}
