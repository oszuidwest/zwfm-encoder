//go:build linux

package audio

import (
	"errors"
	"testing"
)

func TestBuildCaptureCommandWithoutCommand(t *testing.T) {
	t.Parallel()
	if _, _, err := BuildCaptureCommand("", ""); !errors.Is(err, ErrNoCaptureCommand) {
		t.Fatalf("BuildCaptureCommand() error = %v, want ErrNoCaptureCommand", err)
	}
}
