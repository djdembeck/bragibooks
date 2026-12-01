//go:build !linux && !darwin && !windows

package audio

import (
	"errors"
	"os"
)

func openDirectoryAt(dir *os.File, name string) (*os.File, error) {
	return nil, errors.New("rooted directory handles are unavailable on this platform")
}

func fileIdentityAt(dir *os.File, name string) (fileID, bool) {
	return fileID{}, false
}

func targetIdentityAt(dir *os.File, name string) (fileID, bool) {
	return fileID{}, false
}

func removeFileAt(dir *os.File, name string) error {
	return errors.New("rooted file removal is unavailable on this platform")
}

func linkFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string) error {
	return errors.New("rooted cross-directory hard links are unavailable on this platform")
}

func renameFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string, noReplace bool) error {
	return errors.New("rooted cross-directory moves are unavailable on this platform")
}

func trustedSymlinkTarget(string, fileID) bool {
	return false
}
