//go:build windows

package audio

// inodeOf on Windows: the identity check is skipped. Windows file identity
// (the 64-bit file ID) is not needed here — symlink mode's source-identity
// guard is a Unix concern (a same-path, new-inode replacement is the race
// it closes), and degrading to "identity unknown" keeps the mode working
// with the path-based checks only.
func inodeOf(path string) (ino uint64, ok bool) {
	return 0, false
}
