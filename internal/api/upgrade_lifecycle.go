package api

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func upgradeDestination(action *upgradeJobAction) string {
	if action == nil {
		return ""
	}
	return action.DestinationPath
}

func sameUpgradePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return resolveOutputPath(filepath.Clean(a)) == resolveOutputPath(filepath.Clean(b))
}

type mediaRecoveryBackup struct {
	Original string
	Dir      string
	Path     string
	// Root is the authorized output root that pinned this backup's path at
	// pin time. Every lifecycle mutation on the backup re-opens this root and
	// re-validates containment before the operation, so a principal with
	// write access to the output tree cannot rename a parent component
	// between operations and redirect the file operation outside the
	// authorized tree (N08).
	Root string
	// Identity is the stat snapshot of the retired candidate, re-checked
	// before restore so a changed recovery copy is never moved back over
	// live media.
	Identity OutputFileIdentity
}

// openBackupAnchor opens the backup's authorized output root and re-validates
// that the recovery copy and its original path are still contained by it. A
// backup without a recorded root anchor (an older job record) cannot be
// re-anchored, so the mutation refuses rather than proceeding unanchored.
func (b *mediaRecoveryBackup) openBackupAnchor() (*os.Root, error) {
	if b == nil || b.Root == "" || b.Original == "" {
		return nil, errors.New("recovery copy has no authorized output root anchor")
	}
	if !filepath.IsAbs(b.Root) {
		return nil, fmt.Errorf("output root %q is not absolute", b.Root)
	}
	descriptor, err := openLifecycleRoot(filepath.Clean(b.Root))
	if err != nil {
		return nil, fmt.Errorf("open output root %s: %w", b.Root, err)
	}
	// The caller that proceeds with a mutation MUST defer descriptor.Close()
	// on the returned handle (D20/D31): the handle is the binding the
	// rooted operations below use, and the lifecycle operations run through
	// root-relative names so a renamed or symlink-swapped ancestor cannot
	// re-resolve a path outside the authorized tree (D21).
	for _, path := range []string{b.Original, b.Path} {
		if path == "" {
			continue
		}
		if !outputPathContains(filepath.Clean(b.Root), filepath.Clean(path)) {
			descriptor.Close()
			return nil, fmt.Errorf("path %q is outside the output root %s", path, b.Root)
		}
	}
	return descriptor, nil
}

// rootedName converts an absolute path under root to the root-relative name
// the os.Root operations accept. A path outside root is refused: the rooted
// operations are the D21 binding for every backup/restore/retirement mutation,
// so an absolute path that re-resolves a renamed or symlink-swapped ancestor
// never reaches them.
func rootedName(root, path string) (string, error) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q is not absolute", path)
	}
	if !outputPathContains(root, path) {
		return "", fmt.Errorf("path %q is outside the output root %s", path, root)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the output root %s", path, root)
	}
	if rel == "." {
		return "", errors.New("path is the output root itself")
	}
	return filepath.ToSlash(rel), nil
}

// rootedRemove removes an absolute path through the opened root handle, so
// the removal is bound to the authorized tree instead of re-resolving a
// renamed ancestor by name (D21). A recovery-directory removal failure is a
// cleanup report, never a failure of the operation that preceded it (D24).
func rootedRemove(root *os.Root, path string) error {
	name, err := rootedName(root.Name(), path)
	if err != nil {
		return err
	}
	return root.Remove(name)
}

// rootedRenameNoReplace moves src to dst through the opened root handle with
// the platform's atomic no-replace primitive (D21, D38): both endpoints are
// resolved root-relative, so a renamed or symlink-swapped ancestor cannot
// re-resolve either path outside the authorized tree, and the kernel refuses
// an occupied destination instead of the fallback overwriting it. The handle
// must be the one openBackupAnchor returned and validated.
func rootedRenameNoReplace(root *os.Root, src, dst string) error {
	srcName, err := rootedName(root.Name(), src)
	if err != nil {
		return err
	}
	dstName, err := rootedName(root.Name(), dst)
	if err != nil {
		return err
	}
	return renameNoReplaceRooted(root, srcName, dstName)
}

// rootedLstat inspects an absolute path through the opened root handle: the
// descriptor binds the stat to the authorized tree, so a path that a writer
// redirected outside the root is refused instead of followed (D21).
func rootedLstat(root *os.Root, path string) (os.FileInfo, error) {
	name, err := rootedName(root.Name(), path)
	if err != nil {
		return nil, err
	}
	return root.Lstat(name)
}

func upgradeCandidateRecoveryPath(jobID string, candidate candidateIdentity, index int) string {
	dir := fmt.Sprintf(".bragibooks-upgrade-recovery-%s-%d", jobID, index)
	return filepath.Join(filepath.Dir(filepath.Clean(candidate.Path)), dir, "media")
}

func upgradeOutputRecoveryPath(jobID, destination string) string {
	dir := fmt.Sprintf(".bragibooks-upgrade-recovery-%s-output", jobID)
	return filepath.Join(filepath.Dir(filepath.Clean(destination)), dir, "new-output")
}

func assignUpgradeRecoveryPaths(jobID string, action *upgradeJobAction) {
	if action == nil {
		return
	}
	action.OutputRecoveryPath = upgradeOutputRecoveryPath(jobID, action.DestinationPath)
	if action.Replace != nil {
		action.Replace.RecoveryPath = upgradeCandidateRecoveryPath(jobID, *action.Replace, 0)
	}
	for i := range action.Retire {
		action.Retire[i].RecoveryPath = upgradeCandidateRecoveryPath(jobID, action.Retire[i], i+1)
	}
}

func backupUpgradeCandidate(root string, candidate candidateIdentity) (*mediaRecoveryBackup, error) {
	path, err := pinUpgradePath(root, candidate.Path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("candidate %q is unavailable: %w", candidate.Path, err)
	}
	if !info.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(path, info)) {
		return nil, fmt.Errorf("candidate %q changed before it could be retired", candidate.Path)
	}
	if candidate.RecoveryPath == "" || filepath.Dir(filepath.Clean(candidate.RecoveryPath)) == filepath.Dir(path) {
		return nil, fmt.Errorf("candidate %q has no valid job-scoped recovery path", candidate.Path)
	}
	recoveryPath, err := pinUpgradePath(root, candidate.RecoveryPath)
	if err != nil {
		return nil, err
	}
	// Every mutation below runs through the OPENED ROOT handle, never the
	// absolute pathnames pinUpgradePath returned: a concurrent writer with
	// access to an output parent can redirect an absolute os.Mkdir/os.Rename
	// after containment was checked, and an absolute rename can overwrite an
	// occupied recovery entry on Unix. The rooted operations resolve both
	// endpoints root-relative (D21) and the platform's atomic no-replace
	// primitive refuses an occupied destination instead of overwriting it
	// (D38). An unopenable root refuses the backup instead of falling back
	// to unanchored mutations (the D21 binding for every backup/restore/
	// retirement mutation).
	rootHandle, err := openLifecycleRoot(filepath.Clean(root))
	if err != nil {
		return nil, fmt.Errorf("open output root %s: %w", root, err)
	}
	defer rootHandle.Close()
	dir := filepath.Dir(recoveryPath)
	dirName, err := rootedName(rootHandle.Name(), dir)
	if err != nil {
		return nil, err
	}
	created := false
	if err := rootHandle.Mkdir(dirName, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create recovery directory %q: %w", dir, err)
		}
		dirInfo, statErr := rootHandle.Lstat(dirName)
		if statErr != nil || !dirInfo.IsDir() {
			return nil, fmt.Errorf("recovery directory %q is occupied", dir)
		}
	} else {
		created = true
	}
	backup := &mediaRecoveryBackup{Original: path, Dir: dir, Path: recoveryPath, Root: root, Identity: candidate.Identity}
	if err := rootedRenameNoReplace(rootHandle, path, backup.Path); err != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("move candidate %q into recovery: recovery path %q is occupied", candidate.Path, backup.Path)
		}
		return nil, fmt.Errorf("move candidate %q into recovery: %w", candidate.Path, err)
	}
	moved, err := rootedLstat(rootHandle, backup.Path)
	if err != nil || !moved.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(backup.Path, moved)) {
		cause := "moved candidate identity changed"
		if err != nil {
			cause = err.Error()
		}
		// The rename succeeded but the moved file is not what the candidate
		// recorded: restore the original path by rename (no hard links) when
		// it is free; keep the recovery copy visible otherwise.
		if _, statErr := rootedLstat(rootHandle, path); errors.Is(statErr, os.ErrNotExist) {
			if err != nil {
				return nil, fmt.Errorf("candidate %q changed while moving (%s); recoverable media remains at %s", candidate.Path, cause, backup.Path)
			}
			if restoreErr := restoreBackupNoReplace(backup, path, moved); restoreErr != nil {
				return nil, fmt.Errorf("candidate %q changed while moving (%s); %v", candidate.Path, cause, restoreErr)
			}
			return nil, fmt.Errorf("candidate %q changed while moving; original path restored", candidate.Path)
		}
		return nil, fmt.Errorf("candidate %q changed while moving (%s); recoverable media remains at %s", candidate.Path, cause, backup.Path)
	}
	return backup, nil
}

// pinUpgradePath resolves path and refuses a symlink anywhere below its
// configured root. The recovery directory is created inside the root, so a
// renamed component would let an external writer redirect every lifecycle
// operation (backup, restore, retire) to a file outside the authorized tree.
func pinUpgradePath(root, path string) (string, error) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q is not absolute", path)
	}
	if !outputPathContains(root, path) {
		return "", fmt.Errorf("path %q is outside the configured output root %s", path, root)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve output root %s: %w", root, err)
	}
	canonical := resolveOutputPath(path)
	if !outputPathContains(resolvedRoot, canonical) {
		return "", fmt.Errorf("path %q escapes output root %s through a symlink", path, root)
	}
	return canonical, nil
}

