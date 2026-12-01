//go:build linux

package api

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// sameRenameDomain positively reports whether a rename from srcPath into
// completedDir cannot be an EXDEV cross-device move: both name entries on the
// same mounted filesystem of a type whose rename domain is the mount itself.
//
// A device-number comparison is deliberately NOT used — Linux returns EXDEV
// across different mount points even when the same device is mounted at both,
// so equal st_dev cannot prove a rename domain. Equal statx mount IDs alone
// are not enough either: Btrfs subvolumes accessed through one mount reject
// cross-subvolume renames with EXDEV while sharing a mount ID.
//
// A rename domain is positive only when the mount IDs match AND both paths'
// filesystem type is a proven same-domain type (see isSameDomainFS). Any
// shortcoming in the probes leaves the answer false, and the caller then
// captures the content digest (a read, never a trust decision).
func sameRenameDomain(srcPath, completedDir string) bool {
	srcID, srcType, ok := mountDomain(srcPath)
	if !ok {
		return false
	}
	dstID, dstType, ok := mountDomain(completedDir)
	if !ok {
		return false
	}
	return provesSameRenameDomain(srcID, dstID, srcType, dstType)
}

// provesSameRenameDomain applies the positive classification to two probe
// results. Kept pure so the decision is testable without real mounts.
func provesSameRenameDomain(srcID, dstID uint64, srcType, dstType int64) bool {
	if srcID != dstID {
		return false
	}
	return isSameDomainFS(srcType) && isSameDomainFS(dstType)
}

// mountDomain returns the kernel mount id and filesystem type for path,
// following any symlink the way the engine's own path resolution will.
func mountDomain(path string) (id uint64, fsType int64, ok bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, 0, false
	}
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, abs, 0, unix.STATX_MNT_ID, &stx); err != nil {
		return 0, 0, false
	}
	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, 0, false
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(abs, &fs); err != nil {
		return 0, 0, false
	}
	return stx.Mnt_id, int64(fs.Type), true
}

func isSameDomainFS(fsType int64) bool {
	// Btrfs subvolumes and disk filesystem directory policies can block
	// renames within one mount. Only tmpfs gives us a simple positive case.
	return fsType == unix.TMPFS_MAGIC
}
