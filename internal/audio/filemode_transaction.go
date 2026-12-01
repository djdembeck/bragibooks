package audio

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type fileModeTransaction struct {
	outputParent        *os.Root
	outputDir           *os.File
	backupDir           *os.File
	backupDirectory     string
	outputName          string
	originalName        string
	installedName       string
	movedSourceName     string
	recoveryDirPath     string
	originalRecovery    string
	movedSourceRecover  string
	originalID          fileID
	claimedID           fileID
	claimedIDOK         bool
	outputClaimed       bool
	installedID         fileID
	installedIDOK       bool
	outputInstalled     bool
	stagedInstalled     bool
	mode                string
	hooks               fileModeHooks
	sourceID            fileID
	current             *currentSource
	sourceClaim         string
	sourceClaimID       fileID
	sourceClaimIDOK     bool
	sourceClaimed       bool
	movedSourceLinked   bool
	movedSourceCopied   bool
	movedSourceBackup   fileID
	movedSourceBackupOK bool
	sidecars            []sidecarBackup
	sidecarsClosed      bool
	closed              bool
}

func newFileModeTransaction(parent *os.Root, outputDir *os.File, parentPath, outputName string, outputID fileID, sourceID fileID, current *currentSource, mode string, sidecars []sidecarBackup, hooks fileModeHooks) (*fileModeTransaction, error) {
	directory, err := newFileModeTempDir(parent)
	if err != nil {
		return nil, err
	}
	backupDir, err := openStagingDirectoryAt(outputDir, directory)
	if err != nil {
		return nil, fmt.Errorf("open audio recovery directory: %w", err)
	}
	openedInfo, err := backupDir.Stat()
	if err != nil {
		_ = backupDir.Close()
		return nil, err
	}
	namedInfo, err := parent.Lstat(directory)
	if err != nil || !namedInfo.IsDir() || !os.SameFile(openedInfo, namedInfo) {
		// The path may have been replaced after creation. Only attempt cleanup
		// through the opened expected handle, which refuses a different entry.
		_ = removeDirectoryAt(outputDir, directory, backupDir)
		_ = backupDir.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("audio recovery directory changed")
	}
	// Prove the OPENED staging directory itself is private before any
	// regular file moves into it. The check binds to the same handle every
	// later staging operation (create, link, rename, remove) uses, so the
	// directory verified here is the directory the files land in. A
	// group-writable parent is valid: the staging directory's own 0700
	// mode (or, on Windows, its ACL) is what protects its contents.
	trusted := stagingDirectoryTrusted(backupDir)
	if hooks.stagingDirectoryTrusted != nil {
		trusted = hooks.stagingDirectoryTrusted(backupDir)
	}
	if !trusted {
		_ = removeDirectoryAt(outputDir, directory, backupDir)
		_ = backupDir.Close()
		return nil, errors.New("audio recovery staging directory is not private")
	}
	recoveryDirPath := filepath.Join(parentPath, directory)
	return &fileModeTransaction{
		outputParent:       parent,
		outputDir:          outputDir,
		backupDir:          backupDir,
		backupDirectory:    directory,
		outputName:         outputName,
		originalName:       "original",
		installedName:      "installed",
		movedSourceName:    "moved-source",
		recoveryDirPath:    recoveryDirPath,
		originalRecovery:   filepath.Join(recoveryDirPath, "original"),
		movedSourceRecover: filepath.Join(recoveryDirPath, "moved-source"),
		originalID:         outputID,
		mode:               mode,
		hooks:              hooks,
		sourceID:           sourceID,
		current:            current,
		sidecars:           sidecars,
	}, nil
}

func (tx *fileModeTransaction) claimOutput() error {
	if tx.outputClaimed {
		return errors.New("processed output was already claimed")
	}
	if err := renameFileAt(tx.outputDir, tx.outputName, tx.backupDir, tx.originalName, true); err != nil {
		return err
	}
	tx.outputClaimed = true
	tx.claimedID, tx.claimedIDOK = fileIdentityAt(tx.backupDir, tx.originalName)
	if !tx.claimedIDOK || !tx.claimedID.equal(tx.originalID) {
		return errors.New("processed output changed while being claimed")
	}
	if tx.hooks.afterOutputClaim != nil {
		tx.hooks.afterOutputClaim(tx)
	}
	return nil
}