// restoreBackupNoReplace moves the recovery copy back to the original path
// without following symlinks and without hard links, so a volume that
// refuses link(2) can still restore prior media. An occupied or changed
// destination is refused and the recovery copy is kept. The move is an
// ATOMIC no-replace rename performed through the opened root handle
// (rootedRenameNoReplace), not a check-then-rename: a concurrent writer
// that creates the destination between the absence check below and the move
// cannot have its file overwritten — the kernel refuses the move and the
// recovery copy stays put. Both endpoints are resolved root-relative
// (D21, D38): the rename cannot re-resolve a renamed ancestor or follow a
// symlink-swapped component outside the authorized tree.
func restoreBackupNoReplace(backup *mediaRecoveryBackup, destination string, info os.FileInfo) error {
	if backup == nil {
		return errors.New("cannot restore prior media without a recovery copy")
	}
	// Re-validate containment through the authorized root anchor before any
	// mutation: a renamed parent component must not redirect the restore
	// outside the authorized tree (N08). The opened handle is the binding
	// for the rooted operations below (D20/D31).
	root, err := backup.openBackupAnchor()
	if err != nil {
		return fmt.Errorf("cannot re-validate the authorized output root before restoring %s: %w; recovery copy remains at %s", destination, err, backup.Path)
	}
	defer root.Close()
	if _, err := rootedLstat(root, destination); err == nil {
		return fmt.Errorf("cannot restore prior media to occupied path %s; recovery copy remains at %s", destination, backup.Path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot inspect restore path %s: %w; recovery copy remains at %s", destination, err, backup.Path)
	}
	if err := rootedRenameNoReplace(root, backup.Path, destination); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("cannot restore prior media to occupied path %s; recovery copy remains at %s", destination, backup.Path)
		}
		return fmt.Errorf("restore prior media to %s: %w; recovery copy remains at %s", destination, err, backup.Path)
	}
	moved, err := rootedLstat(root, destination)
	if err != nil || !moved.Mode().IsRegular() || !os.SameFile(info, moved) {
		return fmt.Errorf("restored media at %s changed identity during restore; recovery copy is gone", destination)
	}
	// The prior media is restored at this point. Recovery-directory cleanup
	// is separated from the restore result (E2/D24): the restore SUCCEEDED,
	// so a cleanup failure must never turn it into a failure. It is logged
	// and the restore is reported as successful; the caller's own
	// new-output report covers the retained artifact path.
	if err := rootedRemove(root, backup.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("upgrade recovery: prior media restored to %s but recovery directory %s could not be removed: %v", destination, backup.Dir, err)
	}
	return nil
}

func (b *mediaRecoveryBackup) restore() error {
	if b == nil {
		return nil
	}
	info, err := os.Lstat(b.Path)
	if err != nil {
		return fmt.Errorf("cannot inspect recovery copy %s: %w; prior media was not restored", b.Path, err)
	}
	if !info.Mode().IsRegular() || !sameOutputIdentity(b.Identity, outputFileIdentity(b.Path, info)) {
		return fmt.Errorf("recovery copy %s no longer matches the retired candidate; prior media was not restored", b.Path)
	}
	if err := restoreBackupNoReplace(b, b.Original, info); err != nil {
		return err
	}
	return nil
}

// retire removes a recovery copy after the replacement has completed. The
// removal runs through the opened root handle (D21), so a renamed ancestor
// cannot redirect it outside the authorized tree. Before the removal, the
// recovery copy's identity is verified against the retired candidate's
// recorded identity: a changed recovery entry is never permanently deleted,
// even though rooting limits WHERE cleanup happens — rooting says nothing
// about WHICH file is removed. If cleanup fails, the old media remains
// hidden at the reported recovery path; it is never discarded as part of
// rollback.
func (b *mediaRecoveryBackup) retire() error {
	if b == nil {
		return nil
	}
	// Re-validate containment through the authorized root anchor before the
	// retire removes anything: a renamed parent component must not redirect
	// the removal outside the authorized tree (N08).
	root, err := b.openBackupAnchor()
	if err != nil {
		return fmt.Errorf("cannot re-validate the authorized output root before retiring %s: %w; retired media remains recoverable at %s", b.Path, err, b.Path)
	}
	defer root.Close()
	// The startup-cleanup path (retireUpgradeJobBackups) already checks the
	// recovery copy's identity before retiring; make that an invariant of
	// retire itself: the live completion path calls finishUpgradeLifecycle
	// after the encode and job commit, and a recovery entry changed in the
	// window between commit and retire must not be permanently deleted.
	// A MISSING recovery copy is the already-retired state: the copy is
	// skipped and the removal below never runs, so an absent copy that
	// becomes occupied between the absence check and the removal cannot
	// have an entry the retire never inspected deleted (finding #5). A
	// PRESENT copy that no longer matches the candidate's recorded identity
	// is refused.
	if info, err := rootedLstat(root, b.Path); err == nil {
		if !sameOutputIdentity(b.Identity, outputFileIdentity(b.Path, info)) {
			return fmt.Errorf("recovery copy %s no longer matches the retired candidate; it was left untouched", b.Path)
		}
		if err := rootedRemove(root, b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("retired media remains recoverable at %s: %w", b.Path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect recovery copy %s before retiring: %w; retired media remains recoverable at %s", b.Path, err, b.Path)
	}
	if err := rootedRemove(root, b.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("retired media recovery directory remains at %s: %w", b.Dir, err)
	}
	return nil
}

func validateCandidateForJob(ctx context.Context, index *OutputIndexService, expected candidateIdentity) error {
	if index == nil {
		return errors.New("output index is unavailable for confirmed media action")
	}
	current, err := index.RevalidateCandidate(ctx, expected.ID)
	if err != nil {
		return fmt.Errorf("candidate %q is no longer safe to use: %w", expected.ID, err)
	}
	if current.Path != expected.Path || current.Root != expected.Root || !sameOutputIdentity(current.Identity, expected.Identity) {
		return fmt.Errorf("candidate %q changed before use", expected.ID)
	}
	return nil
}

func pathMatchesUpgradeInputs(path string, inputs []string) bool {
	for _, input := range inputs {
		if abs, err := filepath.Abs(input); err == nil && sameUpgradePath(abs, path) {
			return true
		}
	}
	return false
}

func prepareUpgradeLifecycle(ctx context.Context, index *OutputIndexService, jobID string, action *upgradeJobAction, inputs []string) (*mediaRecoveryBackup, error) {
	if action == nil {
		return nil, nil
	}
	destination := filepath.Clean(action.DestinationPath)
	if !filepath.IsAbs(destination) {
		return nil, errors.New("confirmed output destination is not absolute")
	}
	if action.OutputRecoveryPath != upgradeOutputRecoveryPath(jobID, destination) {
		return nil, errors.New("confirmed output recovery path does not match its job")
	}
	allInputs := append(append([]string(nil), inputs...), action.BatchInputs...)
	if pathMatchesUpgradeInputs(destination, allInputs) {
		return nil, fmt.Errorf("cannot publish output over an input source at %s", destination)
	}
	candidates := make([]candidateIdentity, 0, len(action.Retire)+1)
	if action.Replace != nil {
		candidate := *action.Replace
		if !candidate.Exact || !sameUpgradePath(candidate.Path, destination) {
			return nil, errors.New("replacement candidate does not match the confirmed exact destination")
		}
		if candidate.RecoveryPath != upgradeCandidateRecoveryPath(jobID, candidate, 0) {
			return nil, errors.New("replacement recovery path does not match its job")
		}
		candidates = append(candidates, candidate)
	}
	for i, candidate := range action.Retire {
		if candidate.Exact {
			return nil, fmt.Errorf("exact destination candidate %q must be selected for replacement", candidate.ID)
		}
		if candidate.RecoveryPath != upgradeCandidateRecoveryPath(jobID, candidate, i+1) {
			return nil, fmt.Errorf("retirement recovery path for candidate %q does not match its job", candidate.ID)
		}
		candidates = append(candidates, candidate)
	}
	for _, candidate := range candidates {
		if pathMatchesUpgradeInputs(candidate.Path, allInputs) {
			return nil, fmt.Errorf("cannot replace or retire an input source at %s", candidate.Path)
		}
	}

	if len(action.Retire) > 0 && index == nil {
		return nil, errors.New("cannot retire separate copies because output index is unavailable")
	}
	if action.Replace != nil || len(action.Retire) > 0 {
		if index == nil {
			return nil, errors.New("output index is unavailable for confirmed media action")
		}
		for _, candidate := range candidates {
			if err := validateCandidateForJob(ctx, index, candidate); err != nil {
				return nil, err
			}
		}
	}
	if action.Replace == nil {
		if _, err := os.Lstat(destination); err == nil {
			return nil, fmt.Errorf("planned destination %q appeared after review and was not explicitly selected for replacement", destination)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect planned destination %q: %w", destination, err)
		}
		return nil, nil
	}
	root, err := candidateOutputRoot(index, *action.Replace)
	if err != nil {
		return nil, err
	}
	return backupUpgradeCandidate(root, *action.Replace)
}

// candidateOutputRoot resolves the configured output root that authorizes a
// lifecycle operation on candidate. A candidate without a pinned root falls
// back to the index's current root lookup; an unresolvable root refuses the
// operation instead of guessing (C23).
func candidateOutputRoot(index *OutputIndexService, candidate candidateIdentity) (string, error) {
	if candidate.OutputRoot != "" {
		return candidate.OutputRoot, nil
	}
	if index == nil {
		return "", fmt.Errorf("output index is unavailable to pin candidate %q", candidate.Path)
	}
	root := index.outputRootForPath(candidate.Path)
	if root == "" {
		return "", fmt.Errorf("candidate %q is outside every configured output root", candidate.Path)
	}
	return root, nil
}

func retireUpgradeCopies(ctx context.Context, index *OutputIndexService, action *upgradeJobAction) ([]*mediaRecoveryBackup, error) {
	if action == nil || len(action.Retire) == 0 {
		return nil, nil
	}
	backups := make([]*mediaRecoveryBackup, 0, len(action.Retire))
	if index == nil {
		return backups, errors.New("cannot retire separate copies because output index is unavailable")
	}
	for _, candidate := range action.Retire {
		if err := validateCandidateForJob(ctx, index, candidate); err != nil {
			return backups, err
		}
		root, err := candidateOutputRoot(index, candidate)
		if err != nil {
			return backups, err
		}
		backup, err := backupUpgradeCandidate(root, candidate)
		if err != nil {
			return backups, err
		}
		backups = append(backups, backup)
	}
	return backups, nil
}

func restoreUpgradeBackups(backups []*mediaRecoveryBackup) []string {
	var failures []string
	for i := len(backups) - 1; i >= 0; i-- {
		if err := backups[i].restore(); err != nil {
			failures = append(failures, err.Error())
		}
	}
	return failures
}

// errSymlinkReferentUnresolved marks a rebase failure caused by a referent
// that no longer resolves (moved or removed). Restart recovery may adopt an
// already-installed artifact for that case only; an authorization failure
// must still refuse, or recovery would retire the published link around a
// target the install-time bound rejected.
var errSymlinkReferentUnresolved = errors.New("symlink referent unresolved")

// rebaseSymlinkTargetForRecovery recomputes a relocated symlink's RELATIVE
// target so it still resolves from the recovery directory (finding #9).
// applyFileMode creates the published link's target RELATIVE to the output
// directory (filepath.Rel(outputParentPath, canonicalSource), e.g.
// "../../source/source.m4a"). Renaming the link into a recovery subdirectory
// keeps the target string unchanged, so the target then resolves from the
// recovery directory instead of the original output directory — the link can
// point outside the tree or at a nonexistent path. This helper recomputes the
// relative target from the recovery directory's REAL location to the original
// target's RESOLVED location, so the relocated link stays readable.
//
// linkPath is the link's absolute path at its ORIGINAL location (before the
// move); recoveryDir is the recovery directory's absolute path (the link's
// new parent); root is the configured output root that authorizes the recovery
// location (the same root preserveProducedOutput opened); sourceRoots are the
// job's authorized source roots (the roots applyFileMode validated the
// symlink's source against when it published the link — see below). Returns
// the recomputed relative target, or an error when the link's target cannot
// be resolved or the rebased target would escape the authorized tree. The
// caller moves the link afterward.
func rebaseSymlinkTargetForRecovery(linkPath, recoveryDir, root string, sourceRoots []string) (string, error) {
	if linkPath == "" || recoveryDir == "" {
		return "", errors.New("cannot rebase a symlink target without the link path and recovery directory")
	}
	resolvedRecoveryDir, err := filepath.EvalSymlinks(filepath.Clean(recoveryDir))
	if err != nil {
		return "", fmt.Errorf("resolve recovery directory %s: %w", recoveryDir, err)
	}
	return rebaseSymlinkTargetForRecoveryAt(linkPath, resolvedRecoveryDir, root, sourceRoots)
}

// rebaseSymlinkTargetForRecoveryAt is rebaseSymlinkTargetForRecovery for a
// caller that already resolved — and pinned — the recovery directory, so the
// authorization cannot be computed against a parent other than the one the
// link entry is later inspected under.
func rebaseSymlinkTargetForRecoveryAt(linkPath, resolvedRecoveryDir, root string, sourceRoots []string) (string, error) {
	if linkPath == "" || resolvedRecoveryDir == "" {
		return "", errors.New("cannot rebase a symlink target without the link path and recovery directory")
	}
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", fmt.Errorf("read produced output %s symlink target: %w", linkPath, err)
	}
	// Resolve the original target so the rebase is computed from the location
	// the target was written for. An ABSOLUTE target resolves directly
	// (filepath.Join(originalParent, "/c/d") would append it beneath the
	// parent — "a/b/c/d" — resolving the WRONG file, finding #20). A RELATIVE
	// target resolves against the link's ORIGINAL parent.
	var resolvedTarget string
	if filepath.IsAbs(target) {
		resolvedTarget, err = filepath.EvalSymlinks(target)
	} else {
		originalParent := filepath.Dir(filepath.Clean(linkPath))
		resolvedTarget, err = filepath.EvalSymlinks(filepath.Join(originalParent, target))
	}
	if err != nil {
		// Only a MISSING referent may be resumed without it: permission,
		// symlink-loop, and I/O failures establish nothing about absence and
		// must stop recovery.
		if errors.Is(err, fs.ErrNotExist) {
			err = errors.Join(errSymlinkReferentUnresolved, err)
		}
		return "", fmt.Errorf("resolve produced output %s target %q: %w", linkPath, target, err)
	}
	rebased, err := filepath.Rel(resolvedRecoveryDir, resolvedTarget)
	if err != nil {
		return "", fmt.Errorf("compute relative target for recovery directory %s: %w", resolvedRecoveryDir, err)
	}
	// The bound that matters is ESCAPING THE AUTHORIZED TREE, not containing no
	// ".." at all (finding #21): filepath.Rel LEGITIMATELY returns
	// "../../source/book.m4b" when the target is inside the authorized output
	// root but outside the recovery directory — a valid recovery layout.
	// Validate that the rebased target, resolved from the recovery directory,
	// stays inside the authorized output root; keep rejecting genuinely
	// escaping targets.
	if rebased == "" || rebased == "." || filepath.IsAbs(rebased) {
		return "", fmt.Errorf("rebased target %q for recovery directory %s is not a safe relative path", rebased, resolvedRecoveryDir)
	}
	resolvedRebased, err := filepath.EvalSymlinks(filepath.Join(resolvedRecoveryDir, rebased))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = errors.Join(errSymlinkReferentUnresolved, err)
		}
		return "", fmt.Errorf("resolve rebased target %q for recovery directory %s: %w", rebased, resolvedRecoveryDir, err)
	}
	if root != "" {
		resolvedRoot, rerr := filepath.EvalSymlinks(filepath.Clean(root))
		if rerr != nil {
			return "", fmt.Errorf("resolve output root %s: %w", root, rerr)
		}
		// Finding #32: the bound is "inside the output root OR an authorized
		// source root", mirroring the bound applyFileMode enforced when it
		// PUBLISHED the link: applyFileMode validated the symlink's source
		// against the job's authorized source roots (captureFileModeSource:
		// every input must live inside one of them, and applyFileMode's
		// symlink mode required withinRoot(canonicalSourceRoot,
		// canonicalSource) — the resolved source may be inside a DIFFERENT
		// authorized source root than the one that selected it, and a source
		// root may sit entirely outside the output root). A Replace rollback
		// relocating such a link must accept precisely the targets
		// publication accepted, not a narrower output-root-only set: a
		// valid target rejected here would strand the old media in recovery
		// and fail the rollback. The containment check stays: a genuinely
		// unauthorized target is still rejected.
		if outputPathContains(resolvedRoot, resolvedRebased) {
			return rebased, nil
		}
		authorized := false
		for _, sourceRoot := range sourceRoots {
			if strings.TrimSpace(sourceRoot) == "" {
				continue
			}
			resolvedSourceRoot, serr := filepath.EvalSymlinks(filepath.Clean(sourceRoot))
			if serr != nil {
				continue
			}
			if outputPathContains(resolvedSourceRoot, resolvedRebased) {
				authorized = true
				break
			}
		}
		if !authorized {
			return "", fmt.Errorf("rebased target %q for recovery directory %s escapes the authorized output root %s and every authorized source root", rebased, resolvedRecoveryDir, root)
		}
	}
	return rebased, nil
}

