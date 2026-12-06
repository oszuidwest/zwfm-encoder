package coreaudio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// fakeNative fails the binding named by step.
type fakeNative struct {
	step                      string
	stops, disposes, enqueues atomic.Int32
	cfCreated, cfReleased     atomic.Int32
	enqueueBlock              chan struct{} // An enqueue sends on it, then waits for a send.
}

func installFakeNative(t *testing.T, f *fakeNative) {
	t.Helper()
	if err := load(); err != nil { // A later load must not replace the fakes.
		t.Fatal(err)
	}
	newInput, setProperty, allocate, enqueue := audioQueueNewInput, audioQueueSetPropertyRef, audioQueueAllocateBuffer, audioQueueEnqueueBuffer
	start, stop, dispose, cfCreate, release := audioQueueStart, audioQueueStop, audioQueueDispose, cfStringCreateWithBytes, cfRelease
	t.Cleanup(func() {
		audioQueueNewInput, audioQueueSetPropertyRef, audioQueueAllocateBuffer, audioQueueEnqueueBuffer = newInput, setProperty, allocate, enqueue
		audioQueueStart, audioQueueStop, audioQueueDispose, cfStringCreateWithBytes, cfRelease = start, stop, dispose, cfCreate, release
		current.Store(nil)
		leaked.Store(false)
	})
	status := func(step string) int32 {
		if f.step == step {
			return -50 // kAudio_ParamError
		}
		return 0
	}
	buffers := make([]audioQueueBuffer, queueBuffers)
	allocated := 0
	audioQueueNewInput = func(_ *audioStreamBasicDescription, _, _, _, _ uintptr, _ uint32, out *uintptr) int32 {
		*out = 0x1234
		return status("new")
	}
	audioQueueSetPropertyRef = func(uintptr, uint32, *uintptr, uint32) int32 { return status("device") }
	audioQueueAllocateBuffer = func(_ uintptr, _ uint32, out **audioQueueBuffer) int32 {
		*out = &buffers[allocated%len(buffers)]
		allocated++
		return status("allocate")
	}
	audioQueueEnqueueBuffer = func(uintptr, *audioQueueBuffer, uint32, uintptr) int32 {
		f.enqueues.Add(1)
		if f.enqueueBlock != nil {
			f.enqueueBlock <- struct{}{}
			<-f.enqueueBlock
		}
		return status("enqueue")
	}
	audioQueueStart = func(uintptr, uintptr) int32 { return status("start") }
	audioQueueStop = func(uintptr, uint8) int32 { f.stops.Add(1); return 0 }
	audioQueueDispose = func(uintptr, uint8) int32 { f.disposes.Add(1); return status("dispose") }
	cfStringCreateWithBytes = func(uintptr, *byte, int, uint32, uint8) uintptr {
		if f.step == "cfstring" {
			return 0
		}
		f.cfCreated.Add(1)
		return 0x5678
	}
	cfRelease = func(uintptr) { f.cfReleased.Add(1) }
}

var testDevice = capture.Device{ID: "uid", Name: "Test"}

