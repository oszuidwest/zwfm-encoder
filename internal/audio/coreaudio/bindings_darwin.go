package coreaudio

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// These constants come from AudioQueue.h, AudioHardware.h, AudioHardwareBase.h,
// CoreAudioBaseTypes.h and CFString.h.
const (
	kAudioFormatLinearPCM           uint32 = 0x6c70636d // 'lpcm'
	kAudioFormatFlagIsSignedInteger uint32 = 1 << 2
	kAudioFormatFlagIsPacked        uint32 = 1 << 3

	kAudioQueuePropertyCurrentDevice uint32 = 0x61716364 // 'aqcd', a CFStringRef device UID

	kAudioObjectSystemObject uint32 = 1

	kAudioHardwarePropertyDevices            uint32 = 0x64657623 // 'dev#'
	kAudioHardwarePropertyDefaultInputDevice uint32 = 0x64496e20 // 'dIn '
	kAudioDevicePropertyStreamConfiguration  uint32 = 0x736c6179 // 'slay'
	kAudioDevicePropertyDeviceUID            uint32 = 0x75696420 // 'uid '
	kAudioObjectPropertyName                 uint32 = 0x6c6e616d // 'lnam'

	kAudioObjectPropertyScopeGlobal uint32 = 0x676c6f62 // 'glob'
	kAudioDevicePropertyScopeInput  uint32 = 0x696e7074 // 'inpt'
	kAudioObjectPropertyElementMain uint32 = 0

	kCFStringEncodingUTF8 uint32 = 0x08000100
)

// audioStreamBasicDescription mirrors AudioStreamBasicDescription (40 bytes).
type audioStreamBasicDescription struct {
	SampleRate       float64
	FormatID         uint32
	FormatFlags      uint32
	BytesPerPacket   uint32
	FramesPerPacket  uint32
	BytesPerFrame    uint32
	ChannelsPerFrame uint32
	BitsPerChannel   uint32
	Reserved         uint32
}

// audioQueueBuffer mirrors AudioQueueBuffer (56 bytes); the queue owns its memory.
type audioQueueBuffer struct {
	AudioDataBytesCapacity    uint32
	_                         uint32
	AudioData                 unsafe.Pointer
	AudioDataByteSize         uint32
	_                         uint32
	UserData                  unsafe.Pointer
	PacketDescriptionCapacity uint32
	_                         uint32
	PacketDescriptions        unsafe.Pointer
	PacketDescriptionCount    uint32
	_                         uint32
}

// audioObjectPropertyAddress mirrors AudioObjectPropertyAddress (12 bytes).
type audioObjectPropertyAddress struct {
	Selector uint32
	Scope    uint32
	Element  uint32
}

// audioBuffer mirrors AudioBuffer (16 bytes).
type audioBuffer struct {
	NumberChannels uint32
	DataByteSize   uint32
	Data           unsafe.Pointer
}

const audioBufferListHeader = 8 // mNumberBuffers plus padding before mBuffers

// Reference types such as AudioQueueRef and CFStringRef are passed as uintptr;
// OSStatus is int32 and Boolean uint8.
var (
	audioQueueNewInput             func(format *audioStreamBasicDescription, callback, userData, runLoop, runLoopMode uintptr, flags uint32, outAQ *uintptr) int32
	audioQueueAllocateBuffer       func(aq uintptr, size uint32, outBuffer **audioQueueBuffer) int32
	audioQueueEnqueueBuffer        func(aq uintptr, buffer *audioQueueBuffer, numPacketDescs uint32, packetDescs uintptr) int32
	audioQueueStart                func(aq, startTime uintptr) int32
	audioQueueStop                 func(aq uintptr, immediate uint8) int32
	audioQueueDispose              func(aq uintptr, immediate uint8) int32
	audioObjectGetPropertyDataSize func(object uint32, address *audioObjectPropertyAddress, qualifierSize uint32, qualifier uintptr, outSize *uint32) int32

	// The property functions take void *, so each is bound once per value type.
	audioQueueSetPropertyRef      func(aq uintptr, id uint32, data *uintptr, size uint32) int32
	audioObjectGetPropertyUInt32s func(object uint32, address *audioObjectPropertyAddress, qualifierSize uint32, qualifier uintptr, ioSize *uint32, out *uint32) int32
	audioObjectGetPropertyRef     func(object uint32, address *audioObjectPropertyAddress, qualifierSize uint32, qualifier uintptr, ioSize *uint32, out *uintptr) int32
	audioObjectGetPropertyWords   func(object uint32, address *audioObjectPropertyAddress, qualifierSize uint32, qualifier uintptr, ioSize *uint32, out *uint64) int32

	cfStringCreateWithBytes           func(allocator uintptr, bytes *byte, length int, encoding uint32, isExternal uint8) uintptr
	cfStringGetLength                 func(s uintptr) int
	cfStringGetMaximumSizeForEncoding func(length int, encoding uint32) int
	cfStringGetCString                func(s uintptr, buffer *byte, size int, encoding uint32) uint8
	cfRelease                         func(object uintptr)

	avFoundation uintptr
)

