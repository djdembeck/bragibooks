//go:build !windows

package api

import (
	"os"

	"golang.org/x/sys/unix"
)

// openVerifiedInput opens rel against the verified root descriptor
// (openat, O_NOFOLLOW|O_NONBLOCK), the same rooted nonblocking pattern
// as the audio file-mode read helper (openPartInDir): the entry is
// bound to the file at open time and a FIFO swapped in at the name
// opens without blocking the worker, so the descriptor's own type is
// what the caller's fstat checks refuse. No unsafe path resolution
// happens on this platform: the open is relative to the root's own
// descriptor.
func openVerifiedInput(root *os.Root, rel string) (*os.File, error) {
	return root.OpenFile(rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}
