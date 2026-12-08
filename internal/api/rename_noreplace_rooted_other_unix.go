//go:build !windows && !linux && !darwin

package api

import (
	"errors"
	"io/fs"
	"os"
)

// renameNoReplaceRootedPlatform refuses on platforms without an atomic
// no-replace rename primitive: the rooted no-replace guarantee the lifecycle
// paths rely on cannot be provided by a check-then-rename fallback here, so
// the operation fails closed and the recovery copy stays intact (D23).
func renameNoReplaceRootedPlatform(root *os.Root, srcName, dstName string) error {
	return errors.New("no atomic no-replace rename is available on this platform: " + fs.ErrExist.Error() + "; recovery copy remains in place")
}
