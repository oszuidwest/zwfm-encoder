//go:build !(amd64 || arm64)

package wasapi

import (
	"context"
	"errors"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

var errUnsupportedArch = errors.New("WASAPI capture needs a 64-bit (amd64 or arm64) Windows build")

// Open fails: the COM bindings pass REFERENCE_TIME in one 64-bit register.
func Open(context.Context, string) (capture.Source, error) { return nil, errUnsupportedArch }

// Devices fails on this architecture.
func Devices() ([]Device, error) { return nil, errUnsupportedArch }