// newRebaseStagingName generates a collision-safe staging name for the
// rebased link: dstName plus a ".rebase-tmp-" suffix carrying a random
// token (finding #34). The name is NEVER a fixed string a pre-existing
// entry could occupy, and the caller creates it EXCLUSIVELY through
// os.Root.Symlink (which fails when the name exists), so a legitimate file
// or symlink already at a staging name is never removed or overwritten.
func newRebaseStagingName(root *os.Root, dstName string) (string, error) {
	for range 8 {
		var random [12]byte
		if _, err := cryptorand.Read(random[:]); err != nil {
			return "", err
		}
		name := dstName + ".rebase-tmp-" + hex.EncodeToString(random[:])
		if _, err := root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not create a unique rebase staging name")
}

// rootEntryPath renders a root-relative name as an absolute path below the
// handle's root. The identity lookup opens the path on Windows, so it needs
// the absolute spelling; the path is a lookup input only, never a mutation
// target.
func rootEntryPath(root *os.Root, name string) string {
	return filepath.Join(root.Name(), filepath.FromSlash(name))
}

// verifyInstalledRebasedLink verifies that name holds exactly the staged
// recovery link: a symlink carrying rebasedTarget with the staged entry's own
// identity. A concurrent writer that replaced the installed entry is refused
// instead of being accepted (and later deleted) as this job's artifact.
func verifyInstalledRebasedLink(root *os.Root, name, rebasedTarget string, stagedIdentity OutputFileIdentity) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect installed recovery link %s: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("installed recovery link %s is not a symlink", name)
	}
	target, err := root.Readlink(name)
	if err != nil {
		return fmt.Errorf("read installed recovery link %s: %w", name, err)
	}
	if target != rebasedTarget {
		return fmt.Errorf("installed recovery link %s carries target %q instead of %q", name, target, rebasedTarget)
	}
	if !sameOutputIdentity(outputFileIdentity(rootEntryPath(root, name), info), stagedIdentity) {
		return fmt.Errorf("installed recovery link %s is not the staged artifact", name)
	}
	return nil
}

// retirePublishedSymlink vacates the destination after the recovery artifact
// is installed and verified: the published link is moved to a unique staging
// name inside the recovery directory, the moved entry is verified by identity
// against the publication evidence, and only then removed. A swap between the
// last pre-move check and the rename is therefore detected after the move:
// the entry is left at the staging name (reported) instead of being deleted
// as this job's output.
func retirePublishedSymlink(root *os.Root, srcName, dstName string, published OutputFileIdentity) error {
	// Re-validate the source immediately before the rename: the caller's
	// earlier check can be separated from this move by the recovery-link
	// work, and a destination replaced in the interval must not be displaced
	// from its path.
	current, err := root.Lstat(srcName)
	if err != nil || current.Mode()&os.ModeSymlink == 0 || !sameOutputIdentity(outputFileIdentity(rootEntryPath(root, srcName), current), published) {
		return errors.New("published output changed before it could be retired")
	}
	staged, err := newRebaseStagingName(root, dstName)
	if err != nil {
		return fmt.Errorf("allocate staging name: %w", err)
	}
	if err := renameNoReplaceRooted(root, srcName, staged); err != nil {
		return fmt.Errorf("move published output: %w", err)
	}
	moved, err := root.Lstat(staged)
	if err != nil || moved.Mode()&os.ModeSymlink == 0 || !sameOutputIdentity(outputFileIdentity(rootEntryPath(root, staged), moved), published) {
		// The entry moved out of the published path is not the published
		// link. It is NOT moved back: the staging name cannot be verified
		// against the entry that was moved, so installing it at the
		// published path could place a concurrent writer's entry there.
		// Leave it where it is and report the location.
		return fmt.Errorf("published output changed while it was moved to recovery; the moved entry is left at %s", staged)
	}
	if err := root.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("published output moved to %s but could not be removed: %w", staged, err)
	}
	return nil
}

