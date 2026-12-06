package streaming

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestFFmpegCallerStreamsDecodeWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	for _, tc := range []struct {
		codec            types.Codec
		encoder, format  string
		wantCodecName    string
		transportPackets bool
	}{
		{types.CodecMP3, "libmp3lame", "mp3", "mp3", false},
		{types.CodecOpus, "", "mpegts", "opus", true}, // encoded in process
	} {
		t.Run(string(tc.codec), func(t *testing.T) {
			t.Parallel()
			skipWithoutEncoder(t, ffmpegPath, tc.encoder)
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
			m, _ := startStreamWith(t, ffmpegPath, stream)
			feedAudio(t, m)
			waitUntil(t, "a second of the stream", func() bool { mu.Lock(); defer mu.Unlock(); return size >= 20000 })
			if err := m.Stop(stream.ID); err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			received := slices.Concat(msgs...)
			for i, msg := range msgs {
				if len(msg) > srtfanout.PayloadSize || tc.transportPackets && len(msg)%pcmts.PacketSize != 0 {
					t.Errorf("message %d has %d bytes, want at most %d (whole TS packets: %t)", i, len(msg), srtfanout.PayloadSize, tc.transportPackets)
				}
			}
			mu.Unlock()
			if tc.transportPackets {
				if !bytes.HasPrefix(received, []byte{0x47, 0x40, 0x00}) {
					t.Fatalf("transport stream starts with % x, want a PAT", received[:min(4, len(received))])
				}
				// Stop can cut the last PES short; up to the last PAT the PES packets are whole.
				if last, ok := lastPAT(received); ok {
					received = received[:last]
				}
			}

			decoded := probeAndDecode(t, ffmpegPath, ffprobePath, tc.format, tc.wantCodecName, received)
			if len(decoded) < pcmts.SampleRate*4/2 {
				t.Fatalf("FFmpeg decoded %d bytes, want at least half a second", len(decoded))
			}
		})
	}
}

// At most 3 s of audio: FFmpeg 7.1 and 8.0 read 4.3 s by default before their first output.
func TestFFmpegListenerStreamServesLateSubscriber(t *testing.T) {
	t.Parallel()
	ffmpegPath, _ := requireFFmpegTools(t)
	skipWithoutEncoder(t, ffmpegPath, "libmp3lame")
	port := testnet.FreeUDPPort(t)
	stream := &types.Stream{ID: "mp3-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecMP3}
	m, events := startStreamWith(t, ffmpegPath, stream)
	received, fed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fed)
		block := testPCM(pcmts.BlockFrames)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(pcmts.BlockDuration) {
			select {
			case <-received:
				return
			default:
				m.WriteAudioFanOut(block)
			}
		}
	}()
	t.Cleanup(func() { _ = m.Stop(stream.ID); <-fed })
	time.Sleep(500 * time.Millisecond)

	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	defer time.AfterFunc(10*time.Second, func() { _ = conn.Close() }).Stop() // unblocks a stalled Read
	n, err := conn.Read(make([]byte, 2048))
	close(received)
	_ = conn.Close()
	if n == 0 {
		t.Fatalf("late subscriber Read() = 0, %v; want encoded audio", err)
	}
	if err := m.Stop(stream.ID); err != nil {
		t.Fatal(err)
	}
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

// A late subscriber must be able to decode from the next PAT on.
func TestOpusListenerStreamDecodesWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	port := testnet.FreeUDPPort(t)
	stream := &types.Stream{ID: "opus-listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: port, Codec: types.CodecOpus}
	m, _ := startPCMStream(t, stream) // no FFmpeg for the encoder
	t.Cleanup(func() { _ = m.Stop(stream.ID) })
	feedAudio(t, m)
	time.Sleep(500 * time.Millisecond) // several PES go out before the join

	conn := dialTestSubscriber(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	defer time.AfterFunc(10*time.Second, func() { _ = conn.Close() }).Stop() // unblocks a stalled Read
	var ts []byte
	for buf := make([]byte, 2048); len(ts) < 25000; { // enough for two PATs
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("subscriber Read() error = %v", err)
		}
		ts = append(ts, buf[:n]...)
	}
	_ = conn.Close()
	if err := m.Stop(stream.ID); err != nil {
		t.Fatal(err)
	}
	first, ok := fromPAT(ts)
	last, okLast := lastPAT(first)
	if !ok || !okLast {
		t.Fatal("no two PATs in a second of the stream")
	}
	ts = first[:last]

	if decoded := probeAndDecode(t, ffmpegPath, ffprobePath, "mpegts", "opus", ts); len(decoded) == 0 || len(decoded)%pcmts.BlockBytes != 0 {
		t.Fatalf("FFmpeg decoded %d bytes, want whole 10 ms frames", len(decoded))
	}
}

// probeAndDecode checks that data holds one 48 kHz stereo stream of codec and
// returns FFmpeg's s16le decode of it.
func probeAndDecode(t *testing.T, ffmpegPath, ffprobePath, format, codec string, data []byte) []byte {
	t.Helper()
	out := runTool(t, false, data, ffprobePath, "-v", "error", "-f", format, "-i", "pipe:0", "-of", "json",
		"-show_entries", "stream=codec_name,sample_rate,channels")
	var probed struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out, &probed); err != nil || len(probed.Streams) != 1 {
		t.Fatalf("ffprobe: %v, %s", err, out)
	}
	s := probed.Streams[0]
	if got, want := fmt.Sprintf("%v %v %v", s["codec_name"], s["sample_rate"], s["channels"]), codec+" 48000 2"; got != want {
		t.Fatalf("ffprobe stream = %s, want %s", got, want)
	}
	return runTool(t, false, data, ffmpegPath, "-nostdin", "-v", "error", "-f", format, "-i", "pipe:0",
		"-map", "0:a", "-f", "s16le", "pipe:1")
}

// skipWithoutEncoder skips unless FFmpeg has encoder; "" needs none.
func skipWithoutEncoder(t *testing.T, ffmpegPath, encoder string) {
	t.Helper()
	if encoder != "" && !ffmpegHasEncoder(t, ffmpegPath, encoder) && os.Getenv("REQUIRE_FFMPEG") == "" {
		t.Skipf("ffmpeg encoder %s not available", encoder)
	}
}
