//go:build linux || darwin

package audio

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func fileIdentityAt(dir *os.File, name string) (fileID, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fileID{}, false
	}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileID{}, false
	}
	return fileID{lo: stat.Ino, hi: uint64(stat.Dev)}, true
}

func targetIdentityAt(dir *os.File, name string) (fileID, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fileID{}, false
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fileID{}, false
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fileID{}, false
	}
	return fileID{lo: stat.Ino, hi: uint64(stat.Dev)}, true
}
