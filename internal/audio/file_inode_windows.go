//go:build windows

package audio

import (
	"os"
	"syscall"
	"unsafe"
)

// Windows file identity: the 64-bit FILE_ID (VolumeSerialNumber + stable
// per-volume ID) is not in the basic Win32FileAttributeData that
// os.Stat/os.Lstat populate, so fileIdentity opens the path read-only and
// queries it with GetFileInformationByHandleEx. The ID is stable for the
// life of a file and unique per volume, so a same-path replacement (a new
// file) gets a different ID — the guard works on Windows, not just Unix.
//
// On Windows the source identity is captured from the path (a fresh
// read-only open) rather than from the validating Lstat result, because the
// basic attribute data has no ID; that is one extra open, but it is the
// only way to get the stable ID, and the open is read-only (no mutation).

var getFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

// fileIDInfo mirrors FILE_ID_INFO (winbase.h).
type fileIDInfo struct {
	VolumeSerialNumber int64
	DwellTime          uint16
	Id                 uint64
}

// fileIdentity returns the 64-bit file ID for the file at path (the same
// file a concurrent reader would open through that path). ok is false when
// the ID cannot be obtained (the caller skips the identity check). fi is
// unused on Windows (the ID requires a handle, not the basic stat data); it
// is in the signature so the Unix and Windows callers share one call.
func fileIdentity(path string, fi os.FileInfo) (ino uint64, ok bool) {
	p, err := syscall.UTF16FromString(path)
	if err != nil {
		return 0, false
	}
	h, err := syscall.CreateFile(&p[0], syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, false
	}
	defer syscall.CloseHandle(h)
	var info fileIDInfo
	r, _, _ := getFileInformationByHandleEx.Call(
		uintptr(h),
		18, // FILE_INFO_BY_HANDLE_CLASS::FileIdInfo
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Sizeof(info)),
	)
	if r != 0 {
		return 0, false
	}
	return info.Id, true
}

// targetInodeOf stats (following symlinks) the resolved target path and
// returns its 64-bit file ID — the file the installed link points at.
func targetInodeOf(path string) (ino uint64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return fileIdentity(path, fi)
}
