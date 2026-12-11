//go:build linux || darwin

package audio

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func fileIdentityAt(dir *os.File, name string) (fileID, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fileID{}, false
	}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileID{}, false
	}
	return fileID{lo: stat.Ino, hi: uint64(stat.Dev)}, true
}

// fileIdentityAtWithStat returns the no-follow stat WITH the identity that
// stat describes (finding #10). The identity and the stat come from ONE
// fstatat no-follow observation, so they always describe the same entry: a
// concurrent writer that substitutes one entry for another cannot make the
// identity describe one entry while the stat describes a different one. The
// caller records the stat as the publication evidence bound to this identity.
func fileIdentityAtWithStat(dir *os.File, name string) (fileID, os.FileInfo, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fileID{}, nil, false
	}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileID{}, nil, false
	}
	id := fileID{lo: stat.Ino, hi: uint64(stat.Dev)}
	info := symlinkFileInfo{name: name, stat: stat}
	return id, &info, true
}

// symlinkFileInfo is the minimal os.FileInfo for a no-follow fstatat result.
// It describes the entry the identity names, so the publication evidence
// (size + mtime) and the native FileID (inode, device) describe the SAME
// entry even when a concurrent writer substitutes one entry for another
// between two separate pathname lookups (finding #10).
type symlinkFileInfo struct {
	name string
	stat unix.Stat_t
}

func (fi *symlinkFileInfo) Name() string      { return fi.name }
func (fi *symlinkFileInfo) Size() int64       { return fi.stat.Size }
func (fi *symlinkFileInfo) Mode() os.FileMode { return os.FileMode(fi.stat.Mode) }
func (fi *symlinkFileInfo) ModTime() time.Time {
	// Convert to int64: on 32-bit Linux targets (linux/arm, linux/386) the
	// Timespec fields are int32, but time.Unix requires int64.
	return time.Unix(int64(fi.stat.Mtim.Sec), int64(fi.stat.Mtim.Nsec))
}
func (fi *symlinkFileInfo) IsDir() bool      { return fi.Mode().IsDir() }
func (fi *symlinkFileInfo) Sys() interface{} { return &fi.stat }

func targetIdentityAt(dir *os.File, name string) (fileID, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fileID{}, false
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fileID{}, false
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fileID{}, false
	}
	return fileID{lo: stat.Ino, hi: uint64(stat.Dev)}, true
}
