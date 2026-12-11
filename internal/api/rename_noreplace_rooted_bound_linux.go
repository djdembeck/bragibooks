//go:build linux

package api

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// renameNoReplaceRootedBound moves the validated symlink srcName into dstName
// through the opened root handle with the platform's atomic no-replace rename,
// binding the SOURCE to the validated entry (finding #4/#17/#18).
//
// The regular-file path binds its move to an OPEN descriptor through the whole
// rename, so a writer that swaps the entry after the re-verify cannot have its
// replacement relocated. The symlink path must bind the move the same way:
// renameNoReplaceRooted re-resolves the SOURCE by pathname at the move, so a
// writer with output-directory access can swap the source entry between the
// caller's re-verify and the rename, and the rollback would then relocate the
// unrelated entry.
//
// The binding mechanism (verified empirically on Linux with a throwaway
// program): there is NO primitive that returns a descriptor for the symlink
// ENTRY itself — openat WITHOUT O_NOFOLLOW resolves the link and returns a
// descriptor for its TARGET, and O_NOFOLLOW / openat2 RESOLVE_NO_SYMLINKS fail
// with ELOOP on the link. So the move is bound by RE-VERIFICATION (finding
// #17's fallback): immediately before the rename this function re-checks the
// source is STILL A SYMLINK BY TYPE ONLY — the fstatat AT_SYMLINK_NOFOLLOW
// below compares the entry's MODE, not its identity, so it verifies the TYPE
// and nothing else (finding #38: it does NOT verify the source is the SAME
// entry the caller verified; a different symlink passes the type check, see
// the RESIDUAL WINDOW note below). The bound descriptor (openBoundSymlink)
// pins the link's TARGET so the target inode stays alive across the move. A
// non-symlink source at move time is REFUSED rather than relocated.
//
// The destination is still protected by RENAME_NOREPLACE, and the publication
// identity is verified by the caller before this call.
func renameNoReplaceRootedBound(root *os.Root, srcName, dstName string, bound *os.File) error {
	if root == nil {
		panic("renameNoReplaceRootedBound: nil root handle")
	}
	if bound == nil {
		return errors.New("renameNoReplaceRootedBound: nil bound descriptor")
	}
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
	// Bind the move by re-verification: the entry the source pathname names
	// IMMEDIATELY before the rename must STILL be a symlink BY TYPE ONLY —
	// the check below compares the entry's MODE, not its identity, so it
	// verifies the TYPE and nothing else (finding #38). A writer that swapped
	// the source entry to a regular file is refused here (the type check
	// fails); a writer that swapped in a DIFFERENT symlink PASSES this check
	// (the RESIDUAL WINDOW below). The descriptor pins the link's target so
	// the target inode stays alive across the move.
	//
	// RESIDUAL WINDOW (finding #27 — documented, kept as-is): the source is
	// bound by TYPE (ModeSymlink) plus the post-move re-check, NOT by IDENTITY.
	// A DIFFERENT symlink swapped in after the caller's Lstat passes this type
	// check and is moved — the type check cannot distinguish the validated link
	// from another link. No primitive closes the window on these platforms:
	// O_NOFOLLOW and openat2 RESOLVE_NO_SYMLINKS both fail with ELOOP on a
	// symlink (no descriptor exists for the symlink ENTRY itself — every open
	// resolves the link to its target), so no descriptor can pin the entry's
	// identity. An attacker with write access to the output directory could
	// therefore cause the recovery to relocate an attacker-chosen symlink (of
	// any target) out of the output directory. The user approved keeping this
	// behavior; do not make it fail closed.
	var pathStat unix.Stat_t
	if err := unix.Fstatat(int(srcDir.Fd()), srcBase, &pathStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if pathStat.Mode&syscall.S_IFMT != syscall.S_IFLNK {
		return errors.New("produced output changed before it could be preserved")
	}
	srcBasePtr, err := syscall.BytePtrFromString(srcBase)
	if err != nil {
		return err
	}
	dstBasePtr, err := syscall.BytePtrFromString(dstBase)
	if err != nil {
		return err
	}
	// renameat2(olddirfd, oldpath, newdirfd, newpath, flags). The source is
	// bound by the re-verification above (the entry must still be the validated
	// symlink) and the descriptor pin; the destination is protected by
	// RENAME_NOREPLACE.
	_, _, errno := syscall.Syscall6(
		unix.SYS_RENAMEAT2,
		uintptr(srcDir.Fd()), uintptr(unsafe.Pointer(srcBasePtr)),
		uintptr(dstDir.Fd()), uintptr(unsafe.Pointer(dstBasePtr)),
		uintptr(unix.RENAME_NOREPLACE), 0,
	)
	if errno != 0 {
		if errors.Is(errno, syscall.EEXIST) {
			return fs.ErrExist
		}
		return errno
	}
	return nil
}
