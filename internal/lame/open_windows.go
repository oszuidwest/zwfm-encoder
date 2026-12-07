package lame

import "golang.org/x/sys/windows"

var candidates = []string{"libmp3lame.dll", "libmp3lame-0.dll"}

// openLibrary excludes PATH from the DLL search.
func openLibrary(name string) (uintptr, error) {
	handle, err := windows.LoadLibraryEx(name, 0, windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS)
	return uintptr(handle), err
}
