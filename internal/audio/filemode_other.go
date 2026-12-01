//go:build !linux && !darwin && !windows

package audio

import (
	"errors"
	"os"
)

func fileIdentitySupported() bool {
	return false
}

// linkSupportUnavailable is false on platforms without rooted hard-link
// support; the move never reaches a copy there.
func linkSupportUnavailable(error) bool {
	return false
}

func openStagingDirectoryAt(dir *os.File, name string) (*os.File, error) {
	return openDirectoryAt(dir, name)
}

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

func openReadFileAt(dir *os.File, name string) (*os.File, error) {
	return nil, errors.New("rooted file reads are unavailable on this platform")
}

func createFileAt(dir *os.File, name string) (*os.File, error) {
	return nil, errors.New("rooted file creation is unavailable on this platform")
}

func removeDirectoryAt(dir *os.File, name string, expected *os.File) error {
	return errors.New("rooted directory removal is unavailable on this platform")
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

// stagingDirectoryTrusted is false on platforms without rooted directory
// handles; non-copy finalization never reaches a staging directory there.
func stagingDirectoryTrusted(*os.File) bool {
	return false
}
