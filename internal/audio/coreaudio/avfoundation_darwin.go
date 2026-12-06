package coreaudio

import (
	"errors"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// These are the AVAuthorizationStatus values of AVCaptureDevice.h.
const (
	authNotDetermined = 0
	authRestricted    = 1
	authDenied        = 2
	authAuthorized    = 3
)

// ErrMicrophoneDenied is returned when macOS denies microphone access to the
// app that started the encoder.
var ErrMicrophoneDenied = errors.New("macOS denies microphone access to the app that started the encoder; " +
	"allow it in System Settings > Privacy & Security > Microphone")

// withPool locks the OS thread: a pool must be drained on the thread that created it.
func withPool(f func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	f()
}

// nsStringConstant returns zero when this macOS version lacks the constant.
func nsStringConstant(name string) objc.ID {
	addr, err := purego.Dlsym(avFoundation, name)
	if err != nil || addr == 0 {
		return 0
	}
	return **(**objc.ID)(unsafe.Pointer(&addr)) //nolint:gosec // G103: addr is the C address of an NSString * variable
}

func microphoneAuthorization() (int, error) {
	if err := load(); err != nil {
		return 0, err
	}
	audio := nsStringConstant("AVMediaTypeAudio")
	if audio == 0 {
		return 0, errors.New("AVMediaTypeAudio is unavailable")
	}
	var status int
	withPool(func() {
		status = objc.Send[int](objc.ID(objc.GetClass("AVCaptureDevice")),
			objc.RegisterName("authorizationStatusForMediaType:"), audio)
	})
	return status, nil
}
