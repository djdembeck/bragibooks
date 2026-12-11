package audio

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type fileModeSource struct {
	input       sourceLocation
	completed   *sourceLocation
	engineInput string
	roots       []*os.Root
	identity    fileID
}

type sourceLocation struct {
	rootPath string
	root     *os.Root
	relative string
	absolute string
}

type currentSource struct {
	location sourceLocation
	parent   *os.Root
	dir      *os.File
	name     string
}

func (s *currentSource) close() {
	if s == nil {
		return
	}
	if s.dir != nil {
		_ = s.dir.Close()
	}
	if s.parent != nil {
		_ = s.parent.Close()
	}
}

func (s *fileModeSource) close() {
	if s == nil {
		return
	}
	for _, root := range s.roots {
		_ = root.Close()
	}
}

func captureFileModeSource(inputs, authorizedRoots []string, completedDir string) (*fileModeSource, string) {
	if len(inputs) != 1 {
		return nil, ""
	}
	engineInput, err := filepath.Abs(inputs[0])
	if err != nil {
		return nil, fmt.Sprintf("file mode source path cannot be resolved: %v", err)
	}
	leafInfo, err := os.Lstat(engineInput)
	if err != nil {
		return nil, "file mode source path cannot be resolved; kept the processed copy"
	}
	if !leafInfo.Mode().IsRegular() {
		return nil, "file mode source is not a regular file; kept the processed copy"
	}
	input, err := filepath.EvalSymlinks(engineInput)
	if err != nil {
		return nil, fmt.Sprintf("file mode source path cannot be resolved: %v", err)
	}

	var selected *sourceLocation
	var selectedInfo os.FileInfo
	rootByPath := make(map[string]*os.Root)
	var roots []*os.Root
	closeRoots := func() {
		for _, root := range roots {
			_ = root.Close()
		}
	}
	for _, path := range authorizedRoots {
		if strings.TrimSpace(path) == "" {
			continue
		}
		rootPath, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		rootPath, err = filepath.EvalSymlinks(rootPath)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(rootPath, input)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			continue
		}
		root := rootByPath[rootPath]
		if root == nil {
			root, err = os.OpenRoot(rootPath)
			if err != nil {
				continue
			}
			rootByPath[rootPath] = root
			roots = append(roots, root)
		}
		info, err := root.Lstat(relative)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			closeRoots()
			return nil, "file mode source is not a regular file; kept the processed copy"
		}
		if _, ok := fileIdentity(input, info); !ok {
			closeRoots()
			return nil, "file mode source identity is unavailable; kept the processed copy"
		}
		selected = &sourceLocation{
			rootPath: rootPath,
			root:     root,
			relative: relative,
			absolute: input,
		}
		selectedInfo = info
		break
	}
	if selected == nil {
		closeRoots()
		return nil, "file mode source is outside the authorized input roots; kept the processed copy"
	}
	identity, ok := fileIdentity(input, selectedInfo)
	if !ok {
		closeRoots()
		return nil, "file mode source identity is unavailable; kept the processed copy"
	}

	source := &fileModeSource{input: *selected, engineInput: engineInput, roots: roots, identity: identity}
	if strings.TrimSpace(completedDir) == "" {
		return source, ""
	}
	completedRootPath, err := filepath.Abs(completedDir)
	if err != nil {
		return source, "file mode completed directory cannot be resolved; kept the processed copy"
	}
	if err := os.MkdirAll(completedRootPath, 0o755); err != nil {
		return source, "file mode completed directory could not be secured; kept the processed copy"
	}
	completedRootPath, err = filepath.EvalSymlinks(completedRootPath)
	if err != nil {
		return source, "file mode completed directory could not be resolved; kept the processed copy"
	}
	completedRoot := rootByPath[completedRootPath]
	if completedRoot == nil {
		completedRoot, err = os.OpenRoot(completedRootPath)
		if err != nil {
			return source, ""
		}
		rootByPath[completedRootPath] = completedRoot
		source.roots = append(source.roots, completedRoot)
	}
	source.completed = &sourceLocation{
		rootPath: completedRootPath,
		root:     completedRoot,
		relative: filepath.Base(selected.relative),
		absolute: filepath.Join(completedRootPath, filepath.Base(selected.relative)),
	}
	return source, ""
}

