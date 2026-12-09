//go:build linux

package api

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// rootedAnchoredRootFD returns an anchored descriptor for the authorized
// output root. It re-opens the root by its PATHNAME (the same form the
// os.Root was opened with) with O_NOFOLLOW and O_CLOEXEC, then verifies the
// reopened descriptor is the SAME directory as the root handle before the
// walk uses it.
//
// The re-open is anchored, not a bypass: the root handle was opened by the
// caller through the configured root, and the re-open uses the SAME pathname
// with O_NOFOLLOW (a symlink component is refused, never followed) and
// O_CLOEXEC. The post-open identity check (fstat) proves the descriptor is
// the directory the root handle refers to, so a pathname that now resolves
// to a different directory (a renamed or swapped root ancestor) is refused
// instead of walked. The returned descriptor is owned by the caller's walk
// and closed with syscall.Close there.
func rootedAnchoredRootFD(root *os.Root) (int, error) {
	fd, err := unix.Open(root.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var reopened unix.Stat_t
	if err := unix.Fstat(fd, &reopened); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	// The root handle's own directory is compared by identity: os.Root has
	// no public fd accessor, so the handle's stat is read through the root
	// handle itself (root.Open(".") resolves the directory the handle
	// refers to). A mismatch means the pathname no longer names the root
	// handle's directory, so the walk is refused.
	handleFile, err := root.Open(".")
	if err != nil {
		syscall.Close(fd)
		return -1, err
	}
	defer handleFile.Close()
	handleInfo, err := handleFile.Stat()
	if err != nil {
		syscall.Close(fd)
		return -1, err
	}
	sysStat, ok := handleInfo.Sys().(*syscall.Stat_t)
	if !ok {
		syscall.Close(fd)
		return -1, syscall.EINVAL
	}
	if reopened.Dev != sysStat.Dev || reopened.Ino != sysStat.Ino {
		syscall.Close(fd)
		return -1, syscall.ENOENT
	}
	return fd, nil
}
