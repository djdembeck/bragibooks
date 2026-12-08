//go:build windows

package api

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// renameNoReplaceRootedPlatform performs the rooted no-replace rename on
// Windows: MoveFileEx WITHOUT MOVEFILE_REPLACE_EXISTING. The root handle's
// path prefixes both names, so the operation stays inside the authorized
// tree; a destination that already exists is reported as fs.ErrExist and
// the caller keeps the recovery copy.
func renameNoReplaceRootedPlatform(root *os.Root, srcName, dstName string) error {
	src, err := rootedWindowsPath(root, srcName)
	if err != nil {
		return err
	}
	dst, err := rootedWindowsPath(root, dstName)
	if err != nil {
		return err
	}
	srcPtr, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(srcPtr, dstPtr, 0); err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return fs.ErrExist
		}
		return err
	}
	return nil
}

func rootedWindowsPath(root *os.Root, name string) (string, error) {
	name = filepath.ToSlash(name)
	if name == "." {
		return root.Name(), nil
	}
	joined := filepath.Join(root.Name(), filepath.FromSlash(name))
	return filepath.Abs(joined)
}
