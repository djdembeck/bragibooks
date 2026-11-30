//go:build windows

package audio

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// fileID is a file's stable identity: the 128-bit FILE_ID plus the volume
// serial it is unique on (a FILE_ID is unique per volume, so the volume
// serial must be compared too — the Windows analog of the Unix device
// number).
type fileID struct {
	lo     uint64
	hi     uint64
	volume int64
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
// The regular-file validation is bound to the identity handle: the SAME
// handle that yields the ID is checked (via FileStandardInfo) to confirm it
// is not a directory, so the identity is not recorded from a separate
// path-following lookup that a concurrent replacement could slip between.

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

// fileIdentity returns the 128-bit file ID plus its volume serial for the
// file at path. fi is unused on Windows (the ID requires a handle, not the
// basic stat data); it is in the signature so the Unix and Windows callers
// share one call. ok is false when the ID cannot be obtained (the caller
// skips the comparison).
func fileIdentity(path string, fi os.FileInfo) (fileID, bool) {
	p, err := syscall.UTF16FromString(toLongPath(path))
	if err != nil {
		return fileID{}, false
	}
	h, err := syscall.CreateFile(&p[0], syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fileID{}, false
	}
	defer syscall.CloseHandle(h)
	// Confirm the handle is a regular file (not a directory) before
	// trusting its ID — the same handle that yields the ID.
	var std fileStandardInfo
	if r, _, _ := getFileInformationByHandleEx.Call(
		uintptr(h),
		1, // FILE_INFO_BY_HANDLE_CLASS::FileStandardInfo
		uintptr(unsafe.Pointer(&std)),
		uintptr(unsafe.Sizeof(std)),
	); r == 0 || std.Directory != 0 {
		return fileID{}, false
	}
	var info fileIDInfo
	if r, _, _ := getFileInformationByHandleEx.Call(
		uintptr(h),
		18, // FILE_INFO_BY_HANDLE_CLASS::FileIdInfo
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Sizeof(info)),
	); r == 0 {
		return fileID{}, false
	}
	return fileID{info.Id, info.IdHi, info.VolumeSerialNumber}, true
}

// targetIdentity stats (following symlinks) the resolved target path and
// returns its identity — the file the installed link points at.
func targetIdentity(path string) (fileID, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileID{}, false
	}
	return fileIdentity(path, fi)
}
