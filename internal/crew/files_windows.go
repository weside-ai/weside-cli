//go:build windows

package crew

import "golang.org/x/sys/windows"

// moveDurably renames a file and returns once the new name is on disk. Windows
// has no flush of a directory; write-through is its form of it.
func moveDurably(from, to string) error {
	f, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(f, t, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func syncDir(string) error { return nil }
