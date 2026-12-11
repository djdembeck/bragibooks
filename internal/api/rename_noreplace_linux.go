//go:build linux

package api

import (
	"golang.org/x/sys/unix"
)

// renameNoReplace moves src to dst and refuses an existing destination, so a
// concurrent writer that created a file between the caller's absence check
// and this move cannot have it overwritten. renameat2 with RENAME_NOREPLACE
// performs the absence check and the move as ONE atomic step. The lifecycle
// recovery/restore paths rely on this instead of the check-then-rename race
// plain os.Rename has. An existing destination is reported as fs.ErrExist;
// the caller keeps the recovery copy.
func renameNoReplace(src, dst string) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}
