package capture

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/synctest"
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
			for i := range queueChunks + 1 { // the last chunk does not fit
				chunk := []byte{byte(i), byte(i)}
				q.Push(chunk)
				if i < queueChunks {
					want = append(want, chunk...)
				}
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
				t.Fatalf("read %d bytes, want the first %d chunks in order (%d bytes)", len(got), queueChunks, len(want))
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
