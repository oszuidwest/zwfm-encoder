package encoder

import (
	"bytes"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

type inputReadFunc func([]byte) (int, error)

func (f inputReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestInputReadinessClearsAfterFlushedPCMEnds(t *testing.T) {
	e := newSourceLifecycleTestEncoder(t)
	e.state, e.sourceRunID = types.StateRunning, 1
	e.stopChan = make(chan struct{})
	t.Cleanup(func() { e.state = types.StateStopped })
	pcm := bytes.NewReader(singleChannelPCM(16384, 16384))
	sawTail := false
	e.sourceStdout = io.NopCloser(inputReadFunc(func(p []byte) (int, error) {
		n, err := pcm.Read(p)
		if err == io.EOF {
			// The media timeout flush reaches consumers before teardown completes.
			sawTail = e.Status().Input == types.InputReady && e.AudioLevels().Left > -10
		}
		return n, err
	}))
	e.runDistributor(1)
	if !sawTail {
		t.Fatal("flushed PCM did not reach readiness and the level meter")
	}
	if got := e.Status().Input; got != types.InputLost {
		t.Fatalf("Input = %q after the terminal read while source teardown is pending, want lost", got)
	}
	// Supervision reads these to report the source's own exit error, not a stall.
	if _, last := e.audioTimes(1); last.IsZero() {
		t.Fatal("distributor exit erased the run's audio history")
	}
}

func TestRestartedRunIsReadyAfterEarlierRunEnded(t *testing.T) {
	t.Parallel()
	e := &Encoder{state: types.StateRunning, sourceRunID: 1}
	e.noteAudio(1)
	e.runDistributor(1) // run 1's PCM ends
	e.sourceRunID = 2
	e.noteAudio(2)
	e.runDistributor(1) // a stale exit of the old run
	if got := e.Status().Input; got != types.InputReady {
		t.Fatalf("Input = %q for the restarted run after an earlier run's PCM ended, want ready", got)
	}
}

func TestInputStateFollowsPCMFromCurrentRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) { // The clock stands still, so a slow run cannot age the PCM.
		now := time.Now()
		for _, tt := range []struct {
			name       string
			state      types.EncoderState
			last, lost time.Time
			audioRun   uint64
			want       types.InputState
		}{
			{name: "opened but no PCM", state: types.StateRunning, audioRun: 1, want: types.InputWaiting},
			{name: "recent PCM", state: types.StateRunning, audioRun: 1, last: now, want: types.InputReady},
			{name: "stalled PCM", state: types.StateRunning, audioRun: 1, last: now.Add(-3 * time.Second), want: types.InputLost},
			{name: "old run", state: types.StateRunning, audioRun: 2, last: now, want: types.InputWaiting},
			{name: "outage awaiting confirmation", state: types.StateRunning, audioRun: 1, last: now, lost: now.Add(-time.Minute), want: types.InputWaiting},
			{name: "outage before PCM", state: types.StateRunning, audioRun: 1, lost: now, want: types.InputLost},
			{name: "outage while the input opens", state: types.StateStarting, lost: now, want: types.InputLost},
			{name: "stopped", state: types.StateStopped, audioRun: 1, last: now, want: types.InputOff},
		} {
			e := &Encoder{state: tt.state, sourceRunID: 1, audioRunID: tt.audioRun, lastAudioAt: tt.last, inputLostAt: tt.lost}
			if got := e.Status().Input; got != tt.want {
				t.Errorf("%s: Input = %q, want %q", tt.name, got, tt.want)
			}
		}
	})
}
