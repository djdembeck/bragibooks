//go:build windows

package api

import "os"

// openBoundSymlink IS reached on Windows: the Windows symlink branch of
// preserveProducedOutput calls renameNoReplaceRootedBound, whose non-Linux
// implementation (rename_noreplace_rooted_bound_other.go) calls this stub,
// then re-checks the source and the moved entry by TYPE (root.Lstat) and
// renames with the platform's rooted no-replace primitive (finding #38: the
// type re-checks verify the entry's MODE only — a different symlink of the
// same type passes; see the RESIDUAL WINDOW note in the non-Linux bound
// rename). The descriptor pins the link's TARGET so the target inode stays
// alive across the move; it does not identify the link ENTRY.
//
// No O_NONBLOCK here (finding #28 is Linux/Unix only): the descriptor is
// opened through os.Root, and the Windows branch never reaches a FIFO
// target — a Windows "symlink" is a reparse point whose target open goes
// through the root handle's own path.
func openBoundSymlink(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}
