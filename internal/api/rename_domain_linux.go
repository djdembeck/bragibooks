//go:build linux

package api

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// sameRenameDomain positively reports whether a rename from srcPath into
// completedDir cannot be an EXDEV cross-device move: both name entries on the
// same mounted filesystem. A device-number comparison is deliberately NOT
// used — Linux returns EXDEV across different mount points even when the same
// device is mounted at both, so equal st_dev cannot prove a rename domain.
// Anything short of a positive answer stays false, and the caller then
// captures the content digest (a read, never a trust decision).
func sameRenameDomain(srcPath, completedDir string) bool {
	src, err := mountID(srcPath)
	if err != nil {
		return false
	}
	dst, err := mountID(completedDir)
	if err != nil {
		return false
	}
	return src == dst
}

// mountID returns the kernel mount id for path, following any symlink the way
// the engine's own path resolution will.
func mountID(path string) (uint64, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, abs, 0, unix.STATX_MNT_ID, &stx); err != nil {
		return 0, err
	}
	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("statx did not report a mount id")
	}
	return stx.Mnt_id, nil
}
