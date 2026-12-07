//go:build darwin

package audio

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	darwinACLTypeExtended     = 0x00000100
	darwinACLFirstEntry       = 0
	darwinACLNextEntry        = -1
	darwinACLEntryAllow       = 1
	darwinACLEntryDeny        = 2
	darwinACLEntryOnlyInherit = 1 << 8
	darwinVolumeACLFlag       = 0x00000400
	darwinACLMaxEntries       = 128
)

const darwinACLMutationMask = uint64(
	(1 << 2) | // write data / add file
		(1 << 4) | // delete
		(1 << 5) | // append data / add subdirectory
		(1 << 6) | // delete child
		(1 << 8) | // write attributes
		(1 << 10) | // write extended attributes
		(1 << 12) | // write security
		(1 << 13), // change owner
)

type darwinAttrList struct {
	BitmapCount uint16
	Reserved    uint16
	Common      uint32
	Volume      uint32
	Directory   uint32
	File        uint32
	Fork        uint32
}

type darwinACLAPI struct {
	getattrlist     func(int32, *darwinAttrList, unsafe.Pointer, uintptr, uintptr) int32
	aclGetFD        func(int32, int32) unsafe.Pointer
	aclFree         func(unsafe.Pointer) int32
	aclGetEntry     func(unsafe.Pointer, int32, *unsafe.Pointer) int32
	aclGetTagType   func(unsafe.Pointer, *int32) int32
	aclGetPermMask  func(unsafe.Pointer, *uint64) int32
	aclGetFlagset   func(unsafe.Pointer, *unsafe.Pointer) int32
	aclGetFlag      func(unsafe.Pointer, int32) int32
	aclGetQualifier func(unsafe.Pointer) unsafe.Pointer
	mbrUIDToUUID    func(uint32, *[16]byte) int32
	errno           func() *int32
}

var darwinACLAPIOnce sync.Once
var darwinACLAPIValue *darwinACLAPI
var darwinACLAPIReady bool

func trustedDarwinSymlinkTarget(sourcePath string, expected fileID) bool {
	trusted, _ := trustedDarwinSymlinkTargetCheck(sourcePath, expected)
	return trusted
}

func fileModeDirectoryParentSafe(parent, target *os.File) bool {
	var parentStat, targetStat unix.Stat_t
	if unix.Fstat(int(parent.Fd()), &parentStat) != nil || unix.Fstat(int(target.Fd()), &targetStat) != nil {
		return false
	}
	uid := uint32(unix.Geteuid())
	if ownerIsUntrusted(parentStat.Uid, uid) {
		return false
	}
	if parentStat.Mode&0o022 != 0 && (parentStat.Mode&unix.S_ISVTX == 0 || targetStat.Uid != uid) {
		return false
	}
	api, ok := darwinACLAPIs()
	if !ok {
		return false
	}
	var userUUID, rootUUID [16]byte
	if api.mbrUIDToUUID(uid, &userUUID) != 0 || api.mbrUIDToUUID(0, &rootUUID) != 0 {
		return false
	}
	cache := make(map[darwinVolumeACLKey]darwinVolumeACLState)
	trusted, _ := darwinNodeACLTrustCheck(int(parent.Fd()), api, userUUID, rootUUID, cache)
	if !trusted {
		return false
	}
	trusted, _ = darwinNodeACLTrustCheck(int(target.Fd()), api, userUUID, rootUUID, cache)
	return trusted
}