// adoptInstalledSymlink completes an interrupted relocation: a previous
// attempt installed the rebased artifact at dstName and stopped before it
// vacated the published link at srcName. The occupant is adopted only when it
// is a symlink carrying the rebased target recomputed from the still-verified
// published link; any other occupant is refused, and the published link stays
// in place. The artifact is inspected through BOTH the rooted handle and the
// resolved recovery base the target was authorized against, and the two
// observations must name the same entry: the authorization base and the
// adopted link cannot refer to different trees. The parent is validated
// directly: the resolved base and the rooted lookup must both still be the
// directory pinned by dirInfo, so the child inode does not have to
// authenticate its parent. The link text therefore cannot be interpreted
// relative to a parent other than the one the target was authorized against.
// Adoption then retires the published link exactly as preserveProducedOutput
// does.
func adoptInstalledSymlink(root *os.Root, dirName string, dirInfo os.FileInfo, resolvedBase, srcName, dstName, rebasedTarget string, published OutputFileIdentity) error {
	info, err := root.Lstat(dstName)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return errors.New("recovery path occupant is not a symlink")
	}
	target, err := root.Readlink(dstName)
	if err != nil || target != rebasedTarget {
		return errors.New("recovery path occupant does not carry the rebased target")
	}
	// Inspect the same entry through the resolved base the target was
	// authorized against. A writer that redirects a recovery ancestor makes
	// the two lookups name different trees, and that refuses.
	baseArtifact := filepath.Join(resolvedBase, filepath.Base(dstName))
	baseInfo, err := os.Lstat(baseArtifact)
	if err != nil || baseInfo.Mode()&os.ModeSymlink == 0 || !os.SameFile(info, baseInfo) {
		return errors.New("recovery artifact changed while it was inspected")
	}
	if baseTarget, err := os.Readlink(baseArtifact); err != nil || baseTarget != rebasedTarget {
		return errors.New("recovery artifact does not carry the rebased target")
	}
	// Validate the resolved PARENT itself against the pinned identity: the
	// child inode does not authenticate its parent (a hard-linked symlink
	// can appear under another directory with the same text).
	baseDirInfo, err := os.Lstat(resolvedBase)
	if err != nil || !baseDirInfo.IsDir() || !os.SameFile(dirInfo, baseDirInfo) {
		return errors.New("recovery base changed while the artifact was inspected")
	}
	// The rooted lookup must also still reach the pinned directory.
	parentInfo, err := root.Lstat(dirName)
	if err != nil || !parentInfo.IsDir() || !os.SameFile(dirInfo, parentInfo) {
		return errors.New("recovery directory changed while the artifact was inspected")
	}
	return retirePublishedSymlink(root, srcName, dstName, published)
}

// resumeInterruptedSymlinkRelocation completes the relocation a stop left
// between the artifact install and the published-link move: src (the
// destination) still holds the published link and dst (the job's new-output
// path) already holds the rebased artifact. The artifact is adopted only when
// its link text equals the rebased target recomputed from the still-present
// published link; the target computation re-validates the rebased path against
// the authorized root and source roots. The recovery directory is pinned by a
// rooted Lstat, the resolved base is verified against that pin, and both
// authorization paths use the verified base, so the authorization and the
// artifact inspection share one parent.
func resumeInterruptedSymlinkRelocation(src, dst, recoveryDir, authorizedRoot string, sourceRoots []string, published OutputFileIdentity) error {
	rootHandle, err := openLifecycleRoot(authorizedRoot)
	if err != nil {
		return err
	}
	defer rootHandle.Close()
	dirName, err := rootedName(authorizedRoot, recoveryDir)
	if err != nil {
		return err
	}
	// Pin the recovery directory the target authorization resolves against
	// BEFORE computing it. The artifact is inspected later through the root
	// handle, so a replaced recovery ancestor must not make the adopted
	// link's text mean a different parent than the one that was authorized.
	// The pin is a rooted Lstat, never an open: a FIFO swapped in at the name
	// cannot block the synchronous startup recovery.
	dirInfo, err := rootHandle.Lstat(dirName)
	if err != nil {
		return err
	}
	if !dirInfo.IsDir() {
		return errors.New("recovery directory is not a directory")
	}
	resolvedRecoveryDir, err := filepath.EvalSymlinks(filepath.Clean(recoveryDir))
	if err != nil {
		return err
	}
	// The pinned rooted identity and the absolute resolved base are separate
	// lookups. Bind them BEFORE the base authorizes anything, so an ancestor
	// replaced between the two cannot make the authorization use one parent
	// while adoption inspects another. Lstat never opens the entry, so a FIFO
	// swapped in at the base cannot block synchronous startup recovery.
	baseInfo, err := os.Lstat(resolvedRecoveryDir)
	if err != nil {
		return err
	}
	if !baseInfo.IsDir() || !os.SameFile(dirInfo, baseInfo) {
		return errors.New("recovery directory changed before the target could be authorized")
	}
	srcName, err := rootedName(authorizedRoot, src)
	if err != nil {
		return err
	}
	dstName, err := rootedName(authorizedRoot, dst)
	if err != nil {
		return err
	}
	rebasedTarget, err := rebaseSymlinkTargetForRecoveryAt(src, resolvedRecoveryDir, authorizedRoot, sourceRoots)
	if err != nil {
		// Only a referent that moved or disappeared may fall back: an
		// authorization rejection (or an unusable recovery directory) must
		// refuse, or recovery would adopt and retire around a target the
		// install-time bound rejected.
		if !errors.Is(err, errSymlinkReferentUnresolved) {
			return err
		}
		// The published link's referent moved while the service was stopped.
		// The already-installed artifact must still be adopted — the prior
		// media is what recovery restores — so derive the installed target
		// from the link text, bounded by the target's nearest existing
		// ancestor.
		fallback, ok := resumeRebasedSymlinkTarget(src, resolvedRecoveryDir, authorizedRoot, sourceRoots)
		if !ok {
			return err
		}
		rebasedTarget = fallback
	}
	return adoptInstalledSymlink(rootHandle, dirName, dirInfo, resolvedRecoveryDir, srcName, dstName, rebasedTarget, published)
}

// resumeRebasedSymlinkTarget derives the relative target the install wrote
// from the published link's CURRENT target text, without requiring the
// referent to still resolve: restart recovery must adopt an already-installed
// artifact when the source media moved or disappeared while the service was
// stopped. resolvedRecoveryDir is the recovery directory already resolved and
// pinned by the caller, and the missing target is bounded through its nearest
// EXISTING ancestor, which must resolve inside the authorized output root or
// one of the job's source roots — a dangling target under a redirected
// ancestor is refused instead of
// adopted. A foreign entry carrying the identical text resolves from the same
// recovery directory to the same path, so adopting it is equivalent to
// adopting the artifact. ok is false when the link text cannot be read, the
// ancestor is outside the authorized trees, or the derived target is not a
// safe relative name.
func resumeRebasedSymlinkTarget(linkPath, resolvedRecoveryDir, authorizedRoot string, sourceRoots []string) (string, bool) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", false
	}
	resolvedTarget := filepath.Clean(target)
	base := ""
	if !filepath.IsAbs(target) {
		base, err = filepath.EvalSymlinks(filepath.Dir(filepath.Clean(linkPath)))
		if err != nil {
			return "", false
		}
		resolvedTarget = filepath.Join(base, target)
	}
	if !symlinkTargetAncestorAuthorized(target, base, authorizedRoot, sourceRoots) {
		return "", false
	}
	rebased, err := filepath.Rel(resolvedRecoveryDir, resolvedTarget)
	if err != nil || rebased == "" || rebased == "." || filepath.IsAbs(rebased) {
		return "", false
	}
	// The artifact text is derived LEXICALLY from the published target, so
	// authorizing that target alone does not establish where the installed
	// link resolves from its own parent. Authorize the exact text from the
	// recovery directory as well; adoption requires both.
	if !symlinkTargetAncestorAuthorized(rebased, resolvedRecoveryDir, authorizedRoot, sourceRoots) {
		return "", false
	}
	return rebased, true
}

// symlinkTargetAncestorAuthorized reports whether rawTarget's nearest existing
// ancestor lies inside the authorized output root or one of the job's source
// roots. rawTarget is walked component by component in filesystem order from
// base (the published link's resolved parent), or from the filesystem root for
// an absolute target, expanding each symlink BEFORE the components that follow
// it are applied. Lexical cleaning is never used for the check: with a
// symlinked component ahead of "..", cleaning would authorize a different
// ancestor than the one the referent actually resolves through. The walk stops
// at the first missing component, so a dangling target is authorized through
// its nearest existing ancestor.
func symlinkTargetAncestorAuthorized(rawTarget, base, authorizedRoot string, sourceRoots []string) bool {
	if strings.TrimSpace(authorizedRoot) == "" {
		return false
	}
	resolvedAncestor, ok := resolveExistingAncestor(rawTarget, base)
	if !ok {
		return false
	}
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Clean(authorizedRoot))
	if err != nil {
		return false
	}
	if outputPathContains(resolvedRoot, resolvedAncestor) {
		return true
	}
	for _, sourceRoot := range sourceRoots {
		if strings.TrimSpace(sourceRoot) == "" {
			continue
		}
		resolvedSourceRoot, serr := filepath.EvalSymlinks(filepath.Clean(sourceRoot))
		if serr != nil {
			continue
		}
		if outputPathContains(resolvedSourceRoot, resolvedAncestor) {
			return true
		}
	}
	return false
}

