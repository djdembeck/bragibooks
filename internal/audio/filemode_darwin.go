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

// stagingDirectoryTrusted proves an OPENED staging directory is private
// enough to receive regular files: trusted owner, no group- or other-write
// POSIX bits, and no ACL entry granting an untrusted principal mutation
// rights. The check is bound to the opened handle (fstat and ACL read on
// the fd), so it verifies the same directory every later staging operation
// uses; the parent's own group-writable mode is irrelevant.
func stagingDirectoryTrusted(staging *os.File) bool {
	st, ok := stagingStat(staging)
	if !ok {
		return false
	}
	if st.Uid != uint32(unix.Geteuid()) && st.Uid != 0 {
		return false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o022 != 0 {
		return false
	}
	api, ok := darwinACLAPIs()
	if !ok {
		return false
	}
	var userUUID, rootUUID [16]byte
	if api.mbrUIDToUUID(uint32(unix.Geteuid()), &userUUID) != 0 || api.mbrUIDToUUID(0, &rootUUID) != 0 {
		return false
	}
	cache := make(map[darwinVolumeACLKey]darwinVolumeACLState)
	trusted, _ := darwinNodeACLTrustCheck(int(staging.Fd()), api, userUUID, rootUUID, cache)
	return trusted
}