func trustedDarwinSymlinkTargetCheck(sourcePath string, expected fileID) (bool, string) {
	canonical, err := filepath.EvalSymlinks(sourcePath)
	if err != nil || !filepath.IsAbs(canonical) || canonical == string(filepath.Separator) {
		return false, "source path could not be canonicalized"
	}
	api, ok := darwinACLAPIs()
	if !ok {
		return false, "Darwin ACL APIs are unavailable"
	}
	uid := uint32(unix.Geteuid())
	var userUUID, rootUUID [16]byte
	if api.mbrUIDToUUID(uid, &userUUID) != 0 || api.mbrUIDToUUID(0, &rootUUID) != 0 {
		return false, "trusted owner identities are unavailable"
	}

	rootFD, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, "root directory could not be opened"
	}
	fd := rootFD
	defer func() {
		_ = unix.Close(fd)
	}()
	var current unix.Stat_t
	if unix.Fstat(fd, &current) != nil {
		return false, "root directory could not be inspected"
	}
	volumeCache := make(map[darwinVolumeACLKey]darwinVolumeACLState)
	if trusted, reason := darwinNodeACLTrustCheck(fd, api, userUUID, rootUUID, volumeCache); !trusted {
		return false, "root directory " + reason
	}

	parts := strings.Split(strings.TrimPrefix(canonical, string(filepath.Separator)), string(filepath.Separator))
	for index, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false, "canonical path has an invalid component"
		}
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
		last := index == len(parts)-1
		if last {
			flags |= unix.O_NONBLOCK
		} else {
			flags |= unix.O_DIRECTORY
		}
		nextFD, err := unix.Openat(fd, part, flags, 0)
		if err != nil {
			return false, "path component could not be opened without following links"
		}
		var next unix.Stat_t
		if err := unix.Fstat(nextFD, &next); err != nil {
			_ = unix.Close(nextFD)
			return false, "path component could not be inspected"
		}
		if ownerIsUntrusted(current.Uid, uid) || (current.Mode&0o022 != 0 && (current.Mode&unix.S_ISVTX == 0 || next.Uid != uid)) {
			_ = unix.Close(nextFD)
			return false, "path component has an untrusted writer"
		}
		if last {
			if next.Mode&unix.S_IFMT != unix.S_IFREG || next.Mode&0o022 != 0 || ownerIsUntrusted(next.Uid, uid) || !darwinFileID(&next).equal(expected) {
				_ = unix.Close(nextFD)
				return false, "source file permissions or identity were not trusted"
			}
			if trusted, reason := darwinNodeACLTrustCheck(nextFD, api, userUUID, rootUUID, volumeCache); !trusted {
				_ = unix.Close(nextFD)
				return false, "source file " + reason
			}
		} else {
			if next.Mode&unix.S_IFMT != unix.S_IFDIR {
				_ = unix.Close(nextFD)
				return false, "path component is not a directory"
			}
			if trusted, reason := darwinNodeACLTrustCheck(nextFD, api, userUUID, rootUUID, volumeCache); !trusted {
				_ = unix.Close(nextFD)
				return false, "directory " + reason
			}
		}
		_ = unix.Close(fd)
		fd, current = nextFD, next
	}
	return true, ""
}

type darwinVolumeACLKey struct {
	fsid  unix.Fsid
	mount string
}

type darwinVolumeACLState struct {
	supported bool
	known     bool
}

func darwinNodeACLTrustCheck(fd int, api *darwinACLAPI, userUUID, rootUUID [16]byte, cache map[darwinVolumeACLKey]darwinVolumeACLState) (bool, string) {
	var sourceFS unix.Statfs_t
	if unix.Fstatfs(fd, &sourceFS) != nil {
		return false, "filesystem metadata was unavailable"
	}
	mount := unix.ByteSliceToString(sourceFS.Mntonname[:])
	if mount == "" {
		return false, "volume mount point was unavailable"
	}
	key := darwinVolumeACLKey{fsid: sourceFS.Fsid, mount: mount}
	state, cached := cache[key]
	if !cached {
		var ok bool
		state, ok = darwinVolumeACLSupport(mount, &sourceFS, api)
		if !ok {
			return false, "volume ACL capability query failed"
		}
		cache[key] = state
	}
	if !state.known {
		return false, "volume ACL capability was not reported"
	}
	if !state.supported {
		return true, ""
	}
	acl, aclKnown := darwinACLForFD(fd, api)
	if !aclKnown {
		return false, "extended ACL state was unavailable"
	}
	if acl == nil {
		return true, ""
	}
	defer api.aclFree(acl)
	if !darwinACLHasNoUntrustedMutation(acl, api, userUUID, rootUUID) {
		return false, "extended ACL grants untrusted mutation"
	}
	return true, ""
}

func darwinVolumeACLAllows(state darwinVolumeACLState, hasACL, aclKnown, aclTrusted bool) bool {
	if !state.known {
		return false
	}
	if !state.supported {
		return true
	}
	return aclKnown && (!hasACL || aclTrusted)
}

func darwinVolumeACLSupport(mount string, sourceFS *unix.Statfs_t, api *darwinACLAPI) (darwinVolumeACLState, bool) {
	rootFD, err := unix.Open(mount, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return darwinVolumeACLState{}, false
	}
	defer unix.Close(rootFD)
	var rootFS unix.Statfs_t
	if unix.Fstatfs(rootFD, &rootFS) != nil || rootFS.Fsid != sourceFS.Fsid || unix.ByteSliceToString(rootFS.Mntonname[:]) != mount {
		return darwinVolumeACLState{}, false
	}

	attrs := darwinAttrList{BitmapCount: unix.ATTR_BIT_MAP_COUNT, Volume: uint32(unix.ATTR_VOL_INFO | unix.ATTR_VOL_CAPABILITIES)}
	var buffer [64]byte
	size, fetched := darwinCallGetattrlist(api, rootFD, &attrs, buffer[:], uintptr(unix.FSOPT_REPORT_FULLSIZE))
	if !fetched {
		return darwinVolumeACLState{}, false
	}
	state, known := darwinVolumeACLStateFromAttributes(buffer[:], size)
	return state, known
}

