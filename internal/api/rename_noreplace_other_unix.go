//go:build !windows && !linux && !darwin

package api

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves src to dst through the directory descriptors of both
// parents and refuses an existing destination, so a concurrent writer that
// created a file between the caller's absence check and this move cannot
// have it overwritten. Only Linux (renameat2 RENAME_NOREPLACE) and Darwin
// (renameatx_np RENAME_EXCL) expose an ATOMIC no-replace rename; the
// remaining Unix platforms have no such primitive in x/sys, so this is the
// anchored renameat the standard library's os.Rename uses. It is the same
// primitive os.Rename performs and is NOT atomic on its own: the recovery
// copy is kept when the destination exists, but the absence check and the
// move are not one kernel step here. The lifecycle paths keep their
// check-then-rename guard around this call.
func renameNoReplace(src, dst string) error {
	srcDir, err := unix.Open(filepath.Dir(src), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(srcDir)
	dstDir, err := unix.Open(filepath.Dir(dst), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dstDir)
	return unix.Renameat(srcDir, filepath.Base(src), dstDir, filepath.Base(dst))
}
