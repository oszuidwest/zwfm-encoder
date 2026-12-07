//go:build !unix

package recording_test

import (
	"os/exec"
	"time"
)

// crashTests is disabled because the crash harness requires Unix process groups.
const crashTests = false

func ownGroup(*exec.Cmd) {}

func killGroup(int) {}

func waitGroupGone(int, time.Duration) bool { return false }
