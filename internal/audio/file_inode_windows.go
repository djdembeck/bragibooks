//go:build windows

package audio

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// FileIdentityFor returns the native identity associated with fi.
func FileIdentityFor(path string, fi os.FileInfo) (FileIdentity, bool) {
	id, ok := fileIdentity(path, fi)
	return FileIdentity{Low: id.lo, High: id.hi, Volume: id.volume}, ok
}

// fileID is a file's stable identity: the 128-bit FILE_ID plus the volume
// serial it is unique on (a FILE_ID is unique per volume, so the volume
// serial must be compared too — the Windows analog of the Unix device
// number).
type fileID struct {
	lo     uint64
	hi     uint64
	volume int64
}

func persistedFileIdentity(id fileID) FileIdentity {
	return FileIdentity{Low: id.lo, High: id.hi, Volume: id.volume}
}

// equal reports whether two identities name the same file on the same
// volume.
func (a fileID) equal(b fileID) bool {
	return a.lo == b.lo && a.hi == b.hi && a.volume == b.volume
}

// Windows file identity: the 128-bit FILE_ID is not in the basic
// Win32FileAttributeData that os.Stat/os.Lstat populate, so fileIdentity
// opens the path read-only and queries it with GetFileInformationByHandleEx.
// The ID is stable for the life of a file and unique per volume, so a
// same-path replacement (a new file) gets a different ID — the guard works
// on Windows, not just Unix.
//
// The identity handle is a raw CreateFile, NOT os.Open, for two reasons:
//   - CreateFile uses FILE_SHARE_READ ONLY, matching the behavior this
//     guard relied on: a source that another process has open for WRITING
//     yields a sharing violation, so the identity lookup fails and symlink
//     mode keeps the processed copy instead of linking to a file being
//     modified. os.Open shares for write too and would let an active writer
//     through.
//   - the source is opened no-follow (FILE_FLAG_OPEN_REPARSE_POINT), so a
//     same-path symlink swapped in after the caller's os.Lstat is recorded
//     by its own ID, not the target's — and the post-install check then
//     fails, keeping the processed copy.
//
// The regular-file validation is bound to the identity handle: the SAME
// handle that yields the ID is checked (via FileStandardInfo) to confirm it
// is not a directory, so the identity is not recorded from a separate
// path-following lookup that a concurrent replacement could slip between.
//
// The identity check is BEST-EFFORT HARDENING: it guards against a same-path
// replacement between capture and the post-install check, but it resolves the
// path by name rather than anchoring it to a directory handle (the structural
// close is deferred). A long path with a trailing dot or space may fail
// identification because the \\?\ prefix disables Win32 normalization; the
// failure mode is benign in both directions — symlink mode keeps the
// processed copy, never drops it. The no-data-loss invariant (a recoverable
// backup hardlink) holds regardless.

var getFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

// fileIDInfo mirrors the native FILE_ID_INFO (winbase.h): a 64-bit volume
// serial followed by a 128-bit FILE_ID_128 { Id, IdHi }.
type fileIDInfo struct {
	VolumeSerialNumber int64
	Id                 uint64
	IdHi               uint64
}

// fileStandardInfo mirrors the native FILE_STANDARD_INFO; only Directory is
// read.
type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  byte
	Directory      byte
}

// toLongPath adds the \\?\ extended-length prefix to a path only when it is
// at or beyond MAX_PATH, so a raw CreateFile call is not subject to MAX_PATH
// (matching Go's own extended-length path handling). Short paths are returned
// unchanged so ordinary Win32 normalization still applies — prefixing a short
// path would make the raw open resolve a different name than os.Stat. Paths
// already in the \\?\ or \\.\ namespace are returned unchanged.
func toLongPath(p string) string {
	p = strings.ReplaceAll(p, "/", "\\")
	switch {
	case strings.HasPrefix(p, `\\?\`), strings.HasPrefix(p, `\\.\`):
		return p // already extended-length
	case len(p) < syscall.MAX_PATH:
		return p // short path: keep Win32 normalization
	}
	if len(p) >= 3 && p[0] == '\\' && p[1] == '\\' && p[2] != '\\' {
		// UNC path: \\?\UNC\server\share\...
		return `\\?\UNC` + p[1:]
	}
	if len(p) >= 3 && p[1] == ':' && p[2] == '\\' {
		return `\\?\` + p
	}
	return p
}

// fileIdentityFor opens the file at path and returns its 128-bit ID plus
// volume serial. It also checks that the opened handle still names the same
// entry described by fi, which binds the ID to the caller's no-follow stat.
// noFollow opens the reparse point itself rather than the file it points at.
func fileIdentityFor(path string, fi os.FileInfo, noFollow bool) (fileID, bool) {
	p, err := syscall.UTF16FromString(toLongPath(path))
	if err != nil {
		return fileID{}, false
	}
	flags := uint32(syscall.FILE_FLAG_BACKUP_SEMANTICS)
	if noFollow {
		flags |= syscall.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := syscall.CreateFile(&p[0], syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, flags, 0)
	if err != nil {
		return fileID{}, false
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil || fi != nil && !os.SameFile(fi, openedInfo) {
		return fileID{}, false
	}
	// Confirm the handle is a regular file (not a directory) before
	// trusting its ID — the same handle that yields the ID.
	var std fileStandardInfo
	if r, _, _ := getFileInformationByHandleEx.Call(
		f.Fd(),
		1, // FILE_INFO_BY_HANDLE_CLASS::FileStandardInfo
		uintptr(unsafe.Pointer(&std)),
		uintptr(unsafe.Sizeof(std)),
	); r == 0 || std.Directory != 0 {
		return fileID{}, false
	}
	var info fileIDInfo
	if r, _, _ := getFileInformationByHandleEx.Call(
		f.Fd(),
		18, // FILE_INFO_BY_HANDLE_CLASS::FileIdInfo
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Sizeof(info)),
	); r == 0 {
		return fileID{}, false
	}
	return fileID{info.Id, info.IdHi, info.VolumeSerialNumber}, true
}

// fileIdentity returns the source's identity, opened NO-FOLLOW: the caller
// has already confirmed via os.Lstat that the source is a regular file (not
// a symlink), so no-follow is safe and it records a swapped-in symlink by its
// own ID rather than the target's.
func fileIdentity(path string, fi os.FileInfo) (fileID, bool) {
	return fileIdentityFor(path, fi, true)
}

// targetIdentity stats (following symlinks) the installed link and returns
// the identity of the file it points at — the source's ID, which the
// post-install check compares against the captured source ID.
func targetIdentity(path string) (fileID, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileID{}, false
	}
	return fileIdentityFor(path, fi, false)
}
