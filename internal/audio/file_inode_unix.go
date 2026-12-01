//go:build !windows

package audio

import (
	"os"
	"syscall"
)

// FileIdentityFor returns the native identity associated with fi.
func FileIdentityFor(path string, fi os.FileInfo) (FileIdentity, bool) {
	id, ok := fileIdentity(path, fi)
	return FileIdentity{Low: id.lo, High: id.hi}, ok
}

// fileID is a file's stable identity: (inode, device) on Unix. The device
// number is included because an inode is unique only within one filesystem.
type fileID struct {
	lo uint64
	hi uint64
}

func persistedFileIdentity(id fileID) FileIdentity {
	return FileIdentity{Low: id.lo, High: id.hi}
}

// equal reports whether two identities name the same file.
func (a fileID) equal(b fileID) bool {
	return a.lo == b.lo && a.hi == b.hi
}

// fileIdentity returns the file's identity from fi — the SAME stat result
// that validated the source as a regular file, so it is bound to that file,
// not to a second pathname lookup a concurrent same-path replacement could
// slip between. path is unused on Unix; it is in the signature so the Unix
// and Windows callers share one call. ok is false when the platform does
// not expose the identity (the caller skips the comparison).
func fileIdentity(path string, fi os.FileInfo) (fileID, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{st.Ino, uint64(st.Dev)}, true
}

// fileIdentityOfHandle returns the identity bound to an open file handle via
// fstat, so it names the same file the handle refers to regardless of any
// concurrent same-path replacement.
func fileIdentityOfHandle(f *os.File) (fileID, bool) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return fileID{}, false
	}
	return fileID{st.Ino, uint64(st.Dev)}, true
}

// targetIdentity stats (following symlinks) the resolved target path and
// returns its identity. The installed link's destination is a regular file,
// so this identifies the file the library will actually read.
func targetIdentity(path string) (fileID, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileID{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{st.Ino, uint64(st.Dev)}, true
}

func ownerIsUntrusted(ownerUID, currentUID uint32) bool {
	return ownerUID != 0 && ownerUID != currentUID
}

func hasUntrustedOwner(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || ownerIsUntrusted(st.Uid, uint32(syscall.Geteuid()))
}
