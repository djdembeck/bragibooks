//go:build windows

package api

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// renameNoReplaceRootedPlatform performs the rooted no-replace rename on
// Windows. Windows MoveFileEx resolves both pathnames at mutation time, so
// a path-based rename bypasses the os.Root containment: a junction or
// symlink in a writable descendant can be swapped between the containment
// check and the move and redirect the operation outside the authorized
// tree. This implementation binds the mutation to handles instead: the
// source file is opened with DELETE access through the walked parent
// handles, and the rename is performed with
// NtSetInformationFile(FileRenameInformation) against that handle with
// RootDirectory set to the destination parent handle. The source handle
// pins the exact file object, and the destination is resolved against the
// destination parent handle — neither endpoint is a pathname the kernel
// re-resolves at mutation time, so a swap of any parent directory between
// the opens and the rename cannot repoint the move. A destination that
// already exists fails the rename with STATUS_OBJECT_NAME_COLLISION,
// reported as fs.ErrExist so the caller keeps the recovery copy.
func renameNoReplaceRootedPlatform(root *os.Root, srcName, dstName string) error {
	srcParent, srcBase, err := rootedWindowsPathNames(srcName)
	if err != nil {
		return err
	}
	dstParent, dstBase, err := rootedWindowsPathNames(dstName)
	if err != nil {
		return err
	}
	srcParentDir, err := rootedWindowsDir(root, srcParent)
	if err != nil {
		return err
	}
	defer srcParentDir.Close()
	dstParentDir, err := rootedWindowsDir(root, dstParent)
	if err != nil {
		return err
	}
	defer dstParentDir.Close()

	// Open-time containment proof: the root handle's raw path is the
	// comparison base, and both endpoints are verified to stay inside it
	// BEFORE any mutation. A path that cannot be proven contained is
	// refused instead of renamed.
	rootRaw, err := rootedWindowsRootRaw(root)
	if err != nil {
		return err
	}
	rootCanonical := rawPathForCompare(rootRaw)

	// Open the source with DELETE access through the walked source-parent
	// handle: the handle binds the exact file object the rename will move.
	srcHandle, err := rootedWindowsOpenSource(srcParentDir, srcBase)
	if err != nil {
		return err
	}
	defer srcHandle.Close()
	srcRaw, ok := rawPathByHandle(srcHandle)
	if !ok {
		return errors.New("resolve opened rename source path for containment")
	}
	if !withinResolvedRoot(rootCanonical, rawPathForCompare(srcRaw)) {
		return errors.New("rename path escapes the authorized output root")
	}

	// Containment-check the destination raw path through the walked
	// destination-parent handle before the mutation.
	dstRaw, err := rootedWindowsRawPath(dstParentDir, dstBase)
	if err != nil {
		return err
	}
	if !withinResolvedRoot(rootCanonical, rawPathForCompare(dstRaw)) {
		return errors.New("rename path escapes the authorized output root")
	}

	// The handle-relative rename: the source handle pins the file object,
	// the destination parent handle pins the parent directory, and the
	// destination name is resolved against that handle — no pathname is
	// re-resolved at mutation time. ReplaceIfExists stays zero so an
	// occupied destination fails the rename (fs.ErrExist).
	if err := rootedWindowsRenameHandle(srcHandle, dstParentDir, dstBase); err != nil {
		return err
	}
	return nil
}

// rootedWindowsPathNames splits a root-relative name into its parent
// directory name and final component (both slash-normalized).
//
// filepath.Dir cleans its result back to the platform's native separators
// (backslashes on Windows) even though name was converted to slashes first,
// so the parent is re-normalized to slashes before it is returned: the
// caller (rootedWindowsDir) splits the parent on "/" to walk the components
// one at a time, and an un-normalized multi-component parent would be passed
// to ONE NtCreateFile call as a single component, skipping the
// component-by-component handle walk the code relies on.
func rootedWindowsPathNames(name string) (string, string, error) {
	name = filepath.ToSlash(name)
	if name == "." {
		return "", "", errors.New("rename path is the output root itself")
	}
	parent := filepath.Dir(name)
	if parent == "." {
		return "", filepath.Base(name), nil
	}
	return filepath.ToSlash(parent), filepath.Base(name), nil
}

// rootedWindowsDir opens the parent directory of a root-relative name
// through the root handle. Each component is opened HANDLE-RELATIVE from
// the previously verified parent handle (NtCreateFile with the parent handle
// as RootDirectory), never by resolving the parent handle's own pathname
// back into a path, so a writer that swaps an earlier component between the
// opens cannot repoint the walk and a symlink or junction component is
// refused instead of followed.
func rootedWindowsDir(root *os.Root, parent string) (*os.File, error) {
	if parent == "" {
		return root.Open(".")
	}
	handle, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	dir := handle
	for _, comp := range strings.Split(parent, "/") {
		// The walk opens each component HANDLE-RELATIVE from the verified
		// parent handle: the parent handle's own path is never resolved
		// back into a pathname (a writer could change an earlier component
		// between the handle open and a pathname resolution, and
		// FILE_FLAG_OPEN_REPARSE_POINT protects only the last component).
		next, openErr := rootedWindowsOpenChild(dir, comp)
		if openErr != nil {
			dir.Close()
			return nil, openErr
		}
		dir.Close()
		dir = next
	}
	return dir, nil
}

