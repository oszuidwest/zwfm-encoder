//go:build amd64 || arm64

package wasapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// packetWait bounds each wait for the next packet. After a device
	// removal the event may never fire again, and only a call such as
	// GetNextPacketSize reports AUDCLNT_E_DEVICE_INVALIDATED.
	packetWait = 500 * time.Millisecond
	// maxDrainPackets bounds the packets one next call reads: about 100 ms at
	// the usual 10 ms engine period.
	maxDrainPackets = 10
	// listTimeout bounds a device list, which runs on the HTTP path.
	listTimeout = 5 * time.Second
)

// Open starts shared-mode capture of 16-bit PCM at rate and channels. device
// is an endpoint ID, [DefaultDevice], or a legacy [LegacyPrefix] DirectShow
// name; it is resolved during setup, on the capture thread. Windows converts
// from the device format. ctx ends the capture; Open itself returns when the
// stream runs, ctx ends, or setup takes longer than setupTimeout.
func Open(ctx context.Context, device string, rate, channels int) (*Capture, error) {
	format := pcm16Format(rate, channels)
	return start(ctx, func() (session, error) {
		return openSession(device, &format)
	})
}

// wasapiSession is one IAudioClient capture stream and its COM apartment.
type wasapiSession struct {
	uninit     bool
	enumerator *comObject
	device     *comObject
	client     *comObject
	capture    *comObject
	started    bool
	ready      windows.Handle // auto-reset, signalled by the audio engine
	stop       windows.Handle // manual-reset, signalled by wake
	blockAlign int
	buf        []byte

	discontinuities int
	lastGlitchLog   time.Time
}

func openSession(device string, format *waveFormatExt) (session, error) {
	s := &wasapiSession{blockAlign: int(format.blockAlign)}
	if err := s.open(device, format); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// open sets the stream up; close releases whatever it got to.
func (s *wasapiSession) open(device string, format *waveFormatExt) error {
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
	// An event-driven shared stream takes no buffer duration or period: the
	// engine sizes its buffer from its own period. Capture keeps up because
	// run never blocks on the reader.
	flags := uint32(audclntStreamFlagsEventCallback | audclntStreamFlagsAutoConvertPCM | audclntStreamFlagsSRCDefaultQual)
	if err := initializeShared(s.client, flags, 0, format); err != nil {
		return err
	}
	frames, err := bufferSize(s.client)
	if err != nil {
		return err
	}
	slog.Debug("WASAPI capture buffer", "frames", frames)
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

// findDevice resolves device (see Open) to an IMMDevice.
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

func (s *wasapiSession) next() ([]byte, error) {
	s.buf = s.buf[:0]
	// Bounded, so a device that keeps delivering cannot keep run from
	// noticing that capture should stop.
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
		size := int(frames) * s.blockAlign
		if flags&audclntBufferFlagsSilent != 0 || data == nil {
			s.buf = append(s.buf, make([]byte, size)...)
		} else {
			s.buf = append(s.buf, unsafe.Slice(data, size)...) //nolint:gosec // G103: the engine's packet, copied before ReleaseBuffer
		}
		if flags&audclntBufferFlagsDataDiscontinuity != 0 {
			s.discontinuities++
			if now := time.Now(); now.Sub(s.lastGlitchLog) >= dropLogInterval {
				s.lastGlitchLog = now
				slog.Warn("audio capture glitch: WASAPI reported a discontinuity", "total", s.discontinuities)
			}
		}
		if err := releaseBuffer(s.capture, frames); err != nil {
			return nil, err
		}
	}
	if len(s.buf) > 0 {
		return s.buf, nil
	}
	// Nothing captured: wait for the engine, a wake, or the poll timeout.
	event, err := windows.WaitForMultipleObjects([]windows.Handle{s.ready, s.stop}, false, uint32(packetWait/time.Millisecond))
	if err != nil {
		return nil, fmt.Errorf("WaitForMultipleObjects: %w", err)
	}
	if event != windows.WAIT_OBJECT_0 && event != windows.WAIT_OBJECT_0+1 && event != uint32(windows.WAIT_TIMEOUT) {
		return nil, fmt.Errorf("WaitForMultipleObjects returned 0x%X", event)
	}
	return nil, nil
}

func (s *wasapiSession) wake() {
	_ = windows.SetEvent(s.stop)
}

func (s *wasapiSession) close() {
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

// listSlot allows one device list at a time, so a list stuck in COM is not
// joined by a new thread on every config fetch.
var listSlot = make(chan struct{}, 1)

// Devices lists the active capture endpoints, the default one first.
func Devices() ([]Device, error) {
	select {
	case listSlot <- struct{}{}:
	default:
		return nil, errors.New("an earlier audio device list has not returned")
	}
	type result struct {
		devices []Device
		err     error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-listSlot }()
		runtime.LockOSThread() // never unlocked: the thread exits with its COM state
		devices, err := listDevices()
		done <- result{devices, err}
	}()
	select {
	case r := <-done:
		return r.devices, r.err
	case <-time.After(listTimeout):
		return nil, fmt.Errorf("listing audio devices did not finish within %s", listTimeout)
	}
}

func listDevices() ([]Device, error) {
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

// listEndpoints lists the active capture endpoints, the default one first.
func listEndpoints(enumerator *comObject) ([]Device, error) {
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
	} // E_NOTFOUND when there is no capture endpoint at all

	devices := make([]Device, 0, count)
	for i := range count {
		d, err := describe(collection, i)
		if err != nil {
			return nil, err
		}
		if d.ID == defaultID {
			devices = append([]Device{d}, devices...)
		} else {
			devices = append(devices, d)
		}
	}
	return devices, nil
}

func describe(collection *comObject, i uint32) (Device, error) {
	device, err := collectionItem(collection, i)
	if err != nil {
		return Device{}, err
	}
	defer device.release()
	id, err := deviceID(device)
	if err != nil {
		return Device{}, err
	}
	name, err := friendlyName(device)
	if err != nil || name == "" {
		name = id
	}
	return Device{ID: id, Name: name}, nil
}
