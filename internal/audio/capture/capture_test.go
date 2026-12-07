package capture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueue(t *testing.T) {
	errDevice := errors.New("device gone")
	tests := []struct {
		name    string
		endErr  error
		wantErr error
	}{
		{name: "cancelled", wantErr: io.EOF},
		{name: "failed", endErr: errDevice, wantErr: errDevice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := NewQueue()
			var want []byte
			for i := range queueChunks + 1 {
				chunk := []byte{byte(i), byte(i)}
				q.Push(chunk)
				if i > 0 {
					want = append(want, chunk...)
				}
			}
			if d := q.drops.Load(); d != 1 {
				t.Fatalf("drops = %d after one overflow, want 1", d)
			}
			q.End(tt.endErr)
			q.End(errors.New("too late"))
			if err := q.Wait(); !errors.Is(err, tt.endErr) {
				t.Fatalf("Wait() = %v without a reader, want %v", err, tt.endErr)
			}
			var got []byte
			p := make([]byte, 1)
			for {
				n, err := q.Read(p)
				if err != nil {
					if n != 0 || !errors.Is(err, tt.wantErr) {
						t.Fatalf("Read() = %d, %v at the end, want 0, %v", n, err, tt.wantErr)
					}
					break
				}
				got = append(got, p[:n]...)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("read %d bytes, want the last %d chunks in order (%d bytes)", len(got), queueChunks, len(want))
			}
		})
	}
}

func TestQueueEndUnblocksRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewQueue()
		read := make(chan error, 1)
		go func() {
			_, err := q.Read(make([]byte, 4))
			read <- err
		}()
		synctest.Wait()
		q.End(nil)
		if err := <-read; !errors.Is(err, io.EOF) {
			t.Fatalf("Read() = %v after End, want EOF", err)
		}
	})
}

// fakeSession yields one chunk, then fails with err or blocks until woken.
type fakeSession struct {
	err              error
	chunks           int
	woken            chan struct{}
	closed           bool
	closedDuringWake bool
}

func (s *fakeSession) Next() ([]byte, error) {
	s.chunks++
	if s.chunks == 1 {
		return []byte{1, 2, 3, 4}, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	<-s.woken
	return nil, errors.New("interrupted") // as a real device read reports a wake
}

// Wake lets Next return, then takes a moment, so a Close that does not wait
// for it lands inside it.
func (s *fakeSession) Wake() {
	close(s.woken)
	time.Sleep(time.Millisecond)
	s.closedDuringWake = s.closed
}

func (s *fakeSession) Close() { s.closed = true }

func TestPump(t *testing.T) {
	errDevice := errors.New("device gone")
	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "cancel ends cleanly", wantErr: io.EOF},
		{name: "a failure ends the queue with it", err: errDevice, wantErr: errDevice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &fakeSession{err: tt.err, woken: make(chan struct{})}
				q := NewQueue()
				go Pump(ctx, q, s)
				synctest.Wait()
				cancel() // a cancel after a failure must not hide it
				if err := q.Wait(); !errors.Is(err, tt.err) {
					t.Fatalf("Wait() = %v, want %v", err, tt.err)
				}
				if !s.closed || s.closedDuringWake {
					t.Fatalf("closed = %v, during a wake = %v; want closed after the wake", s.closed, s.closedDuringWake)
				}
				got, err := io.ReadAll(io.LimitReader(q, 4))
				if !bytes.Equal(got, []byte{1, 2, 3, 4}) || err != nil {
					t.Fatalf("read %v, %v; want the chunk", got, err)
				}
				if _, err := q.Read(make([]byte, 1)); !errors.Is(err, tt.wantErr) {
					t.Fatalf("Read() after the chunk = %v, want %v", err, tt.wantErr)
				}
			})
		})
	}
}
