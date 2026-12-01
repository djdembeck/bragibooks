//go:build !linux && !darwin && !windows

package audio

import (
	"errors"
	"os"
)

func linkFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string) error {
	return errors.New("rooted cross-directory hard links are unavailable on this platform")
}

func renameFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string, noReplace bool) error {
	return errors.New("rooted cross-directory moves are unavailable on this platform")
}

func trustedSymlinkTarget(string, fileID) bool {
	return false
}
