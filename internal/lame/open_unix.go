//go:build linux || darwin

package lame

import (
	"runtime"

	"github.com/ebitengine/purego"
)

// candidates leaves the search on Linux to the loader, which only looks in
// system directories. macOS gets Homebrew's absolute paths, so dyld never
// searches for the bare name.
var candidates = func() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/opt/homebrew/lib/libmp3lame.0.dylib", "/usr/local/lib/libmp3lame.0.dylib"}
	}
	return []string{"libmp3lame.so.0"}
}()

func openLibrary(name string) (uintptr, error) {
	return purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
}
