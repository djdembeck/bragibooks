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
// BEFORE it is used for lifecycle mutations: rawPathByHandle reports the
// file the opened handle bound to (the handle-bound form of a pathname — a
// reparse point swapped after the open cannot repoint it), the configured
// root is symlink-resolved the same way openInsideRoot resolves its
// comparison base, and withinResolvedRoot proves the opened handle stays
// inside that resolved root. A resolution failure or a mismatch refuses the
// open instead of silently binding the mutations to an unvalidated root.
// Fail-closed: every check below is a refusal, not a fallback.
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
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		handle.Close()
		return nil, fmt.Errorf("resolve output root %s: %w", root, err)
	}
	if !withinResolvedRoot(resolvedRoot, finalRaw) {
		handle.Close()
		return nil, fmt.Errorf("opened output root %s escapes the authorized root %s: %s", finalRaw, root, resolvedRoot)
	}
	return handle, nil
}
