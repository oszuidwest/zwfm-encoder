package streaming

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/proc"
	"github.com/oszuidwest/zwfm-encoder/internal/proc/proctest"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/testnet"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

const (
	testSecond = 100 * pcmts.BlockBytes
	opusPacket = 10 * pcmts.BlockBytes
)

func TestIdleListenerEncodesOnlyTestSeconds(t *testing.T) {
	stream := &types.Stream{Host: "127.0.0.1", Port: testnet.FreeUDPPort(t)}
	fanout, err := srtfanout.NewServer(listenerFanoutConfig(stream))
	if err != nil {
		t.Fatal(err)
	}
	if err := fanout.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fanout.Shutdown(); _ = fanout.Wait() })

	// The second size does not divide an Opus packet; the third is the largest read of the capture loop.
	for _, size := range []int{pcmts.BlockBytes, 1024 * 4, opusPacket} {
		m := NewManager()
		run, caller := &encoderRun{audioCh: make(chan []byte, 1)}, make(chan []byte, 1)
		m.streams["listener"] = &Stream{state: types.ProcessRunning, mode: types.StreamModeListener, fanout: fanout, encoder: run}
		m.streams["caller"] = &Stream{state: types.ProcessRunning, mode: types.StreamModeCaller, audioCh: caller}
		chunk := make([]byte, size)
		feed := func(seconds int) (queued, all int) {
			for ; all < seconds*testSecond; all += size {
				copies := 0
				m.WriteAudioFanOutShared(size, func() []byte { copies++; return chunk })
				if want := len(run.audioCh) + len(caller); copies != want {
					t.Fatalf("chunks of %d bytes: asked for %d chunks to queue %d", size, copies, want)
				}
				if len(caller) != 1 || len(<-caller) != size {
					t.Fatalf("chunks of %d bytes: the push stream did not get the whole chunk after %d bytes", size, all)
				}
				if len(run.audioCh) == 1 {
					queued += len(<-run.audioCh)
				}
			}
			return queued, all
		}

		idle, _ := feed(150)
		if idle < 3*testSecond || idle > 3*(testSecond+opusPacket) || idle%opusPacket != 0 {
			t.Errorf("chunks of %d bytes: 150 s without clients queued %d bytes, want three seconds in whole Opus packets", size, idle)
		}

		conn := dialTestSubscriber(t, stream.Endpoint())
		waitUntil(t, "the client to register", func() bool { return fanout.ClientCount() == 1 })
		served, all := feed(10)
		if served != all {
			t.Errorf("chunks of %d bytes: 10 s with a client queued %d bytes, want all %d", size, served, all)
		}

		_ = conn.Close()
		waitUntil(t, "the client to leave", func() bool {
			fanout.Write([]byte{0}) // The server notices a closed client only on a write.
			return fanout.ClientCount() == 0
		})
		if rest, _ := feed(10); rest >= opusPacket || (served+rest)%opusPacket != 0 {
			t.Errorf("chunks of %d bytes: %d bytes with a client and %d after it left, want only the last Opus packet filled", size, served, rest)
		}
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

func TestIdleListenerReportsEncoderFailure(t *testing.T) {
	for _, seconds := range []struct{ healthy, broken int }{{0, 1}, {10, 60}} {
		stream := &types.Stream{ID: "listener", Enabled: true, Mode: types.StreamModeListener, Host: "127.0.0.1", Port: testnet.FreeUDPPort(t), Codec: types.CodecOpus}
		m, events := startStreamWith(t, func(ctx context.Context, _ *types.Stream) (proc.Process, error) {
			return failingEncoder{proctest.Start(ctx, longRunning)}, nil
		}, stream)
		m.current(stream.ID).backoff = util.NewBackoff(time.Hour, time.Hour)
		startMonitor(t, m, stream)

		chunk := make([]byte, testSecond/10)
		for range 10 * seconds.healthy {
			m.WriteAudioFanOut(chunk)
		}
		if !m.Statuses()[stream.ID].EncoderRunning {
			t.Errorf("%+v: a healthy encoder without clients is not reported as running", seconds)
		}
		chunk[0] = 1
		for range 10 * seconds.broken {
			m.WriteAudioFanOut(chunk)
		}

		events.waitFor(t, "stream_retry", 1)
		if got := events.names(); !slices.Equal(got, []string{"stream_started", "stream_error", "stream_retry"}) {
			t.Errorf("%+v: events = %v, want [stream_started stream_error stream_retry]", seconds, got)
		}
		if got := m.Statuses()[stream.ID]; got.State != types.ProcessRunning || got.EncoderRunning || got.Error == "" || got.RetryCount != 1 {
			t.Errorf("%+v: status = %+v, want a running listener whose encoder failed once", seconds, got)
		}
	}
}
