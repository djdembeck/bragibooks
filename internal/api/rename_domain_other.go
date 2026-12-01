//go:build !linux

package api

// sameRenameDomain cannot be positively established off Linux with the
// available primitives, so the caller captures the content digest. That is
// fail-safe: the digest only enables a verified adoption after a copy, and a
// missing digest leaves the record fail-closed as before.
func sameRenameDomain(srcPath, completedDir string) bool {
	return false
}
