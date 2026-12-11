//go:build linux

package api

import "golang.org/x/sys/unix"

// openLifecycleSearchMode is the access mode for the INTERMEDIATE component
// opens in anchoredWalkFromRootFD (open_root_lifecycle_unix.go). On Linux an
// intermediate directory is opened with O_PATH: a search-only descriptor —
// open() with O_PATH requires only search (x) permission on the ancestor
// (no read), the walk never fstats or enumerates through it (only the final
// component is opened O_RDONLY and verified), and O_PATH refuses a symlink
// at this level together with the walk's O_NOFOLLOW. A service account that
// legitimately holds a search-only parent of the output root can still reach
// it (finding 4849278873). O_PATH is a Linux-only flag; the non-Linux Unix
// targets use unix.O_EXEC (open_root_lifecycle_exec_unix.go) and the
// remaining targets fall back to the open() default (
// open_root_lifecycle_exec_other_unix.go).
const openLifecycleSearchMode = unix.O_PATH
