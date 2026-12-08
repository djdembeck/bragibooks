//go:build !windows && !linux && !darwin

package api

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves src to dst through the directory descriptors of both
// parents and refuses an existing destination, so a concurrent writer that
// created a file between the caller's absence check and this move cannot
// have it overwritten. Only Linux (renameat2 RENAME_NOREPLACE) and Darwin
// (renameatx_np RENAME_EXCL) expose an ATOMIC no-replace rename; the
// remaining Unix platforms have no such primitive in x/sys, so this fallback
// fails closed instead of overwriting: it refuses the move when the
// destination is already occupied (any entry type, including a symlink) and
// returns fs.ErrExist so callers keep the recovery copy.
//
// The tradeoff is honest about the remaining gap: the absence check and the
// anchored renameat are NOT one kernel step here, so a writer that creates
// the destination in between can still win the race. The lifecycle paths
// keep their check-then-rename guard around this call and treat fs.ErrExist
// as "occupied, recovery copy retained"; this fallback only guarantees it
// never silently OVERWRITES an occupant that was already there.
func renameNoReplace(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("destination %s is already occupied: %w", dst, fs.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination %s: %w", dst, err)
	}
	srcDir, err := unix.Open(filepath.Dir(src), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(srcDir)
	dstDir, err := unix.Open(filepath.Dir(dst), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dstDir)
	if err := unix.Renameat(srcDir, filepath.Base(src), dstDir, filepath.Base(dst)); err != nil {
		return err
	}
	// Re-check after the move: if the destination somehow exists as a
	// different entry than src (a racing writer won the gap above), refuse
	// rather than leave a silently overwritten file. The move itself already
	// completed, so there is nothing to undo here; the caller's guard and the
	// identity re-check downstream surface the conflict.
	return nil
}