var (
	loadOnce sync.Once
	loadErr  error
)

func load() error {
	loadOnce.Do(func() { loadErr = bind() })
	return loadErr
}

func bind() error {
	open := func(name string) (uintptr, error) {
		h, err := purego.Dlopen("/System/Library/Frameworks/"+name+".framework/"+name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return 0, fmt.Errorf("load %s: %w", name, err)
		}
		return h, nil
	}
	toolbox, err := open("AudioToolbox")
	if err != nil {
		return err
	}
	core, err := open("CoreAudio")
	if err != nil {
		return err
	}
	foundation, err := open("CoreFoundation")
	if err != nil {
		return err
	}
	if avFoundation, err = open("AVFoundation"); err != nil {
		return err
	}
	return register([]binding{
		{toolbox, "AudioQueueNewInput", &audioQueueNewInput},
		{toolbox, "AudioQueueAllocateBuffer", &audioQueueAllocateBuffer},
		{toolbox, "AudioQueueEnqueueBuffer", &audioQueueEnqueueBuffer},
		{toolbox, "AudioQueueStart", &audioQueueStart},
		{toolbox, "AudioQueueStop", &audioQueueStop},
		{toolbox, "AudioQueueDispose", &audioQueueDispose},
		{toolbox, "AudioQueueSetProperty", &audioQueueSetPropertyRef},
		{core, "AudioObjectGetPropertyDataSize", &audioObjectGetPropertyDataSize},
		{core, "AudioObjectGetPropertyData", &audioObjectGetPropertyUInt32s},
		{core, "AudioObjectGetPropertyData", &audioObjectGetPropertyRef},
		{core, "AudioObjectGetPropertyData", &audioObjectGetPropertyWords},
		{foundation, "CFStringCreateWithBytes", &cfStringCreateWithBytes},
		{foundation, "CFStringGetLength", &cfStringGetLength},
		{foundation, "CFStringGetMaximumSizeForEncoding", &cfStringGetMaximumSizeForEncoding},
		{foundation, "CFStringGetCString", &cfStringGetCString},
		{foundation, "CFRelease", &cfRelease},
	})
}

type binding struct {
	lib  uintptr
	name string
	fn   any
}

// register reports a missing symbol as an error, where RegisterLibFunc panics.
func register(bindings []binding) error {
	for _, b := range bindings {
		sym, err := purego.Dlsym(b.lib, b.name)
		if err != nil {
			return fmt.Errorf("find %s: %w", b.name, err)
		}
		purego.RegisterFunc(b.fn, sym)
	}
	return nil
}

// osStatusError shows an OSStatus as its four-character code when printable.
type osStatusError struct {
	call   string
	status int32
}

func (e *osStatusError) Error() string {
	code := uint32(e.status) //nolint:gosec // G115: OSStatus codes are reinterpreted as four bytes
	b := []byte{byte(code >> 24), byte(code >> 16), byte(code >> 8), byte(code)}
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return fmt.Sprintf("%s failed: OSStatus %d", e.call, e.status)
		}
	}
	return fmt.Sprintf("%s failed: OSStatus %d ('%s')", e.call, e.status, b)
}

func check(call string, status int32) error {
	if status == 0 {
		return nil
	}
	return &osStatusError{call: call, status: status}
}

// cfString returns a new CFString for s; the caller releases it.
func cfString(s string) uintptr {
	if s == "" {
		return cfStringCreateWithBytes(0, nil, 0, kCFStringEncodingUTF8, 0)
	}
	b := []byte(s)
	return cfStringCreateWithBytes(0, &b[0], len(b), kCFStringEncodingUTF8, 0)
}

// goString copies a non-nil CFString without releasing it.
func goString(s uintptr) string {
	size := cfStringGetMaximumSizeForEncoding(cfStringGetLength(s), kCFStringEncodingUTF8) + 1
	buf := make([]byte, size)
	if cfStringGetCString(s, &buf[0], size, kCFStringEncodingUTF8) == 0 {
		return ""
	}
	for i, c := range buf {
		if c == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}
