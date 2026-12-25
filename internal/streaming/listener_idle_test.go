package streaming

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/lame/lametest"
	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

const testSecond = 100 * pcmts.BlockBytes

func listenerStream(t *testing.T, codec types.Codec) *types.Stream {
	t.Helper()
	return &types.Stream{ID: "listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: testnet.FreeUDPPort(t), Codec: codec}
}

// closeClient keeps writing, because fanout notices a closed client only then.
func closeClient(t *testing.T, conn srt.Conn, fanout *srtfanout.Server) {
	t.Helper()
	_ = conn.Close()
	waitUntil(t, "the client to leave", func() bool {
		fanout.Write([]byte{0})
		return fanout.ClientCount() == 0
	})
}

func queuedBytes(ch chan []byte) (n int) {
	for len(ch) > 0 {
		n += len(<-ch)
	}
	return n
}

func TestListenerEncodesOnlyTestSecondsWithoutClients(t *testing.T) {
	stream := listenerStream(t, types.CodecOpus)
	fanout, err := srtfanout.NewServer(listenerFanoutConfig(stream))
	if err != nil {
		t.Fatal(err)
	}
	if err := fanout.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fanout.Shutdown(); _ = fanout.Wait() })

	for _, chunkBytes := range []int{pcmts.BlockBytes, 2 * pcmts.BlockBytes, 1024 * 4, 10 * pcmts.BlockBytes} {
		const queue = 60 * 100
		m := NewManager()
		run := &encoderRun{audioCh: make(chan []byte, queue)}
		caller := &Stream{state: types.ProcessRunning, mode: types.StreamModeCaller, audioCh: make(chan []byte, queue)}
		m.streams["listener"] = &Stream{state: types.ProcessRunning, mode: types.StreamModeListener, fanout: fanout, encoder: run}
		m.streams["caller"] = caller

		chunk := make([]byte, chunkBytes)
		minute := func() (listener, all int) {
			for fed := 0; fed < 60*testSecond; fed += len(chunk) {
				m.WriteAudioFanOutShared(func() []byte { return chunk })
				all += len(chunk)
			}
			if got := queuedBytes(caller.audioCh); got != all {
				t.Fatalf("chunks of %d bytes: caller got %d bytes, want all %d", chunkBytes, got, all)
			}
			return queuedBytes(run.audioCh), all
		}

		for i := range 3 {
			got, _ := minute()
			if got < testSecond-chunkBytes || got > testSecond+2*opusPacketBytes || i == 0 && got%opusPacketBytes != 0 {
				t.Errorf("chunks of %d bytes: minute %d without clients queued %d bytes, want one second in whole Opus packets", chunkBytes, i, got)
			}
		}
		conn := dialTestSubscriber(t, stream.Endpoint())
		waitUntil(t, "the client to register", func() bool { return fanout.ClientCount() == 1 })
		if got, all := minute(); got != all {
			t.Errorf("chunks of %d bytes: a minute with a client queued %d bytes, want all %d", chunkBytes, got, all)
		}
		closeClient(t, conn, fanout)
	}
}

// failingEncoder fails on a chunk that starts with a 1.
type failingEncoder struct{ *proctest.Fake }

func (e failingEncoder) WriteStdin(data []byte) (int, error) {
	if data[0] == 1 {
		_ = e.Kill()
	}
	return e.Fake.WriteStdin(data)
}

func TestListenerEncoderFailureShowsWithoutClients(t *testing.T) {
	for _, tc := range []struct {
		name                string
		healthy, afterwards int // seconds of audio before and after the encoder breaks
		wantUp              bool
		wantEvents          []string
	}{
		{"on the first audio", 0, 1, false, []string{"stream_started", "stream_error", "stream_retry"}},
		{"within a minute", 10, 60, false, []string{"stream_started", "stream_error", "stream_retry"}},
		{"healthy", 150, 0, true, []string{"stream_started"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := listenerStream(t, types.CodecOpus)
			m, events := startStreamWith(t, func(ctx context.Context, _ *types.Stream) (proc.Process, error) {
				return failingEncoder{proctest.Start(ctx, longRunning)}, nil
			}, stream)
			m.current(stream.ID).backoff = util.NewBackoff(time.Hour, time.Hour)
			startMonitor(t, m, stream)

			chunk := make([]byte, 10*pcmts.BlockBytes)
			feed := func(seconds int) {
				for range seconds * testSecond / len(chunk) {
					m.WriteAudioFanOut(chunk)
				}
			}
			feed(tc.healthy)
			chunk[0] = 1
			feed(tc.afterwards)

			waitUntil(t, "the expected events", func() bool { return slices.Equal(events.names(), tc.wantEvents) })
			got := m.Statuses()[stream.ID]
			if got.State != types.ProcessRunning || got.EncoderRunning != tc.wantUp || (got.Error == "") != tc.wantUp || (got.RetryCount == 0) != tc.wantUp {
				t.Errorf("status = %+v, want encoder running, no error and no retries: %t", got, tc.wantUp)
			}
		})
	}
}

