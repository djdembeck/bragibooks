package api

import (
	"os"
)

// renameNoReplaceRooted moves srcName to dstName (root-relative names)
// through the opened root handle with an atomic no-replace rename. It is the
// rooted form of renameNoReplace the lifecycle paths use (D21, D38): the
// operation stays bound to the authorized tree, so a renamed or
// symlink-swapped ancestor cannot redirect either endpoint outside the tree,
// and the kernel refuses an occupied destination instead of the fallback
// overwriting it.
func renameNoReplaceRooted(root *os.Root, srcName, dstName string) error {
	if root == nil {
		panic("renameNoReplaceRooted: nil root handle")
	}
	return renameNoReplaceRootedPlatform(root, srcName, dstName)
}
