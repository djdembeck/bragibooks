//go:build !windows

package api

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// openLifecycleRoot opens the lifecycle output root ANCHORED to the
// directory the path names at open time: every component is resolved with
// openat + O_NOFOLLOW from the filesystem root, so a writer that swaps a
// writable ancestor of root to an escaping symlink between the open and the
// rooted operations cannot re-base the handle on a different directory.
// This is the finding-4848470654 binding: the restore and relocation
// mutations must run through the validated root, not a pathname the kernel
// re-resolves at mutation time.
//
// The anchored descriptor is verified to be the SAME directory the plain
// os.OpenRoot handle refers to (fstat dev/ino comparison, the same identity
// check rootedAnchoredRootFD runs) before it is returned, so a retargeted
// root is refused instead of silently bound. On a mismatch the anchored
// walk and the pathname handle are both closed and the open refuses.
func openLifecycleRoot(root string) (*os.Root, error) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("output root %q is not absolute", root)
	}
	if root == string(filepath.Separator) {
		return os.OpenRoot(root)
	}
	dirFD, err := anchoredWalkFromRootFD(root)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(dirFD)
	handle, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	handleFile, err := handle.Open(".")
	if err != nil {
		handle.Close()
		return nil, err
	}
	defer handleFile.Close()
	handleInfo, err := handleFile.Stat()
	if err != nil {
		handle.Close()
		return nil, err
	}
	sysStat, ok := handleInfo.Sys().(*syscall.Stat_t)
	if !ok {
		handle.Close()
		return nil, syscall.EINVAL
	}
	var anchored unix.Stat_t
	if err := unix.Fstat(dirFD, &anchored); err != nil {
		handle.Close()
		return nil, err
	}
	if anchored.Dev != sysStat.Dev || anchored.Ino != sysStat.Ino {
		handle.Close()
		return nil, fmt.Errorf("output root %s no longer resolves to the directory the anchored open bound to", root)
	}
	return handle, nil
}

// anchoredWalkFromRootFD walks every component of an absolute root path from
// the filesystem root with openat + O_NOFOLLOW and returns the descriptor of
// the final directory component. O_NOFOLLOW refuses a symlink at ANY level,
// so the walk anchors to the real directory the path names, never to a
// swapped ancestor. The caller owns the descriptor and closes it.
//
// Every INTERMEDIATE component is opened with the search-only access mode
// (openLifecycleSearchMode): traversing an ancestor needs only search (x)
// permission, not read (r), so a service account that legitimately holds a
// search-only parent of the output root can still reach it (finding
// 4849278873). The FINAL component keeps O_RDONLY: it is the directory the
// handle binds to and the lifecycle operations enumerate and mutate it.
func anchoredWalkFromRootFD(root string) (int, error) {
	components := strings.Split(strings.TrimPrefix(filepath.Clean(root), string(filepath.Separator)), string(filepath.Separator))
	dirFD, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for i, comp := range components {
		final := i == len(components)-1
		access := openLifecycleSearchMode
		if final {
			access = unix.O_RDONLY
		}
		next, err := unix.Openat(dirFD, comp, access|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			syscall.Close(dirFD)
			return -1, err
		}
		syscall.Close(dirFD)
		dirFD = next
	}
	return dirFD, nil
}
