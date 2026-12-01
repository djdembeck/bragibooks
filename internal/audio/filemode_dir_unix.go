//go:build linux || darwin

package audio

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func openDirectoryAt(dir *os.File, name string) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return nil, errors.New("directory entry name must be a single path component")
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func removeFileAt(dir *os.File, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return errors.New("file entry name must be a single path component")
	}
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}
