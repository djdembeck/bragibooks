//go:build windows

package api

import "os"

// openVerifiedInput opens rel against the verified root descriptor.
// Windows has no O_NOFOLLOW/O_NONBLOCK open flags: a named pipe opens
// without blocking on read (a blocking read-open waits for a writer,
// but the CreateFile used here does not), and the no-follow guarantee
// the Unix flags give comes from the caller's rooted Lstat — the same
// split openRootAnchored relies on. The plain rooted open is therefore
// the Windows-equivalent of the Unix nonblocking no-follow open.
func openVerifiedInput(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}