// recoverMoveSourceByCopy creates a descriptor-bound copy of the current
// source as the move recovery entry. It is used when a recovery hard link is
// unavailable (link(2) EPERM: unsupported filesystem, protected_hardlinks).
// The copy preserves the source's bytes; the source itself is not touched.
//
// The source's regular type and identity are verified on the OPENED handle
// (fstat), not on a second pathname lookup, so a concurrent same-path
// replacement cannot slip between open and copy. The created backup's
// identity is captured from its own handle and saved for rollback/commit
// verification.
func (tx *fileModeTransaction) recoverMoveSourceByCopy() error {
	source, err := openReadFileAt(tx.current.dir, tx.current.name)
	if err != nil {
		return fmt.Errorf("open source for recovery copy: %w", err)
	}
	defer source.Close()
	sourceInfo, err := source.Stat()
	if err != nil || !sourceInfo.Mode().IsRegular() {
		if err == nil {
			err = errors.New("source is no longer a regular file")
		}
		return fmt.Errorf("stat source for recovery copy: %w", err)
	}
	sourceID, ok := fileIdentityOfHandle(source)
	if !ok || !sourceID.equal(tx.sourceID) {
		return errors.New("source changed before recovery copy could be made")
	}
	backup, err := createFileAt(tx.backupDir, tx.movedSourceName)
	if err != nil {
		return fmt.Errorf("create recovery copy: %w", err)
	}
	backupID, ok := fileIdentityOfHandle(backup)
	if !ok {
		_ = backup.Close()
		return errors.New("recovery copy identity is unavailable")
	}
	written, copyErr := io.Copy(backup, source)
	closeErr := backup.Close()
	if copyErr == nil && written != sourceInfo.Size() {
		copyErr = fmt.Errorf("copied %d bytes, want %d", written, sourceInfo.Size())
	}
	if err := errors.Join(copyErr, closeErr); err != nil {
		if namedID, ok := fileIdentityAt(tx.backupDir, tx.movedSourceName); ok && namedID.equal(backupID) {
			_ = removeFileAt(tx.backupDir, tx.movedSourceName)
		}
		return fmt.Errorf("copy source bytes to recovery: %w", err)
	}
	tx.movedSourceBackup = backupID
	tx.movedSourceBackupOK = true
	return nil
}

func (tx *fileModeTransaction) closeHandles() {
	if tx == nil || tx.closed {
		return
	}
	tx.closed = true
	if !tx.sidecarsClosed {
		for i := range tx.sidecars {
			tx.sidecars[i].close()
		}
	}
	if tx.current != nil {
		tx.current.close()
	}
	if tx.backupDir != nil {
		_ = tx.backupDir.Close()
	}
	if tx.outputDir != nil {
		_ = tx.outputDir.Close()
	}
	if tx.outputParent != nil {
		_ = tx.outputParent.Close()
	}
}

func (tx *fileModeTransaction) preserve() {
	tx.closeHandles()
}

// cleanupRecoveryDirectory removes the now-empty recovery directory. A
// refusal to remove an EMPTY directory (for example a group-writable output
// directory without the sticky bit, a valid layout under umask 0002) is a
// cleanup-only condition and returns a warning; a non-empty directory means
// verified recovery files were retained and returns an error.
func (tx *fileModeTransaction) cleanupRecoveryDirectory() (string, error) {
	if err := tx.removeRecoveryDirectory(); err == nil {
		return "", nil
	}
	// A recovery directory that was never created leaves nothing to remove.
	if _, err := tx.outputParent.Lstat(tx.backupDirectory); os.IsNotExist(err) {
		return "", nil
	}
	entries, readErr := tx.backupDir.ReadDir(0)
	switch {
	case readErr != nil || len(entries) > 0:
		return "", fmt.Errorf("recovery files remain at %s", tx.recoveryDirPath)
	default:
		return fmt.Sprintf("empty recovery directory remains at %s (directory removal refused; no files retained)", tx.recoveryDirPath), nil
	}
}

func (tx *fileModeTransaction) removeRecoveryDirectory() error {
	if tx.hooks.recoveryDirRemove != nil {
		return tx.hooks.recoveryDirRemove(tx.outputDir, tx.backupDirectory)
	}
	return removeDirectoryAt(tx.outputDir, tx.backupDirectory, tx.backupDir)
}

// movedSourceBackupValid verifies the secured recovery entry: a hard link
// must be the source's own inode; a copy must be the exact file this
// transaction created (the identity captured from its own handle).
func (tx *fileModeTransaction) movedSourceBackupValid() (bool, string) {
	backupID, ok := fileIdentityAt(tx.backupDir, tx.movedSourceName)
	if !ok {
		return false, "identity changed"
	}
	if tx.movedSourceLinked {
		if !backupID.equal(tx.sourceID) {
			return false, "identity changed"
		}
		return true, ""
	}
	if !tx.movedSourceBackupOK || !backupID.equal(tx.movedSourceBackup) {
		return false, "identity changed"
	}
	return true, ""
}

