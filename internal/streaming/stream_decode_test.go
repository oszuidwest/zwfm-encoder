package streaming

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/lame/lametest"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// TestCallerStreamsDecodeWithFFmpeg checks that an independent decoder accepts the SRT payload.
func TestCallerStreamsDecodeWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	for _, tc := range []struct {
		codec         types.Codec
		format        string
		wantCodecName string
	}{
		{types.CodecMP3, "mp3", "mp3"},
		{types.CodecOpus, "mpegts", "opus"},
	} {
		t.Run(string(tc.codec), func(t *testing.T) {
			t.Parallel()
			if tc.codec == types.CodecMP3 {
				lametest.Require(t)
			}
			var (
				mu   sync.Mutex
				msgs [][]byte
				size int
			)
			port := startTestSRTServer(t, acceptEncrypted, func(conn srt.Conn) {
				for buf := make([]byte, 2048); ; {
					n, err := conn.Read(buf)
					mu.Lock()
					if n > 0 {
						msgs, size = append(msgs, bytes.Clone(buf[:n])), size+n
					}
					mu.Unlock()
					if err != nil {
						return
					}
				}
			})
			stream := pcmCallerStream(port)
			stream.Codec, stream.Password = tc.codec, callerPassword
			m, _ := startStreamWith(t, nil, stream)
			feedAudio(t, m)
			waitUntil(t, "20,000 encoded bytes", func() bool { mu.Lock(); defer mu.Unlock(); return size >= 20000 })
			m.Stop(stream.ID)

			mu.Lock()
			received := slices.Concat(msgs...)
			for i, msg := range msgs {
				if len(msg) > srtfanout.PayloadSize || tc.format == "mpegts" && len(msg)%pcmts.PacketSize != 0 {
					t.Errorf("message %d has %d bytes, want at most %d (whole TS packets: %t)", i, len(msg), srtfanout.PayloadSize, tc.format == "mpegts")
				}
			}
			mu.Unlock()
			if tc.format == "mpegts" {
				if !bytes.HasPrefix(received, []byte{0x47, 0x40, 0x00}) {
					t.Fatalf("transport stream starts with % x, want a PAT", received[:min(4, len(received))])
				}
				// Stop can cut the last PES short; a PAT comes before each PES.
				if last, ok := lastPAT(received); ok {
					received = received[:last]
				}
			}

			var probed struct {
				Streams []map[string]any `json:"streams"`
			}
			out := runTool(t, false, received, ffprobePath, "-v", "error", "-f", tc.format, "-i", "pipe:0", "-of", "json",
				"-show_entries", "stream=codec_name,sample_rate,channels")
			if err := json.Unmarshal(out, &probed); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"codec_name": tc.wantCodecName, "sample_rate": "48000", "channels": "2"}
			if len(probed.Streams) != 1 {
				t.Fatalf("ffprobe streams = %v, want one with %v", probed.Streams, want)
			}
			for key, value := range want {
				if got := fmt.Sprint(probed.Streams[0][key]); got != value {
					t.Errorf("stream %s = %s, want %s", key, got, value)
				}
			}
			decoded := runTool(t, false, received, ffmpegPath, "-nostdin", "-v", "error", "-f", tc.format, "-i", "pipe:0",
				"-map", "0:a", "-f", "s16le", "pipe:1")
			if len(decoded) < pcmts.SampleRate*4/2 {
				t.Fatalf("FFmpeg decoded %d bytes, want at least half a second", len(decoded))
			}
		})
	}
}

func TestMP3ListenerStreamServesLateSubscriber(t *testing.T) {
	lametest.Require(t)
	port := testnet.FreeUDPPort(t) // Keep this test serial.
	stream := &types.Stream{ID: "mp3-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecMP3}
	m, events := startStreamWith(t, nil, stream)
	block := testPCM(pcmts.BlockFrames)
	for range 110 { // Past the first second, so the encoder idles when the client connects.
		m.WriteAudioFanOut(block)
	}
	received, fed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fed)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(pcmts.BlockDuration) {
			select {
			case <-received:
				return
			default:
				m.WriteAudioFanOut(block)
			}
		}
	}()
	t.Cleanup(func() { m.Stop(stream.ID); <-fed })
	time.Sleep(500 * time.Millisecond)

	conn := dialTestSubscriber(t, stream.Endpoint())
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, err := conn.Read(make([]byte, 2048))
	close(received)
	_ = conn.Close()
	if n == 0 {
		t.Fatalf("late subscriber Read() = 0, %v; want encoded audio", err)
	}
	m.Stop(stream.ID)
	if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_stopped"}) {
		t.Fatalf("events = %v, want [stream_started stream_stopped]", got)
	}
	assertUDPPortAvailable(t, port)
}

func lastPAT(ts []byte) (int, bool) {
	for off := len(ts) - len(ts)%pcmts.PacketSize - pcmts.PacketSize; off > 0; off -= pcmts.PacketSize {
		if pat, ok := fromPAT(ts[off : off+pcmts.PacketSize]); ok && len(pat) > 0 {
			return off, true
		}
	}
	return 0, false
}