// current returns the original input if it still names the captured file.
// If the engine moved it to CompletedDir, the moved entry must have the same
// identity. A replacement at the original path blocks non-copy finalization.
func (s *fileModeSource) current() (*currentSource, bool) {
	if s == nil {
		return nil, false
	}
	locations := []sourceLocation{s.input}
	if s.completed != nil {
		locations = append(locations, *s.completed)
	}
	for i, location := range locations {
		info, err := location.root.Lstat(location.relative)
		if i == 0 && err == nil {
			id, ok := fileIdentity(location.absolute, info)
			pathInfo, pathErr := os.Lstat(location.absolute)
			var pathID fileID
			pathOK := false
			if pathErr == nil {
				pathID, pathOK = fileIdentity(location.absolute, pathInfo)
			}
			if !ok || !pathOK || pathErr != nil || !info.Mode().IsRegular() || !id.equal(s.identity) || !pathID.equal(s.identity) {
				return nil, false
			}
			engineInfo, engineErr := os.Lstat(s.engineInput)
			if engineErr != nil {
				return nil, false
			}
			engineID, engineOK := fileIdentity(s.engineInput, engineInfo)
			if !engineOK || !engineInfo.Mode().IsRegular() || !engineID.equal(s.identity) {
				return nil, false
			}
		} else if err != nil || !info.Mode().IsRegular() {
			continue
		} else {
			id, ok := fileIdentity(location.absolute, info)
			pathInfo, pathErr := os.Lstat(location.absolute)
			var pathID fileID
			pathOK := false
			if pathErr == nil {
				pathID, pathOK = fileIdentity(location.absolute, pathInfo)
			}
			if !ok || !pathOK || pathErr != nil || !id.equal(s.identity) || !pathID.equal(s.identity) {
				continue
			}
		}
		parentName := filepath.Dir(location.relative)
		parent, err := location.root.OpenRoot(parentName)
		if err != nil {
			continue
		}
		parentInfo, err := parent.Stat(".")
		if err != nil {
			_ = parent.Close()
			continue
		}
		canonicalRoot, err := filepath.EvalSymlinks(location.rootPath)
		if err != nil {
			_ = parent.Close()
			continue
		}
		parentPath, err := filepath.EvalSymlinks(filepath.Join(location.rootPath, parentName))
		if err != nil || !withinRoot(canonicalRoot, parentPath) {
			_ = parent.Close()
			continue
		}
		pathInfo, err := os.Stat(parentPath)
		if err != nil || !os.SameFile(parentInfo, pathInfo) {
			_ = parent.Close()
			continue
		}
		dir, err := os.Open(parentPath)
		if err != nil {
			_ = parent.Close()
			continue
		}
		dirInfo, err := dir.Stat()
		if err != nil || !os.SameFile(parentInfo, dirInfo) {
			_ = dir.Close()
			_ = parent.Close()
			continue
		}
		return &currentSource{
			location: location,
			parent:   parent,
			dir:      dir,
			name:     filepath.Base(location.relative),
		}, true
	}
	return nil, false
}

