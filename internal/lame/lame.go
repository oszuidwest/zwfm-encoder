// Package lame encodes PCM as MP3 with a dynamically loaded libmp3lame.
package lame

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
)

const (
	sampleRate = 48000
	channels   = 2
	frameBytes = channels * 2

	// modeJointStereo and vbrOff match JOINT_STEREO and vbr_off in lame.h.
	modeJointStereo = 1
	vbrOff          = 0
)

// ErrUnavailable indicates that libmp3lame or a required symbol could not be loaded.
var ErrUnavailable = errors.New("libmp3lame not found")

type lib struct {
	version          func() string
	initFlags        func() uintptr
	setNumChannels   func(gfp uintptr, n int32) int32
	setInSampleRate  func(gfp uintptr, hz int32) int32
	setOutSampleRate func(gfp uintptr, hz int32) int32
	setBrate         func(gfp uintptr, kbit int32) int32
	setMode          func(gfp uintptr, mode int32) int32
	setVBR           func(gfp uintptr, mode int32) int32
	setWriteVbrTag   func(gfp uintptr, on int32) int32
	initParams       func(gfp uintptr) int32
	encodeInterleave func(gfp uintptr, pcm *int16, samples int32, out *byte, size int32) int32
	encodeFlush      func(gfp uintptr, out *byte, size int32) int32
	closeFlags       func(gfp uintptr) int32
}

var (
	loadOnce sync.Once
	loaded   *lib
	loadErr  error

	// setupMu serializes LAME setup because lame_init_params writes shared quantization tables.
	setupMu sync.Mutex
)

func load() (*lib, error) {
	loadOnce.Do(func() {
		handle, err := openLibrary()
		if err != nil {
			loadErr = fmt.Errorf("%w: %w", ErrUnavailable, err)
			return
		}
		loaded, loadErr = bind(handle)
	})
	return loaded, loadErr
}

// bind translates purego's panic on a missing symbol into [ErrUnavailable].
func bind(handle uintptr) (l *lib, err error) {
	defer func() {
		if r := recover(); r != nil {
			l, err = nil, fmt.Errorf("%w: %v", ErrUnavailable, r)
		}
	}()
	l = &lib{}
	for name, fn := range map[string]any{
		"get_lame_version":               &l.version,
		"lame_init":                      &l.initFlags,
		"lame_set_num_channels":          &l.setNumChannels,
		"lame_set_in_samplerate":         &l.setInSampleRate,
		"lame_set_out_samplerate":        &l.setOutSampleRate,
		"lame_set_brate":                 &l.setBrate,
		"lame_set_mode":                  &l.setMode,
		"lame_set_VBR":                   &l.setVBR,
		"lame_set_bWriteVbrTag":          &l.setWriteVbrTag,
		"lame_init_params":               &l.initParams,
		"lame_encode_buffer_interleaved": &l.encodeInterleave,
		"lame_encode_flush":              &l.encodeFlush,
		"lame_close":                     &l.closeFlags,
	} {
		purego.RegisterLibFunc(fn, handle, name)
	}
	return l, nil
}

// Available returns nil if all required libmp3lame symbols are available.
func Available() error {
	_, err := load()
	return err
}

// Version returns the libmp3lame version or an empty string on load failure.
func Version() string {
	l, err := load()
	if err != nil {
		return ""
	}
	return l.version()
}

// Encoder converts 48 kHz s16le stereo PCM to constant-bitrate joint-stereo MP3.
// Callers must serialize access to each encoder.
type Encoder struct {
	l       *lib
	gfp     uintptr
	samples []int16
	out     []byte
	partial []byte
}

// NewEncoder creates an MP3 encoder. For targets from 64 to 320 kbit/s,
// LAME selects the nearest MPEG-1 Layer III bitrate.
func NewEncoder(kbit int) (*Encoder, error) {
	l, err := load()
	if err != nil {
		return nil, err
	}
	setupMu.Lock()
	defer setupMu.Unlock()
	gfp := l.initFlags()
	if gfp == 0 {
		return nil, errors.New("lame_init failed")
	}
	// Keep 48 kHz even at low bitrates. Streamed output cannot backpatch a LAME tag.
	if l.setNumChannels(gfp, channels) < 0 || l.setInSampleRate(gfp, sampleRate) < 0 ||
		l.setOutSampleRate(gfp, sampleRate) < 0 ||
		l.setMode(gfp, modeJointStereo) < 0 || l.setVBR(gfp, vbrOff) < 0 ||
		l.setBrate(gfp, int32(kbit)) < 0 || l.setWriteVbrTag(gfp, 0) < 0 { //nolint:gosec // G115: LAME takes a C int.
		l.closeFlags(gfp)
		return nil, fmt.Errorf("configure lame for %d kbit/s", kbit)
	}
	if code := l.initParams(gfp); code < 0 {
		l.closeFlags(gfp)
		return nil, fmt.Errorf("lame_init_params failed: %d", code)
	}
	return &Encoder{l: l, gfp: gfp}, nil
}

// AppendPCM appends encoded MP3 to dst, buffering incomplete PCM sample frames.
// When end is true, it drops any incomplete sample frame and flushes LAME.
func (e *Encoder) AppendPCM(dst, pcm []byte, end bool) ([]byte, error) {
	if e.gfp == 0 {
		return dst, errors.New("lame encoder closed")
	}
	if len(e.partial) > 0 {
		need := frameBytes - len(e.partial)
		if len(pcm) < need {
			e.partial = append(e.partial, pcm...)
			pcm = nil
		} else {
			e.partial = append(e.partial, pcm[:need]...)
			var err error
			if dst, err = e.encode(dst, e.partial); err != nil {
				return dst, err
			}
			e.partial, pcm = e.partial[:0], pcm[need:]
		}
	}
	whole := len(pcm) - len(pcm)%frameBytes
	dst, err := e.encode(dst, pcm[:whole])
	if err != nil {
		return dst, err
	}
	e.partial = append(e.partial, pcm[whole:]...)
	if !end {
		return dst, nil
	}
	e.partial = e.partial[:0]
	e.out = grow(e.out, 7200)                                 // Minimum flush buffer size recommended by lame.h.
	n := e.l.encodeFlush(e.gfp, &e.out[0], int32(len(e.out))) //nolint:gosec // G115: buffer fits int32
	if n < 0 {
		return dst, fmt.Errorf("lame_encode_flush failed: %d", n)
	}
	return append(dst, e.out[:n]...), nil
}

func (e *Encoder) encode(dst, pcm []byte) ([]byte, error) {
	frames := len(pcm) / frameBytes
	if frames == 0 {
		return dst, nil
	}
	if cap(e.samples) < frames*channels {
		e.samples = make([]int16, frames*channels)
	}
	samples := e.samples[:frames*channels]
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:])) //nolint:gosec // G115: s16le samples
	}
	e.out = grow(e.out, frames*5/4+7200)                                                       // The lame.h size estimate uses samples per channel.
	n := e.l.encodeInterleave(e.gfp, &samples[0], int32(frames), &e.out[0], int32(len(e.out))) //nolint:gosec // G115: LAME takes C int lengths.
	if n < 0 {
		return dst, fmt.Errorf("lame_encode_buffer_interleaved failed: %d", n)
	}
	return append(dst, e.out[:n]...), nil
}

// Close releases the encoder without flushing it and may be called repeatedly.
func (e *Encoder) Close() error {
	if e.gfp == 0 {
		return nil
	}
	setupMu.Lock()
	defer setupMu.Unlock()
	e.l.closeFlags(e.gfp)
	e.gfp = 0
	return nil
}

func grow(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, n)
	}
	return b[:n]
}
