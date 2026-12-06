//go:build amd64 || arm64

//nolint:gosec // G103, G115: COM calls pass pointers and HRESULTs through syscall.SyscallN by design.
package wasapi

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The COM bindings below follow mmdeviceapi.idl, audioclient.idl and
// propsys.idl. Each method calls syscall.SyscallN itself, so the pointers it
// converts to uintptr stay valid for the call. REFERENCE_TIME (int64) fits
// one argument register on the 64-bit targets this file is built for.

var (
	ole32                = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procPropVariantClear = ole32.NewProc("PropVariantClear")
)

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	ksDataFormatSubtypePCM  = windows.GUID{Data1: 0x00000001, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

	pkeyDeviceFriendlyName = propertyKey{
		fmtid: windows.GUID{Data1: 0xA45C254E, Data2: 0xDF1C, Data3: 0x4EFD, Data4: [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}},
		pid:   14,
	}
)

const (
	clsctxAll         = 0x17 // CLSCTX_INPROC_SERVER | INPROC_HANDLER | LOCAL_SERVER | REMOTE_SERVER
	eCapture          = 1    // EDataFlow
	eConsole          = 0    // ERole
	deviceStateActive = 0x1
	stgmRead          = 0
	vtLPWSTR          = 31

	audclntShareModeShared           = 0
	audclntStreamFlagsEventCallback  = 0x00040000
	audclntStreamFlagsSRCDefaultQual = 0x08000000
	audclntStreamFlagsAutoConvertPCM = 0x80000000

	audclntBufferFlagsDataDiscontinuity = 0x1
	audclntBufferFlagsSilent            = 0x2

	waveFormatExtensible = 0xFFFE
	speakerFrontLeft     = 0x1
	speakerFrontRight    = 0x2

	sFalse              = 1
	audclntSBufferEmpty = 0x08890001
)

// HRESULTs this package names in errors (FACILITY_AUDCLNT is 0x889).
var hresultNames = map[uint32]string{
	0x88890001: "AUDCLNT_E_NOT_INITIALIZED",
	0x88890003: "AUDCLNT_E_WRONG_ENDPOINT_TYPE",
	0x88890004: "AUDCLNT_E_DEVICE_INVALIDATED",
	0x88890008: "AUDCLNT_E_UNSUPPORTED_FORMAT",
	0x8889000A: "AUDCLNT_E_DEVICE_IN_USE",
	0x88890010: "AUDCLNT_E_SERVICE_NOT_RUNNING",
	0x88890026: "AUDCLNT_E_RESOURCES_INVALIDATED",
	0x80070490: "E_NOTFOUND",
	0x80070005: "E_ACCESSDENIED",
	0x80004002: "E_NOINTERFACE",
	0x80040154: "REGDB_E_CLASSNOTREG",
	0x800401F0: "CO_E_NOTINITIALIZED",
	0x80070057: "E_INVALIDARG",
	0x8007000E: "E_OUTOFMEMORY",
}

// errDeviceInvalidated reports that the endpoint went away, for example when
// a USB interface was unplugged.
var errDeviceInvalidated = errors.New("audio device removed or disabled")

// hresultError is a failed COM call.
type hresultError struct {
	op string
	hr uint32
}

func (e *hresultError) Error() string {
	if name, ok := hresultNames[e.hr]; ok {
		return fmt.Sprintf("%s: %s (0x%08X)", e.op, name, e.hr)
	}
	return fmt.Sprintf("%s: HRESULT 0x%08X", e.op, e.hr)
}

func (e *hresultError) Is(target error) bool {
	return target == errDeviceInvalidated && (e.hr == 0x88890004 || e.hr == 0x88890026)
}

// check turns a failure HRESULT into an error; success codes are nil.
func check(op string, r uintptr) error {
	if hr := uint32(r); int32(hr) < 0 {
		return &hresultError{op: op, hr: hr}
	}
	return nil
}

// propertyKey is PROPERTYKEY: a GUID and a DWORD, 20 bytes.
type propertyKey struct {
	fmtid windows.GUID
	pid   uint32
}

// propVariant is PROPVARIANT on 64-bit Windows: the type tag, three reserved
// WORDs and a 16-byte union, 24 bytes in all.
type propVariant struct {
	vt       uint16
	reserved [3]uint16
	val      [2]uintptr
}