// resolveExistingAncestor walks rawTarget component by component, expanding a
// symlink in filesystem order and applying later ".." components to the
// already-resolved prefix, and returns the nearest existing ancestor. rawTarget
// is resolved from base unless it is absolute. The walk is bounded so a symlink
// loop refuses. ok is false for a resolution failure other than a missing
// component, or when the walk is exhausted.
func resolveExistingAncestor(rawTarget, base string) (string, bool) {
	var resolved string
	var queue []string
	if filepath.IsAbs(rawTarget) {
		volume := filepath.VolumeName(rawTarget)
		resolved = volume + string(filepath.Separator)
		queue = splitSymlinkTargetComponents(strings.TrimPrefix(rawTarget, volume))
	} else {
		resolved = base
		queue = splitSymlinkTargetComponents(rawTarget)
	}
	if resolved == "" {
		return "", false
	}
	for range 1024 {
		if len(queue) == 0 {
			return resolved, true
		}
		component := queue[0]
		queue = queue[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, component)
		info, err := os.Lstat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			return resolved, true
		} else if err != nil {
			return "", false
		}
		if info.Mode()&os.ModeSymlink == 0 {
			// Filesystem lookup refuses to traverse through a non-directory,
			// including a directory separator or "." left to consume; only a
			// final component may be a regular file.
			if len(queue) > 0 && !info.IsDir() {
				return "", false
			}
			resolved = candidate
			continue
		}
		linkTarget, err := os.Readlink(candidate)
		if err != nil {
			return "", false
		}
		if filepath.IsAbs(linkTarget) {
			volume := filepath.VolumeName(linkTarget)
			resolved = volume + string(filepath.Separator)
			linkTarget = strings.TrimPrefix(linkTarget, volume)
		}
		queue = append(splitSymlinkTargetComponents(linkTarget), queue...)
	}
	return "", false
}

// splitSymlinkTargetComponents splits a target path into the components the
// filesystem resolves, preserving ".." and "." entries: only the separators
// are removed, so those components can be applied after symlink expansion.
func splitSymlinkTargetComponents(path string) []string {
	if path == "" {
		return nil
	}
	return strings.Split(filepath.ToSlash(path), "/")
}

// preserveProducedOutput moves a produced output file to its durable
// recovery path. root is the configured output root that authorizes the
// move (candidateOutputRoot for the job's action): the recovery path sits
// under that root, and the rooted operations resolve the endpoints through
// the root handle instead of re-resolving absolute paths that a renamed
// ancestor could redirect outside the tree (D21). An empty root refuses the
// operation instead of guessing (C23). sourceRoots are the job's authorized
// source roots: a symlink's rebased target may resolve inside one of them
// even when it sits outside the output root (finding #32 — the bound
// publication enforced when it wrote the link).
//
// published is the job's publication evidence for the opened recovery source:
// the stat identity captured at publication. The opened file MUST match it
// before the move, so a relocation never moves a file the job did not
// publish (finding 4849278887). A nil or mismatched identity refuses the
// operation; the caller without publication evidence cannot preserve.
func preserveProducedOutput(path, recoveryPath, root string, sourceRoots []string, published *OutputFileIdentity) (string, error) {
	if path == "" {
		return "", nil
	}
	if recoveryPath == "" {
		return "", errors.New("produced output has no durable recovery path")
	}
	if root == "" {
		return "", fmt.Errorf("produced output %s has no authorized output root anchor", path)
	}
	if published == nil {
		return "", fmt.Errorf("produced output %s has no publication evidence; refusing to relocate it", path)
	}
	// The produced output is opened through the ROOTED handle with the rooted
	// nonblocking no-follow open (openVerifiedInput): the descriptor binds the
	// file the move will relocate, and a FIFO swapped in at the name after the
	// scan opens without blocking the worker. The detached pre-check Lstat is
	// gone: the open's own errors cover it (a missing source surfaces as
	// ErrNotExist from the open below, reported as-is).
	rootHandle, err := openLifecycleRoot(filepath.Clean(root))
	if err != nil {
		return "", fmt.Errorf("open output root %s: %w", root, err)
	}
	defer rootHandle.Close()
	dir := filepath.Dir(filepath.Clean(recoveryPath))
	created := false
	dirName, err := rootedName(rootHandle.Name(), dir)
	if err != nil {
		return "", err
	}
	if err := rootHandle.Mkdir(dirName, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("create output recovery directory %s: %w", dir, err)
		}
		info, statErr := rootHandle.Lstat(dirName)
		if statErr != nil || !info.IsDir() {
			return "", fmt.Errorf("output recovery path %s is occupied", dir)
		}
	} else {
		created = true
	}
	srcName, err := rootedName(rootHandle.Name(), path)
	if err != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", err
	}
	dstName, err := rootedName(rootHandle.Name(), recoveryPath)
	if err != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", err
	}
	if _, err := rootHandle.Lstat(dstName); err == nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("output recovery path %s is already occupied", recoveryPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("inspect output recovery path %s: %w", recoveryPath, err)
	}
	// Symlink entries are preserved by their LINK identity (finding #9):
	// the anchored walk (fileIdentityFromRoot) captures the link's identity
	// via fstatat no-follow, and the rollback path (rollbackOccupantVerified)
	// accepts a symlink WHEN its identity matches the published evidence.
	// The regular-only openVerifiedInput path (O_NOFOLLOW on Unix) rejects
	// symlinks, so the symlink case is handled separately: Lstat the entry,
	// verify its identity, and rename the LINK itself (not the target) to
	// the recovery path.
	entryInfo, lstatErr := rootHandle.Lstat(srcName)
	if lstatErr != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		if errors.Is(lstatErr, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("inspect produced output %s: %w", path, lstatErr)
	}
	if entryInfo.Mode()&os.ModeSymlink != 0 {
		// Symlink: verify identity against the published evidence, then
		// stage a REBASED recovery link BEFORE moving the original. The
		// recovery artifact is the durable evidence a restart recovery
		// relocates, so it must be readable from the recovery directory
		// BEFORE the original is moved (finding #15): the original is moved
		// only AFTER the artifact is staged and verified readable, and the
		// artifact is installed onto the recovery path with the rooted
		// NO-REPLACE primitive (finding #1/#7/#14) so the kernel refuses an
		// occupied destination instead of the fallback overwriting it. The
		// original entry is never unlinked before the replacement is in
		// place, and the recovery artifact is never destroyed by a failure in
		// the rebase path: the original is removed LAST, after the artifact
		// is verified in place.
		//
		// The move is bound by RE-VERIFICATION, not by a descriptor: there is
		// NO primitive that returns a descriptor for the symlink ENTRY itself
		// (openat resolves the link to its target; O_NOFOLLOW / openat2
		// RESOLVE_NO_SYMLINKS both refuse the link with ELOOP), and opening
		// the link would follow its target BEFORE the authorization check
		// (finding #5/#13) — an open that follows an unvalidated link lets a
		// writer who controls the output path or its target make the service
		// open an unauthorized object. This branch therefore NEVER opens the
		// link: it Lstat-verifies the entry's identity, re-verifies the entry
		// is STILL A SYMLINK immediately before the move (finding #38: the
		// re-check compares the entry's MODE, not its identity), and moves the
		// link with the rooted no-replace primitive. The documented residual
		// window is that a DIFFERENT symlink of the same type PASSES the type
		// re-check and is moved (finding #27 — user-approved).
		if !sameOutputIdentity(outputFileIdentity(path, entryInfo), *published) {
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("produced output %s does not match the job's publication evidence; refusing to relocate it", path)
		}
		// Recompute the link's RELATIVE target for the recovery directory
		// (finding #9/#15): applyFileMode writes the target relative to the
		// OUTPUT directory, so the link at its ORIGINAL location resolves
		// against the output directory. Compute the rebased target NOW (while
		// the source link is still at its original location, so the target
		// resolves against the output directory).
		rebasedTarget, rebaseErr := rebaseSymlinkTargetForRecovery(path, dir, root, sourceRoots)
		if rebaseErr != nil {
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("rebase produced output %s symlink target for recovery: %w", path, rebaseErr)
		}
		// Stage the rebased recovery link at a UNIQUE name BEFORE anything is
		// moved (finding #15): the recovery artifact is created EXCLUSIVELY
		// at a staging name (Symlink fails when the name exists), so a
		// failure before the install leaves the ORIGINAL link untouched at
		// its original path (nothing was moved) and the recovery artifact —
		// already readable from the recovery directory — as the durable
		// artifact.
		stagedArtifact, stageErr := newRebaseStagingName(rootHandle, dstName)
		if stageErr != nil {
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("allocate rebase staging name for produced output %s: %w", path, stageErr)
		}
		if err := rootHandle.Symlink(rebasedTarget, stagedArtifact); err != nil {
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("stage recovery link for produced output %s: %w", path, err)
		}
		// Verify the staged recovery link BEFORE the install (finding #15):
		// Readlink proves the entry is a symlink carrying the rebased target,
		// and the entry's own identity is what the install must reproduce
		// before the published link is touched.
		stagedTarget, targetErr := rootHandle.Readlink(stagedArtifact)
		stagedInfo, stagedErr := rootHandle.Lstat(stagedArtifact)
		if targetErr != nil || stagedErr != nil || stagedInfo.Mode()&os.ModeSymlink == 0 || stagedTarget != rebasedTarget {
			_ = rootHandle.Remove(stagedArtifact)
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("staged recovery link for produced output %s is unreadable or carries the wrong target: %v", path, errors.Join(targetErr, stagedErr))
		}
		stagedIdentity := outputFileIdentity(rootEntryPath(rootHandle, stagedArtifact), stagedInfo)
		// Re-verify immediately before the move: a concurrent writer that
		// swapped the entry is refused when its identity no longer matches
		// the published link. The residual window between this check and the
		// rename is closed AFTER the move by retirePublishedSymlink, which
		// verifies the moved entry's identity before removing it, so a
		// swapped entry is never deleted as this job's published output.
		recheckInfo, recheckErr := rootHandle.Lstat(srcName)
		if recheckErr != nil || !sameOutputIdentity(outputFileIdentity(path, recheckInfo), outputFileIdentity(path, entryInfo)) {
			_ = rootHandle.Remove(stagedArtifact)
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			return "", fmt.Errorf("produced output %s changed before it could be preserved", path)
		}
		// Install the staged recovery artifact onto the recovery path FIRST,
		// with the rooted NO-REPLACE primitive (finding #1/#7/#14): the
		// kernel refuses an occupied destination instead of the fallback
		// overwriting it, and the published link has NOT been moved yet, so a
		// failure here leaves it at its path and the artifact is the only
		// durable entry.
		if err := renameNoReplaceRooted(rootHandle, stagedArtifact, dstName); err != nil {
			_ = rootHandle.Remove(stagedArtifact)
			if created {
				_ = rootedRemove(rootHandle, dir)
			}
			if errors.Is(err, fs.ErrExist) {
				return "", fmt.Errorf("output recovery path %s is already occupied", recoveryPath)
			}
			return "", fmt.Errorf("install recovery link for produced output %s: %w", path, err)
		}
		// The installed entry must STILL be the staged artifact — same link
		// text AND same entry identity — before the published link is moved
		// or deleted. A concurrent writer that replaced the destination is
		// refused instead of being accepted (and later deleted) as this job's
		// artifact; the published link is still at its path.
		if err := verifyInstalledRebasedLink(rootHandle, dstName, rebasedTarget, stagedIdentity); err != nil {
			return "", fmt.Errorf("recovery link for produced output %s was replaced before it could be verified; the published output was not moved: %w", path, err)
		}
		// The artifact is verified in place at dstName. Vacate the published
		// link LAST: it is moved to a unique staging name, the moved entry is
		// verified by identity against the publication evidence, and only
		// then removed. A swap between the last pre-move check and the rename
		// is detected after the move, so the entry is left at its staging
		// name (reported) instead of being deleted as this job's output.
		if err := retirePublishedSymlink(rootHandle, srcName, dstName, *published); err != nil {
			return "", fmt.Errorf("recovery link installed at %s but the published output %s could not be retired: %w", recoveryPath, path, err)
		}
		return filepath.Clean(recoveryPath), nil
	}
	// Regular file: open through the verified root with the rooted
	// nonblocking no-follow open (openVerifiedInput) and keep the descriptor
	// OPEN through the move: a FIFO swapped in at the name opens without
	// blocking the worker, and the descriptor's own type is what the check
	// below refuses. A missing source is reported as the caller expects
	// (ErrNotExist).
	srcFile, openErr := openVerifiedInput(rootHandle, srcName)
	if openErr != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		if errors.Is(openErr, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("inspect produced output %s: %w", path, openErr)
	}
	defer srcFile.Close()
	srcInfo, statErr := srcFile.Stat()
	if statErr != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("inspect produced output %s: %w", path, statErr)
	}
	if !srcInfo.Mode().IsRegular() {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("produced output %s is not a regular file", path)
	}
	// The opened file must match the job's publication evidence: the helper
	// verifies the entry at srcName is STILL the file the open descriptor
	// refers to, but that only proves the descriptor and the name agree — it
	// does NOT prove the file is the one this job published. Require the
	// publication identity to match the opened descriptor before the move, so
	// a relocation never moves a file the job did not publish (finding
	// 4849278887).
	if !sameOutputIdentity(outputFileIdentity(path, srcInfo), *published) {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("produced output %s does not match the job's publication evidence; refusing to relocate it", path)
	}
	// The rename re-resolves the source basename, so immediately before the
	// move re-verify that the entry at srcName is STILL the file the open
	// descriptor refers to. A concurrent writer that swapped the entry after
	// the verification above is refused instead of having its replacement
	// relocated as this job's output (finding 4849278887).
	entryInfo, statErr = rootHandle.Lstat(srcName)
	if statErr != nil || !entryInfo.Mode().IsRegular() || !sameOutputIdentity(outputFileIdentity(path, entryInfo), outputFileIdentity(path, srcInfo)) {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		return "", fmt.Errorf("produced output %s changed before it could be preserved", path)
	}
	if err := renameNoReplaceRooted(rootHandle, srcName, dstName); err != nil {
		if created {
			_ = rootedRemove(rootHandle, dir)
		}
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("output recovery path %s is already occupied", recoveryPath)
		}
		return "", fmt.Errorf("move produced output to recovery path %s: %w", recoveryPath, err)
	}
	return filepath.Clean(recoveryPath), nil
}

