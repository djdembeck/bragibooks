//go:build !windows

package audio

import (
	"os"
	"syscall"
)

// fileIdentity returns the file's stable identity as two 64-bit words —
// (inode, device) on Unix. The identity is taken from fi, the SAME stat
// result that validated the source as a regular file, so it is bound to that
// file, not to a second pathname lookup a concurrent same-path replacement
// could slip between. The device number is included because an inode is
// unique only within one filesystem. path is unused on Unix; it is in the
// signature so the Unix and Windows callers share one call. ok is false when
// the platform does not expose the identity (the caller skips the
// comparison).
func fileIdentity(path string, fi os.FileInfo) (lo, hi uint64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Ino, uint64(st.Dev), true
}

// targetIdentity stats (following symlinks) the resolved target path and
// returns its (inode, device). The installed link's destination is a regular
// file, so this identifies the file the library will actually read.
func targetIdentity(path string) (lo, hi uint64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	st, okk := fi.Sys().(*syscall.Stat_t)
	if !okk {
		return 0, 0, false
	}
	return st.Ino, uint64(st.Dev), true
}