func openOutputParent(root *os.Root, rootPath, relative string, expected os.FileInfo) (*os.Root, *os.File, string, error) {
	parentName := filepath.Dir(relative)
	parent, err := root.OpenRoot(parentName)
	if err != nil {
		return nil, nil, "", err
	}
	parentInfo, err := parent.Stat(".")
	if err != nil || (expected != nil && !os.SameFile(expected, parentInfo)) {
		_ = parent.Close()
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", errors.New("output directory changed after artifact validation")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(rootPath, parentName))
	if err != nil || !withinRoot(rootPath, resolved) {
		_ = parent.Close()
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", errors.New("output directory escaped its root")
	}
	resolvedInfo, err := os.Stat(resolved)
	if err != nil || !os.SameFile(parentInfo, resolvedInfo) {
		_ = parent.Close()
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", errors.New("output directory changed after artifact validation")
	}
	dir, err := os.Open(resolved)
	if err != nil {
		_ = parent.Close()
		return nil, nil, "", err
	}
	dirInfo, err := dir.Stat()
	if err != nil || !os.SameFile(parentInfo, dirInfo) {
		_ = dir.Close()
		_ = parent.Close()
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", errors.New("output directory changed after artifact validation")
	}
	return parent, dir, resolved, nil
}

func fileIdentityFromRoot(root *os.Root, rootPath, relative string, parentInfo os.FileInfo) (fileID, os.FileInfo, bool, error) {
	parent, dir, _, err := openOutputParent(root, rootPath, relative, parentInfo)
	if err != nil {
		return fileID{}, nil, false, err
	}
	defer parent.Close()
	defer dir.Close()
	name := filepath.Base(relative)
	// ONE observation for both the identity check and the evidence: open the
	// entry through the anchored directory handle and read its identity from
	// the OPENED descriptor (fstat — no second pathname lookup); the
	// descriptor's own stat is the evidence, so both describe the same file
	// object (finding 4849278887). When the open cannot complete (on Unix a
	// published symlink, where O_NOFOLLOW refuses the link itself), the
	// identity falls back to the anchored fstatat and the no-follow stat is
	// returned WITH the identity through fileIdentityAtWithStat — the
	// identity and the evidence describe the SAME entry, never a second
	// observation of a possibly different one (finding #10).
	if f, openErr := openReadFileAt(dir, name); openErr == nil {
		id, idOK := fileIdentityOfHandle(f)
		info, statErr := f.Stat()
		_ = f.Close()
		if idOK && statErr == nil {
			return id, info, true, nil
		}
		if idOK {
			return id, nil, true, nil
		}
	}
	// The open above could not complete (on Unix a published symlink, where
	// O_NOFOLLOW refuses the link itself): fall back to the anchored
	// fstatat and return the no-follow stat WITH the identity it names
	// (finding #10). The identity and the stat come from ONE observation, so
	// they describe the same entry: a concurrent writer that substitutes one
	// entry for another cannot make the identity describe one entry while the
	// recorded evidence describes a different one. Returning nil here would
	// leave the caller recording a DETACHED stat (a separate pathname Lstat)
	// against this identity — the substitution window finding #10 describes.
	id, info, ok := fileIdentityAtWithStat(dir, name)
	if !ok {
		return id, nil, false, nil
	}
	return id, info, true, nil
}

func newFileModeTempName(root *os.Root, suffix string) (string, error) {
	for range 8 {
		var random [12]byte
		if _, err := cryptorand.Read(random[:]); err != nil {
			return "", err
		}
		name := ".bragi-filemode-" + hex.EncodeToString(random[:]) + "-" + suffix
		if _, err := root.Lstat(name); os.IsNotExist(err) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not create a unique file-mode name")
}

func newFileModeTempDir(root *os.Root) (string, error) {
	for range 8 {
		var random [12]byte
		if _, err := cryptorand.Read(random[:]); err != nil {
			return "", err
		}
		name := ".bragi-filemode-" + hex.EncodeToString(random[:])
		if err := root.Mkdir(name, 0o700); err == nil {
			return name, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
	return "", errors.New("could not create a unique file-mode directory")
}

type sidecarBackup struct {
	parent     *os.Root
	dir        *os.File
	backupDir  *os.File
	directory  string
	original   string
	backup     string
	identity   fileID
	recoveryAt string
	// cleanupRemove, when set, removes this backup's (now empty) recovery
	// directory in place of the platform call. Bound per backup at capture
	// time so restore and cleanup share one seam.
	cleanupRemove func(backup *sidecarBackup) error
}

func (b *sidecarBackup) close() {
	if b == nil {
		return
	}
	if b.backupDir != nil {
		_ = b.backupDir.Close()
	}
	if b.dir != nil {
		_ = b.dir.Close()
	}
	if b.parent != nil {
		_ = b.parent.Close()
	}
}

func removeSidecarBackupDirectory(backup *sidecarBackup) error {
	if backup.backupDir == nil {
		return errors.New("chapter sidecar backup directory handle is unavailable")
	}
	if backup.cleanupRemove != nil {
		return backup.cleanupRemove(backup)
	}
	return removeDirectoryAt(backup.dir, backup.directory, backup.backupDir)
}

func backupChapterSidecars(root *os.Root, rootPath string, sidecars []string, hooks fileModeHooks) ([]sidecarBackup, error) {
	var backups []sidecarBackup
	for _, relative := range sidecars {
		parentName := filepath.Dir(relative)
		parent, err := root.OpenRoot(parentName)
		if err != nil {
			return backups, err
		}
		parentInfo, err := parent.Stat(".")
		if err != nil {
			_ = parent.Close()
			return backups, err
		}
		parentPath, err := filepath.EvalSymlinks(filepath.Join(rootPath, parentName))
		if err != nil || !withinRoot(rootPath, parentPath) {
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			return backups, errors.New("chapter sidecar directory escaped the output root")
		}
		pathInfo, err := os.Stat(parentPath)
		if err != nil || !os.SameFile(parentInfo, pathInfo) {
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			return backups, errors.New("chapter sidecar directory changed")
		}
		dir, err := os.Open(parentPath)
		if err != nil {
			_ = parent.Close()
			return backups, err
		}
		dirInfo, err := dir.Stat()
		if err != nil || !os.SameFile(parentInfo, dirInfo) {
			_ = dir.Close()
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			return backups, errors.New("chapter sidecar directory changed")
		}
		name := filepath.Base(relative)
		info, err := parent.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			_ = dir.Close()
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			return backups, errors.New("chapter sidecar is not a regular file")
		}
		if hooks.afterSidecarLstat != nil {
			hooks.afterSidecarLstat(filepath.Join(parentPath, name))
		}
		identity, ok := fileIdentity(filepath.Join(parentPath, name), info)
		if !ok {
			_ = dir.Close()
			_ = parent.Close()
			return backups, errors.New("chapter sidecar identity is unavailable")
		}
		tmp, err := newFileModeTempDir(parent)
		if err != nil {
			_ = dir.Close()
			_ = parent.Close()
			return backups, err
		}
		backupDir, err := openDirectoryAt(dir, tmp)
		if err != nil {
			_ = dir.Close()
			_ = parent.Close()
			return backups, fmt.Errorf("open chapter sidecar recovery directory: %w", err)
		}
		backupDirInfo, err := backupDir.Stat()
		namedBackupInfo, namedErr := parent.Lstat(tmp)
		if err != nil || namedErr != nil || !namedBackupInfo.IsDir() || !os.SameFile(backupDirInfo, namedBackupInfo) {
			_ = backupDir.Close()
			_ = dir.Close()
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			if namedErr != nil {
				return backups, namedErr
			}
			return backups, errors.New("chapter sidecar recovery directory changed")
		}
		recoveryAt := filepath.Join(parentPath, tmp, name)
		if err := renameFileAt(dir, name, backupDir, name, true); err != nil {
			backup := sidecarBackup{parent: parent, dir: dir, backupDir: backupDir, directory: tmp, original: name, backup: name, identity: identity, recoveryAt: recoveryAt, cleanupRemove: hooks.sidecarCleanupRemove}
			_ = removeSidecarBackupDirectory(&backup)
			backup.close()
			return backups, err
		}
		movedID, movedOK := fileIdentityAt(backupDir, name)
		if !movedOK || !identity.equal(movedID) {
			restoreErr := error(nil)
			if movedOK {
				currentID, currentOK := fileIdentityAt(backupDir, name)
				if !currentOK || !currentID.equal(movedID) {
					restoreErr = errors.New("chapter sidecar recovery entry changed")
				} else {
					restoreErr = renameFileAt(backupDir, name, dir, name, true)
				}
			} else {
				restoreErr = errors.New("chapter sidecar recovery identity is unavailable")
			}
			backup := sidecarBackup{parent: parent, dir: dir, backupDir: backupDir, directory: tmp, original: name, backup: name, identity: identity, recoveryAt: recoveryAt, cleanupRemove: hooks.sidecarCleanupRemove}
			if restoreErr != nil {
				backups = append(backups, backup)
				return backups, fmt.Errorf("chapter sidecar changed during finalization; recovery file retained at %s (restore failed: %v)", recoveryAt, restoreErr)
			}
			if cleanupErr := removeSidecarBackupDirectory(&backup); cleanupErr != nil {
				backup.close()
				return backups, fmt.Errorf("chapter sidecar restored; recovery directory remains at %s (%v)", filepath.Dir(recoveryAt), cleanupErr)
			}
			backup.close()
			return backups, errors.New("chapter sidecar changed during finalization")
		}
		backup := sidecarBackup{
			parent: parent, dir: dir, backupDir: backupDir, directory: tmp, original: name, backup: name,
			identity: identity, recoveryAt: recoveryAt, cleanupRemove: hooks.sidecarCleanupRemove,
		}
		if hooks.afterSidecarBackup != nil {
			hooks.afterSidecarBackup(&backup)
		}
		backups = append(backups, backup)
	}
	return backups, nil
}

// restoreChapterSidecars puts each backed-up sidecar back at its original
// path. A file that cannot be restored is a genuine failure (the error); a
// restored file whose EMPTY recovery directory cannot be removed is a
// cleanup-only warning (the return string), never a failure.
func restoreChapterSidecars(backups []sidecarBackup) (string, error) {
	var failures, warnings []string
	for i := len(backups) - 1; i >= 0; i-- {
		backup := &backups[i]
		currentID, ok := fileIdentityAt(backup.backupDir, backup.backup)
		if !ok || !backup.identity.equal(currentID) {
			failures = append(failures, fmt.Sprintf("%s (backup identity changed)", backup.recoveryAt))
			continue
		}
		if err := renameFileAt(backup.backupDir, backup.backup, backup.dir, backup.original, true); err != nil {
			failures = append(failures, fmt.Sprintf("%s (%v)", backup.recoveryAt, err))
			continue
		}
		if err := removeSidecarBackupDirectory(backup); err != nil {
			warnings = append(warnings, fmt.Sprintf("empty sidecar recovery directory remains at %s (directory removal refused; no files retained)", filepath.Dir(backup.recoveryAt)))
		}
	}
	for i := range backups {
		backups[i].close()
	}
	if len(failures) > 0 {
		return strings.Join(warnings, "; "), fmt.Errorf("chapter sidecar recovery files retained at %s", strings.Join(failures, ", "))
	}
	return strings.Join(warnings, "; "), nil
}

func cleanupChapterSidecars(backups []sidecarBackup) string {
	var retained, warnings []string
	for i := range backups {
		backup := &backups[i]
		currentID, ok := fileIdentityAt(backup.backupDir, backup.backup)
		if !ok || !backup.identity.equal(currentID) {
			retained = append(retained, backup.recoveryAt)
		} else if err := removeFileAt(backup.backupDir, backup.backup); err != nil {
			retained = append(retained, backup.recoveryAt)
		} else if err := removeSidecarBackupDirectory(backup); err != nil {
			// The backup file is removed; only its EMPTY directory remains.
			// A cleanup-only condition, reported as a warning, never as a
			// retained recovery file.
			warnings = append(warnings, fmt.Sprintf("empty sidecar recovery directory remains at %s (directory removal refused; no files retained)", filepath.Dir(backup.recoveryAt)))
		}
		backup.close()
	}
	if len(retained) > 0 {
		return "chapter sidecar recovery files remain at " + strings.Join(retained, ", ")
	}
	return strings.Join(warnings, "; ")
}

type fileModeOutcome struct {
	warning         string
	applied         bool
	movedSourcePath string
	removedSidecars []string
	outputIdentity  fileID
	outputIDOK      bool
	transaction     *fileModeTransaction
	// stagingSource is the location applyFileMode verified the source at
	// finalization time. For a published symlink it is the file the link
	// targets, which may be the engine's CompletedDir entry rather than the
	// original input path: the final trust check must cover that location
	// too, not only the captured input.
	stagingSource sourceLocation
}

type fileModeHooks struct {
	afterSymlinkInstall     func()
	restoreSymlink          func(root *os.Root, backup, output string) error
	symlinkTargetTrusted    func(path string, expected fileID) bool
	afterSidecarLstat       func(path string)
	afterArtifactValidation func()
	afterFileModeApply      func(path string)
	// moveRecoveryLink, when set, performs the move's recovery hard link in
	// place of linkFileAt. Tests use it to inject a deterministic link
	// denial (a filesystem without hard-link support).
	moveRecoveryLink func(sourceDir, destDir *os.File, name string) error
	// movePostInstall, when set, runs after the move has installed the
	// source at the output and verified it. Tests use it to arrange a late,
	// genuine failure (for example removing the source) so the rollback must
	// recover from the secured recovery entry.
	movePostInstall func(tx *fileModeTransaction)
	// recoveryDirRemove, when set, removes the (now empty) recovery
	// directory in place of the platform call. Tests use it to inject a
	// deterministic directory-removal refusal, modeling a group-writable
	// output directory without the sticky bit.
	recoveryDirRemove func(dir *os.File, name string) error
	// sidecarCleanupRemove, when set, removes a sidecar backup's (now
	// empty) recovery directory in place of the platform call. Tests use
	// it to inject a deterministic empty-directory refusal while a
	// genuine restore failure is injected through the same transaction's
	// other seams.
	sidecarCleanupRemove func(backup *sidecarBackup) error
	// stagingDirectoryTrusted, when set, reports whether the opened
	// recovery staging directory is private enough to receive regular
	// files. It is checked on the opened handle before the first file
	// moves into staging. Tests use it to inject a deterministic
	// refusal; production binds the check to the same handle every
	// staging operation already uses.
	stagingDirectoryTrusted func(staging *os.File) bool
	// afterOutputClaim, when set, runs after the processed output has
	// been claimed into staging and before the staged entry is
	// installed at the output name. Tests use it to re-occupy the
	// output name so the no-replace install must refuse.
	afterOutputClaim func(tx *fileModeTransaction)
	// afterSidecarBackup, when set, runs after a sidecar is safely in
	// its recovery directory. Tests use it to arrange a deterministic
	// restore failure (for example removing the backup) so the
	// rollback must report a genuine restore error.
	afterSidecarBackup func(backup *sidecarBackup)
}

// appendNotices joins cleanup-only notices (for example a retained empty
// recovery directory) onto a user-facing cause string.
func appendNotices(cause string, notices ...string) string {
	var kept []string
	for _, notice := range notices {
		if notice != "" {
			kept = append(kept, notice)
		}
	}
	if len(kept) == 0 {
		return cause
	}
	return cause + "; " + strings.Join(kept, "; ")
}

func applyFileMode(root *os.Root, rootPath, relative string, outputID fileID, outputIDOK bool, outputParentInfo os.FileInfo, source *fileModeSource, sourceWarning string, mode string, chapterSidecars []string, hooks fileModeHooks) (fileModeOutcome, error) {
	fallback := func(reason string) (fileModeOutcome, error) {
		return fileModeOutcome{warning: reason + " — kept the processed copy"}, nil
	}
	if mode == "" || mode == "copy" {
		return fileModeOutcome{}, nil
	}
	if mode != "move" && mode != "hardlink" && mode != "symlink" {
		return fallback(fmt.Sprintf("file mode %q is unknown", mode))
	}
	if sourceWarning != "" {
		return fallback(fmt.Sprintf("file mode %q: %s", mode, sourceWarning))
	}
	if source == nil {
		return fallback(fmt.Sprintf("file mode %q: source identity could not be established", mode))
	}
	current, ok := source.current()
	if !ok {
		return fallback(fmt.Sprintf("file mode %q: source changed or moved after the engine started", mode))
	}
	handlesTransferred := false
	defer func() {
		if !handlesTransferred {
			current.close()
		}
	}()

	if !outputIDOK || outputParentInfo == nil {
		return fallback(fmt.Sprintf("file mode %q: output identity could not be established", mode))
	}
	outputParent, outputDir, outputParentPath, err := openOutputParent(root, rootPath, relative, outputParentInfo)
	if err != nil {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: output directory changed after validation: %w", mode, err)
	}
	defer func() {
		if !handlesTransferred {
			_ = outputParent.Close()
			_ = outputDir.Close()
		}
	}()
	outputName := filepath.Base(relative)
	_, err = outputParent.Lstat(outputName)
	if err != nil {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: validated output is no longer available: %w", mode, err)
	}
	currentOutputID, currentOutputOK := fileIdentityAt(outputDir, outputName)
	if !currentOutputOK || !outputID.equal(currentOutputID) {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: validated output changed before replacement", mode)
	}

	var symlinkTarget, canonicalSource string
	if mode == "symlink" {
		trustSource := hooks.symlinkTargetTrusted
		if trustSource == nil {
			trustSource = trustedSymlinkTarget
		}
		if !trustSource(current.location.absolute, source.identity) {
			return fallback("file mode symlink: source path is not proven safe from less-trusted changes")
		}
		canonicalSource, err = filepath.EvalSymlinks(current.location.absolute)
		if err != nil {
			return fallback("file mode symlink: source no longer resolves")
		}
		canonicalRoot, rerr := filepath.EvalSymlinks(current.location.rootPath)
		if rerr != nil || !withinRoot(canonicalRoot, canonicalSource) {
			return fallback("file mode symlink: source is outside its authorized root")
		}
		symlinkTarget, err = filepath.Rel(outputParentPath, canonicalSource)
		if err != nil {
			return fallback(fmt.Sprintf("file mode symlink: cannot compute relative target: %v", err))
		}
	}

	backups, err := backupChapterSidecars(root, rootPath, chapterSidecars, hooks)
	if err != nil {
		restoreWarning, restoreErr := restoreChapterSidecars(backups)
		if restoreErr != nil {
			return fileModeOutcome{}, fmt.Errorf("file mode %q: %v; %w", mode, err, restoreErr)
		}
		return fallback(appendNotices(fmt.Sprintf("chapter sidecar could not be moved safely: %v", err), restoreWarning))
	}
	restoreSidecars := func(cause string) (fileModeOutcome, error) {
		restoreWarning, restoreErr := restoreChapterSidecars(backups)
		if restoreErr != nil {
			return fileModeOutcome{}, fmt.Errorf("file mode %q: %s; %w", mode, cause, restoreErr)
		}
		return fallback(appendNotices(cause, restoreWarning))
	}
	removedSidecars := append([]string(nil), chapterSidecars...)

	tx, err := newFileModeTransaction(outputParent, outputDir, outputParentPath, outputName, outputID, source.identity, current, mode, backups, hooks)
	if err != nil {
		return restoreSidecars(fmt.Sprintf("file mode %q: could not secure recovery data: %v", mode, err))
	}
	handlesTransferred = true
	rollback := func(reason string, allowFallback bool) (fileModeOutcome, error) {
		warning, err := tx.rollback()
		if err != nil {
			return fileModeOutcome{}, fmt.Errorf("%s; %w", appendNotices(reason, warning), err)
		}
		if allowFallback {
			return fallback(appendNotices(reason, warning))
		}
		return fileModeOutcome{}, errors.New(appendNotices(reason, warning))
	}

	switch mode {
	case "move":
		// Secure a recovery entry for the source before the rename-based
		// move. A hard link keeps the source's own inode (rollback restores
		// the original identity); when the filesystem refuses links
		// (link(2) EPERM: unsupported filesystem, protected_hardlinks) a
		// descriptor-bound copy preserves the source's bytes instead.
		link := hooks.moveRecoveryLink
		if link == nil {
			link = func(sourceDir, destDir *os.File, name string) error {
				return linkFileAt(sourceDir, name, destDir, tx.movedSourceName)
			}
		}
		switch err := link(current.dir, tx.backupDir, current.name); {
		case err == nil:
			tx.movedSourceLinked = true
		case linkSupportUnavailable(err):
			if err := tx.recoverMoveSourceByCopy(); err != nil {
				return rollback(fmt.Sprintf("file mode move: source recovery could not be secured: %v", err), true)
			}
			tx.movedSourceCopied = true
		default:
			return rollback(fmt.Sprintf("file mode move: source recovery could not be secured: %v", err), true)
		}
		movedID, movedOK := fileIdentityAt(tx.backupDir, tx.movedSourceName)
		if !movedOK || (tx.movedSourceLinked && !movedID.equal(source.identity)) {
			return rollback("file mode move: source changed before it could be claimed", true)
		}
		claimName, err := newFileModeTempName(current.parent, "claimed")
		if err != nil {
			return rollback(fmt.Sprintf("file mode move: %v", err), true)
		}
		tx.sourceClaim = claimName
		if err := renameFileAt(current.dir, current.name, current.dir, claimName, true); err != nil {
			return rollback(fmt.Sprintf("file mode move: source could not be claimed: %v", err), true)
		}
		tx.sourceClaimed = true
		tx.sourceClaimID, tx.sourceClaimIDOK = fileIdentityAt(current.dir, claimName)
		if !tx.sourceClaimIDOK || !tx.sourceClaimID.equal(source.identity) {
			return rollback("file mode move: source changed before it could be claimed", true)
		}
		if err := tx.claimOutput(); err != nil {
			return rollback(fmt.Sprintf("file mode move: %v", err), false)
		}
		if err := renameFileAt(current.dir, claimName, tx.backupDir, tx.installedName, true); err != nil {
			return rollback(fmt.Sprintf("file mode move: source could not be staged: %v", err), true)
		}
		tx.sourceClaimed = false
		tx.stagedInstalled = true
		tx.installedID = source.identity
		tx.installedIDOK = true
		// The claim moved the validated output out of outputName, so the
		// name is free and the install must not clobber anything that
		// reappeared: no-replace turns a re-occupied name into a safe
		// rollback, never an overwrite.
		if err := renameFileAt(tx.backupDir, tx.installedName, outputDir, outputName, true); err != nil {
			return rollback(fmt.Sprintf("file mode move: %v", err), true)
		}
		tx.stagedInstalled = false
		tx.outputInstalled = true
		installedID, installedOK := fileIdentityAt(outputDir, outputName)
		if !installedOK || !installedID.equal(source.identity) {
			return rollback("file mode move: final output identity could not be verified", false)
		}
		if hooks.movePostInstall != nil {
			hooks.movePostInstall(tx)
		}
		return fileModeOutcome{
			warning: "file mode move applied — the output carries the source's own bytes; fetched metadata was not applied",
			applied: true, movedSourcePath: filepath.Join(rootPath, relative), removedSidecars: removedSidecars,
			outputIdentity: installedID, outputIDOK: true, transaction: tx, stagingSource: current.location,
		}, nil

	case "hardlink":
		if err := linkFileAt(current.dir, current.name, tx.backupDir, tx.installedName); err != nil {
			return rollback(fmt.Sprintf("file mode hardlink: %v", err), true)
		}
		tx.stagedInstalled = true
		tx.installedID = source.identity
		tx.installedIDOK = true
		stagedID, stagedOK := fileIdentityAt(tx.backupDir, tx.installedName)
		if !stagedOK || !stagedID.equal(source.identity) {
			return rollback("file mode hardlink: linked source identity changed", false)
		}
		if err := tx.claimOutput(); err != nil {
			return rollback(fmt.Sprintf("file mode hardlink: %v", err), false)
		}
		// The claim moved the validated output out of outputName, so the
		// name is free and the install must not clobber anything that
		// reappeared: no-replace turns a re-occupied name into a safe
		// rollback, never an overwrite.
		if err := renameFileAt(tx.backupDir, tx.installedName, outputDir, outputName, true); err != nil {
			return rollback(fmt.Sprintf("file mode hardlink: %v", err), true)
		}
		tx.stagedInstalled = false
		tx.outputInstalled = true
		installedID, installedOK := fileIdentityAt(outputDir, outputName)
		if !installedOK || !installedID.equal(source.identity) {
			return rollback("file mode hardlink: final output identity could not be verified", false)
		}
		return fileModeOutcome{
			warning: "file mode hardlink applied — the output carries the source's own bytes; fetched metadata was not applied",
			applied: true, removedSidecars: removedSidecars,
			outputIdentity: installedID, outputIDOK: true, transaction: tx, stagingSource: current.location,
		}, nil

	case "symlink":
		stagedTarget := symlinkTarget
		stagedPath := filepath.Join(tx.backupDirectory, tx.installedName)
		if err := tx.outputParent.Symlink(stagedTarget, stagedPath); err != nil {
			return rollback(fmt.Sprintf("file mode symlink: %v", err), true)
		}
		tx.stagedInstalled = true
		tx.installedID, tx.installedIDOK = fileIdentityAt(tx.backupDir, tx.installedName)
		if !tx.installedIDOK {
			return rollback("file mode symlink: staged link identity is unavailable", false)
		}
		stagedLink, readErr := tx.outputParent.Readlink(stagedPath)
		if readErr != nil || stagedLink != stagedTarget {
			return rollback("file mode symlink: staged target changed before install", true)
		}
		resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(outputParentPath, stagedLink))
		if resolveErr != nil || resolved != canonicalSource {
			return rollback("file mode symlink: target does not resolve to the authorized source", true)
		}
		targetInfo, statErr := os.Stat(resolved)
		var targetID fileID
		targetOK := false
		if statErr == nil {
			targetID, targetOK = fileIdentity(resolved, targetInfo)
		}
		if statErr != nil || !targetOK || !targetID.equal(source.identity) {
			return rollback("file mode symlink: target identity changed before install", true)
		}
		currentAgain, sourceOK := source.current()
		if currentAgain != nil {
			currentAgain.close()
		}
		if !sourceOK {
			return rollback("file mode symlink: source changed before install", true)
		}
		if err := tx.claimOutput(); err != nil {
			return rollback(fmt.Sprintf("file mode symlink: %v", err), false)
		}
		// The claim moved the validated output out of outputName, so the
		// name is free and the install must not clobber anything that
		// reappeared: no-replace turns a re-occupied name into a safe
		// rollback, never an overwrite.
		if err := renameFileAt(tx.backupDir, tx.installedName, outputDir, outputName, true); err != nil {
			return rollback(fmt.Sprintf("file mode symlink: %v", err), true)
		}
		tx.stagedInstalled = false
		tx.outputInstalled = true
		if hooks.afterSymlinkInstall != nil {
			hooks.afterSymlinkInstall()
		}
		installedTarget, readErr := outputParent.Readlink(outputName)
		installedInfo, installedErr := outputParent.Lstat(outputName)
		installedID, installedOK := fileIdentityAt(outputDir, outputName)
		resolved, resolveErr = filepath.EvalSymlinks(filepath.Join(outputParentPath, installedTarget))
		targetInfo, statErr = os.Stat(resolved)
		targetID = fileID{}
		targetOK = false
		if statErr == nil {
			targetID, targetOK = fileIdentity(resolved, targetInfo)
		}
		currentAgain, sourceOK = source.current()
		if currentAgain != nil {
			currentAgain.close()
		}
		invalid := readErr != nil || installedTarget != symlinkTarget || resolveErr != nil || resolved != canonicalSource ||
			statErr != nil || !targetOK || !targetID.equal(source.identity) || installedErr != nil || !installedOK ||
			installedInfo.Mode()&os.ModeSymlink == 0 || !installedID.equal(tx.installedID) || !sourceOK
		if invalid {
			return rollback("file mode symlink: installed link failed verification and the processed copy was restored", true)
		}
		return fileModeOutcome{
			warning: "file mode symlink applied — the output carries the source's own bytes; fetched metadata was not applied",
			applied: true, removedSidecars: removedSidecars,
			outputIdentity: installedID, outputIDOK: true, transaction: tx, stagingSource: current.location,
		}, nil
	}
	return fallback(fmt.Sprintf("file mode %q is unsupported", mode))
}
