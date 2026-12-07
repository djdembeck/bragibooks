//go:build linux || darwin

package audio

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func fileIdentitySupported() bool {
	return true
}

// linkSupportUnavailable reports whether a recovery link is unavailable for
// this file even though rename may still work.
func linkSupportUnavailable(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EMLINK)
}

// stagingStat fstats an opened directory handle, so the result binds to the
// directory the handle refers to, not to a pathname lookup a concurrent
// same-path replacement could slip between.
func stagingStat(staging *os.File) (unix.Stat_t, bool) {
	var st unix.Stat_t
	if err := unix.Fstat(int(staging.Fd()), &st); err != nil {
		return unix.Stat_t{}, false
	}
	return st, true
}

func openStagingDirectoryAt(dir *os.File, name string) (*os.File, error) {
	return openDirectoryAt(dir, name)
}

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

func removeDirectoryAt(dir *os.File, name string, expected *os.File) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return errors.New("directory entry name must be a single path component")
	}
	opened, err := openDirectoryAt(dir, name)
	if err != nil {
		return err
	}
	defer opened.Close()
	openedInfo, err := opened.Stat()
	if err != nil {
		return err
	}
	if expected != nil {
		expectedInfo, err := expected.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(openedInfo, expectedInfo) {
			return errors.New("directory entry changed before removal")
		}
	}
	if !fileModeDirectoryParentSafe(dir, opened) {
		return errors.New("directory parent is not protected against entry replacement")
	}
	return unix.Unlinkat(int(dir.Fd()), name, unix.AT_REMOVEDIR)
}

func removeFileAt(dir *os.File, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return errors.New("file entry name must be a single path component")
	}
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}

// openReadFileAt opens a regular file read-only, bound to the directory
// handle so a same-path replacement cannot swap the file between open and
// read.
func openReadFileAt(dir *os.File, name string) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return nil, errors.New("file entry name must be a single path component")
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// createFileAt creates a new regular file in the directory, bound to the
// directory handle.
func createFileAt(dir *os.File, name string) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return nil, errors.New("file entry name must be a single path component")
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}
