package dante

import (
	"encoding/binary"
	"testing"
	"testing/synctest"
	"time"
)

// A reader stall must cost audio, not reception or latency.
func TestReceiverStaysLiveAfterReaderStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeTransmitter()
		defer h.close(t)
		h.start(t)
		r, err := Open(t.Context(), testInput)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		flow := <-h.flows

		const packetFrames = 32 // As negotiated with the fake transmitter.
		start := time.Now()
		age := func(frame uint64) time.Duration {
			return time.Since(start.Add(time.Duration(frame) * time.Second / sampleRate)) //nolint:gosec // Test positions are small.
		}
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for frame := uint64(0); ; frame += packetFrames {
				select {
				case <-stop:
					return
				default:
				}
				payload := make([]byte, packetFrames*4)
				for i := range uint64(packetFrames) {
					// Each frame carries its own position; silence reads as zero.
					binary.BigEndian.PutUint16(payload[i*4:], uint16(frame+i))
					binary.BigEndian.PutUint16(payload[i*4+2:], uint16((frame+i)>>16)+1)
				}
				_, _ = h.media.WriteTo(mediaDatagram(uint32(frame), payload), flow.target)
				time.Sleep(packetFrames * time.Second / sampleRate)
			}
		}()
		defer func() { close(stop); <-stopped }()

		buffer := make([]byte, 4096)
		var next uint64
		read := func(resync bool) (first, last uint64) {
			t.Helper()
			n, err := r.Read(buffer)
			if err != nil {
				t.Fatalf("Read after %s: %v", time.Since(start), err)
			}
			for offset := 0; offset+outputFrameSize <= n; offset += outputFrameSize {
				left := uint64(binary.LittleEndian.Uint16(buffer[offset:]))
				right := uint64(binary.LittleEndian.Uint16(buffer[offset+2:]))
				frame := (right-1)<<16 | left
				if right == 0 || frame != next && (!resync || offset != 0) {
					t.Fatalf("read frame %d after %d at %s; want transmitted audio in order", frame, next-1, time.Since(start))
				}
				next = frame + 1
				if offset == 0 {
					first = frame
				}
				last = frame
			}
			return first, last
		}
		for time.Since(start) < time.Second {
			read(false)
		}

		for len(h.media.packets) > 0 {
			<-h.media.packets
		}
		const stall = 3 * time.Second
		time.Sleep(stall)
		if sent := len(h.media.packets); sent < int(stall/keepaliveInterval)-1 {
			t.Fatalf("%d keepalives during the stall; want one every %s", sent, keepaliveInterval)
		}
		// Only the queue's second of the newest audio is left over.
		if first, _ := read(true); age(first) < 900*time.Millisecond || age(first) > 1100*time.Millisecond {
			t.Fatalf("first audio after the stall is %s old; want the newest second", age(first))
		}
		resumed := time.Now()
		var last uint64
		for time.Since(resumed) < 100*time.Millisecond {
			_, last = read(false)
		}
		if age(last) > 20*time.Millisecond || time.Since(resumed) > 120*time.Millisecond {
			t.Fatalf("audio is %s old %s after resuming; want live within 100 ms", age(last), time.Since(resumed))
		}
	})
}