func (tx *fileModeTransaction) recoveryLocations() []string {
	locations := make([]string, 0, 4)
	if tx.outputClaimed {
		locations = append(locations, tx.originalRecovery)
	}
	if tx.movedSourceLinked || tx.movedSourceCopied {
		locations = append(locations, tx.movedSourceRecover)
	}
	if tx.stagedInstalled {
		locations = append(locations, filepath.Join(tx.recoveryDirPath, tx.installedName))
	}
	return locations
}

// rollback restores everything the transaction touched. It returns a
// warning for cleanup-only conditions (a restored file whose EMPTY recovery
// directory remains) plus an error for genuine failures; a warning never
// masks a failure and, on its own, does not make the rollback fail.
func (tx *fileModeTransaction) rollback() (string, error) {
	if tx == nil || tx.closed {
		return "", nil
	}
	var failures []string
	if tx.outputInstalled && tx.installedIDOK {
		currentID, ok := fileIdentityAt(tx.outputDir, tx.outputName)
		if ok && currentID.equal(tx.installedID) {
			if err := renameFileAt(tx.outputDir, tx.outputName, tx.backupDir, tx.installedName, true); err != nil {
				failures = append(failures, fmt.Sprintf("installed output remains at the destination: %v", err))
			} else {
				tx.outputInstalled = false
				tx.stagedInstalled = true
			}
		}
	}

	sourceRestored := tx.mode != "move"
	if tx.stagedInstalled {
		stagedID, ok := fileIdentityAt(tx.backupDir, tx.installedName)
		if !ok || !tx.installedIDOK || !stagedID.equal(tx.installedID) {
			failures = append(failures, fmt.Sprintf("staged output recovery remains at %s (identity changed)", filepath.Join(tx.recoveryDirPath, tx.installedName)))
		} else if tx.mode == "move" {
			// In move mode the staged entry IS the source (the move renames
			// the claimed source into staging). Restore it to the source
			// path, preserving the source's original inode, before falling
			// back to the moved-source recovery.
			if _, occupied := fileIdentityAt(tx.current.dir, tx.current.name); occupied {
				failures = append(failures, fmt.Sprintf("staged source recovery remains at %s (source path is occupied)", filepath.Join(tx.recoveryDirPath, tx.installedName)))
			} else if err := renameFileAt(tx.backupDir, tx.installedName, tx.current.dir, tx.current.name, true); err != nil {
				failures = append(failures, fmt.Sprintf("staged source recovery remains at %s: %v", filepath.Join(tx.recoveryDirPath, tx.installedName), err))
			} else {
				tx.stagedInstalled = false
				sourceRestored = true
			}
		} else if err := removeFileAt(tx.backupDir, tx.installedName); err != nil {
			failures = append(failures, fmt.Sprintf("staged output recovery remains at %s: %v", filepath.Join(tx.recoveryDirPath, tx.installedName), err))
		} else {
			tx.stagedInstalled = false
		}
	}

	if tx.mode == "move" {
		if tx.sourceClaimed {
			claimID, ok := fileIdentityAt(tx.current.dir, tx.sourceClaim)
			if ok && tx.sourceClaimIDOK && claimID.equal(tx.sourceClaimID) {
				if err := renameFileAt(tx.current.dir, tx.sourceClaim, tx.current.dir, tx.current.name, true); err != nil {
					failures = append(failures, fmt.Sprintf("source recovery remains at %s: %v", tx.sourceClaim, err))
				} else {
					tx.sourceClaimed = false
					sourceRestored = true
				}
			} else {
				failures = append(failures, fmt.Sprintf("source recovery remains at %s (identity changed)", tx.sourceClaim))
			}
		}
		if tx.movedSourceLinked || tx.movedSourceCopied {
			backupValid, invalidReason := tx.movedSourceBackupValid()
			if !backupValid {
				failures = append(failures, fmt.Sprintf("moved source recovery remains at %s (%s)", tx.movedSourceRecover, invalidReason))
			} else {
				originalID, originalOK := fileIdentityAt(tx.current.dir, tx.current.name)
				if originalOK {
					if !originalID.equal(tx.sourceID) {
						failures = append(failures, fmt.Sprintf("moved source recovery remains at %s (source path is occupied)", tx.movedSourceRecover))
					} else if err := removeFileAt(tx.backupDir, tx.movedSourceName); err != nil {
						failures = append(failures, fmt.Sprintf("moved source recovery remains at %s: %v", tx.movedSourceRecover, err))
					} else {
						tx.movedSourceLinked = false
						tx.movedSourceCopied = false
						sourceRestored = true
					}
				} else if err := renameFileAt(tx.backupDir, tx.movedSourceName, tx.current.dir, tx.current.name, true); err != nil {
					failures = append(failures, fmt.Sprintf("moved source recovery remains at %s: %v", tx.movedSourceRecover, err))
				} else {
					// A hard link restores the source's own inode; a copy
					// restores its bytes under a new inode.
					tx.movedSourceLinked = false
					tx.movedSourceCopied = false
					sourceRestored = true
				}
			}
		}
		if !sourceRestored {
			originalID, originalOK := fileIdentityAt(tx.current.dir, tx.current.name)
			if originalOK && originalID.equal(tx.sourceID) {
				sourceRestored = true
			}
		}
	}

	if tx.outputClaimed {
		claimedID, ok := fileIdentityAt(tx.backupDir, tx.originalName)
		if !ok || !tx.claimedIDOK || !claimedID.equal(tx.claimedID) {
			failures = append(failures, fmt.Sprintf("processed audio recovery remains at %s (identity changed)", tx.originalRecovery))
		} else {
			var restoreErr error
			if tx.mode == "symlink" && tx.hooks.restoreSymlink != nil {
				restoreErr = tx.hooks.restoreSymlink(tx.outputParent, filepath.Join(tx.backupDirectory, tx.originalName), tx.outputName)
			} else {
				restoreErr = renameFileAt(tx.backupDir, tx.originalName, tx.outputDir, tx.outputName, true)
			}
			if restoreErr != nil {
				failures = append(failures, fmt.Sprintf("processed audio recovery remains at %s: %v", tx.originalRecovery, restoreErr))
			} else {
				tx.outputClaimed = false
			}
		}
	}
	var sidecarNotices string
	if len(tx.sidecars) > 0 && !tx.sidecarsClosed {
		// A sidecar file that cannot be restored is a genuine failure; a
		// restored file whose EMPTY recovery directory remains is a
		// cleanup-only notice, reported alongside any cleanup warning so
		// it never masks a failure and never turns a clean rollback into
		// a failure.
		notice, err := restoreChapterSidecars(tx.sidecars)
		if err != nil {
			failures = append(failures, err.Error())
		}
		sidecarNotices = notice
		tx.sidecarsClosed = true
	}
	if len(failures) == 0 {
		if _, cleanupErr := tx.cleanupRecoveryDirectory(); cleanupErr != nil {
			failures = append(failures, cleanupErr.Error())
		}
	}
	locations := tx.recoveryLocations()
	tx.closeHandles()
	if len(failures) > 0 {
		if len(locations) == 0 {
			locations = append(locations, tx.recoveryDirPath)
		}
		if tx.outputClaimed {
			return sidecarNotices, fmt.Errorf("file-mode recovery requires attention; recovery copy retained at %s; %s", tx.originalRecovery, strings.Join(failures, "; "))
		}
		return sidecarNotices, fmt.Errorf("file-mode recovery requires attention at %s: %s", strings.Join(locations, ", "), strings.Join(failures, "; "))
	}
	return sidecarNotices, nil
}

