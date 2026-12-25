package recording

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// gatedEncoder holds every write until open is closed.
type gatedEncoder struct {
	proc.Process
	held chan struct{}
	open chan struct{}
}

func (g *gatedEncoder) WriteStdin(pcm []byte) (int, error) {
	select {
	case <-g.open:
	case g.held <- struct{}{}:
		<-g.open
	}
	return g.Process.WriteStdin(pcm)
}

func TestBlockedRecorderKeeps3s(t *testing.T) {
	held, open := make(chan struct{}), make(chan struct{})
	previous := startSegmentEncoder
	startSegmentEncoder = func(cfg *types.Recorder, out io.Writer) (proc.Process, error) {
		enc, err := previous(cfg, out)
		return &gatedEncoder{Process: enc, held: held, open: open}, err
	}
	t.Cleanup(func() { startSegmentEncoder = previous })
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: localOnDemandRecorder(t, "blocked")})
	file := startCaptureTestRecorder(t, r)

	const chunkBytes = audio.BytesPerSecond / 100 // 10 ms
	input := make([]byte, 301*chunkBytes)
	for i := range len(input) / 2 {
		binary.LittleEndian.PutUint16(input[2*i:], uint16(i&0xFFFF)) //nolint:gosec // G115: masked to 16 bits.
	}
	r.WriteAudio(input[:chunkBytes])
	<-held // The first chunk is already outside the queue.
	for chunk := range slices.Chunk(input[chunkBytes:], chunkBytes) {
		r.WriteAudio(chunk)
	}
	drops := r.Status().AudioDrops
	close(open)
	r.Stop()

	if drops != 0 {
		t.Fatalf("AudioDrops = %d, want 0", drops)
	}
	recorded, err := os.ReadFile(file) //nolint:gosec // G304: test reads its own temp recording.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(recorded, input) {
		t.Fatalf("recorded %d bytes that differ from the %d captured", len(recorded), len(input))
	}
}
