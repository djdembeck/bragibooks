//go:build windows

package audio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsFinalPathFlags = 0
const (
	fileAddFileAccessMask     = 0x00000002
	fileDeleteChildAccessMask = 0x00000040
)

func fileIdentitySupported() bool {
	return true
}

// linkSupportUnavailable reports whether the native hard-link operation is
// unsupported and a recovery copy can stand in for it.
func linkSupportUnavailable(err error) bool {
	return errors.Is(err, windows.STATUS_NOT_SUPPORTED) || errors.Is(err, windows.STATUS_INVALID_DEVICE_REQUEST)
}

type fileRenameInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [1]uint16
}

type fileLinkInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [1]uint16
}

type fileDispositionInformation struct {
	DeleteFile byte
}

func rawPathByAudioHandle(f *os.File) (string, bool) {
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), nil, 0, windowsFinalPathFlags)
	if err != nil || n == 0 {
		return "", false
	}
	buf := make([]uint16, n)
	written, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], n, windowsFinalPathFlags)
	if err != nil || written == 0 || written > uint32(len(buf)) {
		return "", false
	}
	path := windows.UTF16ToString(buf[:written])
	if strings.HasPrefix(path, `\\?\UNC\`) {
		path = `\\` + path[len(`\\?\UNC\`):]
	}
	return path, true
}

func openFileAt(dir *os.File, name string, access uint32) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return nil, errors.New("file-mode entry name must be a single path component")
	}
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid file-mode entry name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	nameString := windows.NTUnicodeString{
		Length:        uint16(nameBytes),
		MaximumLength: uint16(nameBytes + 2),
		Buffer:        &nameUTF16[0],
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    &nameString,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var handle windows.Handle
	var ioStatus windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE, 0, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), name)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		_ = f.Close()
		return nil, errors.New("opened entry is not a regular file or symlink")
	}
	return f, nil
}

// openReadFileAt opens a regular file read-only, bound to the directory
// handle so a same-path replacement cannot swap the file between open and
// read.
func openReadFileAt(dir *os.File, name string) (*os.File, error) {
	return openFileAt(dir, name, windows.FILE_READ_DATA)
}

// createFileAt creates a new regular file in the directory, bound to the
// directory handle.
func createFileAt(dir *os.File, name string) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return nil, errors.New("file-mode entry name must be a single path component")
	}
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid file-mode entry name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	nameString := windows.NTUnicodeString{
		Length:        uint16(nameBytes),
		MaximumLength: uint16(nameBytes + 2),
		Buffer:        &nameUTF16[0],
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    &nameString,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var handle windows.Handle
	var ioStatus windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.SYNCHRONIZE, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_CREATE, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE, 0, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), name)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("created entry is not a regular file")
	}
	return f, nil
}

func openDirectoryAt(dir *os.File, name string) (*os.File, error) {
	return openDirectoryAtAccess(dir, name, uint32(windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE))
}

// openStagingDirectoryAt requests READ_CONTROL only for the recovery staging
// handle used to inspect its owner and DACL.
func openStagingDirectoryAt(dir *os.File, name string) (*os.File, error) {
	return openDirectoryAtAccess(dir, name, uint32(windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE))
}

func openDirectoryAtAccess(dir *os.File, name string, access uint32) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return nil, errors.New("file-mode directory name must be a single path component")
	}
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid file-mode directory name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	nameString := windows.NTUnicodeString{
		Length:        uint16(nameBytes),
		MaximumLength: uint16(nameBytes + 2),
		Buffer:        &nameUTF16[0],
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    &nameString,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var handle windows.Handle
	var ioStatus windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_DIRECTORY_FILE, 0, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), name)
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("opened entry is not a directory")
	}
	return f, nil
}

func openTargetAt(dir *os.File, name string) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return nil, errors.New("file-mode target name must be a single path component")
	}
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid file-mode target name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	nameString := windows.NTUnicodeString{
		Length:        uint16(nameBytes),
		MaximumLength: uint16(nameBytes + 2),
		Buffer:        &nameUTF16[0],
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    &nameString,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	var handle windows.Handle
	var ioStatus windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE, 0, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), name)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("opened symlink target is not a regular file")
	}
	return f, nil
}

func writableDirectoryHandle(dir *os.File, addFile, deleteChild bool) (*os.File, error) {
	path, ok := rawPathByAudioHandle(dir)
	if !ok {
		return nil, errors.New("resolve destination directory handle")
	}
	access := uint32(windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
	if addFile {
		access |= fileAddFileAccessMask
	}
	if deleteChild {
		access |= fileDeleteChildAccessMask
	}
	p, err := syscall.UTF16FromString(toLongPath(path))
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(&p[0], access,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("destination handle is not a directory")
	}
	want, wantOK := fileIdentityFromAudioHandle(dir)
	got, gotOK := fileIdentityFromAudioHandle(f)
	if !wantOK || !gotOK || !want.equal(got) {
		_ = f.Close()
		return nil, errors.New("destination directory changed while opening its mutation handle")
	}
	return f, nil
}

func fileIDFromAudioHandle(f *os.File) (fileID, bool) {
	var info fileIDInfo
	if r, _, _ := getFileInformationByHandleEx.Call(
		uintptr(f.Fd()), 18, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Sizeof(info)),
	); r == 0 {
		return fileID{}, false
	}
	return fileID{lo: info.Id, hi: info.IdHi, volume: info.VolumeSerialNumber}, true
}

func fileIdentityFromAudioHandle(f *os.File) (fileID, bool) {
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return fileID{}, false
	}
	return fileIDFromAudioHandle(f)
}

// fileIdentityOfHandle returns the identity bound to an open file handle via
// GetFileInformationByHandleEx, so it names the same file the handle refers
// to regardless of any concurrent same-path replacement.
func fileIdentityOfHandle(f *os.File) (fileID, bool) {
	return fileIDFromAudioHandle(f)
}

func fileIdentityAt(dir *os.File, name string) (fileID, bool) {
	f, err := openFileAt(dir, name, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return fileID{}, false
	}
	defer f.Close()
	return fileIDFromAudioHandle(f)
}

// fileIdentityAtWithStat returns the entry's stat WITH the identity that stat
// describes (finding #10). On Windows the anchored open (OBJ_DONT_REPARSE)
// returns the entry's own stat through the opened handle, so the stat and the
// identity describe the same entry. The caller records the stat as the
// publication evidence bound to this identity.
func fileIdentityAtWithStat(dir *os.File, name string) (fileID, os.FileInfo, bool) {
	f, err := openFileAt(dir, name, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return fileID{}, nil, false
	}
	defer f.Close()
	id, ok := fileIDFromAudioHandle(f)
	if !ok {
		return fileID{}, nil, false
	}
	info, statErr := f.Stat()
	if statErr != nil {
		// Finding #37: the identity and the stat must come from ONE
		// observation. When the paired stat fails, fail the lookup instead
		// of returning an identity with NO stat: the caller
		// (fileIdentityFromRoot) would return nil info as a success and
		// finishJobRun would retain the earlier detached regularInfo for
		// the published evidence — a replacement observed by that earlier
		// stat could then be recorded alongside a DIFFERENT handle identity,
		// defeating the same-observation guarantee.
		return fileID{}, nil, false
	}
	return id, info, true
}

func targetIdentityAt(dir *os.File, name string) (fileID, bool) {
	f, err := openTargetAt(dir, name)
	if err != nil {
		return fileID{}, false
	}
	defer f.Close()
	return fileIDFromAudioHandle(f)
}

func setHandleRename(f *os.File, destDir *os.File, name string, replace bool) error {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	var sample fileRenameInformation
	buffer := make([]byte, int(unsafe.Offsetof(sample.FileName))+nameBytes)
	info := (*fileRenameInformation)(unsafe.Pointer(&buffer[0]))
	if replace {
		info.ReplaceIfExists = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	}
	info.RootDirectory = windows.Handle(destDir.Fd())
	info.FileNameLength = uint32(nameBytes)
	copy(unsafe.Slice(&info.FileName[0], nameBytes/2), nameUTF16[:len(nameUTF16)-1])
	var ioStatus windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(windows.Handle(f.Fd()), &ioStatus, &buffer[0], uint32(len(buffer)), windows.FileRenameInformation)
}

func setHandleLink(f *os.File, destDir *os.File, name string) error {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	var sample fileLinkInformation
	buffer := make([]byte, int(unsafe.Offsetof(sample.FileName))+nameBytes)
	info := (*fileLinkInformation)(unsafe.Pointer(&buffer[0]))
	info.RootDirectory = windows.Handle(destDir.Fd())
	info.FileNameLength = uint32(nameBytes)
	copy(unsafe.Slice(&info.FileName[0], nameBytes/2), nameUTF16[:len(nameUTF16)-1])
	var ioStatus windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(windows.Handle(f.Fd()), &ioStatus, &buffer[0], uint32(len(buffer)), windows.FileLinkInformation)
}

func linkFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string) error {
	f, err := openFileAt(sourceDir, sourceName, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer f.Close()
	mutationDir, err := writableDirectoryHandle(destDir, true, false)
	if err != nil {
		return err
	}
	defer mutationDir.Close()
	return setHandleLink(f, mutationDir, destName)
}

func renameFileAt(sourceDir *os.File, sourceName string, destDir *os.File, destName string, noReplace bool) error {
	f, err := openFileAt(sourceDir, sourceName, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer f.Close()
	mutationDir, err := writableDirectoryHandle(destDir, true, !noReplace)
	if err != nil {
		return err
	}
	defer mutationDir.Close()
	return setHandleRename(f, mutationDir, destName, !noReplace)
}

func removeFileAt(dir *os.File, name string) error {
	f, err := openFileAt(dir, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer f.Close()
	info := fileDispositionInformation{DeleteFile: 1}
	var ioStatus windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(windows.Handle(f.Fd()), &ioStatus, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), windows.FileDispositionInformation)
}

func removeDirectoryAt(dir *os.File, name string, expected *os.File) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return errors.New("file-mode directory name must be a single path component")
	}
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return errors.New("invalid file-mode directory name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	nameString := windows.NTUnicodeString{
		Length:        uint16(nameBytes),
		MaximumLength: uint16(nameBytes + 2),
		Buffer:        &nameUTF16[0],
	}
	attributes := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    &nameString,
		Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	var handle windows.Handle
	var ioStatus windows.IO_STATUS_BLOCK
	access := uint32(windows.DELETE | windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
	err = windows.NtCreateFile(&handle, access, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_DIRECTORY_FILE, 0, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(handle), name)
	defer f.Close()
	if expected != nil {
		want, wantOK := fileIdentityFromAudioHandle(expected)
		got, gotOK := fileIdentityFromAudioHandle(f)
		if !wantOK || !gotOK || !want.equal(got) {
			return errors.New("file-mode directory entry changed before removal")
		}
	}
	info := fileDispositionInformation{DeleteFile: 1}
	return windows.NtSetInformationFile(windows.Handle(f.Fd()), &ioStatus, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), windows.FileDispositionInformation)
}

// stagingDirectoryTrusted proves an OPENED staging directory is private
// enough to receive regular files: its owner and DACL allow no write grant
// to an untrusted principal. The ACL is read from the opened handle, so the
// check verifies the same directory every later staging operation uses; the
// parent's own grants are irrelevant to the staging entry's contents.
func stagingDirectoryTrusted(staging *os.File) bool {
	info, err := staging.Stat()
	if err != nil || !info.IsDir() {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(staging.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	return trustedWindowsACLPolicy(owner, acl, user.User.Sid)
}

func trustedSymlinkTarget(sourcePath string, expected fileID) bool {
	canonical, err := filepath.EvalSymlinks(sourcePath)
	if err != nil {
		return false
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	id, ok := fileIdentity(canonical, info)
	if !ok || !id.equal(expected) {
		return false
	}
	if !trustedWindowsACL(canonical, false) {
		return false
	}
	for dir := filepath.Dir(canonical); ; dir = filepath.Dir(dir) {
		if !trustedWindowsACL(dir, true) {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
	}
}

func trustedWindowsACL(path string, directory bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() != directory {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	return trustedWindowsACLPolicy(owner, acl, user.User.Sid)
}

func trustedWindowsACLPolicy(owner *windows.SID, acl *windows.ACL, user *windows.SID) bool {
	if owner == nil || acl == nil || user == nil {
		return false
	}
	if !owner.Equals(user) && !owner.IsWellKnown(windows.WinLocalSystemSid) && !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return false
	}
	trusted := func(sid *windows.SID) bool {
		return sid != nil && (sid.Equals(owner) || sid.Equals(user) || sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	}
	writeMask := uint32(windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.DELETE |
		windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | fileDeleteChildAccessMask |
		windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA | windows.WRITE_DAC | windows.WRITE_OWNER)
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		if uint32(ace.Mask)&writeMask == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !trusted(sid) {
			return false
		}
	}
	return true
}
