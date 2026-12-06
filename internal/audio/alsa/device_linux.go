//go:build linux

package alsa

import (
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

// DefaultDevice is the HiFiBerry ADC of the reference Raspberry Pi setup.
const DefaultDevice = "default:CARD=sndrpihifiberry"

// pcmAddress names one PCM device on one card. card is an index or a card
// ID; subdevice -1 takes any free subdevice.
type pcmAddress struct {
	card      string
	device    int
	subdevice int
}

// parseDevice maps an ALSA PCM name to the hardware device it opens.
//
// default and sysdefault open device 0 of the card. That is what alsa-lib's
// generic pcm/default.conf does (plug over hw:CARD) unless the card's driver
// ships its own configuration or asound.conf overrides it; the HiFiBerry
// drivers ship none. hw and plughw take the card, device and subdevice
// positionally or as CARD=, DEV= and SUBDEV=, without alsa-lib's quoting
// rules; plughw converts formats here, not through alsa-lib's plug layer.
// Other names, such as dsnoop or names from asound.conf, need alsa-lib.
func parseDevice(name string) (pcmAddress, error) {
	addr := pcmAddress{card: defaultCard(), device: 0, subdevice: -1}
	kind, args, hasArgs := strings.Cut(strings.TrimSpace(name), ":")
	var keys []string
	switch kind {
	case "default", "sysdefault":
		keys = []string{"CARD"}
	case "hw", "plughw":
		keys = []string{"CARD", "DEV", "SUBDEV"}
		if dev := os.Getenv("ALSA_PCM_DEVICE"); dev != "" {
			n, err := parseNumber(dev, 0)
			if err != nil {
				return pcmAddress{}, fmt.Errorf("invalid ALSA_PCM_DEVICE %q", dev)
			}
			addr.device = n
		}
	default:
		return pcmAddress{}, fmt.Errorf("unsupported ALSA device %q: use default:CARD=<card>, hw:<card>,<device> or plughw:<card>,<device>", name)
	}
	if !hasArgs {
		return addr, nil
	}
	for i, arg := range strings.Split(args, ",") {
		key, value, named := strings.Cut(arg, "=")
		if !named {
			if i >= len(keys) {
				return pcmAddress{}, fmt.Errorf("ALSA device %q: too many arguments", name)
			}
			key, value = keys[i], arg
		}
		key = strings.TrimSpace(key)
		if !slices.Contains(keys, key) {
			return pcmAddress{}, fmt.Errorf("ALSA device %q: unsupported argument %q", name, arg)
		}
		if err := addr.set(key, strings.Trim(strings.TrimSpace(value), `"'`)); err != nil {
			return pcmAddress{}, fmt.Errorf("ALSA device %q: %w", name, err)
		}
	}
	return addr, nil
}

// set applies one CARD, DEV or SUBDEV argument.
func (a *pcmAddress) set(key, value string) error {
	var err error
	switch key {
	case "CARD":
		if value == "" {
			return errors.New("empty CARD")
		}
		a.card = value
	case "DEV":
		a.device, err = parseNumber(value, 0)
	case "SUBDEV":
		a.subdevice, err = parseNumber(value, -1)
	}
	if err != nil {
		return fmt.Errorf("invalid %s %q", key, value)
	}
	return nil
}

// parseNumber parses a decimal integer of at least lowest.
func parseNumber(s string, lowest int) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < lowest || n > math.MaxInt32 {
		return 0, errors.New("out of range")
	}
	return n, nil
}

// defaultCard follows alsa-lib's pcm.default: ALSA_PCM_CARD, then ALSA_CARD,
// then card 0 (defaults.pcm.card).
func defaultCard() string {
	for _, env := range []string{"ALSA_PCM_CARD", "ALSA_CARD"} {
		if card := os.Getenv(env); card != "" {
			return card
		}
	}
	return "0"
}

// deviceID is the name a listed capture device is stored under: device 0
// keeps the default:CARD= form the arecord listing produced, so saved
// configurations still match.
func deviceID(cardID string, device int) string {
	if device == 0 {
		return "default:CARD=" + cardID
	}
	return fmt.Sprintf("plughw:CARD=%s,DEV=%d", cardID, device)
}
