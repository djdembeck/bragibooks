//go:build !windows && !linux && !(darwin || freebsd || solaris || illumos || aix)

package api

// openLifecycleSearchMode is the access mode for the INTERMEDIATE component
// opens in anchoredWalkFromRootFD (open_root_lifecycle_unix.go). This
// platform has no distinct execute-only open flag in x/sys/unix (O_EXEC is
// undefined here), so the mode is the open() default — O_RDONLY (0): an
// intermediate ancestor RESIDUALLY needs read (r) as well as search (x)
// permission, and no flag combination does better. See openRootSearchMode in
// open_root_exec_other_unix.go for the same fallback the scan-root walk uses.
const openLifecycleSearchMode = 0
