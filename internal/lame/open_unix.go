//go:build linux || darwin

package lame

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/ebitengine/purego"
)

func openLibrary() (uintptr, error) {
	name := "libmp3lame.so.0"
	candidates := []string{name}
	if runtime.GOOS == "darwin" {
		name = "libmp3lame.0.dylib"
		candidates = []string{name, "/opt/homebrew/lib/" + name, "/usr/local/lib/" + name}
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), name)}, candidates...)
	}
	var errs []error
	for _, path := range candidates {
		handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err == nil {
			return handle, nil
		}
		errs = append(errs, err)
	}
	return 0, errors.Join(errs...)
}
