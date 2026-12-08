//go:build linux

package api

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameNoReplaceRootedPlatform performs the rooted no-replace rename on
// Linux: renameat2 with RENAME_NOREPLACE between the two parent directory
// descriptors, so the absence check and the move are ONE atomic step. The
// descriptors are the anchored per-component opens rootedParentFD performs
// for each endpoint (openat + O_NOFOLLOW per component from the root
// descriptor), so a renamed or symlink-swapped ancestor cannot redirect
// either endpoint outside the authorized tree (D21, D38). An occupied
// destination is reported as fs.ErrExist and the caller keeps the recovery
// copy.
func renameNoReplaceRootedPlatform(root *os.Root, srcName, dstName string) error {
	srcDir, srcBase, err := rootedParentFD(root, srcName)
	if err != nil {
		return err
	}
	defer syscall.Close(srcDir)
	dstDir, dstBase, err := rootedParentFD(root, dstName)
	if err != nil {
		return err
	}
	defer syscall.Close(dstDir)
	if err := unix.Renameat2(srcDir, srcBase, dstDir, dstBase, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			return fs.ErrExist
		}
		return err
	}
	return nil
}

// rootedParentFD opens the parent directory of a root-relative name and
// returns its descriptor plus the final component name. The walk is anchored
// per component from the root descriptor (openat + O_NOFOLLOW), so every
// intermediate component is resolved against a verified parent fd: a
// component swapped to an escaping symlink is refused by the walk instead of
// followed outside the authorized tree.
func rootedParentFD(root *os.Root, name string) (int, string, error) {
	name = filepath.ToSlash(name)
	if name == "." {
		f, err := root.Open(".")
		if err != nil {
			return -1, "", err
		}
		return int(f.Fd()), "", nil
	}
	parent := filepath.Dir(name)
	if parent == "." {
		f, err := root.Open(".")
		if err != nil {
			return -1, "", err
		}
		return int(f.Fd()), filepath.Base(name), nil
	}
	rootFD, err := unix.Open(root.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", err
	}
	dirFD := rootFD
	for _, comp := range strings.Split(parent, "/") {
		fd, err := unix.Openat(dirFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			syscall.Close(rootFD)
			return -1, "", err
		}
		if dirFD != rootFD {
			syscall.Close(dirFD)
		}
		dirFD = fd
	}
	syscall.Close(rootFD)
	return dirFD, filepath.Base(name), nil
}
