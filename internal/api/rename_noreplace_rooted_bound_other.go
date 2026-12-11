//go:build !linux

package api

import (
	"errors"
	"io/fs"
	"os"
)

// renameNoReplaceRootedBound moves the validated symlink srcName into dstName
// on the non-Linux platforms, binding the SOURCE to the validated entry
// (finding #4/#17). The Linux path (rename_noreplace_rooted_bound_linux.go)
// binds the move the same way by RE-VERIFICATION — it checks the source type
// with fstatat and then renames by pathname (renameat2 with RENAME_NOREPLACE;
// the held descriptor pins the link's TARGET, not the symlink entry, and is
// NOT passed to the rename) — but these platforms lack a raw atomic no-replace
// rename primitive that also binds the source to a descriptor (Darwin's
// renameatx_np is a libc symbol, not a raw syscall, and x/sys does not expose
// a source-fd variant), so the move is bound by RE-VERIFICATION (finding #17's
// fallback):
//
//   - the validated descriptor (openBoundSymlink) is held open across the
//     rename, pinning the link's target so the target inode stays alive;
//   - immediately before the rename the source entry is re-checked to STILL be
//     a symlink BY TYPE ONLY (root.Lstat, portable across every non-Linux
//     platform; finding #38: the check compares the entry's MODE, not its
//     identity — a writer that swapped in a DIFFERENT symlink PASSES this
//     type check, the RESIDUAL WINDOW below);
//   - after the rename the moved entry is re-checked to STILL be a symlink BY
//     TYPE ONLY; if it is not, the move is reported as a failure rather than
//     success.
//
// On platforms without an atomic no-replace rename primitive at all
// (renameNoReplaceRootedPlatform refuses), the rename returns an error and the
// move is refused — an unbound move that reports success is the worse failure.
func renameNoReplaceRootedBound(root *os.Root, srcName, dstName string, bound *os.File) error {
	if root == nil {
		panic("renameNoReplaceRootedBound: nil root handle")
	}
	if bound == nil {
		return errors.New("renameNoReplaceRootedBound: nil bound descriptor")
	}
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
	srcInfo, err := root.Lstat(srcName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink == 0 {
		return errors.New("produced output changed before it could be preserved")
	}
	// The rooted no-replace rename moves the entry. On platforms without an
	// atomic no-replace primitive this refuses (the move is refused, not
	// performed unbound).
	if err := renameNoReplaceRooted(root, srcName, dstName); err != nil {
		return err
	}
	// Re-verify after the move: the moved entry at dstName must STILL be a
	// symlink. If it is not, the move is reported as a failure rather than
	// success (finding #17: an unbound move that reports success is the worse
	// failure).
	dstInfo, err := root.Lstat(dstName)
	if err != nil {
		return err
	}
	if dstInfo.Mode()&os.ModeSymlink == 0 {
		return errors.New("produced output changed during the move; refusing to report success")
	}
	return nil
}