// waveFormatExtensible is WAVEFORMATEXTENSIBLE. mmreg.h packs it to 1 byte;
// flattened, every field already sits at its natural alignment, so this
// layout is identical: 40 bytes.
type waveFormatExt struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16 // bytes after the WAVEFORMATEX part: 22
	validBits      uint16
	channelMask    uint32
	subFormat      windows.GUID
}

// pcm16Format is s16le PCM at rate with channels front-left/front-right.
func pcm16Format(rate, channels int) waveFormatExt {
	blockAlign := channels * 2
	return waveFormatExt{
		formatTag:      waveFormatExtensible,
		channels:       uint16(channels),
		samplesPerSec:  uint32(rate),
		avgBytesPerSec: uint32(rate * blockAlign),
		blockAlign:     uint16(blockAlign),
		bitsPerSample:  16,
		cbSize:         uint16(unsafe.Sizeof(waveFormatExt{}) - 18), // after the 18-byte WAVEFORMATEX
		validBits:      16,
		channelMask:    channelMask(channels),
		subFormat:      ksDataFormatSubtypePCM,
	}
}

func channelMask(channels int) uint32 {
	if channels == 1 {
		return 0x4 // SPEAKER_FRONT_CENTER
	}
	return speakerFrontLeft | speakerFrontRight
}

// comObject is any COM interface pointer: a pointer to its vtable.
type comObject struct {
	vtbl *[32]uintptr
}

// release calls IUnknown::Release on a non-nil object.
func (o *comObject) release() {
	if o != nil {
		_, _, _ = syscall.SyscallN(o.vtbl[2], uintptr(unsafe.Pointer(o)))
	}
}

// coInitialize joins the calling, locked thread to the multithreaded
// apartment. On success, CoUninitialize must balance it; S_FALSE (already in
// the MTA) counts as success. A thread in another apartment
// (RPC_E_CHANGED_MODE) is an error.
func coInitialize() error {
	err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	if err == nil || errors.Is(err, syscall.Errno(sFalse)) {
		return nil
	}
	return fmt.Errorf("CoInitializeEx(COINIT_MULTITHREADED): %w", err)
}

// newDeviceEnumerator creates an IMMDeviceEnumerator.
func newDeviceEnumerator() (*comObject, error) {
	var e *comObject
	r, _, _ := syscall.SyscallN(procCoCreateInstance.Addr(),
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&e)))
	if err := check("CoCreateInstance(MMDeviceEnumerator)", r); err != nil {
		return nil, err
	}
	return e, nil
}

// IMMDeviceEnumerator methods.

func enumCaptureEndpoints(e *comObject) (*comObject, error) {
	var c *comObject
	r, _, _ := syscall.SyscallN(e.vtbl[3], uintptr(unsafe.Pointer(e)), eCapture, deviceStateActive, uintptr(unsafe.Pointer(&c)))
	if err := check("IMMDeviceEnumerator::EnumAudioEndpoints", r); err != nil {
		return nil, err
	}
	return c, nil
}

func defaultCaptureEndpoint(e *comObject) (*comObject, error) {
	var d *comObject
	r, _, _ := syscall.SyscallN(e.vtbl[4], uintptr(unsafe.Pointer(e)), eCapture, eConsole, uintptr(unsafe.Pointer(&d)))
	if err := check("IMMDeviceEnumerator::GetDefaultAudioEndpoint", r); err != nil {
		return nil, err
	}
	return d, nil
}

func getDevice(e *comObject, id string) (*comObject, error) {
	id16, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, fmt.Errorf("audio input %q: %w", id, err)
	}
	var d *comObject
	r, _, _ := syscall.SyscallN(e.vtbl[5], uintptr(unsafe.Pointer(e)), uintptr(unsafe.Pointer(id16)), uintptr(unsafe.Pointer(&d)))
	if err := check("IMMDeviceEnumerator::GetDevice", r); err != nil {
		return nil, err
	}
	return d, nil
}

// IMMDeviceCollection methods.

func collectionCount(c *comObject) (uint32, error) {
	var n uint32
	r, _, _ := syscall.SyscallN(c.vtbl[3], uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	return n, check("IMMDeviceCollection::GetCount", r)
}

func collectionItem(c *comObject, i uint32) (*comObject, error) {
	var d *comObject
	r, _, _ := syscall.SyscallN(c.vtbl[4], uintptr(unsafe.Pointer(c)), uintptr(i), uintptr(unsafe.Pointer(&d)))
	if err := check("IMMDeviceCollection::Item", r); err != nil {
		return nil, err
	}
	return d, nil
}

// IMMDevice methods.

func activateAudioClient(d *comObject) (*comObject, error) {
	var a *comObject
	r, _, _ := syscall.SyscallN(d.vtbl[3], uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&a)))
	if err := check("IMMDevice::Activate(IAudioClient)", r); err != nil {
		return nil, err
	}
	return a, nil
}

