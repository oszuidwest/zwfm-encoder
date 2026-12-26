package recording

import (
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestWriteAudioNeverBlocksAndCountsDrops(t *testing.T) {
	t.Parallel()
	const queued = 300 // 3 s in 10 ms chunks
	r := &GenericRecorder{id: "r1", audioCh: make(chan []byte, recorderAudioBufferChunks)}
	r.recording.Store(true)
	r.status.Store(&types.ProcessStatus{})
	done := make(chan struct{})
	go func() {
		for i := range queued + 3 {
			r.WriteAudio([]byte{byte(i)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WriteAudio blocked when the buffer was full")
	}
	if got := r.Status().AudioDrops; got != 3 {
		t.Fatalf("audioDrops = %d, want 3", got)
	}
	if got := len(r.audioCh); got != queued {
		t.Fatalf("buffered chunks = %d, want %d", got, queued)
	}
	for i := range queued {
		if got := <-r.audioCh; got[0] != byte(i) {
			t.Fatalf("buffered chunk %d = %d, want %d", i, got[0], byte(i))
		}
	}
}

func TestWriteAudioConcurrentWithTeardownNoPanic(t *testing.T) {
	t.Parallel()
	for range 50 {
		r := &GenericRecorder{id: "r1", audioCh: make(chan []byte, 4)}
		r.recording.Store(true)
		ch := r.audioCh
		drained := make(chan struct{})
		go func() {
			for range ch {
			}
			close(drained)
		}()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 200 {
					r.WriteAudio([]byte{1, 2, 3, 4})
				}
			})
		}
		wg.Go(func() {
			r.audioMu.Lock()
			audioCh := r.audioCh
			r.audioCh = nil
			r.audioMu.Unlock()
			if audioCh != nil {
				close(audioCh)
			}
		})
		wg.Wait()
		<-drained
	}
}

func TestWriteAudioNoopWhenNotRecording(t *testing.T) {
	t.Parallel()
	noCh := &GenericRecorder{id: "r1"}
	noCh.recording.Store(true)
	noCh.WriteAudio([]byte{1})
	if got := noCh.audioDrops.Load(); got != 0 {
		t.Fatalf("audioDrops with nil channel = %d, want 0", got)
	}
	stopped := &GenericRecorder{id: "r2", audioCh: make(chan []byte, 2)}
	stopped.WriteAudio([]byte{1})
	if got := len(stopped.audioCh); got != 0 {
		t.Fatalf("buffered chunks while stopped = %d, want 0", got)
	}
}

func TestCaptureRecordingFlagFollowsLifecycle(t *testing.T) {
	t.Setenv(fakeEncoderFailWriteEnv, "1")
	r := newTestRecorder(t, GenericRecorderConfig{
		Recorder: localOnDemandRecorder(t, "capture-state"),
	})
	t.Cleanup(func() { r.Stop() })
	for range 2 {
		startCaptureTestRecorder(t, r)
		if !r.IsRecording() {
			t.Fatal("running recorder is not accepting audio")
		}
		writeUntilRecorderLeavesRunning(t, r)
		waitForRecorderState(t, r, types.ProcessError)
		r.WriteAudio([]byte{1, 2, 3, 4})
		if r.IsRecording() || r.audioCh != nil {
			t.Fatal("failed recorder is still accepting audio")
		}
		r.Stop()
		if r.IsRecording() {
			t.Fatal("stopped recorder is still accepting audio")
		}
	}
}

func TestManagerWriteAudioSharesOneCopyAcrossRecorders(t *testing.T) {
	t.Parallel()
	m, err := NewManager(t.TempDir(), 60, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	add := func(id string, recording bool) *GenericRecorder {
		cfg := localOnDemandRecorder(t, id)
		if err := m.AddRecorder(cfg); err != nil {
			t.Fatalf("add recorder %s: %v", id, err)
		}
		rec := m.recorders[id]
		rec.recording.Store(recording)
		rec.audioCh = make(chan []byte, 4)
		return rec
	}
	a := add("a", true)
	b := add("b", true)
	c := add("c", false)
	src := []byte{1, 2, 3, 4}
	m.WriteAudio(src)
	src[0] = 99 // Simulate distributor buffer reuse.
	ga := <-a.audioCh
	gb := <-b.audioCh
	if ga[0] != 1 || gb[0] != 1 {
		t.Fatalf("recorders saw the mutated source buffer: a=%d b=%d, want 1", ga[0], gb[0])
	}
	if &ga[0] != &gb[0] {
		t.Fatal("running recorders did not share one copied slice")
	}
	if got := len(c.audioCh); got != 0 {
		t.Fatalf("inactive recorder received %d chunks, want 0", got)
	}
}
