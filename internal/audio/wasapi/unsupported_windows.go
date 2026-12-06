//go:build !(amd64 || arm64)

package wasapi

import (
	"context"
	"errors"
)

var errUnsupportedArch = errors.New("WASAPI capture needs a 64-bit (amd64 or arm64) Windows build")

// Open is unavailable: the COM bindings pass 64-bit arguments in one register.
func Open(context.Context, string, int, int) (*Capture, error) { return nil, errUnsupportedArch }

// Devices is unavailable on this architecture.
func Devices() ([]Device, error) { return nil, errUnsupportedArch }
