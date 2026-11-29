//go:build !windows

package audio

import (
	"os"
	"syscall"
)

// inodeOf returns the inode number of the file at path (via Lstat, so a
// symlink's own inode is reported). ok is false when the file cannot be
// stat'd or the platform does not expose an inode; the caller treats that
// as "identity unknown" and skips the inode comparison.
func inodeOf(path string) (ino uint64, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, false
	}
	st, okk := fi.Sys().(*syscall.Stat_t)
	if !okk {
		return 0, false
	}
	return st.Ino, true
}
