package audio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type fileModeTransaction struct {
	outputParent       *os.Root
	outputDir          *os.File
	backupDir          *os.File
	backupDirectory    string
	outputName         string
	originalName       string
	installedName      string
	movedSourceName    string
	recoveryDirPath    string
	originalRecovery   string
	movedSourceRecover string
	originalID         fileID
	claimedID          fileID
	claimedIDOK        bool
	outputClaimed      bool
	installedID        fileID
	installedIDOK      bool
	outputInstalled    bool
	mode               string
	sourceID           fileID
	current            *currentSource
	sourceClaim        string
	sourceClaimID      fileID
	sourceClaimIDOK    bool
	sourceClaimed      bool
	movedSourceLinked  bool
	sidecars           []sidecarBackup
	sidecarsClosed     bool
	closed             bool
}

func newFileModeTransaction(parent *os.Root, outputDir *os.File, parentPath, outputName string, outputID fileID, sourceID fileID, current *currentSource, mode string, sidecars []sidecarBackup) (*fileModeTransaction, error) {
	directory, err := newFileModeTempDir(parent)
	if err != nil {
		return nil, err
	}
	backupDir, err := openDirectoryAt(outputDir, directory)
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
		_ = backupDir.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("audio recovery directory changed")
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
		sourceID:           sourceID,
		current:            current,
		sidecars:           sidecars,
	}, nil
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

func (tx *fileModeTransaction) removeRecoveryDirectory() error {
	openedInfo, err := tx.backupDir.Stat()
	if err != nil {
		return err
	}
	namedInfo, err := tx.outputParent.Lstat(tx.backupDirectory)
	if err != nil {
		return err
	}
	if !namedInfo.IsDir() || !os.SameFile(openedInfo, namedInfo) {
		return errors.New("audio recovery directory changed")
	}
	return tx.outputParent.Remove(tx.backupDirectory)
}

func (tx *fileModeTransaction) recoveryLocations() []string {
	locations := make([]string, 0, 3)
	if tx.outputClaimed {
		locations = append(locations, tx.originalRecovery)
	}
	if tx.movedSourceLinked {
		locations = append(locations, tx.movedSourceRecover)
	}
	if tx.outputInstalled && tx.installedIDOK {
		locations = append(locations, filepath.Join(tx.recoveryDirPath, tx.installedName))
	}
	return locations
}

func (tx *fileModeTransaction) rollback() error {
	if tx == nil || tx.closed {
		return nil
	}
	var failures []string
	installedMoved := false
	if tx.outputInstalled && tx.installedIDOK {
		currentID, ok := fileIdentityAt(tx.outputDir, tx.outputName)
		if ok && currentID.equal(tx.installedID) {
			if err := renameFileAt(tx.outputDir, tx.outputName, tx.backupDir, tx.installedName, true); err != nil {
				failures = append(failures, fmt.Sprintf("installed output remains at the destination: %v", err))
			} else {
				installedMoved = true
			}
		}
	}

	sourceRestored := tx.mode != "move"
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
		if tx.movedSourceLinked {
			backupID, ok := fileIdentityAt(tx.backupDir, tx.movedSourceName)
			if !ok || !backupID.equal(tx.sourceID) {
				failures = append(failures, fmt.Sprintf("moved source recovery remains at %s (identity changed)", tx.movedSourceRecover))
			} else {
				originalID, originalOK := fileIdentityAt(tx.current.dir, tx.current.name)
				if originalOK {
					if !originalID.equal(tx.sourceID) {
						failures = append(failures, fmt.Sprintf("moved source recovery remains at %s (source path is occupied)", tx.movedSourceRecover))
					} else if err := removeFileAt(tx.backupDir, tx.movedSourceName); err != nil {
						failures = append(failures, fmt.Sprintf("moved source recovery remains at %s: %v", tx.movedSourceRecover, err))
					} else {
						tx.movedSourceLinked = false
						sourceRestored = true
					}
				} else if err := renameFileAt(tx.backupDir, tx.movedSourceName, tx.current.dir, tx.current.name, true); err != nil {
					failures = append(failures, fmt.Sprintf("moved source recovery remains at %s: %v", tx.movedSourceRecover, err))
				} else {
					tx.movedSourceLinked = false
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
		} else if err := renameFileAt(tx.backupDir, tx.originalName, tx.outputDir, tx.outputName, true); err != nil {
			failures = append(failures, fmt.Sprintf("processed audio recovery remains at %s: %v", tx.originalRecovery, err))
		} else {
			tx.outputClaimed = false
		}
	}
	if installedMoved && sourceRestored {
		installedID, ok := fileIdentityAt(tx.backupDir, tx.installedName)
		if ok && installedID.equal(tx.installedID) {
			if err := removeFileAt(tx.backupDir, tx.installedName); err != nil {
				failures = append(failures, fmt.Sprintf("installed audio recovery remains at %s: %v", filepath.Join(tx.recoveryDirPath, tx.installedName), err))
			}
		}
	}
	if len(tx.sidecars) > 0 && !tx.sidecarsClosed {
		if err := restoreChapterSidecars(tx.sidecars); err != nil {
			failures = append(failures, err.Error())
		}
		tx.sidecarsClosed = true
	}
	if len(failures) == 0 {
		if err := tx.removeRecoveryDirectory(); err != nil {
			failures = append(failures, fmt.Sprintf("empty recovery directory remains at %s: %v", tx.recoveryDirPath, err))
		}
	}
	locations := tx.recoveryLocations()
	tx.closeHandles()
	if len(failures) > 0 {
		if len(locations) == 0 {
			locations = append(locations, tx.recoveryDirPath)
		}
		return fmt.Errorf("file-mode recovery requires attention at %s: %s", strings.Join(locations, ", "), strings.Join(failures, "; "))
	}
	return nil
}

func (tx *fileModeTransaction) commit() string {
	if tx == nil || tx.closed {
		return ""
	}
	var retained []string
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
	if tx.movedSourceLinked {
		movedID, ok := fileIdentityAt(tx.backupDir, tx.movedSourceName)
		if !ok || !movedID.equal(tx.sourceID) {
			retained = append(retained, tx.movedSourceRecover)
		} else if err := removeFileAt(tx.backupDir, tx.movedSourceName); err != nil {
			retained = append(retained, tx.movedSourceRecover)
		} else {
			tx.movedSourceLinked = false
		}
	}
	if len(tx.sidecars) > 0 && !tx.sidecarsClosed {
		if warning := cleanupChapterSidecars(tx.sidecars); warning != "" {
			retained = append(retained, warning)
		}
		tx.sidecarsClosed = true
	}
	if len(retained) == 0 {
		if err := tx.removeRecoveryDirectory(); err != nil {
			retained = append(retained, tx.recoveryDirPath)
		}
	}
	tx.closeHandles()
	if len(retained) > 0 {
		return "file-mode recovery files remain at " + strings.Join(retained, ", ")
	}
	return ""
}
