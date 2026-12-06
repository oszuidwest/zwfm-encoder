//go:build linux

package alsa

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// devDir holds the ALSA device nodes; tests point it elsewhere.
var devDir = "/dev/snd"

// Device is a capture PCM: ID is what Open takes.
type Device struct {
	ID   string
	Name string
}

// card is one sound card's control device.
type card struct {
	index int
	f     *os.File
	info  ctlCardInfo
}

// openCard opens the control device of card index and reads its info.
func openCard(index int) (*card, error) {
	f, err := os.OpenFile(filepath.Join(devDir, fmt.Sprintf("controlC%d", index)), os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: an ALSA device node by number
	if err != nil {
		return nil, err
	}
	c := &card{index: index, f: f}
	if err := cardIoctl(c, ioctlCtlCardInfo, &c.info); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("read card %d info: %w", index, err)
	}
	return c, nil
}

func (c *card) close() { _ = c.f.Close() }

// cardIoctl runs a control request on the card.
func cardIoctl[T any](c *card, request uintptr, arg *T) error {
	rc, err := c.f.SyscallConn()
	if err != nil {
		return err
	}
	var opErr error
	if err := rc.Control(func(fd uintptr) { opErr = ioctlArg(fd, request, arg) }); err != nil {
		return err
	}
	return opErr
}

func (c *card) id() string   { return cString(c.info.id[:]) }
func (c *card) name() string { return cString(c.info.name[:]) }

// captureInfo reads the capture stream info of device, or reports that the
// device has none.
func (c *card) captureInfo(device int) (pcmInfo, bool, error) {
	info := pcmInfo{device: uint32(device), stream: pcmStreamCapture} //nolint:gosec // G115: device comes from the kernel or a parsed non-negative int
	err := cardIoctl(c, ioctlCtlPCMInfo, &info)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENXIO) {
		return pcmInfo{}, false, nil
	}
	return info, err == nil, err
}

// pcmDevices returns the card's PCM device numbers in kernel order.
func (c *card) pcmDevices() ([]int, error) {
	var devices []int
	next := int32(-1)
	for {
		if err := cardIoctl(c, ioctlCtlPCMNextDev, &next); err != nil {
			return devices, err
		}
		if next < 0 {
			return devices, nil
		}
		devices = append(devices, int(next))
	}
}

// cardIndexes lists the cards that have a control device.
func cardIndexes() ([]int, error) {
	paths, err := filepath.Glob(filepath.Join(devDir, "controlC*"))
	if err != nil {
		return nil, err
	}
	var indexes []int
	for _, p := range paths {
		if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(p), "controlC")); err == nil && n >= 0 {
			indexes = append(indexes, n)
		}
	}
	slices.Sort(indexes)
	return indexes, nil
}

// findCard opens the card named by an index or a card ID, which alsa-lib
// matches exactly (snd_card_get_index).
func findCard(name string) (*card, error) {
	if n, err := strconv.Atoi(name); err == nil {
		if n < 0 {
			return nil, fmt.Errorf("invalid ALSA card %q", name)
		}
		c, err := openCard(n)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("ALSA card %d not found", n)
		}
		return c, err
	}
	indexes, err := cardIndexes()
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, n := range indexes {
		c, err := openCard(n)
		if err != nil {
			errs = append(errs, err) // a card being removed, or one we may not open
			continue
		}
		if c.id() == name {
			return c, nil
		}
		c.close()
	}
	return nil, errors.Join(append([]error{fmt.Errorf("ALSA card %q not found", name)}, errs...)...)
}

// Devices lists every capture PCM of every card. Cards that cannot be read
// are skipped; the error reports why nothing could be listed.
func Devices() ([]Device, error) {
	indexes, err := cardIndexes()
	if err != nil {
		return nil, err
	}
	var devices []Device
	var errs []error
	for _, n := range indexes {
		c, err := openCard(n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		devices = append(devices, c.captureDevices(&errs)...)
		c.close()
	}
	if len(devices) == 0 {
		return nil, errors.Join(errs...)
	}
	return devices, nil
}

func (c *card) captureDevices(errs *[]error) []Device {
	pcms, err := c.pcmDevices()
	if err != nil {
		*errs = append(*errs, fmt.Errorf("list PCM devices of card %d: %w", c.index, err))
	}
	var devices []Device
	for _, dev := range pcms {
		info, ok, err := c.captureInfo(dev)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("read card %d device %d: %w", c.index, dev, err))
		}
		if !ok {
			continue
		}
		name := c.name()
		if dev != 0 {
			name += ": " + cString(info.name[:])
		}
		devices = append(devices, Device{ID: deviceID(c.id(), dev), Name: name})
	}
	return devices
}
