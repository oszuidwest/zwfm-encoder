package wasapi

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
	"golang.org/x/sys/windows"
)

const (
	// packetWait polls for AUDCLNT_E_DEVICE_INVALIDATED: after a removal the
	// event may never fire again.
	packetWait      = 500 * time.Millisecond
	maxDrainPackets = 10
)

// Open starts shared-mode capture of 48 kHz s16le stereo from an endpoint ID,
// [DefaultDevice] or a [LegacyPrefix] name, with Windows converting the format.
func Open(ctx context.Context, device string) (capture.Source, error) {
	return start(ctx, func() (capture.Session, error) { return openSession(device) })
}

type wasapiSession struct {
	uninit     bool
	enumerator *comObject
	device     *comObject
	client     *comObject
	capture    *comObject
	started    bool
	ready      windows.Handle // auto-reset
	stop       windows.Handle // manual-reset, so a wake is never lost
	glitches   int
}

func openSession(device string) (capture.Session, error) {
	s := &wasapiSession{}
	if err := s.open(device); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *wasapiSession) open(device string) error {
	if err := coInitialize(); err != nil {
		return err
	}
	s.uninit = true
	var err error
	if s.enumerator, err = newDeviceEnumerator(); err != nil {
		return err
	}
	if s.device, err = findDevice(s.enumerator, device); err != nil {
		return err
	}
	if s.client, err = activateAudioClient(s.device); err != nil {
		return err
	}
	// Zero lets the engine size the buffer from its period; Pump does not
	// block on the reader.
	flags := uint32(audclntStreamFlagsEventCallback | audclntStreamFlagsAutoConvertPCM | audclntStreamFlagsSRCDefaultQual)
	if err := initializeShared(s.client, flags, 0, &pcm16Stereo); err != nil {
		return err
	}
	if s.ready, err = windows.CreateEvent(nil, 0, 0, nil); err != nil {
		return fmt.Errorf("CreateEvent: %w", err)
	}
	if s.stop, err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		return fmt.Errorf("CreateEvent: %w", err)
	}
	if err := setEventHandle(s.client, s.ready); err != nil {
		return err
	}
	if s.capture, err = captureService(s.client); err != nil {
		return err
	}
	if err := startClient(s.client); err != nil {
		return err
	}
	s.started = true
	return nil
}

func findDevice(enumerator *comObject, device string) (*comObject, error) {
	if device == DefaultDevice {
		d, err := defaultCaptureEndpoint(enumerator)
		if err != nil {
			return nil, fmt.Errorf("default audio input: %w", err)
		}
		return d, nil
	}
	id := device
	if name, ok := strings.CutPrefix(device, LegacyPrefix); ok {
		devices, err := listEndpoints(enumerator)
		if err != nil {
			return nil, err
		}
		d, truncated, err := FindByDirectShowName(devices, name)
		if err != nil {
			return nil, err
		}
		slog.Info("audio input from a DirectShow name; select it again to store its endpoint ID",
			"name", name, "endpoint", d.Name, "endpoint_id", d.ID, "truncated", truncated)
		id = d.ID
	}
	d, err := getDevice(enumerator, id)
	if err != nil {
		return nil, fmt.Errorf("audio input %q: %w", device, err)
	}
	return d, nil
}

func (s *wasapiSession) Next() ([]byte, error) {
	var pcm []byte
	// Bounded, so Pump checks for cancellation while packets keep arriving.
	for range maxDrainPackets {
		n, err := nextPacketSize(s.capture)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
		data, frames, flags, ok, err := getBuffer(s.capture)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		size := int(frames) * int(pcm16Stereo.blockAlign)
		if flags&audclntBufferFlagsSilent != 0 || data == nil {
			pcm = append(pcm, make([]byte, size)...)
		} else {
			pcm = append(pcm, unsafe.Slice(data, size)...) //nolint:gosec // G103: the engine's packet, copied before ReleaseBuffer
		}
		if flags&audclntBufferFlagsDataDiscontinuity != 0 {
			s.glitches++
			if s.glitches == 1 || s.glitches%100 == 0 {
				slog.Warn("audio capture glitch: WASAPI reported a discontinuity", "total", s.glitches)
			}
		}
		if err := releaseBuffer(s.capture, frames); err != nil {
			return nil, err
		}
	}
	if len(pcm) > 0 {
		return pcm, nil
	}
	event, err := windows.WaitForMultipleObjects([]windows.Handle{s.ready, s.stop}, false, uint32(packetWait/time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("WaitForMultipleObjects: %w", err)
	}
	if event != windows.WAIT_OBJECT_0 && event != windows.WAIT_OBJECT_0+1 && event != uint32(windows.WAIT_TIMEOUT) {
		return nil, fmt.Errorf("WaitForMultipleObjects returned 0x%X", event)
	}
	return nil, nil
}

func (s *wasapiSession) Wake() {
	_ = windows.SetEvent(s.stop)
}

func (s *wasapiSession) Close() {
	if s.started {
		_ = stopClient(s.client)
	}
	s.capture.release()
	s.client.release()
	s.device.release()
	s.enumerator.release()
	for _, h := range []windows.Handle{s.ready, s.stop} {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}
	if s.uninit {
		windows.CoUninitialize()
	}
}

// Devices lists the active capture endpoints, the default one first when known.
func Devices() ([]capture.Device, error) {
	runtime.LockOSThread() // COM stays on this thread until CoUninitialize
	defer runtime.UnlockOSThread()
	if err := coInitialize(); err != nil {
		return nil, err
	}
	defer windows.CoUninitialize()
	enumerator, err := newDeviceEnumerator()
	if err != nil {
		return nil, err
	}
	defer enumerator.release()
	return listEndpoints(enumerator)
}

func listEndpoints(enumerator *comObject) ([]capture.Device, error) {
	collection, err := enumCaptureEndpoints(enumerator)
	if err != nil {
		return nil, err
	}
	defer collection.release()
	count, err := collectionCount(collection)
	if err != nil {
		return nil, err
	}

	defaultID := ""
	if d, err := defaultCaptureEndpoint(enumerator); err == nil {
		defaultID, _ = deviceID(d)
		d.release()
	}

	devices := make([]capture.Device, 0, count)
	for i := range count {
		d, err := describe(collection, i)
		if err != nil {
			return nil, err
		}
		if d.ID == defaultID {
			devices = append([]capture.Device{d}, devices...)
		} else {
			devices = append(devices, d)
		}
	}
	return devices, nil
}

func describe(collection *comObject, i uint32) (capture.Device, error) {
	device, err := collectionItem(collection, i)
	if err != nil {
		return capture.Device{}, err
	}
	defer device.release()
	id, err := deviceID(device)
	if err != nil {
		return capture.Device{}, err
	}
	name, err := friendlyName(device)
	if err != nil || name == "" {
		name = id
	}
	return capture.Device{ID: id, Name: name}, nil
}
