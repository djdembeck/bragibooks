//go:build !windows

package audio

import (
	"os"
	"syscall"
)

// fileIdentity returns the inode of the file described by fi — the SAME
// stat result that validated the source as a regular file, so the captured
// identity is bound to that file, not to a second pathname lookup that a
// concurrent same-path replacement could slip between. path is unused on
// Unix (the inode is in the stat result); it is in the signature so the
// Unix and Windows callers share one call. ok is false when the platform
// does not expose an inode (the caller skips the identity check).
func fileIdentity(path string, fi os.FileInfo) (ino uint64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Ino, true
}

// targetInodeOf stats (following symlinks) the resolved target path and
// returns its inode. The installed link's destination is a regular file, so
// this identifies the file the library will actually read.
func targetInodeOf(path string) (ino uint64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, okk := fi.Sys().(*syscall.Stat_t)
	if !okk {
		return 0, false
	}
	return st.Ino, true
}
