package lame

import "golang.org/x/sys/windows"

// The release ZIP ships libmp3lame-0.dll, so it wins over a DLL left from an older setup.
var candidates = []string{"libmp3lame-0.dll", "libmp3lame.dll"}

// openLibrary excludes PATH from the DLL search.
func openLibrary(name string) (uintptr, error) {
	handle, err := windows.LoadLibraryEx(name, 0, windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS)
	return uintptr(handle), err
}
