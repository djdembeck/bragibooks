//go:build !windows && !linux

package api

import (
	"os"

	"golang.org/x/sys/unix"
)

// openBoundSymlink opens the symlink at rel through the verified root
// descriptor, returning a descriptor that pins the validated link's TARGET
// (finding #4/#18). The descriptor is the source-bound anchor the caller holds
// open across the recovery rename.
//
// The mechanism (verified empirically on Linux with a throwaway program, and
// the same openat primitive the other Unix platforms expose): openat WITHOUT
// O_NOFOLLOW resolves the link and returns a descriptor for its target.
// O_NOFOLLOW is the WRONG primitive here — it makes the open fail with ELOOP
// on a symlink (the link itself is the reparse point), so the descriptor could
// never be obtained and the finding #4/#5 symlink fixes were non-functional on
// every Unix platform. openat2 with RESOLVE_NO_SYMLINKS is ALSO wrong: it
// refuses the final component with ELOOP too. There is NO primitive that
// returns a descriptor for the symlink ENTRY itself — every open resolves the
// link to its target.
//
// Because no link-entry descriptor exists, the move is bound by RE-
// VERIFICATION (finding #17's fallback): the caller Lstat-verifies the entry
// against the published identity, and renameNoReplaceRootedBound re-checks the
// source is still a symlink immediately before the rename. This descriptor
// pins the link's target so the target inode stays alive across the move.
func openBoundSymlink(root *os.Root, rel string) (*os.File, error) {
	// Obtain the root's directory descriptor through the handle (os.Root has
	// no public fd accessor): root.Open(".") resolves the directory the handle
	// refers to, and its fd is the anchor for the openat below.
	rootFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer rootFile.Close()
	// Open the link WITHOUT O_NOFOLLOW: O_NOFOLLOW fails with ELOOP on a
	// symlink. Plain openat resolves the link and returns a descriptor for its
	// target, so the open succeeds on the primary use case (a validated
	// produced-output symlink, whose target applyFileMode verified resolves).
	// O_NONBLOCK keeps a FIFO target from stalling the open (finding #28): the
	// descriptor is NEVER READ — it is held only to pin the target inode across
	// the move — so a target that was swapped to a FIFO with no writer (or a
	// symlink replaced during recovery) must not block the preservation path.
	// For the primary case (a regular-file target) O_NONBLOCK changes nothing:
	// the open succeeds immediately and the descriptor is never read.
	fd, err := unix.Openat(int(rootFile.Fd()), rel, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}
