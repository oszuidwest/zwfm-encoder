package coreaudio

import (
	"fmt"
	"unsafe"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// Devices lists the input devices by UID, the system default first when known.
func Devices() ([]capture.Device, error) {
	if err := load(); err != nil {
		return nil, err
	}
	ids, err := deviceIDs()
	if err != nil {
		return nil, err
	}
	defaultID, err := defaultInputDevice()
	if err != nil {
		defaultID = 0
	}
	var devices []capture.Device
	for _, id := range ids {
		d, ok := inputDevice(id)
		switch {
		case !ok:
		case id == defaultID:
			devices = append([]capture.Device{d}, devices...)
		default:
			devices = append(devices, d)
		}
	}
	return devices, nil
}

// inputDevice returns the device with this AudioObjectID if it has input
// channels. Its ID is the UID, which stays stable across reboots.
func inputDevice(id uint32) (capture.Device, bool) {
	channels, err := inputChannels(id)
	if err != nil || channels == 0 {
		return capture.Device{}, false
	}
	uid, err := stringProperty(id, kAudioDevicePropertyDeviceUID)
	if err != nil || uid == "" {
		return capture.Device{}, false
	}
	name, err := stringProperty(id, kAudioObjectPropertyName)
	if err != nil || name == "" {
		name = uid
	}
	return capture.Device{ID: uid, Name: name}, true
}

func globalAddress(selector uint32) *audioObjectPropertyAddress {
	return &audioObjectPropertyAddress{Selector: selector, Scope: kAudioObjectPropertyScopeGlobal, Element: kAudioObjectPropertyElementMain}
}

func deviceIDs() ([]uint32, error) {
	address := globalAddress(kAudioHardwarePropertyDevices)
	var size uint32
	if err := check("AudioObjectGetPropertyDataSize(devices)", audioObjectGetPropertyDataSize(kAudioObjectSystemObject, address, 0, 0, &size)); err != nil {
		return nil, err
	}
	if size == 0 {
		return nil, nil
	}
	ids := make([]uint32, size/4)
	size = uint32(len(ids) * 4) //nolint:gosec // G115: bounded by the size the HAL reported
	if err := check("AudioObjectGetPropertyData(devices)", audioObjectGetPropertyUInt32s(kAudioObjectSystemObject, address, 0, 0, &size, &ids[0])); err != nil {
		return nil, err
	}
	return ids[:size/4], nil
}

func defaultInputDevice() (uint32, error) {
	var id uint32
	size := uint32(unsafe.Sizeof(id))
	err := check("AudioObjectGetPropertyData(default input)", audioObjectGetPropertyUInt32s(kAudioObjectSystemObject, globalAddress(kAudioHardwarePropertyDefaultInputDevice), 0, 0, &size, &id))
	return id, err
}

func inputChannels(id uint32) (int, error) {
	address := &audioObjectPropertyAddress{Selector: kAudioDevicePropertyStreamConfiguration, Scope: kAudioDevicePropertyScopeInput, Element: kAudioObjectPropertyElementMain}
	var size uint32
	if err := check("AudioObjectGetPropertyDataSize(stream configuration)", audioObjectGetPropertyDataSize(id, address, 0, 0, &size)); err != nil {
		return 0, err
	}
	if size < audioBufferListHeader {
		return 0, nil
	}
	// A uint64 backing array gives the list the 8-byte alignment of its pointers.
	list := make([]uint64, (size+7)/8)
	if err := check("AudioObjectGetPropertyData(stream configuration)", audioObjectGetPropertyWords(id, address, 0, 0, &size, &list[0])); err != nil {
		return 0, err
	}
	return bufferListChannels(list, size)
}

// bufferListChannels sums mNumberChannels of an AudioBufferList read into
// little-endian words: mNumberBuffers is word 0, AudioBuffer i words 1+2i and 2+2i.
func bufferListChannels(list []uint64, size uint32) (int, error) {
	if size < audioBufferListHeader || len(list) == 0 {
		return 0, nil
	}
	count := int(uint32(list[0])) //nolint:gosec // G115: the low 32 bits are the UInt32 count
	if audioBufferListHeader+count*int(unsafe.Sizeof(audioBuffer{})) > int(size) || 1+2*count > len(list) {
		return 0, fmt.Errorf("stream configuration of %d buffers does not fit %d bytes", count, size)
	}
	channels := 0
	for i := range count {
		channels += int(uint32(list[1+2*i])) //nolint:gosec // G115: mNumberChannels is the low 32 bits
	}
	return channels, nil
}

// stringProperty releases the CFString, which the HAL returns retained
// (AudioHardwareBase.h).
func stringProperty(object, selector uint32) (string, error) {
	var ref uintptr
	size := uint32(unsafe.Sizeof(ref))
	if err := check("AudioObjectGetPropertyData", audioObjectGetPropertyRef(object, globalAddress(selector), 0, 0, &size, &ref)); err != nil {
		return "", err
	}
	if ref == 0 {
		return "", nil
	}
	defer cfRelease(ref)
	return goString(ref), nil
}
