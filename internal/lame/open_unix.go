//go:build linux || darwin

package lame

import (
	"errors"
	"runtime"

	"github.com/ebitengine/purego"
)

// openLibrary leaves the search on Linux to the loader, which only looks in
// system directories. macOS gets Homebrew's absolute paths, so dyld never
// searches for the bare name.
func openLibrary() (uintptr, error) {
	candidates := []string{"libmp3lame.so.0"}
	if runtime.GOOS == "darwin" {
		candidates = []string{"/opt/homebrew/lib/libmp3lame.0.dylib", "/usr/local/lib/libmp3lame.0.dylib"}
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
