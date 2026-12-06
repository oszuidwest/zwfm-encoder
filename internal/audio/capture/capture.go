// Package capture holds what every in-process audio backend shares: the
// Source contract and the queue between a device and its reader.
package capture

import (
	"cmp"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Source is in-process capture of s16le stereo PCM at 48 kHz.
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
// reader. Push never blocks: a reader that falls behind loses the incoming
// audio, so the device is always drained and Wait never depends on Read.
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
	default:
		q.drops.Add(1) // Read logs it, off the device's thread.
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