func mustStart(t *testing.T) *source {
	t.Helper()
	s, err := start(testDevice)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStartCleansUpEveryFailedStep(t *testing.T) {
	for _, step := range []string{"new", "cfstring", "device", "allocate", "enqueue", "start", ""} {
		t.Run("fail="+step, func(t *testing.T) {
			f := &fakeNative{step: step}
			installFakeNative(t, f)
			s, err := start(testDevice)
			if step == "" {
				if err != nil || current.Load() != s || f.disposes.Load() != 0 {
					t.Fatalf("start() = %v; current=%t disposes=%d", err, current.Load() == s, f.disposes.Load())
				}
				if err := s.stop(); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || s != nil {
				t.Fatalf("start() = %v, %v; want an error", s, err)
			}
			wantDisposed := int32(1)
			if step == "new" {
				wantDisposed = 0
			}
			if f.stops.Load() != wantDisposed || f.disposes.Load() != wantDisposed {
				t.Fatalf("stops=%d disposes=%d, want %d each", f.stops.Load(), f.disposes.Load(), wantDisposed)
			}
			if current.Load() != nil || leaked.Load() {
				t.Fatalf("current=%v leaked=%t after cleanup", current.Load(), leaked.Load())
			}
			if f.cfCreated.Load() != f.cfReleased.Load() {
				t.Fatalf("CFStrings created %d, released %d", f.cfCreated.Load(), f.cfReleased.Load())
			}
		})
	}
}

func TestDisposeFailureRefusesLaterOpens(t *testing.T) {
	for _, during := range []string{"setup", "stop"} {
		t.Run(during, func(t *testing.T) {
			f := &fakeNative{}
			installFakeNative(t, f)
			var err error
			if during == "setup" {
				f.step = "dispose"
				audioQueueStart = func(uintptr, uintptr) int32 { return -50 }
				_, err = start(testDevice)
			} else {
				s := mustStart(t)
				f.step = "dispose"
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				go s.run(ctx)
				err = s.Wait()
			}
			if !errors.Is(err, errLeaked) || !leaked.Load() {
				t.Fatalf("err = %v, leaked = %t; want %v", err, leaked.Load(), errLeaked)
			}
			if _, err := Open(context.Background(), "uid"); !errors.Is(err, errLeaked) {
				t.Fatalf("Open() after a failed dispose = %v, want %v", err, errLeaked)
			}
		})
	}
}

func TestStopWaitsForACallbackInProgress(t *testing.T) {
	f := &fakeNative{}
	installFakeNative(t, f)
	s := mustStart(t)
	f.enqueueBlock = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go s.run(ctx)
	data := []byte{1, 2, 3, 4}
	buf := &audioQueueBuffer{AudioDataBytesCapacity: 4, AudioDataByteSize: 4, AudioData: unsafe.Pointer(&data[0])} //nolint:gosec // G103: a stand-in for queue memory

	inCallback := make(chan struct{})
	go func() { inputCallback(0, 0x1234, buf, nil, 0, nil); close(inCallback) }()
	<-f.enqueueBlock
	cancel()
	time.Sleep(50 * time.Millisecond)
	if s.mu.TryRLock() || f.disposes.Load() != 0 {
		t.Fatalf("stop not waiting, or disposes=%d, while a callback was enqueueing", f.disposes.Load())
	}
	f.enqueueBlock <- struct{}{}
	<-inCallback
	if err := s.Wait(); err != nil || f.disposes.Load() != 1 {
		t.Fatalf("Wait() = %v, disposes = %d; want nil, 1", err, f.disposes.Load())
	}
	inputCallback(0, 0x1234, buf, nil, 0, nil) // After End: must not push.
	if got, err := io.ReadAll(s); !bytes.Equal(got, data) || err != nil {
		t.Fatalf("ReadAll() = %v, %v; want %v, nil", got, err, data)
	}
	if f.enqueues.Load() != queueBuffers+1 {
		t.Fatalf("enqueues = %d; a callback after stopping enqueued", f.enqueues.Load())
	}
}

func TestEnqueueFailureEndsCapture(t *testing.T) {
	f := &fakeNative{}
	installFakeNative(t, f)
	s := mustStart(t)
	f.step = "enqueue"
	go s.run(context.Background())
	inputCallback(0, 0x9999, &audioQueueBuffer{}, nil, 0, nil) // Another queue.
	inputCallback(0, 0x1234, &audioQueueBuffer{}, nil, 0, nil)
	var status *osStatusError
	if err := s.Wait(); !errors.As(err, &status) || status.status != -50 {
		t.Fatalf("Wait() = %v, want OSStatus -50", err)
	}
	if _, err := io.ReadAll(s); !errors.As(err, &status) {
		t.Fatalf("Read() = %v, want the enqueue failure", err)
	}
	if f.enqueues.Load() != queueBuffers+1 || f.disposes.Load() != 1 {
		t.Fatalf("enqueues=%d disposes=%d, want %d, 1", f.enqueues.Load(), f.disposes.Load(), queueBuffers+1)
	}
}

func TestBufferDataReturnsWholeFramesWithinCapacity(t *testing.T) {
	t.Parallel()
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	tests := []struct {
		name           string
		size, capacity uint32
		want           int
	}{
		{"whole frames", 8, 12, 8},
		{"partial frame dropped", 7, 12, 4},
		{"size beyond capacity", 12, 8, 8},
		{"empty", 0, 12, 0},
	}
	for _, tt := range tests {
		buf := &audioQueueBuffer{AudioDataBytesCapacity: tt.capacity, AudioData: unsafe.Pointer(&data[0]), AudioDataByteSize: tt.size} //nolint:gosec // G103: a stand-in for queue memory
		if got := bufferData(buf); len(got) != tt.want || (tt.want > 0 && !bytes.Equal(got, data[:tt.want])) {
			t.Errorf("%s: bufferData() = %v, want the first %d bytes", tt.name, got, tt.want)
		}
	}
}

func TestBufferListChannels(t *testing.T) {
	t.Parallel()
	// Two AudioBuffers, of 2 and 6 channels.
	list := []uint64{2, 2 | 3840<<32, 0, 6 | 11520<<32, 0}
	tests := []struct {
		name    string
		list    []uint64
		size    uint32
		want    int
		wantErr bool
	}{
		{"two buffers", list, 8 + 2*16, 8, false},
		{"no buffers", []uint64{0}, 8, 0, false},
		{"shorter than the header", []uint64{0}, 4, 0, false},
		{"count beyond size", list, 8 + 16, 0, true},
		{"count beyond words", list[:3], 8 + 2*16, 0, true},
	}
	for _, tt := range tests {
		got, err := bufferListChannels(tt.list, tt.size)
		if got != tt.want || (err != nil) != tt.wantErr {
			t.Errorf("%s: bufferListChannels() = %d, %v; want %d, error %t", tt.name, got, err, tt.want, tt.wantErr)
		}
	}
}
