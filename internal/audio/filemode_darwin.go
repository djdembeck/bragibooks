//go:build darwin

package audio

import (
	"os"

	"golang.org/x/sys/unix"
)

func linkFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string) error {
	return unix.Linkat(int(sourceDir.Fd()), sourceName, int(destDir.Fd()), destName, 0)
}

func renameFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string, noReplace bool) error {
	flags := uint32(0)
	if noReplace {
		flags = unix.RENAME_EXCL
	}
	return unix.RenameatxNp(int(sourceDir.Fd()), sourceName, int(destDir.Fd()), destName, flags)
}

func trustedSymlinkTarget(sourcePath string, expected fileID) bool {
	return trustedDarwinSymlinkTarget(sourcePath, expected)
}
