package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
)

type movedSourceProvenance struct {
	Root     string             `json:"root"`
	Relative string             `json:"relative"`
	Identity audio.FileIdentity `json:"identity"`
}

// reprocessContentEvidence is the transient content binding captured from the
// already-verified reprocess input handle before the engine starts: the
// digest and size of the exact bytes the engine is authorized to consume. It
// is never persisted — a crash before the post-run reconciliation simply
// leaves the next reprocess failing closed, exactly as it did before this
// evidence existed.
type reprocessContentEvidence struct {
	Digest [sha256.Size]byte
	Size   int64
	Valid  bool
}

// verifyMovedSource validates the rooted, no-follow path and its saved identity.
func verifyMovedSource(p movedSourceProvenance) (string, audio.FileIdentity, error) {
	path, identity, _, err := verifyMovedSourceContent(context.Background(), p, false)
	return path, identity, err
}

// verifyMovedSourceContent validates the rooted, no-follow path and its saved
// identity and, when capture is set, streams a digest from the SAME verified
// regular-file handle: the handle's identity must equal the Lstat identity
// before and after the read, so the digest describes the file the engine is
// authorized to consume. A capture failure is logged and leaves the evidence
// invalid (the run still proceeds); verification itself still fails closed.
func verifyMovedSourceContent(ctx context.Context, p movedSourceProvenance, capture bool) (string, audio.FileIdentity, reprocessContentEvidence, error) {
	rootPath := p.Root
	rawRelative := p.Relative
	if rootPath == "" || rawRelative == "" || !filepath.IsLocal(rawRelative) {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("invalid moved-source root or relative path")
	}
	rel := filepath.Clean(rawRelative)
	if rel == "." || filepath.IsAbs(rel) {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("invalid moved-source root or relative path")
	}
	canonical, err := filepath.EvalSymlinks(rootPath)
	if err != nil || !filepath.IsAbs(canonical) {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("moved-source root is unavailable")
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, err
	}
	defer root.Close()
	return verifyRootedMovedSource(ctx, root, canonical, rel, p.Identity, capture)
}

func verifyRootedMovedSource(ctx context.Context, root *os.Root, canonical, rel string, expected audio.FileIdentity, capture bool) (string, audio.FileIdentity, reprocessContentEvidence, error) {
	parts := strings.Split(rel, string(filepath.Separator))
	parent := ""
	for _, part := range parts[:len(parts)-1] {
		if parent == "" {
			parent = part
		} else {
			parent = filepath.Join(parent, part)
		}
		parentInfo, parentErr := root.Lstat(parent)
		if parentErr != nil || !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
			return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("moved-source parent is missing or is not a no-follow directory")
		}
	}
	fi, err := root.Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("moved source is missing or is not a regular no-follow file")
	}
	absolute := filepath.Join(canonical, rel)
	identity, ok := audio.FileIdentityFor(absolute, fi)
	if !ok {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("moved-source identity is unavailable")
	}
	if expected != (audio.FileIdentity{}) && !expected.Equal(identity) {
		return "", audio.FileIdentity{}, reprocessContentEvidence{}, errors.New("moved source changed since it was recorded")
	}
	var evidence reprocessContentEvidence
	if capture {
		captured, captureErr := digestVerifiedInput(ctx, root, absolute, rel, identity)
		if captureErr != nil {
			log.Printf("capture reprocess input digest for completion reconciliation: %v", captureErr)
		} else {
			evidence = captured
		}
	}
	return absolute, identity, evidence, nil
}