func TestListenerServesQuickClients(t *testing.T) {
	stream := listenerStream(t, types.CodecOpus)
	serve := func(m *Manager) {
		t.Helper()
		conn := dialTestSubscriber(t, stream.Endpoint())
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if n, err := conn.Read(make([]byte, 2048)); n == 0 {
			t.Fatalf("client got no audio: %v; status = %+v", err, m.Statuses()[stream.ID])
		}
	}
	// Around the end of the first test second.
	for _, blocks := range []int{99, 100, 101} {
		m, _ := startStreamWith(t, nil, stream)
		startMonitor(t, m, stream)
		run := waitListenerRun(t, m, stream.ID, nil)
		block := testPCM(pcmts.BlockFrames)
		for range blocks {
			m.WriteAudioFanOut(block)
			waitForListenerWriterToTakeAudio(t, run)
		}
		feedAudio(t, m)
		for range 4 {
			serve(m)
		}
		if got := m.Statuses()[stream.ID]; !got.EncoderRunning || got.RetryCount != 0 {
			t.Errorf("status = %+v, want a running encoder without retries", got)
		}
		m.Stop(stream.ID)
	}
}

func tone(hz float64, block int) []byte {
	pcm := make([]byte, 0, pcmts.BlockBytes)
	for i := range pcmts.BlockFrames {
		v := uint16(int(12000*math.Sin(2*math.Pi*hz*float64(block*pcmts.BlockFrames+i)/pcmts.SampleRate)) & 0xFFFF)
		pcm = binary.LittleEndian.AppendUint16(pcm, v)
		pcm = binary.LittleEndian.AppendUint16(pcm, v)
	}
	return pcm
}

func toneLevel(block []byte, hz float64) float64 {
	var re, im float64
	for i := range len(block) / 4 {
		v := float64(int16(binary.LittleEndian.Uint16(block[4*i:]))) //nolint:gosec // G115: s16le samples
		phase := 2 * math.Pi * hz * float64(i) / pcmts.SampleRate
		re, im = re+v*math.Cos(phase), im+v*math.Sin(phase)
	}
	return re*re + im*im
}

func TestListenerClientHearsNoOldAudioFFmpeg(t *testing.T) {
	ffmpegPath, _ := requireFFmpegTools(t)
	const before, after = 500, 1500 // Hz, before and since the first client left
	for _, tc := range []struct {
		codec  types.Codec
		format string
		maxOld int // blocks of 10 ms, for the encoder's own delay
	}{
		{types.CodecOpus, "mpegts", 1},
		{types.CodecMP3, "mp3", 6},
		{types.CodecPCM, "mpegts", 0},
	} {
		t.Run(string(tc.codec), func(t *testing.T) {
			if tc.codec == types.CodecMP3 {
				lametest.Require(t)
			}
			stream := listenerStream(t, tc.codec)
			m, _ := startStreamWith(t, nil, stream)
			t.Cleanup(func() { m.Stop(stream.ID) })
			run := waitListenerRun(t, m, stream.ID, nil)
			fanout := m.current(stream.ID).fanout
			dial := func() srt.Conn {
				conn := dialTestSubscriber(t, stream.Endpoint())
				waitUntil(t, "the client to register", func() bool { return fanout.ClientCount() == 1 })
				return conn
			}
			pos := 0
			feed := func(hz float64, blocks int) {
				for range blocks {
					m.WriteAudioFanOut(tone(hz, pos))
					waitForListenerWriterToTakeAudio(t, run) // a dropped chunk would shift the Opus packets
					pos++
				}
			}

			first := dial()
			feed(before, 107) // ends inside an Opus packet
			closeClient(t, first, fanout)
			feed(after, 300)
			second := dial()
			received := make(chan []byte)
			go func() { received <- readUntilIdle(second) }()
			feed(after, 60)
			ts := <-received
			if last, ok := lastPAT(ts); ok && tc.format == "mpegts" {
				ts = ts[:last]
			}

			pcm := runTool(t, false, ts, ffmpegPath, "-nostdin", "-v", "error", "-f", tc.format, "-i", "pipe:0", "-f", "s16le", "pipe:1")
			old, blocks := 0, len(pcm)/pcmts.BlockBytes
			for i := range blocks {
				if block := pcm[i*pcmts.BlockBytes:][:pcmts.BlockBytes]; toneLevel(block, before) > toneLevel(block, after) {
					old = i + 1
				}
			}
			if blocks < 40 || old > tc.maxOld {
				t.Errorf("client heard old audio in the first %d of %d blocks, want at most %d", old, blocks, tc.maxOld)
			}
		})
	}
}

func readUntilIdle(conn srt.Conn) (data []byte) {
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 2048)
	for wait := 10 * time.Second; ; wait = time.Second {
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		n, err := conn.Read(buf)
		if err != nil {
			return data
		}
		data = append(data, buf[:n]...)
	}
}
