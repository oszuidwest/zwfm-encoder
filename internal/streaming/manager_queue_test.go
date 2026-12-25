package streaming

import (
	"io"
	"testing"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestBlockedStreamKeeps500ms(t *testing.T) {
	t.Parallel()
	start := fakeStart(proctest.Behavior{BlockStdin: true})
	chunk := make([]byte, audio.BytesPerSecond/100) // 10 ms

	keeps500ms := func(t *testing.T, stream *types.Stream, queue func(*Stream) chan []byte) {
		t.Helper()
		m, _ := startStreamWith(t, start, stream)
		t.Cleanup(func() { m.Stop(stream.ID) })
		q := queue(m.current(stream.ID))
		m.WriteAudioFanOut(chunk)
		waitUntil(t, "the writer to block on the first chunk", func() bool { return len(q) == 0 })

		for range 50 {
			m.WriteAudioFanOut(chunk)
		}
		if drops := m.Statuses()[stream.ID].AudioDrops; drops != 0 || len(q) != 50 {
			t.Fatalf("%d chunks dropped and %d queued, want 0 and 50", drops, len(q))
		}
	}

	t.Run("caller", func(t *testing.T) {
		t.Parallel()
		// A refused connection would end the run, and with it the blocked writer.
		port := startTestSRTServer(t, func(srt.ConnRequest) srt.ConnType { return srt.PUBLISH },
			func(conn srt.Conn) { _, _ = io.Copy(io.Discard, conn) })
		keeps500ms(t, pcmCallerStream(port), func(s *Stream) chan []byte { return s.audioCh })
	})
	t.Run("listener", func(t *testing.T) {
		t.Parallel()
		stream := validStream()
		stream.Mode, stream.Host, stream.Port = types.StreamModeListener, "127.0.0.1", testnet.FreeUDPPort(t)
		keeps500ms(t, stream, func(s *Stream) chan []byte { return s.encoder.audioCh })
	})
}
