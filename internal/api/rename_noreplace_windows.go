//go:build windows

package api

import (
	"golang.org/x/sys/windows"
)

// renameNoReplace moves src to dst and refuses an existing destination, so a
// concurrent writer that created a file between the caller's absence check
// and this move cannot have it overwritten. MoveFileEx WITHOUT
// MOVEFILE_REPLACE_EXISTING fails when the destination already exists
// (ERROR_ALREADY_EXISTS / ERROR_FILE_EXISTS, reported as fs.ErrExist), which
// is the no-replace guarantee the lifecycle recovery/restore paths need. The
// standard library's os.Rename uses MOVEFILE_REPLACE_EXISTING and would
// overwrite the occupant, so it is not used here.
func renameNoReplace(src, dst string) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, 0)
}
