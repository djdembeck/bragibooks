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
	defer srcDir.Close()
	dstDir, dstBase, err := rootedParentFD(root, dstName)
	if err != nil {
		return err
	}
	defer dstDir.Close()
	if err := unix.Renameat2(int(srcDir.Fd()), srcBase, int(dstDir.Fd()), dstBase, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			return fs.ErrExist
		}
		return err
	}
	return nil
}

// rootedParentFD opens the parent directory of a root-relative name and
// returns its descriptor plus the final component name. The descriptor is
// owned by the returned *os.File: the caller closes it with Close, so the
// file's finalizer can never close a borrowed integer or a reused descriptor.
// The walk is anchored per component from the ROOT HANDLE's own descriptor
// (openat + O_NOFOLLOW), so the walk never re-opens the root by pathname —
// O_NOFOLLOW guards only the final component, and a pathname reopen would
// let a swapped root ancestor redirect the walk outside the validated tree.
// Every intermediate component is resolved against a verified parent fd: a
// component swapped to an escaping symlink is refused by the walk instead of
// followed outside the authorized tree.
func rootedParentFD(root *os.Root, name string) (*os.File, string, error) {
	name = filepath.ToSlash(name)
	parent := filepath.Dir(name)
	if parent == "." {
		f, err := root.Open(".")
		if err != nil {
			return nil, "", err
		}
		if name == "." {
			return f, "", nil
		}
		return f, filepath.Base(name), nil
	}
	rootFD, err := rootedAnchoredRootFD(root)
	if err != nil {
		return nil, "", err
	}
	// The walk owns the anchored root descriptor: it must be closed after
	// the walk on BOTH success and failure, because only the final parent
	// descriptor is transferred to the returned *os.File (the caller
	// closes that one). Without this, every nested-parent walk leaked the
	// root descriptor on both paths.
	defer syscall.Close(rootFD)
	dirFD := rootFD
	for _, comp := range strings.Split(parent, "/") {
		fd, err := unix.Openat(dirFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if dirFD != rootFD {
				syscall.Close(dirFD)
			}
			return nil, "", err
		}
		if dirFD != rootFD {
			syscall.Close(dirFD)
		}
		dirFD = fd
	}
	return os.NewFile(uintptr(dirFD), root.Name()), filepath.Base(name), nil
}
