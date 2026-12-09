//go:build windows

package api

import (
	"fmt"
	"os"
	"path/filepath"
)

// openLifecycleRoot opens the lifecycle output root. Windows os.Root already
// opens the root handle once and resolves every rooted operation relative to
// that handle, so the plain open is the platform's anchor; the rooted
// rename carries the per-endpoint binding (renameNoReplaceRootedPlatform).
//
// The plain open alone does NOT establish that this is the directory the
// path authorized earlier: os.OpenRoot confines operations to the directory
// it actually opens, but the initial open still resolves the full pathname,
// so a junction swapped into an ancestor of the root between the earlier
// authorization and this open would re-base the handle on a different
// directory (finding 4849278910). The opened root is therefore verified
// BEFORE it is used for lifecycle mutations against a SEPARATE anchor that
// os.OpenRoot did not resolve.
//
// The old check resolved the expected path with EvalSymlinks(root) — the
// SAME mutable pathname os.OpenRoot resolved — so a junction swapped into
// an ancestor of root BEFORE the open made both sides follow the junction and
// agree, passing a root that had been redirected outside the authorized tree.
// The separate anchor is root's PARENT directory, resolved on its own, plus
// root's own base name as the known-good final component: rawPathByHandle
// reports the file the opened handle bound to (the handle-bound form of a
// pathname — a reparse point swapped after the open cannot repoint it), and
// the opened handle must sit inside the resolved parent AND carry root's base
// name. A junction that redirected root to a different directory (different
// name, different volume, or outside the parent tree) is refused. A
// resolution failure or a mismatch refuses the open instead of silently
// binding the mutations to an unvalidated root. Fail-closed: every check
// below is a refusal, not a fallback.
//
// Residual: Windows has no per-component anchor (no openat), so a junction
// redirecting root to a target that mirrors its base name under a redirected
// parent is not caught by a pathname check — the same platform residual
// openIndexChildDir documents. The base-name + parent-containment check is
// the strongest the platform allows without threading a stored resolved
// anchor through every caller.
func openLifecycleRoot(root string) (*os.Root, error) {
	root = filepath.Clean(root)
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
	finalRaw, ok := rawPathByHandle(handleFile)
	if !ok {
		handle.Close()
		return nil, fmt.Errorf("resolve opened output root for containment: %s", root)
	}
	parent := filepath.Dir(root)
	parentResolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		handle.Close()
		return nil, fmt.Errorf("resolve output root parent %s: %w", parent, err)
	}
	if !withinResolvedRoot(parentResolved, filepath.Dir(finalRaw)) || filepath.Base(finalRaw) != filepath.Base(root) {
		handle.Close()
		return nil, fmt.Errorf("opened output root %s escapes the authorized root %s: %s", finalRaw, root, parentResolved)
	}
	return handle, nil
}
