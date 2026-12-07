// Package capture holds what every in-process audio backend shares: the
// Source contract and the queue between a device and its reader.
package capture

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

// The PCM format every Source delivers: s16le, interleaved.
const (
	SampleRate = 48000
	Channels   = 2
)

// Device is an input as the settings page lists it.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Source is in-process capture of s16le stereo PCM at SampleRate.
//
// Read returns PCM or an error, never both: the encoder drops bytes that come
// with an error. Wait returns once the device is released and must not depend
// on Read, which runs concurrently. Cancelling the open's ctx unblocks Read and
// ends Wait; a failed capture ends Wait with the failure.
type Source interface {
	io.Reader
	Wait() error
}

// queueChunks holds at least a second of audio in chunks of 10 ms or more.
const queueChunks = 100

// Queue is a Source that a device goroutine or callback feeds, read by one
// reader. Push never blocks: a full queue drops its oldest chunk, so a reader
// that falls behind finds recent audio and Wait never depends on Read.
type Queue struct {
	chunks  chan []byte
	pending []byte // Owned by Read.
	drops   atomic.Int64
	logged  int64 // Drops Read has reported.
	done    chan struct{}
	end     sync.Once
	err     error
}

// NewQueue returns an empty queue.
func NewQueue() *Queue {
	return &Queue{chunks: make(chan []byte, queueChunks), done: make(chan struct{})}
}

// Push queues pcm, whole frames that the queue owns from then on.
func (q *Queue) Push(pcm []byte) {
	select {
	case q.chunks <- pcm:
		return
	default:
	}
	select {
	case <-q.chunks:
		q.drops.Add(1) // Read reports the total, off the device's thread.
	default:
	}
	select {
	case q.chunks <- pcm:
	default:
		q.drops.Add(1) // An overlapping Push took the freed slot.
	}
}

// End is called once the device is released and every Push has returned,
// with nil after a cancel. Only the first call counts.
func (q *Queue) End(err error) {
	q.end.Do(func() {
		q.err = err
		close(q.done)
	})
}

// Read returns queued PCM. After End it returns what is still queued, then
// End's error, or io.EOF after a cancel.
func (q *Queue) Read(p []byte) (int, error) {
	if d := q.drops.Load(); d != q.logged && (q.logged == 0 || d/100 != q.logged/100) {
		q.logged = d
		slog.Warn("audio capture reader fell behind, dropping audio", "drops", d)
	}
	for len(q.pending) == 0 {
		select {
		case q.pending = <-q.chunks:
		case <-q.done:
			select {
			case q.pending = <-q.chunks:
			default:
				return 0, cmp.Or(q.err, io.EOF)
			}
		}
	}
	n := copy(p, q.pending)
	q.pending = q.pending[n:]
	return n, nil
}

// Wait returns End's error once End was called.
func (q *Queue) Wait() error {
	<-q.done
	return q.err
}

// Session is a device that a goroutine pulls PCM from.
type Session interface {
	// Next returns captured PCM, which the caller owns, or none after a Wake.
	Next() ([]byte, error)
	// Wake makes a pending Next return, and the next one if none is pending
	// yet; it is called from another goroutine.
	Wake()
	// Close releases the device.
	Close()
}

// Pump queues s's PCM until ctx is cancelled or Next fails, then closes s and
// ends q: nil after a cancel, decided before Close so a cancel during cleanup
// does not hide a failure.
func Pump(ctx context.Context, q *Queue, s Session) {
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		s.Wake()
		close(woken)
	})
	var err error
	for err == nil && ctx.Err() == nil {
		var pcm []byte
		if pcm, err = s.Next(); len(pcm) > 0 {
			q.Push(pcm)
		}
	}
	if ctx.Err() != nil {
		err = nil
	}
	if !stop() {
		<-woken // Close must not run under a Wake that already started.
	}
	s.Close()
	q.End(err)
}