func rollbackUpgradeLifecycle(exact *mediaRecoveryBackup, retire []*mediaRecoveryBackup, destination string) error {
	return rollbackUpgradeLifecycleWithEvidence(exact, retire, destination, "", nil, nil)
}

// publishedEvidence returns the durable publication evidence recorded on a
// confirmed action: the path the engine published at, or "" when the job
// never reached publication (C04).
func publishedEvidence(action *upgradeJobAction) string {
	if action == nil {
		return ""
	}
	return action.PublishedOutput
}

// publishedIdentity returns the stat identity captured at publication, or
// nil when the job never reached publication or the identity could not be
// captured (D26). A rollback relocates the destination occupant only when
// the evidence identifies it as this job's output by BOTH path and identity.
func publishedIdentity(action *upgradeJobAction) *OutputFileIdentity {
	if action == nil || action.PublishedIdentity == nil {
		return nil
	}
	identity := *action.PublishedIdentity
	return &identity
}

// jobSourceRoots returns the job's authorized source roots: the source roots
// the worker authorizes non-copy finalization against (the same roots
// applyFileMode validated the symlink's source against when it published the
// link). A recovery relocation of a symlink-mode output may resolve the
// link's rebased target inside one of these roots even when the target sits
// outside the output root (finding #32): the bound recovery accepts must
// match the bound publication accepted. The roots are the job's frozen
// provenance (InputRoot, the completed directory, archived-input roots, the
// reprocess root) — the same set the worker composes for RunJob's
// SourceRoots.
func jobSourceRoots(args jobArgs) []string {
	var roots []string
	if args.InputRoot != "" {
		roots = append(roots, args.InputRoot)
	}
	if args.CompletedDir != "" {
		roots = append(roots, args.CompletedDir)
	}
	if args.ArchivedInputs != nil {
		for _, in := range args.ArchivedInputs.Inputs {
			if in.Root != "" {
				roots = append(roots, in.Root)
			}
		}
	}
	if args.ReprocessInput != nil && args.ReprocessInput.Root != "" {
		roots = append(roots, args.ReprocessInput.Root)
	}
	return roots
}

// persistPublicationEvidence records the job's publication evidence (path +
// identity) on the RUNNING job row as part of publication, BEFORE retirement
// or terminal writes (D18): a crash after publication otherwise leaves the
// running row without identity, and the restart recovery cannot distinguish
// this job's output from a later occupant. argsJSON is the full serialized
// job args carrying the evidence. The returned error reports a failed
// persistence: the caller must then abort the job instead of continuing,
// because a crash before the terminal write would strand the prior media —
// the restart recovery refuses to relocate the published occupant without
// the identity evidence this row records.
func persistPublicationEvidence(db *sql.DB, jobID string, argsJSON []byte) error {
	if db == nil || jobID == "" || len(argsJSON) == 0 {
		return nil
	}
	if _, err := db.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ? AND status = ?", string(argsJSON), jobID, jobStatusRunning); err != nil {
		return fmt.Errorf("persist job %s publication evidence: %w", jobID, err)
	}
	return nil
}

// rollbackUpgradeLifecycleWithEvidence rolls back a confirmed media action.
// published is the durable publication evidence for this job's output: the
// destination occupant is only relocated to the recovery path when that
// evidence identifies it as this job's output (C04). publishedIdentity is
// the stat identity captured at publication: the occupant must match BOTH
// the path and the identity before it is relocated, so an occupant replaced
// since publication is left in place (D26). An unverified occupant stays in
// place and is reported, so a rollback never moves a file the job did not
// publish.
func rollbackUpgradeLifecycleWithEvidence(exact *mediaRecoveryBackup, retire []*mediaRecoveryBackup, destination, published string, sourceRoots []string, publishedIdentity *OutputFileIdentity) error {
	failures := restoreUpgradeBackups(retire)
	if exact != nil {
		if published != "" && sameUpgradePath(destination, published) && rollbackOccupantVerified(destination, publishedIdentity) {
			if preserved, err := preserveProducedOutput(destination, filepath.Join(exact.Dir, "new-output"), exact.Root, sourceRoots, publishedIdentity); err != nil {
				failures = append(failures, err.Error())
			} else if preserved != "" {
				// Report the ACTUAL artifact location after the rollback:
				// the new output was moved out of PublishedOutput to its
				// recovery path, so saying it "remains at PublishedOutput"
				// would name a path the job's output no longer occupies
				// (finding 4849278865).
				failures = append(failures, "new output retained at "+preserved)
			}
		} else if info, err := os.Lstat(destination); err == nil && info.Mode().IsRegular() {
			failures = append(failures, fmt.Sprintf("unverified file at %s was left in place; the job has no publishing record for it", destination))
		}
		if err := exact.restore(); err != nil {
			failures = append(failures, err.Error())
		}
		// No second recovery-path message here: the "new output retained at
		// <path>" line above already names where the relocated output
		// actually is. Appending a second message (and the persistence-
		// failure caller still saying the output "remains at PublishedOutput")
		// would report the OLD publication path after a successful relocation
		// (finding 4849278865).
	}
	if len(failures) == 0 {
		return nil
	}
	return errors.New(strings.Join(failures, "; "))
}