func (tx *fileModeTransaction) commit() string {
	if tx == nil || tx.closed {
		return ""
	}
	var retained []string
	if tx.stagedInstalled {
		retained = append(retained, filepath.Join(tx.recoveryDirPath, tx.installedName))
	}
	if tx.outputClaimed {
		claimedID, ok := fileIdentityAt(tx.backupDir, tx.originalName)
		if !ok || !tx.claimedIDOK || !claimedID.equal(tx.claimedID) {
			retained = append(retained, tx.originalRecovery)
		} else if err := removeFileAt(tx.backupDir, tx.originalName); err != nil {
			retained = append(retained, tx.originalRecovery)
		} else {
			tx.outputClaimed = false
		}
	}
	if tx.movedSourceLinked || tx.movedSourceCopied {
		backupValid, invalidReason := tx.movedSourceBackupValid()
		if !backupValid {
			retained = append(retained, fmt.Sprintf("%s (%s)", tx.movedSourceRecover, invalidReason))
		} else if err := removeFileAt(tx.backupDir, tx.movedSourceName); err != nil {
			retained = append(retained, tx.movedSourceRecover)
		} else {
			tx.movedSourceLinked = false
			tx.movedSourceCopied = false
		}
	}
	if len(tx.sidecars) > 0 && !tx.sidecarsClosed {
		if warning := cleanupChapterSidecars(tx.sidecars); warning != "" {
			retained = append(retained, warning)
		}
		tx.sidecarsClosed = true
	}
	var cleanupWarnings []string
	if len(retained) == 0 {
		if warning, cleanupErr := tx.cleanupRecoveryDirectory(); cleanupErr != nil {
			retained = append(retained, cleanupErr.Error())
		} else if warning != "" {
			cleanupWarnings = append(cleanupWarnings, warning)
		}
	}
	tx.closeHandles()
	if len(retained) > 0 {
		return "file-mode recovery files remain at " + strings.Join(retained, ", ")
	}
	if len(cleanupWarnings) > 0 {
		return strings.Join(cleanupWarnings, "; ")
	}
	return ""
}
