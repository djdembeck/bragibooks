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
	directory  string
	original   string
	backup     string
	recoveryAt string
}

func (b *sidecarBackup) close() {
	if b == nil {
		return
	}
	if b.dir != nil {
		_ = b.dir.Close()
	}
	if b.parent != nil {
		_ = b.parent.Close()
	}
}

func backupChapterSidecars(root *os.Root, rootPath string, sidecars []string) ([]sidecarBackup, error) {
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
		identity, ok := fileIdentity(relative, info)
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
		backupName := filepath.Join(tmp, name)
		if err := renameFileAt(dir, name, dir, backupName, true); err != nil {
			_ = parent.RemoveAll(tmp)
			_ = dir.Close()
			_ = parent.Close()
			return backups, err
		}
		movedInfo, err := parent.Lstat(backupName)
		var movedID fileID
		movedOK := false
		if err == nil {
			movedID, movedOK = fileIdentity(relative, movedInfo)
		}
		if err != nil || !movedOK || !identity.equal(movedID) {
			if restoreErr := renameFileAt(dir, backupName, dir, name, true); restoreErr != nil {
				backups = append(backups, sidecarBackup{
					parent: parent, dir: dir, directory: tmp, original: name, backup: backupName,
					recoveryAt: filepath.Join(parentPath, backupName),
				})
				return backups, fmt.Errorf("chapter sidecar changed during finalization; recovery file retained at %s (restore failed: %v)", filepath.Join(parentPath, backupName), restoreErr)
			}
			_ = parent.RemoveAll(tmp)
			_ = dir.Close()
			_ = parent.Close()
			if err != nil {
				return backups, err
			}
			return backups, errors.New("chapter sidecar changed during finalization")
		}
		backups = append(backups, sidecarBackup{
			parent: parent, dir: dir, directory: tmp, original: name, backup: backupName,
			recoveryAt: filepath.Join(parentPath, backupName),
		})
	}
	return backups, nil
}

func restoreChapterSidecars(backups []sidecarBackup) error {
	var failures []string
	for i := len(backups) - 1; i >= 0; i-- {
		backup := &backups[i]
		if err := renameFileAt(backup.dir, backup.backup, backup.dir, backup.original, true); err != nil {
			failures = append(failures, fmt.Sprintf("%s (%v)", backup.recoveryAt, err))
			continue
		}
		_ = backup.parent.RemoveAll(backup.directory)
	}
	for i := range backups {
		backups[i].close()
	}
	if len(failures) > 0 {
		return fmt.Errorf("chapter sidecar recovery files retained at %s", strings.Join(failures, ", "))
	}
	return nil
}

func cleanupChapterSidecars(backups []sidecarBackup) string {
	var retained []string
	for i := range backups {
		if err := backups[i].parent.RemoveAll(backups[i].directory); err != nil {
			retained = append(retained, backups[i].recoveryAt)
		}
		backups[i].close()
	}
	if len(retained) > 0 {
		return "chapter sidecar recovery files remain at " + strings.Join(retained, ", ")
	}
	return ""
}

type fileModeOutcome struct {
	warning         string
	applied         bool
	movedSourcePath string
	removedSidecars []string
	outputIdentity  fileID
	outputIDOK      bool
}