// rootedWindowsOpenSource opens the source file for the handle-relative
// rename: DELETE access (required to rename via
// NtSetInformationFile), full sharing, and FILE_FLAG_OPEN_REPARSE_POINT so
// a reparse point swapped in at the name is refused by the open (the
// OBJECT_ATTRIBUTES carry OBJ_DONT_REPARSE and the open carries
// FILE_OPEN_REPARSE_POINT). The opened handle is the binding for the
// rename: it pins the exact file object, so a pathname swap after the open
// cannot redirect the move.
func rootedWindowsOpenSource(dir *os.File, name string) (*os.File, error) {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid rename source name")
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
	err = windows.NtCreateFile(&handle, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE, 0, 0)
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}

// rootedWindowsRenameHandle moves the file srcHandle names to name inside
// destDir with a handle-relative rename: NtSetInformationFile with
// FileRenameInformation on the source handle, RootDirectory set to the
// destination directory handle, and ReplaceIfExists zero so an occupied
// destination fails the rename. Neither endpoint is a pathname resolved at
// mutation time, so a parent-directory swap between the opens and this call
// cannot redirect the move outside the authorized tree.
func rootedWindowsRenameHandle(srcHandle *os.File, destDir *os.File, name string) error {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return errors.New("invalid rename destination name")
	}
	nameBytes := (len(nameUTF16) - 1) * 2
	var sample rootedWindowsFileRenameInformation
	buffer := make([]byte, int(unsafe.Offsetof(sample.FileName))+nameBytes)
	info := (*rootedWindowsFileRenameInformation)(unsafe.Pointer(&buffer[0]))
	info.RootDirectory = windows.Handle(destDir.Fd())
	info.FileNameLength = uint32(nameBytes)
	copy(unsafe.Slice(&info.FileName[0], nameBytes/2), nameUTF16[:len(nameUTF16)-1])
	var ioStatus windows.IO_STATUS_BLOCK
	if err := windows.NtSetInformationFile(windows.Handle(srcHandle.Fd()), &ioStatus, &buffer[0], uint32(len(buffer)), windows.FileRenameInformation); err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
			return fs.ErrExist
		}
		return err
	}
	return nil
}

// rootedWindowsFileRenameInformation is the FILE_RENAME_INFORMATION layout
// (ntifs.h) for NtSetInformationFile's FileRenameInformation class:
// ReplaceIfExists, RootDirectory, FileNameLength, then the name.
type rootedWindowsFileRenameInformation struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [1]uint16
}

// rootedWindowsOpenChild opens a directory component handle-RELATIVE from
// the verified parent handle: NtCreateFile with the parent handle as the
// RootDirectory and the component name as the relative ObjectName, so the
// parent handle's own pathname is never resolved back (a writer could
// change an earlier component between the handle open and a pathname
// resolution, and FILE_FLAG_OPEN_REPARSE_POINT protects only the last
// component). The open carries OBJ_DONT_REPARSE and FILE_OPEN_REPARSE_POINT
// so a reparse point swapped in at the name is refused instead of followed.
func rootedWindowsOpenChild(dir *os.File, name string) (*os.File, error) {
	nameUTF16, err := windows.UTF16FromString(name)
	if err != nil || len(nameUTF16) > 32766 {
		return nil, errors.New("invalid rooted rename directory component")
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
	// FILE_SYNCHRONOUS_IO_NONALERT requires SYNCHRONIZE in the desired-access
	// mask: a zero mask makes Windows reject the open even for an ordinary
	// directory, so the rooted rename failed as soon as either endpoint had a
	// parent below the root. rootedWindowsOpenSource already requests
	// SYNCHRONIZE alongside its access; the directory child open requests it
	// too (no DELETE/READ_ATTRIBUTES is needed to walk or rename through it).
	err = windows.NtCreateFile(&handle, windows.SYNCHRONIZE, &attributes, &ioStatus, nil,
		windows.FILE_ATTRIBUTE_NORMAL, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_DIRECTORY_FILE, 0, 0)
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}

// rootedWindowsRawPath resolves a name inside a verified directory handle to
// its raw path (the directory's resolved handle path joined with the name,
// with the extended-length prefix preserved). The join base is the verified
// handle's resolved location, so a swap after the open cannot repoint it.
func rootedWindowsRawPath(dir *os.File, name string) (string, error) {
	dirRaw, ok := rawPathByHandle(dir)
	if !ok {
		return "", errors.New("resolve directory path for rooted rename: " + dir.Name())
	}
	return filepath.Join(dirRaw, name), nil
}

// rootedWindowsRootRaw resolves the root handle's own raw path for the
// containment comparison. The comparison base is a resolved path by design:
// the containment proof compares the endpoint identities against the root's
// resolved location, so a root that no longer resolves to itself cannot be
// used as the base. This does not bind any mutation — every mutation runs
// through handles (rootedWindowsOpenChild, rootedWindowsOpenSource,
// rootedWindowsRenameHandle) and never re-resolves a pathname.
func rootedWindowsRootRaw(root *os.Root) (string, error) {
	handle, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer handle.Close()
	raw, ok := rawPathByHandle(handle)
	if !ok {
		return "", errors.New("resolve output root path for rooted rename")
	}
	return raw, nil
}

// rawPathForCompare canonicalizes a raw path for the containment comparison.
func rawPathForCompare(path string) string {
	return canonicalComparePath(path)
}