// rollbackOccupantVerified reports whether the file at destination is the
// file this job published: the publication identity must be present AND
// match the occupant's current stat (D26). Missing or mismatched evidence
// refuses the relocation — the occupant and the prior backup stay in place.
//
// A REGULAR entry is the common case. In SYMLINK mode the published entry
// is a symlink: the anchored walk (fileIdentityFromRoot) captures the LINK's
// identity (fstatat no-follow), and os.Lstat below returns the LINK's own
// stat, so the identity comparison is consistent — but a regular-only check
// would reject the symlink and strand the prior media in recovery (finding
// #9). A symlink is therefore accepted WHEN its identity matches the
// published evidence; the identity match (not the mode) is the authority.
func rollbackOccupantVerified(destination string, publishedIdentity *OutputFileIdentity) bool {
	if publishedIdentity == nil {
		return false
	}
	info, err := os.Lstat(destination)
	if err != nil {
		return false
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	return sameOutputIdentity(outputFileIdentity(destination, info), *publishedIdentity)
}

// recoverUpgradeCandidate restores a retired candidate's prior media from its
// job-scoped recovery copy. The verified recovery copy is the durable
// evidence that this job's lifecycle ran, so the occupant at the candidate
// path is relocated as the output that appeared after the backup; an
// unverified occupant (no matching recovery copy) is never moved. published
// binds the occupant to this job's published file by identity: a restart
// recovery only relocates an occupant when the published evidence matches it,
// so a later occupant that the job did not publish is left in place and
// reported (N06). Restore uses rename, never a hard link, so a volume without
// hard-link support still restores (C03, C11).
// recoverUpgradeCandidate restores a retired candidate's prior media from its
// job-scoped recovery copy. It reports three things separately: the retained
// new-output path (when the published occupant was relocated), a cleanup note
// (when the recovery directory could not be removed AFTER a successful
// restore — reported, never a failure), and the error (when the restore or
// relocation itself failed). E2: cleanup is reported separately from a
// successful media restore so an ordinary error return never precedes the
// new-output report; in exact-replacement recovery the preserved new output
// makes the directory nonempty, so treating cleanup as a failure would
// misreport success as failure.
func recoverUpgradeCandidate(jobID string, args *jobArgs, candidate candidateIdentity, index int, exact bool, published *OutputFileIdentity) (string, string, error) {
	if candidate.RecoveryPath == "" {
		info, err := os.Lstat(candidate.Path)
		if err == nil && info.Mode().IsRegular() && sameOutputIdentity(candidate.Identity, outputFileIdentity(candidate.Path, info)) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("candidate %q has no durable recovery mapping; original media cannot be located safely", candidate.Path)
	}
	if candidate.RecoveryPath != upgradeCandidateRecoveryPath(jobID, candidate, index) {
		return "", "", fmt.Errorf("candidate %q recovery mapping does not match job %s", candidate.Path, jobID)
	}
	backupPath := filepath.Clean(candidate.RecoveryPath)
	backupInfo, err := os.Lstat(backupPath)
	if errors.Is(err, os.ErrNotExist) {
		originalInfo, originalErr := os.Lstat(candidate.Path)
		if originalErr == nil && originalInfo.Mode().IsRegular() && sameOutputIdentity(candidate.Identity, outputFileIdentity(candidate.Path, originalInfo)) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("candidate %q and its matching job recovery copy are unavailable", candidate.Path)
	}
	if err != nil {
		return "", "", fmt.Errorf("inspect job recovery copy %s: %w", backupPath, err)
	}
	if !backupInfo.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(backupPath, backupInfo)) {
		return "", "", fmt.Errorf("job recovery copy %s no longer matches candidate %q; it was left untouched", backupPath, candidate.Path)
	}
	dir := filepath.Dir(backupPath)
	// The restart-recovery root anchor: the candidate's STORED authorized
	// output root, validated BEFORE any mutation so a changed canonical root
	// (D39) or a path outside the root refuses the recovery instead of
	// authorizing its new target. The re-resolved root is compared against
	// the stored root; a mismatch refuses the relocation and leaves the
	// recovery copy untouched, reporting its location (D39).
	restoreRoot := strings.TrimSpace(candidate.OutputRoot)
	if restoreRoot == "" {
		return "", "", fmt.Errorf("candidate %q has no authorized output root anchor; recovery copy remains at %s", candidate.Path, backupPath)
	}
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Clean(restoreRoot))
	if err != nil {
		return "", "", fmt.Errorf("cannot re-resolve the authorized output root %s: %w; recovery copy remains at %s", restoreRoot, err, backupPath)
	}
	// E1: compare the re-resolved root against the STORED path as recorded,
	// not against a second current resolution. sameUpgradePath resolves BOTH
	// operands, so if the stored root now points elsewhere (its old path is
	// a symlink to a new location), both operands would resolve to the new
	// location and the guard would accept it. Comparing the current resolution
	// against the stored lexical path catches a retargeted root: the stored
	// path no longer resolves to itself, so the recovery refuses and leaves
	// the recovery copy untouched.
	if resolvedRoot != filepath.Clean(restoreRoot) {
		return "", "", fmt.Errorf("the authorized output root %s no longer resolves to itself; recovery copy remains at %s", restoreRoot, backupPath)
	}
	// retained is the new-output path once the first rename has moved the
	// published file there; it is reported alongside any later restore error
	// so the operator still gets the artifact path (N03).
	var retained string
	if originalInfo, originalErr := os.Lstat(candidate.Path); originalErr == nil {
		if !exact {
			return "", "", fmt.Errorf("cannot restore prior media to occupied path %s; recovery copy remains at %s", candidate.Path, backupPath)
		}
		if os.SameFile(originalInfo, backupInfo) {
			// The duplicate-copy cleanup runs through the authorized root
			// handle, opened against the STORED root anchor (D21): the
			// absolute pathnames are only reports. A writer with access to
			// an output parent must not be able to redirect the removal of
			// backupPath or dir outside the verified tree. The duplicate
			// state itself was already verified by the identity check above
			// and the SameFile comparison (the candidate and the recovery
			// copy are the same file), so the cleanup deletes only what the
			// job's own lifecycle created.
			rootHandle, err := openLifecycleRoot(resolvedRoot)
			if err != nil {
				return "", "", fmt.Errorf("open output root %s for duplicate-copy cleanup: %w; prior media remains at %s", resolvedRoot, err, candidate.Path)
			}
			defer rootHandle.Close()
			if err := rootedRemove(rootHandle, backupPath); err != nil {
				return "", "", fmt.Errorf("prior media already exists at %s but duplicate recovery copy remains at %s: %w", candidate.Path, backupPath, err)
			}
			if err := rootedRemove(rootHandle, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				newOutput := filepath.Join(dir, "new-output")
				if _, statErr := rootedLstat(rootHandle, newOutput); statErr == nil {
					return newOutput, "", nil
				}
				return "", "", fmt.Errorf("prior media already exists at %s but recovery directory remains at %s: %w", candidate.Path, dir, err)
			}
			return "", "", nil
		}
		// The recovery copy at backupPath was verified to match the
		// candidate above: it is the durable evidence that this job's
		// lifecycle ran, so the occupant at candidate.Path is the output that
		// appeared after the backup. The relocation requires AFFIRMATIVE
		// publication evidence: the job must have recorded both the published
		// path AND its identity, and the occupant must match that identity
		// (D22). Missing evidence leaves the occupant and the backup in place
		// and reports them, so an interrupted running job (whose row predates
		// the evidence persistence) never relocates an occupant on a guess.
		if published == nil {
			return "", "", fmt.Errorf("cannot restore prior media to %s: the job recorded no publication evidence for the occupant; prior media remains at %s", candidate.Path, backupPath)
		}
		if !sameOutputIdentity(outputFileIdentity(candidate.Path, originalInfo), *published) {
			return "", "", fmt.Errorf("cannot restore prior media to %s: the occupant there is not the file this job published (no publication evidence matches it); prior media remains at %s", candidate.Path, backupPath)
		}
		// Validate the recovery root BEFORE the relocation mutates anything
		// (D37): the exact-replacement branch below must not remove or rename
		// anything when the anchor cannot be validated.
		resolvedBackup, err := filepath.EvalSymlinks(filepath.Clean(backupPath))
		if err != nil {
			return "", "", fmt.Errorf("cannot re-resolve recovery copy %s: %w; recovery copy remains at %s", backupPath, err, backupPath)
		}
		if !outputPathContains(resolvedRoot, resolvedBackup) {
			return "", "", fmt.Errorf("recovery copy %s resolves outside the authorized output root %s; it was left untouched at %s", backupPath, restoreRoot, backupPath)
		}
		newOutput := filepath.Join(dir, "new-output")
		resumeOccupant := false
		if _, err := os.Lstat(newOutput); err == nil {
			resumeOccupant = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("inspect output recovery path %s: %w", newOutput, err)
		}
		if resumeOccupant {
			// A stop between installing the rebased recovery link and vacating
			// the published link leaves BOTH ends in place: the artifact at
			// this job's known new-output path and the published link at the
			// destination. The relocation is resumable: adopt the occupant
			// only when it verifiably carries the rebased target recomputed
			// from the still-present published link. Any other occupant is
			// refused, and a refused or failed resume leaves the published
			// link in place.
			if err := resumeInterruptedSymlinkRelocation(candidate.Path, newOutput, dir, resolvedRoot, jobSourceRoots(*args), *published); err != nil {
				return "", "", fmt.Errorf("cannot preserve output at %s because recovery path %s is occupied (%v); prior media remains at %s", candidate.Path, newOutput, err, backupPath)
			}
			// The resume retired the published link; the artifact is retained
			// at new-output (N03).
			retained = filepath.Clean(newOutput)
		} else {
			// The relocation reuses preserveProducedOutput so restart recovery can
			// move the VERIFIED occupant — regular OR symlink — and restore the
			// original (finding #5). The live rollback path already handles
			// symlinks (the c34144a903 fix made rollbackOccupantVerified accept a
			// symlink whose identity matches the published evidence, and
			// preserveProducedOutput moves the link itself); restart recovery must
			// do the same. The previous shape rejected a non-regular occupant
			// BEFORE comparing the persisted publication identity, so a service
			// stop after persisting evidence for a symlink-mode Replace left the
			// old audiobook in recovery even when the link at the destination was
			// the one the job published. preserveProducedOutput binds the move to
			// the authorized root, verifies the publication identity, and moves
			// the entry (regular via an open descriptor, symlink via a bound
			// descriptor), so the verified link is relocated and the original
			// restored.
			preserved, err := preserveProducedOutput(candidate.Path, newOutput, resolvedRoot, jobSourceRoots(*args), published)
			if err != nil {
				return "", "", fmt.Errorf("preserve output at %s: %w; prior media remains at %s", candidate.Path, err, backupPath)
			}
			// The relocation succeeded: the published file now lives at new-output.
			// Record the retained path so a later restore failure can still
			// report it (N03).
			retained = filepath.Clean(preserved)
		}
	} else if !errors.Is(originalErr, os.ErrNotExist) {
		return "", "", fmt.Errorf("inspect restore path %s: %w; prior media remains at %s", candidate.Path, originalErr, backupPath)
	}
	// The restore is anchored to the candidate's STORED authorized output
	// root, re-resolved and re-validated against the filesystem before any
	// move. Deriving the anchor from the candidate's parent directory (the
	// old lexical approach) never re-resolves the configured root: if the
	// directory holding the recovery copy was moved outside its root while
	// the service was stopped and its old path left as a symlink, the lexical
	// parent would still contain the copy and the rename would follow the
	// symlink outside the authorized tree. Using the durable root anchor and
	// letting the anchor re-open and contain-check it refuses the restore and
	// leaves the recovery copy untouched in that case (N08, R8).
	if err := restoreBackupNoReplace(&mediaRecoveryBackup{Original: candidate.Path, Dir: dir, Path: backupPath, Root: restoreRoot, Identity: candidate.Identity}, candidate.Path, backupInfo); err != nil {
		// The first rename above moved the published file to new-output, so
		// the retained path is known to exist even though the restore that
		// follows failed. Return it alongside the error so the operator gets
		// the artifact path; when the rename did not run, retained stays "".
		return retained, "", err
	}
	// E2: the prior media is restored at this point — the restore SUCCEEDED.
	// Recovery-dir cleanup is reported SEPARATELY from that success: a
	// removal failure must not turn the successful restore into a failure
	// (which would misreport the directory as nonempty/failed when the
	// preserved new output makes it nonempty). The retained new-output path
	// (when it exists) and a cleanup note are returned as SEPARATE reports,
	// never as an error, so the operator gets the artifact path even though
	// cleanup failed (N03). The removal runs through the authorized root
	// handle (D21) against the same STORED root anchor the restore used, so
	// a writer with access to an output parent cannot redirect the cleanup
	// outside the verified tree.
	cleanupRoot, err := openLifecycleRoot(resolvedRoot)
	if err != nil {
		newOutput := filepath.Join(dir, "new-output")
		if _, statErr := os.Lstat(newOutput); statErr == nil {
			return newOutput, "", nil
		}
		return "", fmt.Sprintf("prior media restored to %s but recovery directory remains at %s: %v", candidate.Path, dir, err), nil
	}
	defer cleanupRoot.Close()
	if err := rootedRemove(cleanupRoot, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		newOutput := filepath.Join(dir, "new-output")
		if _, statErr := rootedLstat(cleanupRoot, newOutput); statErr == nil {
			return newOutput, "", nil
		}
		return "", fmt.Sprintf("prior media restored to %s but recovery directory remains at %s: %v", candidate.Path, dir, err), nil
	}
	return "", "", nil
}