type fileModeHooks struct {
	afterSymlinkInstall func()
	restoreSymlink      func(root *os.Root, backup, output string) error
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
	defer current.close()

	if !outputIDOK || outputParentInfo == nil {
		return fallback(fmt.Sprintf("file mode %q: output identity could not be established", mode))
	}
	outputParent, outputDir, outputParentPath, err := openOutputParent(root, rootPath, relative, outputParentInfo)
	if err != nil {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: output directory changed after validation: %w", mode, err)
	}
	defer outputParent.Close()
	defer outputDir.Close()
	outputName := filepath.Base(relative)
	outputInfo, err := outputParent.Lstat(outputName)
	if err != nil {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: validated output is no longer available: %w", mode, err)
	}
	currentOutputID, currentOutputOK := fileIdentity(relative, outputInfo)
	if !currentOutputOK || !outputID.equal(currentOutputID) {
		return fileModeOutcome{}, fmt.Errorf("file mode %q: validated output changed before replacement", mode)
	}

	var symlinkTarget, canonicalSource string
	if mode == "symlink" {
		if !trustedSymlinkTarget(current.location.absolute, source.identity) {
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

	backups, err := backupChapterSidecars(root, rootPath, chapterSidecars)
	if err != nil {
		if restoreErr := restoreChapterSidecars(backups); restoreErr != nil {
			return fileModeOutcome{}, fmt.Errorf("file mode %q: %v; %w", mode, err, restoreErr)
		}
		return fallback(fmt.Sprintf("chapter sidecar could not be moved safely: %v", err))
	}
	restoreSidecars := func(cause string) (fileModeOutcome, error) {
		if restoreErr := restoreChapterSidecars(backups); restoreErr != nil {
			return fileModeOutcome{}, fmt.Errorf("file mode %q: %s; %w", mode, cause, restoreErr)
		}
		return fallback(cause)
	}
	removedSidecars := append([]string(nil), chapterSidecars...)

	switch mode {
	case "move":
		claimName, err := newFileModeTempName(current.parent, "claimed")
		if err != nil {
			return restoreSidecars(fmt.Sprintf("file mode move: %v", err))
		}
		recoveryPath := filepath.Join(current.location.rootPath, filepath.Dir(current.location.relative), claimName)
		if err := renameFileAt(current.dir, current.name, current.dir, claimName, true); err != nil {
			return restoreSidecars(fmt.Sprintf("file mode move: source could not be claimed: %v", err))
		}
		claimedInfo, err := current.parent.Lstat(claimName)
		var claimedID fileID
		claimedOK := false
		if err == nil {
			claimedID, claimedOK = fileIdentity(recoveryPath, claimedInfo)
		}
		if err != nil || !claimedOK || !claimedID.equal(source.identity) {
			restoreErr := renameFileAt(current.dir, claimName, current.dir, current.name, true)
			if restoreErr == nil {
				return restoreSidecars("file mode move: source changed before it could be claimed")
			}
			if sidecarErr := restoreChapterSidecars(backups); sidecarErr != nil {
				return fileModeOutcome{}, fmt.Errorf("file mode move: source changed; source recovery is retained at %s (%v); %w", recoveryPath, restoreErr, sidecarErr)
			}
			return fileModeOutcome{warning: fmt.Sprintf("file mode move: source changed; recovery file retained at %s (%v) — kept the processed copy", recoveryPath, restoreErr)}, nil
		}
		if err := renameFileAt(current.dir, claimName, outputDir, outputName, false); err != nil {
			restoreErr := renameFileAt(current.dir, claimName, current.dir, current.name, true)
			if restoreErr == nil {
				return restoreSidecars(fmt.Sprintf("file mode move: %v", err))
			}
			if sidecarErr := restoreChapterSidecars(backups); sidecarErr != nil {
				return fileModeOutcome{}, fmt.Errorf("file mode move failed (%v); source recovery is retained at %s (%v); %w", err, recoveryPath, restoreErr, sidecarErr)
			}
			return fileModeOutcome{warning: fmt.Sprintf("file mode move failed (%v); source recovery is retained at %s (%v) — kept the processed copy", err, recoveryPath, restoreErr)}, nil
		}
		installedInfo, inspectErr := outputParent.Lstat(outputName)
		var installedID fileID
		installedOK := false
		if inspectErr == nil {
			installedID, installedOK = fileIdentity(filepath.Join(rootPath, relative), installedInfo)
		}
		if inspectErr != nil || !installedOK || !installedID.equal(source.identity) {
			if sidecarErr := restoreChapterSidecars(backups); sidecarErr != nil {
				return fileModeOutcome{}, fmt.Errorf("file mode move: final output identity could not be verified; %w", sidecarErr)
			}
			return fileModeOutcome{}, errors.New("file mode move: final output identity could not be verified")
		}
		if err := cleanupChapterSidecars(backups); err != "" {
			return fileModeOutcome{warning: fmt.Sprintf("file mode move applied; %s", err), applied: true, movedSourcePath: filepath.Join(rootPath, relative), removedSidecars: removedSidecars, outputIdentity: installedID, outputIDOK: true}, nil
		}
		return fileModeOutcome{warning: "file mode move applied — the output carries the source's own bytes; fetched metadata was not applied", applied: true, movedSourcePath: filepath.Join(rootPath, relative), removedSidecars: removedSidecars, outputIdentity: installedID, outputIDOK: true}, nil

	case "hardlink":
		linkName, err := newFileModeTempName(outputParent, "link")
		if err != nil {
			return restoreSidecars(fmt.Sprintf("file mode hardlink: %v", err))
		}
		if err := linkFileAt(current.dir, current.name, outputDir, linkName); err != nil {
			return restoreSidecars(fmt.Sprintf("file mode hardlink: %v", err))
		}
		linkInfo, err := outputParent.Lstat(linkName)
		var linkID fileID
		linkOK := false
		if err == nil {
			linkID, linkOK = fileIdentity(filepath.Join(outputParentPath, linkName), linkInfo)
		}
		if err != nil || !linkOK || !linkInfo.Mode().IsRegular() || !linkID.equal(source.identity) {
			_ = outputParent.Remove(linkName)
			return restoreSidecars("file mode hardlink: linked source identity changed")
		}
		if err := renameFileAt(outputDir, linkName, outputDir, outputName, false); err != nil {
			_ = outputParent.Remove(linkName)
			return restoreSidecars(fmt.Sprintf("file mode hardlink: %v", err))
		}
		installedInfo, inspectErr := outputParent.Lstat(outputName)
		var installedID fileID
		installedOK := false
		if inspectErr == nil {
			installedID, installedOK = fileIdentity(filepath.Join(rootPath, relative), installedInfo)
		}
		if inspectErr != nil || !installedOK || !installedInfo.Mode().IsRegular() || !installedID.equal(source.identity) {
			if sidecarErr := restoreChapterSidecars(backups); sidecarErr != nil {
				return fileModeOutcome{}, fmt.Errorf("file mode hardlink: final output identity could not be verified; %w", sidecarErr)
			}
			return fileModeOutcome{}, errors.New("file mode hardlink: final output identity could not be verified")
		}
		cleanupWarning := cleanupChapterSidecars(backups)
		warning := "file mode hardlink applied — the output carries the source's own bytes; fetched metadata was not applied"
		if cleanupWarning != "" {
			warning += "; " + cleanupWarning
		}
		return fileModeOutcome{warning: warning, applied: true, removedSidecars: removedSidecars, outputIdentity: installedID, outputIDOK: true}, nil

	case "symlink":
		tmp, err := newFileModeTempDir(outputParent)
		if err != nil {
			return restoreSidecars(fmt.Sprintf("file mode symlink: %v", err))
		}
		keepTmp := false
		defer func() {
			if !keepTmp {
				_ = outputParent.RemoveAll(tmp)
			}
		}()
		backupName := filepath.Join(tmp, "backup")
		if err := outputParent.Link(outputName, backupName); err != nil {
			return restoreSidecars(fmt.Sprintf("file mode symlink: cannot keep a recovery copy: %v", err))
		}
		linkName := filepath.Join(tmp, "link")
		if err := outputParent.Symlink(symlinkTarget, linkName); err != nil {
			return restoreSidecars(fmt.Sprintf("file mode symlink: %v", err))
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(outputParentPath, symlinkTarget))
		if err != nil || resolved != canonicalSource {
			return restoreSidecars("file mode symlink: target does not resolve to the authorized source")
		}
		targetInfo, err := os.Stat(resolved)
		var targetID fileID
		targetOK := false
		if err == nil {
			targetID, targetOK = fileIdentity(resolved, targetInfo)
		}
		if err != nil || !targetOK || !targetID.equal(source.identity) {
			return restoreSidecars("file mode symlink: target identity changed before install")
		}
		if err := outputParent.Rename(linkName, outputName); err != nil {
			return restoreSidecars(fmt.Sprintf("file mode symlink: %v", err))
		}
		if hooks.afterSymlinkInstall != nil {
			hooks.afterSymlinkInstall()
		}
		installedTarget, readErr := outputParent.Readlink(outputName)
		resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(outputParentPath, installedTarget))
		targetInfo, statErr := os.Stat(resolved)
		targetID = fileID{}
		targetOK = false
		if statErr == nil {
			targetID, targetOK = fileIdentity(resolved, targetInfo)
		}
		installedInfo, installedErr := outputParent.Lstat(outputName)
		var installedID fileID
		installedOK := false
		if installedErr == nil {
			installedID, installedOK = fileIdentity(filepath.Join(rootPath, relative), installedInfo)
		}
		currentAgain, sourceOK := source.current()
		if currentAgain != nil {
			currentAgain.close()
		}
		invalid := readErr != nil || installedTarget != symlinkTarget || resolveErr != nil || resolved != canonicalSource ||
			statErr != nil || !targetOK || !targetID.equal(source.identity) || installedErr != nil || !installedOK || installedInfo.Mode()&os.ModeSymlink == 0 || !sourceOK
		if invalid {
			restore := hooks.restoreSymlink
			if restore == nil {
				restore = func(root *os.Root, backup, output string) error { return root.Rename(backup, output) }
			}
			if rerr := restore(outputParent, backupName, outputName); rerr != nil {
				keepTmp = true
				sidecarPaths := make([]string, len(backups))
				for i := range backups {
					sidecarPaths[i] = backups[i].recoveryAt
				}
				for i := range backups {
					backups[i].close()
				}
				return fileModeOutcome{}, fmt.Errorf("file mode symlink: installed link failed verification; processed output could not be restored (%v), recovery copy retained at %s; chapter recovery files retained at %s", rerr, filepath.Join(outputParentPath, backupName), strings.Join(sidecarPaths, ", "))
			}
			if sidecarErr := restoreChapterSidecars(backups); sidecarErr != nil {
				return fileModeOutcome{}, fmt.Errorf("file mode symlink: installed link failed verification; processed copy was restored; %w", sidecarErr)
			}
			return fallback("file mode symlink: installed link failed verification and the processed copy was restored")
		}
		_ = outputParent.Remove(backupName)
		cleanupWarning := cleanupChapterSidecars(backups)
		warning := "file mode symlink applied — the output carries the source's own bytes; fetched metadata was not applied"
		if cleanupWarning != "" {
			warning += "; " + cleanupWarning
		}
		return fileModeOutcome{warning: warning, applied: true, removedSidecars: removedSidecars, outputIdentity: installedID, outputIDOK: true}, nil
	}
	return fallback(fmt.Sprintf("file mode %q is unsupported", mode))
}
