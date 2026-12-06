// Package wasapi captures audio from Windows Core Audio (WASAPI) endpoints
// without cgo. The capture lifecycle in this file is platform-neutral so it
// can be tested anywhere; the COM bindings are Windows-only.
package wasapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Device is an active capture endpoint.
type Device struct {
	ID   string // endpoint ID, stable across reboots
	Name string // friendly name, as Windows shows it
}

// setupTimeout bounds Open: a hung audio service must not hold up the
// encoder's source loop forever. A variable so tests can shorten it.
var setupTimeout = 10 * time.Second

// session is one running capture stream. Every method except wake runs on
// the goroutine that opened the session, which holds its OS thread.
type session interface {
	// next returns captured PCM, or no data when it waited without any
	// arriving or was woken. The slice is only valid until the next call.
	next() ([]byte, error)
	// wake makes a pending or later next return promptly. Safe from any goroutine.
	wake()
	// close stops the stream and releases it.
	close()
}

// queueChunks bounds the audio held for a reader that falls behind: about a
// second at the usual 10 ms engine period. When it is full the oldest chunk
// goes, so capture keeps draining the device and latency stays bounded.
const queueChunks = 100

// Capture is a running capture: s16le PCM from Read until it ends, and the
// reason it ended from Wait. Read must not be called concurrently with itself.
type Capture struct {
	chunks  chan []byte // closed by run once err is final
	pending []byte      // the rest of the chunk Read is handing out
	cancel  context.CancelFunc
	done    chan struct{}
	err     error

	wakeMu sync.Mutex
	closed bool // the session is closing: wake must not touch it
	drops  int  // chunks dropped because the reader fell behind; run only
}

// start opens a session with open on a dedicated, locked OS thread and runs
// it until ctx ends or capture fails. open's session lives on that thread.
// start returns once the session is open, or when ctx ends or setup takes
// longer than setupTimeout; a session that opens after that is closed on its
// thread. The timeout bounds the wait, not a COM call that never returns.
func start(ctx context.Context, open func() (session, error)) (*Capture, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		s   session
		err error
	}
	results := make(chan result) // unbuffered: exactly one of take and abandon wins
	abandon := make(chan struct{})
	runCtx, cancel := context.WithCancel(ctx)
	c := &Capture{chunks: make(chan []byte, queueChunks), cancel: cancel, done: make(chan struct{})}

	go func() {
		// Never unlocked: the thread exits with this goroutine, so no COM
		// state of this capture outlives it.
		runtime.LockOSThread()
		s, err := open()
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

	timer := time.NewTimer(setupTimeout)
	defer timer.Stop()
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

// run queues PCM from s until ctx ends or s fails, then releases s.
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
			c.enqueue(bytes.Clone(pcm)) // next reuses its buffer
		}
	}
	if ctx.Err() != nil {
		err = nil // stopped, not failed
	}
	c.err = err
	close(c.chunks) // a pending Read returns now, before the release below
	stop()
	c.wakeMu.Lock()
	c.closed = true // a wake already running has finished
	c.wakeMu.Unlock()
	s.close()
	close(c.done)
	c.cancel()
}

// enqueue queues chunk, dropping the oldest queued chunk when full. A read
// between the failed send and the eviction can cost one chunk more than
// needed; that only happens with the reader a full queue behind.
func (c *Capture) enqueue(chunk []byte) {
	select {
	case c.chunks <- chunk:
		return
	default:
	}
	select {
	case <-c.chunks:
	default: // the reader just took one
	}
	c.chunks <- chunk // run is the only sender, so there is room now
	c.drops++
	if c.drops == 1 || c.drops%100 == 0 {
		slog.Warn("audio capture reader fell behind, dropping audio", "dropped_chunks", c.drops)
	}
}

// Read reads interleaved s16le PCM. Once capture has ended and the queued
// audio is read, it returns io.EOF after a stop and the failure otherwise.
func (c *Capture) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 {
		chunk, ok := <-c.chunks
		if !ok {
			if c.err != nil {
				return 0, c.err
			}
			return 0, io.EOF
		}
		c.pending = chunk
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// Wait blocks until capture has ended and its stream is released, without
// needing a Read. It returns nil after the context ended, and the failure
// otherwise.
func (c *Capture) Wait() error {
	<-c.done
	return c.err
}

// Close stops capture and waits for it to end.
func (c *Capture) Close() error {
	c.cancel()
	return c.Wait()
}

// DefaultDevice selects the Windows default capture endpoint (console role)
// each time capture opens, so it follows a change of the default input.
const DefaultDevice = "default"

// LegacyPrefix marks a device stored by the FFmpeg DirectShow capture this
// package replaced: "audio=<DirectShow device name>".
const LegacyPrefix = "audio="

// directShowNameUnits is the longest name of a waveIn-based DirectShow audio
// capture device in UTF-16 units: WAVEINCAPS.szPname holds MAXPNAMELEN (32)
// units including the NUL, so longer endpoint names arrive truncated.
const directShowNameUnits = 31

// FindByDirectShowName returns the device a stored DirectShow device name
// refers to: the device whose name, truncated to the waveIn length and
// trimmed like the old FFmpeg device list did, equals name, or whose full
// name does. It fails when no device or several devices match, for example a
// DirectShow filter that wraps no endpoint, so the input gets selected again.
func FindByDirectShowName(devices []Device, name string) (_ Device, truncated bool, _ error) {
	var found []Device
	for _, d := range devices {
		if d.Name == name || strings.TrimSpace(truncateUTF16(d.Name, directShowNameUnits)) == name {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 1:
		return found[0], found[0].Name != name, nil
	case 0:
		return Device{}, false, fmt.Errorf("audio input %q not found; select the input again", name)
	default:
		return Device{}, false, fmt.Errorf("audio input %q matches %d devices; select the input again", name, len(found))
	}
}

// truncateUTF16 returns the longest prefix of s of at most n UTF-16 units
// that does not split a character.
func truncateUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