func recoverUpgradeJobMedia(jobID string, args *jobArgs, ran bool) (string, error) {
	if args == nil || args.Upgrade == nil {
		return "", nil
	}
	action := args.Upgrade
	if action.OutputRecoveryPath != "" && action.OutputRecoveryPath != upgradeOutputRecoveryPath(jobID, action.DestinationPath) {
		return "", fmt.Errorf("output recovery mapping does not match job %s", jobID)
	}
	var notes []string
	var failures []string
	// published binds a restart-recovery relocation to the file this job
	// published: only the exact replacement occupant matching this identity is
	// relocated; a later occupant stays in place and is reported (N06).
	var published *OutputFileIdentity
	if action.PublishedOutput != "" && action.PublishedIdentity != nil {
		identity := *action.PublishedIdentity
		published = &identity
	}
	for i := len(action.Retire) - 1; i >= 0; i-- {
		path, cleanup, err := recoverUpgradeCandidate(jobID, args, action.Retire[i], i+1, false, published)
		if path != "" {
			notes = append(notes, "new output retained at "+path)
		}
		if cleanup != "" {
			notes = append(notes, cleanup)
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	if action.Replace != nil {
		path, cleanup, err := recoverUpgradeCandidate(jobID, args, *action.Replace, 0, true, published)
		if path != "" {
			notes = append(notes, "new output retained at "+path)
		}
		if cleanup != "" {
			notes = append(notes, cleanup)
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	if action.OutputRecoveryPath != "" {
		if _, err := os.Lstat(action.OutputRecoveryPath); err == nil {
			notes = append(notes, "produced output retained at "+action.OutputRecoveryPath)
		}
	}
	// A keep-both or retire-only job publishes at DestinationPath and has no
	// exact prior file to restore. A running job may have left a file there,
	// but the job does not record publication. Report the file without
	// claiming this job produced it.
	if ran && action.Replace == nil && action.DestinationPath != "" {
		recoveryExists := false
		if action.OutputRecoveryPath != "" {
			if _, err := os.Lstat(action.OutputRecoveryPath); err == nil {
				recoveryExists = true
			}
		}
		if !recoveryExists {
			if info, err := os.Lstat(action.DestinationPath); err == nil && info.Mode().IsRegular() {
				notes = append(notes, "unverified file at "+action.DestinationPath+"; the job has no publishing record")
			}
		}
	}
	if len(failures) > 0 {
		return strings.Join(notes, "; "), errors.New(strings.Join(failures, "; "))
	}
	return strings.Join(notes, "; "), nil
}

func retireUpgradeJobBackups(jobID string, args *jobArgs) error {
	if args == nil || args.Upgrade == nil {
		return nil
	}
	action := args.Upgrade
	candidates := make([]candidateIdentity, 0, len(action.Retire)+1)
	if action.Replace != nil {
		candidates = append(candidates, *action.Replace)
	}
	candidates = append(candidates, action.Retire...)
	for i, candidate := range candidates {
		index := i
		if action.Replace == nil {
			index++
		}
		if candidate.RecoveryPath == "" {
			continue
		}
		if candidate.RecoveryPath != upgradeCandidateRecoveryPath(jobID, candidate, index) {
			return fmt.Errorf("candidate %q recovery mapping does not match job %s", candidate.Path, jobID)
		}
		info, err := os.Lstat(candidate.RecoveryPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect retired media %s: %w", candidate.RecoveryPath, err)
		}
		if !info.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(candidate.RecoveryPath, info)) {
			return fmt.Errorf("retired media at %s no longer matches candidate %q; it was left untouched", candidate.RecoveryPath, candidate.Path)
		}
		// The reconstructed backup carries the persisted candidate root
		// (D19/D32): openBackupAnchor refuses a backup without an authorized
		// root, so an unrooted reconstruction would make restart cleanup
		// fail for every leftover backup. A candidate with no persisted root
		// stays unanchored and the cleanup refuses it, as before.
		backup := &mediaRecoveryBackup{Original: candidate.Path, Dir: filepath.Dir(candidate.RecoveryPath), Path: candidate.RecoveryPath, Root: candidate.OutputRoot, Identity: candidate.Identity}
		if err := backup.retire(); err != nil {
			return err
		}
	}
	return nil
}

// reconcileRecoveredUpgradeArgs re-verifies the recovery provenance of a
// job whose run was rolled back: the rollback can move the consumed input
// back to its recorded location, so the pre-rollback MovedSource/
// ArchivedInputs/ReprocessInput records may name a stale identity. Each
// record is re-verified against the filesystem; a record that no longer
// verifies is left untouched (the next reprocess fails closed, exactly as
// before). ok reports whether any record was re-pointed. (C29)
func reconcileRecoveredUpgradeArgs(args *jobArgs) (jobArgs, []string, bool) {
	if args == nil {
		return jobArgs{}, nil, false
	}
	reconciled := *args
	changed := false
	if args.MovedSource != nil {
		if path, identity, err := verifyMovedSource(*args.MovedSource); err == nil {
			reconciled.MovedSource = &movedSourceProvenance{Root: args.MovedSource.Root, Relative: args.MovedSource.Relative, Identity: identity}
			reconciled.MovedSourcePath = path
			changed = true
		}
	}
	if args.ReprocessInput != nil {
		if path, identity, err := verifyMovedSource(*args.ReprocessInput); err == nil {
			reconciled.ReprocessInput = &movedSourceProvenance{Root: args.ReprocessInput.Root, Relative: args.ReprocessInput.Relative, Identity: identity}
			changed = true
			if len(args.SrcPaths) == 1 && filepath.Clean(path) != filepath.Clean(args.SrcPaths[0]) {
				reconciled.SrcPaths = []string{path}
			}
		}
	}
	if args.ArchivedInputs != nil && len(args.ArchivedInputs.Inputs) == len(args.SrcPaths) {
		inputs := append([]movedSourceProvenance(nil), args.ArchivedInputs.Inputs...)
		paths := append([]string(nil), args.SrcPaths...)
		recordChanged := false
		for i, in := range args.ArchivedInputs.Inputs {
			path, identity, err := verifyMovedSource(in)
			if err != nil {
				continue
			}
			inputs[i] = movedSourceProvenance{Root: in.Root, Relative: in.Relative, Identity: identity}
			paths[i] = path
			recordChanged = true
		}
		if recordChanged {
			reconciled.ArchivedInputs = &archivedInputs{SourcePath: args.ArchivedInputs.SourcePath, Inputs: inputs}
			reconciled.SrcPaths = paths
			changed = true
		}
	}
	return reconciled, reconciled.SrcPaths, changed
}

// recordCancelledOutput keeps the verified published output of a cancelled
// job discoverable: the job row carries the path, so an operator or a later
// recovery pass can find the media instead of it sitting at the destination
// with no job artifact (C31).
func recordCancelledOutput(db *sql.DB, jobID, path string) {
	if db == nil || jobID == "" || path == "" {
		return
	}
	if _, err := db.Exec("UPDATE processing_jobs SET output_file = ? WHERE id = ?", path, jobID); err != nil {
		log.Printf("record cancelled job %s output %s: %v", jobID, path, err)
	}
}

func finishUpgradeLifecycle(exact *mediaRecoveryBackup, retire []*mediaRecoveryBackup) []string {
	var warnings []string
	all := append([]*mediaRecoveryBackup(nil), retire...)
	if exact != nil {
		all = append(all, exact)
	}
	for _, backup := range all {
		if err := backup.retire(); err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	return warnings
}