// digestVerifiedInput streams SHA-256 from the verified entry's own handle and
// binds it to the Lstat identity the caller just checked: the handle must name
// that same inode before and after the read, and the size must match the bytes
// streamed. The open is rooted and, on Unix, nonblocking, and the regular-file
// and identity verdicts come from the OPENED handle, not from the earlier
// Lstat: a FIFO swapped in at the name opens without blocking the worker
// (a blocking digest read would stall it — neither job cancellation nor the
// engine timeout can interrupt an open) and is refused by the descriptor's
// own type. The identity comparison rejects a swapped entry, so a pathname
// replacement cannot substitute the digested content.
func digestVerifiedInput(ctx context.Context, root *os.Root, absolute, rel string, expected audio.FileIdentity) (reprocessContentEvidence, error) {
	f, err := openVerifiedInput(root, rel)
	if err != nil {
		return reprocessContentEvidence{}, fmt.Errorf("open verified input: %w", err)
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return reprocessContentEvidence{}, err
	}
	handleID, ok := audio.FileIdentityFor(absolute, before)
	if !ok || !before.Mode().IsRegular() || !handleID.Equal(expected) {
		return reprocessContentEvidence{}, errors.New("verified input handle does not match its recorded identity")
	}
	h := sha256.New()
	buf := make([]byte, 64*1024)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return reprocessContentEvidence{}, err
		}
		read, readErr := f.Read(buf)
		if read > 0 {
			written, writeErr := h.Write(buf[:read])
			n += int64(written)
			if writeErr != nil {
				return reprocessContentEvidence{}, writeErr
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return reprocessContentEvidence{}, readErr
		}
	}
	if err := ctx.Err(); err != nil {
		return reprocessContentEvidence{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return reprocessContentEvidence{}, err
	}
	afterID, ok := audio.FileIdentityFor(absolute, after)
	if !ok || !afterID.Equal(handleID) || after.Size() != n || before.Size() != n {
		return reprocessContentEvidence{}, errors.New("verified input changed while its digest was captured")
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return reprocessContentEvidence{Digest: sum, Size: n, Valid: true}, nil
}

// movedProvenanceForJob resolves current and path-only branch-era provenance.
func movedProvenanceForJob(args jobArgs) (*movedSourceProvenance, string, error) {
	if args.MovedSource != nil {
		p := *args.MovedSource
		if p.Identity == (audio.FileIdentity{}) {
			return nil, "", errors.New("moved-source identity is missing")
		}
		path, identity, err := verifyMovedSource(p)
		if err != nil {
			return nil, "", err
		}
		p.Identity = identity
		return &p, path, nil
	}
	if args.MovedSourcePath != "" {
		legacy, path, err := legacyMovedProvenance(args)
		if err == nil {
			return legacy, path, nil
		}
		if args.ReprocessInput == nil {
			return nil, "", err
		}
	}
	if args.ReprocessInput != nil {
		p := *args.ReprocessInput
		if p.Identity == (audio.FileIdentity{}) {
			return nil, "", errors.New("reprocess input identity is missing")
		}
		path, identity, err := verifyMovedSource(p)
		if err != nil {
			return nil, "", err
		}
		if len(args.SrcPaths) != 1 || filepath.Clean(path) != filepath.Clean(args.SrcPaths[0]) {
			return nil, "", errors.New("reprocess input provenance does not match the frozen source path")
		}
		p.Identity = identity
		return &p, path, nil
	}
	return nil, "", nil
}

type completedEntryProbe struct {
	Known     bool
	Present   bool
	Identity  audio.FileIdentity
	Directory os.FileInfo // nil when the directory did not exist
}

// probeCompletedEntry records whether the candidate was absent or its rooted
// identity before the engine runs. An uncertain probe cannot authorize digest
// adoption because the engine may leave a preexisting entry untouched.
func probeCompletedEntry(rootPath, relative string) completedEntryProbe {
	if rootPath == "" || relative == "" || !filepath.IsLocal(relative) {
		return completedEntryProbe{}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		if os.IsNotExist(err) {
			return completedEntryProbe{Known: true}
		}
		return completedEntryProbe{}
	}
	defer root.Close()
	directory, err := root.Stat(".")
	if err != nil {
		return completedEntryProbe{}
	}
	info, err := root.Lstat(filepath.Clean(relative))
	if err != nil {
		if os.IsNotExist(err) {
			return completedEntryProbe{Known: true, Directory: directory}
		}
		return completedEntryProbe{}
	}
	if !info.Mode().IsRegular() {
		return completedEntryProbe{}
	}
	absolute := filepath.Join(rootPath, filepath.Clean(relative))
	identity, ok := audio.FileIdentityFor(absolute, info)
	if !ok {
		return completedEntryProbe{}
	}
	return completedEntryProbe{Known: true, Present: true, Identity: identity, Directory: directory}
}

// reconcileReprocessInputAfterRun re-points a successful run's verified
// reprocess input at the engine's completed-directory entry. It keeps an
// identity-matched rename and adopts a copied relocation only when the
// candidate's digest matches the input and the candidate was not already
// present with the same identity before the run.
func reconcileReprocessInputAfterRun(in movedSourceProvenance, srcPaths []string, completedDir string, evidence reprocessContentEvidence, before completedEntryProbe) (movedSourceProvenance, []string, bool) {
	if completedDir == "" || len(srcPaths) != 1 || in.Identity == (audio.FileIdentity{}) {
		return in, srcPaths, false
	}
	if _, _, err := verifyMovedSource(in); err == nil {
		// The input is still at its verified location: the engine did not
		// relocate it, so the recorded provenance stays authoritative.
		return in, srcPaths, false
	}
	base := filepath.Base(filepath.Clean(srcPaths[0]))
	if path, identity, err := verifyMovedSource(movedSourceProvenance{Root: completedDir, Relative: base, Identity: in.Identity}); err == nil {
		return adoptCompletedEntry(path, identity)
	}
	if !before.Known || !evidence.Valid {
		return in, srcPaths, false
	}
	canonical, err := filepath.EvalSymlinks(completedDir)
	if err != nil || !filepath.IsAbs(canonical) || filepath.Join(canonical, base) == filepath.Clean(srcPaths[0]) {
		return in, srcPaths, false
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return in, srcPaths, false
	}
	defer root.Close()
	// Compare the directory held open for readback, not a second lookup of
	// the completed directory path.
	candidateParent, err := root.Stat(".")
	if err != nil || (before.Directory != nil && !os.SameFile(before.Directory, candidateParent)) {
		return in, srcPaths, false
	}
	sourceParent, err := os.Stat(filepath.Dir(srcPaths[0]))
	if err != nil || os.SameFile(sourceParent, candidateParent) {
		return in, srcPaths, false
	}
	path, identity, readback, err := verifyRootedMovedSource(context.Background(), root, canonical, base, audio.FileIdentity{}, true)
	if err != nil || !readback.Valid || readback.Size != evidence.Size || readback.Digest != evidence.Digest {
		return in, srcPaths, false
	}
	if before.Present && before.Identity.Equal(identity) {
		return in, srcPaths, false
	}
	return adoptCompletedEntry(path, identity)
}

// adoptCompletedEntry persists the canonical root/entry of the verified
// completed file with its ACTUAL identity (a cross-device copy changed it).
func adoptCompletedEntry(path string, identity audio.FileIdentity) (movedSourceProvenance, []string, bool) {
	return movedSourceProvenance{
		Root:     filepath.Dir(path),
		Relative: filepath.Base(path),
		Identity: identity,
	}, []string{path}, true
}

func legacyMovedProvenance(args jobArgs) (*movedSourceProvenance, string, error) {
	legacy := args.MovedSourcePath
	if legacy == "" || len(args.SrcPaths) != 1 {
		return nil, "", nil
	}
	rootPath := args.OutputDir
	if rootPath == "" {
		return nil, "", errors.New("legacy moved-source record has no frozen root")
	}
	canonical, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return nil, "", errors.New("legacy moved-source root is unavailable")
	}
	abs, err := filepath.Abs(legacy)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(canonical, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", errors.New("legacy moved source is outside its frozen root")
	}
	p := movedSourceProvenance{Root: canonical, Relative: rel}
	path, identity, err := verifyMovedSource(p)
	if err != nil {
		return nil, "", err
	}
	p.Identity = identity
	return &p, path, nil
}
