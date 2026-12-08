//go:build windows

package api

import "os"

// openLifecycleRoot opens the lifecycle output root. Windows os.Root already
// opens the root handle once and resolves every rooted operation relative to
// that handle, so the plain open is the platform's anchor; the rooted
// rename carries the per-endpoint binding (renameNoReplaceRootedPlatform).
func openLifecycleRoot(root string) (*os.Root, error) {
	return os.OpenRoot(root)
}
