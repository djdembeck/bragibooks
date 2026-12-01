//go:build linux

package audio

import (
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func linkFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string) error {
	return unix.Linkat(int(sourceDir.Fd()), sourceName, int(destDir.Fd()), destName, 0)
}

func renameFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string, noReplace bool) error {
	flags := uint(0)
	if noReplace {
		flags = unix.RENAME_NOREPLACE
	}
	return unix.Renameat2(int(sourceDir.Fd()), sourceName, int(destDir.Fd()), destName, flags)
}

// trustedSymlinkTarget allows links only when less-trusted users cannot
// replace a path component after publication. Sticky directories are safe
// only when the path entry below them belongs to this process's user.
func trustedSymlinkTarget(sourcePath string, expected fileID) bool {
	canonical, err := filepath.EvalSymlinks(sourcePath)
	if err != nil {
		return false
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || hasUntrustedOwner(info) {
		return false
	}
	id, ok := fileIdentity(canonical, info)
	if !ok || !id.equal(expected) {
		return false
	}
	child := canonical
	for dir := filepath.Dir(child); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		mode := info.Mode()
		if hasUntrustedOwner(info) {
			return false
		}
		if mode.Perm()&0o022 != 0 {
			if mode&os.ModeSticky == 0 {
				return false
			}
			childInfo, err := os.Stat(child)
			if err != nil || !ownedByCurrentUser(childInfo) {
				return false
			}
		}
		if dir == filepath.Dir(dir) {
			return true
		}
		child = dir
	}
}

func ownedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(unix.Geteuid())
}

// stagingDirectoryTrusted proves an OPENED staging directory is private
// enough to receive regular files: it must be owned by a trusted principal
// (this user or root) with no group- or other-write bits. The check is bound
// to the opened handle (fstat), so it verifies the same directory every
// later staging operation uses; the parent's own group-writable mode is
// irrelevant, because the staging entry's name cannot be replaced by a
// writer the parent grants without a sticky-bit/ownership violation.
func stagingDirectoryTrusted(staging *os.File) bool {
	st, ok := stagingStat(staging)
	if !ok {
		return false
	}
	if st.Uid != uint32(unix.Geteuid()) && st.Uid != 0 {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Mode&0o022 == 0
}

func fileModeDirectoryParentSafe(parent, target *os.File) bool {
	parentInfo, err := parent.Stat()
	if err != nil {
		return false
	}
	targetInfo, err := target.Stat()
	if err != nil {
		return false
	}
	parentStat, parentOK := parentInfo.Sys().(*syscall.Stat_t)
	targetStat, targetOK := targetInfo.Sys().(*syscall.Stat_t)
	if !parentOK || !targetOK || ownerIsUntrusted(parentStat.Uid, uint32(unix.Geteuid())) {
		return false
	}
	mode := parentInfo.Mode()
	if mode.Perm()&0o022 != 0 && (mode&os.ModeSticky == 0 || targetStat.Uid != uint32(unix.Geteuid())) {
		return false
	}
	return true
}
