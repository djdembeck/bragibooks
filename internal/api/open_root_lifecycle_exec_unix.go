//go:build !windows && !linux && (darwin || freebsd || solaris || illumos || aix)

package api

import "golang.org/x/sys/unix"

// openLifecycleSearchMode is the access mode for the INTERMEDIATE component
// opens in anchoredWalkFromRootFD (open_root_lifecycle_unix.go): the
// execute-only flag, so traversing an ancestor of the output root needs only
// search (x) permission, not read (r). x/sys/unix defines O_EXEC on exactly
// these non-Linux Unix targets; Linux and the remaining Unix targets define
// their own mode in the sibling files. The FINAL component keeps O_RDONLY
// (the directory the lifecycle handle binds to).
const openLifecycleSearchMode = unix.O_EXEC
