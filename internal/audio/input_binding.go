package audio

import (
	"errors"
	"fmt"
	"os"
)

// NativeFileIDKey renders a native FileIdentity in the same string form the
// worker's outputFileID produces from the platform stat, so the review's
// captured FileID string can be compared against the identity read at the
// point of opening. On Unix FileIdentity carries {Low: Ino, High: Dev} and
// outputFileID renders "dev:<Dev>:ino:<Ino>" = "dev:<High>:ino:<Low>". On
// Windows FileIdentity carries the 128-bit FILE_ID {High, Low} plus the
// volume serial, and outputFileID renders "file-index:<High>:<Low>".
//
// The review capture (api.captureSourceIdentities) and the worker's
// point-of-opening check (verifyInputIdentities) BOTH render through this
// function, so the two sides compare the SAME native representation on every
// platform. On Windows the basic stat (Win32FileAttributeData) carries no
// FileIndexHigh/Low, so a stat-derived FileID would be empty while the
// handle-derived FileIdentityFor is nonempty (finding 4849598235); routing
// both sides through FileIdentityFor + NativeFileIDKey keeps them consistent.
func NativeFileIDKey(id FileIdentity) string {
	if id.Volume != 0 {
		return fmt.Sprintf("file-index:%d:%d", id.High, id.Low)
	}
	return fmt.Sprintf("dev:%d:ino:%d", id.High, id.Low)
}

// ReviewedInputIdentity is the reviewed stat identity of one engine input:
// the same (size, mod time, native file ID) triple the review captured and
// the worker's preflight check re-verified. It is the audio-package mirror of
// the worker's serialized identity, carried into RunJob so the point-of-
// opening check can compare the entry the engine is about to read against the
// entry the review bound to.
type ReviewedInputIdentity struct {
	Size    int64
	ModTime string
	FileID  string
}

// InputBinding binds one engine input to the stat identity the operator
// reviewed. The engine opens its inputs by pathname, so the review's identity
// check must stay bound THROUGH the engine's read: verifyInputIdentities runs
// at the point of opening (immediately before the engine child is launched),
// and a mismatch refuses the run before the engine can read a file that
// changed after review (finding 4849278899).
type InputBinding struct {
	Path     string
	Identity ReviewedInputIdentity
}

// verifyInputIdentities re-stats each binding's path and refuses when the
// entry is missing, is not a regular file, or no longer matches the reviewed
// identity. The native file ID is read through the platform's identity
// function (FileIdentityFor) so a same-path replacement (a new inode) is
// caught, not just a changed path. An empty binding list is a no-op: jobs
// without a reviewed identity (legacy rows, non-upgrade jobs) keep the
// existing behavior.
//
// Residual (finding 4849598247): this check and cmd.Start are two separate
// syscalls, so a concurrent writer with write access to an input directory
// can still swap a name's target between this verification and the engine
// child's own open. The engine opens its inputs by pathname, so binding at
// launch — immediately before cmd.Start — is the strongest enforcement the
// platform allows for an external subprocess; there is no handle-relative
// open the child could inherit. The window is documented, not closed.
func verifyInputIdentities(bindings []InputBinding) error {
	for _, binding := range bindings {
		if binding.Path == "" {
			continue
		}
		info, err := os.Lstat(binding.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("input %q is no longer available; start a new review to process the current inputs", binding.Path)
			}
			return fmt.Errorf("inspect input %q: %w", binding.Path, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("input %q is not a regular file; start a new review to process the current inputs", binding.Path)
		}
		native, ok := FileIdentityFor(binding.Path, info)
		if !ok {
			return fmt.Errorf("input %q identity is unavailable; start a new review to process the current inputs", binding.Path)
		}
		if info.Size() != binding.Identity.Size ||
			info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z") != binding.Identity.ModTime ||
			NativeFileIDKey(native) != binding.Identity.FileID {
			return fmt.Errorf("input %q changed after review; start a new review to process the updated files", binding.Path)
		}
	}
	return nil
}
