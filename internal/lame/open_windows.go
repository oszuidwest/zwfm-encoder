package lame

import (
	"errors"

	"golang.org/x/sys/windows"
)

// openLibrary excludes PATH from the DLL search.
func openLibrary() (uintptr, error) {
	var errs []error
	for _, name := range []string{"libmp3lame.dll", "libmp3lame-0.dll"} {
		handle, err := windows.LoadLibraryEx(name, 0, windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS)
		if err == nil {
			return uintptr(handle), nil
		}
		errs = append(errs, err)
	}
	return 0, errors.Join(errs...)
}