func deviceID(d *comObject) (string, error) {
	var p *uint16
	r, _, _ := syscall.SyscallN(d.vtbl[5], uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(&p)))
	if err := check("IMMDevice::GetId", r); err != nil {
		return "", err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p), nil
}

// friendlyName reads PKEY_Device_FriendlyName, or "" when it is not a string.
func friendlyName(d *comObject) (string, error) {
	var store *comObject
	r, _, _ := syscall.SyscallN(d.vtbl[4], uintptr(unsafe.Pointer(d)), stgmRead, uintptr(unsafe.Pointer(&store)))
	if err := check("IMMDevice::OpenPropertyStore", r); err != nil {
		return "", err
	}
	defer store.release()

	var v propVariant
	r, _, _ = syscall.SyscallN(store.vtbl[5], uintptr(unsafe.Pointer(store)),
		uintptr(unsafe.Pointer(&pkeyDeviceFriendlyName)), uintptr(unsafe.Pointer(&v)))
	if err := check("IPropertyStore::GetValue(FriendlyName)", r); err != nil {
		return "", err
	}
	defer func() { _, _, _ = syscall.SyscallN(procPropVariantClear.Addr(), uintptr(unsafe.Pointer(&v))) }()
	if v.vt != vtLPWSTR || v.val[0] == 0 {
		return "", nil
	}
	return windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&v.val[0]))), nil
}

// IAudioClient methods.

func initializeShared(a *comObject, flags uint32, bufferDuration int64, format *waveFormatExt) error {
	r, _, _ := syscall.SyscallN(a.vtbl[3], uintptr(unsafe.Pointer(a)),
		audclntShareModeShared, uintptr(flags), uintptr(bufferDuration), 0,
		uintptr(unsafe.Pointer(format)), 0)
	return check("IAudioClient::Initialize", r)
}

func bufferSize(a *comObject) (uint32, error) {
	var n uint32
	r, _, _ := syscall.SyscallN(a.vtbl[4], uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(&n)))
	return n, check("IAudioClient::GetBufferSize", r)
}

func startClient(a *comObject) error {
	r, _, _ := syscall.SyscallN(a.vtbl[10], uintptr(unsafe.Pointer(a)))
	return check("IAudioClient::Start", r)
}

func stopClient(a *comObject) error {
	r, _, _ := syscall.SyscallN(a.vtbl[11], uintptr(unsafe.Pointer(a)))
	return check("IAudioClient::Stop", r)
}

func setEventHandle(a *comObject, event windows.Handle) error {
	r, _, _ := syscall.SyscallN(a.vtbl[13], uintptr(unsafe.Pointer(a)), uintptr(event))
	return check("IAudioClient::SetEventHandle", r)
}

func captureService(a *comObject) (*comObject, error) {
	var c *comObject
	r, _, _ := syscall.SyscallN(a.vtbl[14], uintptr(unsafe.Pointer(a)),
		uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&c)))
	if err := check("IAudioClient::GetService(IAudioCaptureClient)", r); err != nil {
		return nil, err
	}
	return c, nil
}

// IAudioCaptureClient methods.

// getBuffer returns the next packet; ok is false for AUDCLNT_S_BUFFER_EMPTY.
func getBuffer(c *comObject) (data *byte, frames, flags uint32, ok bool, _ error) {
	r, _, _ := syscall.SyscallN(c.vtbl[3], uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0)
	if err := check("IAudioCaptureClient::GetBuffer", r); err != nil {
		return nil, 0, 0, false, err
	}
	return data, frames, flags, uint32(r) != audclntSBufferEmpty, nil
}

func releaseBuffer(c *comObject, frames uint32) error {
	r, _, _ := syscall.SyscallN(c.vtbl[4], uintptr(unsafe.Pointer(c)), uintptr(frames))
	return check("IAudioCaptureClient::ReleaseBuffer", r)
}

func nextPacketSize(c *comObject) (uint32, error) {
	var n uint32
	r, _, _ := syscall.SyscallN(c.vtbl[5], uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	return n, check("IAudioCaptureClient::GetNextPacketSize", r)
}
