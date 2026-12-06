package coreaudio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

const (
	frameBytes   = capture.Channels * 2                 // s16le
	bufferBytes  = capture.SampleRate / 50 * frameBytes // 20 ms
	queueBuffers = 4
)

// DefaultInput selects the system default input.
const DefaultInput = ":default"

var errLeaked = errors.New("an earlier CoreAudio input queue could not be disposed; restart the encoder to capture again")

var (
	// leaked is set once AudioQueueDispose fails: that queue may still run.
	leaked atomic.Bool
	// current is the source the callback feeds.
	current atomic.Pointer[source]

	callbackOnce sync.Once
	callbackPtr  uintptr
)

// source feeds a capture.Queue from one AudioQueue input.
type source struct {
	*capture.Queue
	aq   uintptr
	fail chan error
	// mu is read-held by each callback and write-held for good from stop on.
	mu sync.RWMutex
}

// Open captures from the input with this CoreAudio UID, or the system default
// for DefaultInput, until ctx ends or capture fails.
func Open(ctx context.Context, device string) (capture.Source, error) {
	if leaked.Load() {
		return nil, errLeaked
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := load(); err != nil {
		return nil, err
	}
	target, err := resolve(device)
	if err != nil {
		return nil, err
	}
	switch status, err := microphoneAuthorization(); {
	case err != nil:
		slog.Warn("could not check macOS microphone permission", "error", err)
	case status == authDenied || status == authRestricted:
		return nil, ErrMicrophoneDenied
	case status == authNotDetermined:
		slog.Warn("macOS has not asked for microphone permission yet; audio stays silent until the app that started the encoder is allowed in System Settings > Privacy & Security > Microphone")
	}
	s, err := start(target)
	if err != nil {
		return nil, err
	}
	go s.run(ctx)
	return s, nil
}

func resolve(device string) (capture.Device, error) {
	if device == DefaultInput {
		id, err := defaultInputDevice()
		if err != nil {
			return capture.Device{}, fmt.Errorf("find the default audio input: %w", err)
		}
		if d, ok := inputDevice(id); ok {
			return d, nil
		}
		return capture.Device{}, errors.New("the default audio input has no input channels")
	}
	devices, err := Devices()
	if err != nil {
		return capture.Device{}, err
	}
	for _, d := range devices {
		if d.ID == device {
			return d, nil
		}
	}
	return capture.Device{}, fmt.Errorf("audio input %q not found; select the input again in the settings", device)
}

func start(d capture.Device) (*source, error) {
	s := &source{Queue: capture.NewQueue(), fail: make(chan error, 1)}
	format := audioStreamBasicDescription{
		SampleRate:       capture.SampleRate,
		FormatID:         kAudioFormatLinearPCM,
		FormatFlags:      kAudioFormatFlagIsSignedInteger | kAudioFormatFlagIsPacked,
		BytesPerPacket:   frameBytes,
		FramesPerPacket:  1,
		BytesPerFrame:    frameBytes,
		ChannelsPerFrame: capture.Channels,
		BitsPerChannel:   16,
	}
	if err := check("AudioQueueNewInput", audioQueueNewInput(&format, callback(), 0, 0, 0, 0, &s.aq)); err != nil {
		return nil, fmt.Errorf("open audio input %q: %w", d.Name, err)
	}
	current.Store(s) // After s.aq is set: callbacks compare it.
	fail := func(err error) (*source, error) { return nil, errors.Join(err, s.stop()) }
	uid := cfString(d.ID)
	if uid == 0 {
		return fail(errors.New("create CFString for the device UID"))
	}
	err := check("AudioQueueSetProperty(CurrentDevice)", audioQueueSetPropertyRef(s.aq, kAudioQueuePropertyCurrentDevice, &uid, uint32(unsafe.Sizeof(uid))))
	cfRelease(uid)
	if err != nil {
		return fail(fmt.Errorf("select audio input %q: %w", d.Name, err))
	}
	for range queueBuffers {
		var buffer *audioQueueBuffer
		if err := check("AudioQueueAllocateBuffer", audioQueueAllocateBuffer(s.aq, bufferBytes, &buffer)); err != nil {
			return fail(err)
		}
		if err := check("AudioQueueEnqueueBuffer", audioQueueEnqueueBuffer(s.aq, buffer, 0, 0)); err != nil {
			return fail(err)
		}
	}
	if err := check("AudioQueueStart", audioQueueStart(s.aq, 0)); err != nil {
		return fail(fmt.Errorf("start audio input %q: %w", d.Name, err))
	}
	slog.Info("CoreAudio capture started", "device", d.Name, "uid", d.ID)
	return s, nil
}

// run ends the queue after it is disposed, so no callback pushes after End.
func (s *source) run(ctx context.Context) {
	var err error
	select {
	case <-ctx.Done():
	case err = <-s.fail:
	}
	s.End(errors.Join(err, s.stop()))
}

// stop shuts out callbacks and waits for running ones, then disposes the
// queue. Once dispose succeeds the queue is gone, whatever AudioQueueStop
// returned, and it calls back no more (AudioQueue.h).
func (s *source) stop() error {
	s.mu.Lock()
	stopErr := check("AudioQueueStop", audioQueueStop(s.aq, 1))
	if err := check("AudioQueueDispose", audioQueueDispose(s.aq, 1)); err != nil {
		leaked.Store(true)
		slog.Error("CoreAudio input queue could not be disposed; restart the encoder to capture again", "error", err)
		return fmt.Errorf("%w: %w", errLeaked, errors.Join(stopErr, err))
	}
	current.CompareAndSwap(s, nil)
	if stopErr != nil {
		slog.Warn("CoreAudio input queue did not stop cleanly", "error", stopErr)
	}
	return nil
}

// inputCallback runs on an AudioQueue thread, so it must not block or stop
// the queue.
func inputCallback(_, aq uintptr, buffer *audioQueueBuffer, _ unsafe.Pointer, _ uint32, _ unsafe.Pointer) {
	s := current.Load()
	if s == nil || s.aq != aq || !s.mu.TryRLock() {
		return
	}
	defer s.mu.RUnlock()
	if pcm := bufferData(buffer); len(pcm) > 0 {
		s.Push(bytes.Clone(pcm))
	}
	if err := check("AudioQueueEnqueueBuffer", audioQueueEnqueueBuffer(aq, buffer, 0, 0)); err != nil {
		select {
		case s.fail <- err:
		default:
		}
	}
}

// bufferData returns the whole frames in a queue buffer, which stay valid
// until the buffer is enqueued again.
func bufferData(b *audioQueueBuffer) []byte {
	if b == nil || b.AudioData == nil {
		return nil
	}
	n := min(b.AudioDataByteSize, b.AudioDataBytesCapacity)
	n -= n % frameBytes
	return unsafe.Slice((*byte)(b.AudioData), n) //nolint:gosec // G103: n is bounded by the buffer's capacity
}

func callback() uintptr {
	callbackOnce.Do(func() { callbackPtr = purego.NewCallback(inputCallback) })
	return callbackPtr
}