func darwinVolumeACLStateFromAttributes(buffer []byte, size uint32) (darwinVolumeACLState, bool) {
	if size < 36 || uint64(size) > uint64(len(buffer)) {
		return darwinVolumeACLState{}, false
	}
	capabilities := binary.LittleEndian.Uint32(buffer[8:12])
	valid := binary.LittleEndian.Uint32(buffer[24:28])
	if valid&darwinVolumeACLFlag == 0 {
		return darwinVolumeACLState{}, false
	}
	return darwinVolumeACLState{supported: capabilities&darwinVolumeACLFlag != 0, known: true}, true
}

func darwinACLForFD(fd int, api *darwinACLAPI) (unsafe.Pointer, bool) {
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil {
		return nil, false
	}

	// acl_get_fd_np reads FILESEC_ACL from this descriptor. On a known ACL-
	// capable volume, ENOENT means the descriptor has no extended ACL; all
	// other failures leave the ACL state unknown and fail closed.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	acl := api.aclGetFD(int32(fd), darwinACLTypeExtended)
	if acl != nil {
		return acl, true
	}
	errno := api.errno()
	if errno != nil && *errno == int32(unix.ENOENT) {
		return nil, true
	}
	return nil, false
}

func darwinCallGetattrlist(api *darwinACLAPI, fd int, attrs *darwinAttrList, buffer []byte, options uintptr) (uint32, bool) {
	if len(buffer) < 4 {
		return 0, false
	}
	result := api.getattrlist(int32(fd), attrs, unsafe.Pointer(&buffer[0]), uintptr(len(buffer)), options)
	runtime.KeepAlive(attrs)
	runtime.KeepAlive(buffer)
	if result != 0 {
		return 0, false
	}
	size := binary.LittleEndian.Uint32(buffer[:4])
	if size < 4 || size > uint32(len(buffer)) {
		return 0, false
	}
	return size, true
}

func darwinACLHasNoUntrustedMutation(acl unsafe.Pointer, api *darwinACLAPI, userUUID, rootUUID [16]byte) bool {
	if acl == nil {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	entryID := int32(darwinACLFirstEntry)
	for range darwinACLMaxEntries {
		var entry unsafe.Pointer
		if api.aclGetEntry(acl, entryID, &entry) != 0 {
			errno := api.errno()
			return errno != nil && *errno == int32(unix.EINVAL)
		}
		if entry == nil {
			return false
		}
		entryID = int32(darwinACLNextEntry)

		var tag int32
		if api.aclGetTagType(entry, &tag) != 0 {
			return false
		}
		if tag == darwinACLEntryDeny {
			continue
		}
		if tag != darwinACLEntryAllow {
			return false
		}
		var flagset unsafe.Pointer
		if api.aclGetFlagset(entry, &flagset) != 0 || flagset == nil {
			return false
		}
		onlyInherit := api.aclGetFlag(flagset, darwinACLEntryOnlyInherit)
		if onlyInherit < 0 {
			return false
		}
		if onlyInherit != 0 {
			continue
		}
		var permissions uint64
		if api.aclGetPermMask(entry, &permissions) != 0 {
			return false
		}
		if permissions&darwinACLMutationMask == 0 {
			continue
		}
		qualifier := api.aclGetQualifier(entry)
		if qualifier == nil {
			return false
		}
		principal := unsafe.Slice((*byte)(qualifier), len(userUUID))
		trusted := bytes.Equal(principal, userUUID[:]) || bytes.Equal(principal, rootUUID[:])
		api.aclFree(qualifier)
		if !trusted {
			return false
		}
	}
	return false
}

func darwinFileID(info *unix.Stat_t) fileID {
	return fileID{lo: uint64(info.Ino), hi: uint64(info.Dev)}
}

func initDarwinACLBindings() (*darwinACLAPI, bool) {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, false
	}
	api := &darwinACLAPI{}
	bind := func(name string, target any) bool {
		address, err := purego.Dlsym(lib, name)
		if err != nil {
			return false
		}
		purego.RegisterFunc(target, address)
		return true
	}
	if !bind("fgetattrlist", &api.getattrlist) ||
		!bind("acl_get_fd_np", &api.aclGetFD) ||
		!bind("acl_free", &api.aclFree) ||
		!bind("acl_get_entry", &api.aclGetEntry) ||
		!bind("acl_get_tag_type", &api.aclGetTagType) ||
		!bind("acl_get_permset_mask_np", &api.aclGetPermMask) ||
		!bind("acl_get_flagset_np", &api.aclGetFlagset) ||
		!bind("acl_get_flag_np", &api.aclGetFlag) ||
		!bind("acl_get_qualifier", &api.aclGetQualifier) ||
		!bind("mbr_uid_to_uuid", &api.mbrUIDToUUID) ||
		!bind("__error", &api.errno) {
		return nil, false
	}
	return api, true
}

func darwinACLAPIs() (*darwinACLAPI, bool) {
	darwinACLAPIOnce.Do(func() {
		darwinACLAPIValue, darwinACLAPIReady = initDarwinACLBindings()
	})
	return darwinACLAPIValue, darwinACLAPIReady
}
