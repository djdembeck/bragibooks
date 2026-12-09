//go:build !windows && !linux && !darwin

package api

import (
	"errors"
	"fmt"
	"io/fs"
)

// errNoAtomicNoReplaceRename is the explicit unsupported error renameNoReplace
// returns on platforms without an atomic no-replace rename primitive (D23).
var errNoAtomicNoReplaceRename = errors.New("no atomic no-replace rename is available on this platform")

// renameNoReplace refuses on platforms without an atomic no-replace rename
// primitive (D23). Only Linux (renameat2 RENAME_NOREPLACE), Darwin
// (renameatx_np RENAME_EXCL), and Windows (MoveFileEx without
// MOVEFILE_REPLACE_EXISTING) can refuse an existing destination as ONE
// kernel step. A check-then-rename fallback here cannot: the absence check
// and the move are NOT one step, so a concurrent writer that creates the
// destination in between can still be overwritten, and the advertised
// post-move re-check cannot undo a completed move. The operation therefore
// fails closed BEFORE mutating either path, returning an explicit unsupported
// error so the recovery copy stays intact. Callers treat this as a genuine
// restore/preserve failure and report it.
func renameNoReplace(src, dst string) error {
	return fmt.Errorf("%w: %s remains untouched", errNoAtomicNoReplaceRename, src)
}

var _ = fs.ErrExist
