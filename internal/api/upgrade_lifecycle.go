package api

import (
	"context"
	"errors"
	"fmt"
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

func backupUpgradeCandidate(candidate candidateIdentity) (*mediaRecoveryBackup, error) {
	path := filepath.Clean(candidate.Path)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("candidate %q is unavailable: %w", path, err)
	}
	if !info.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(info)) {
		return nil, fmt.Errorf("candidate %q changed before it could be retired", path)
	}
	if candidate.RecoveryPath == "" || filepath.Dir(filepath.Clean(candidate.RecoveryPath)) == filepath.Dir(filepath.Clean(candidate.Path)) {
		return nil, fmt.Errorf("candidate %q has no valid job-scoped recovery path", path)
	}
	dir := filepath.Dir(filepath.Clean(candidate.RecoveryPath))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create recovery directory %q: %w", dir, err)
	}
	backup := &mediaRecoveryBackup{Original: path, Dir: dir, Path: filepath.Clean(candidate.RecoveryPath)}
	if err := os.Rename(path, backup.Path); err != nil {
		_ = os.Remove(dir)
		return nil, fmt.Errorf("move candidate %q into recovery: %w", path, err)
	}
	moved, err := os.Lstat(backup.Path)
	if err != nil || !moved.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(moved)) {
		cause := "moved candidate identity changed"
		if err != nil {
			cause = err.Error()
		}
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if restoreErr := os.Link(backup.Path, path); restoreErr == nil {
				if removeErr := os.Remove(backup.Path); removeErr == nil {
					_ = os.Remove(dir)
					return nil, fmt.Errorf("candidate %q changed while moving; original path restored", path)
				} else {
					return nil, fmt.Errorf("candidate %q changed while moving; path restored but recovery copy remains at %s: %v", path, backup.Path, removeErr)
				}
			} else {
				return nil, fmt.Errorf("candidate %q changed while moving (%s); recoverable media remains at %s: %v", path, cause, backup.Path, restoreErr)
			}
		}
		return nil, fmt.Errorf("candidate %q changed while moving (%s); recoverable media remains at %s", path, cause, backup.Path)
	}
	return backup, nil
}

func (b *mediaRecoveryBackup) restore() error {
	if b == nil {
		return nil
	}
	if _, err := os.Lstat(b.Original); err == nil {
		return fmt.Errorf("cannot restore prior media to occupied path %s; recovery copy remains at %s", b.Original, b.Path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot inspect restore path %s: %w; recovery copy remains at %s", b.Original, err, b.Path)
	}
	if err := os.Link(b.Path, b.Original); err != nil {
		return fmt.Errorf("restore prior media to %s: %w; recovery copy remains at %s", b.Original, err, b.Path)
	}
	if err := os.Remove(b.Path); err != nil {
		return fmt.Errorf("prior media restored to %s but recovery copy remains at %s: %w", b.Original, b.Path, err)
	}
	if err := os.Remove(b.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("prior media restored to %s but recovery directory remains at %s: %w", b.Original, b.Dir, err)
	}
	return nil
}

// retire removes a recovery copy after the replacement has completed. If
// cleanup fails, the old media remains hidden at the reported recovery path;
// it is never discarded as part of rollback.
func (b *mediaRecoveryBackup) retire() error {
	if b == nil {
		return nil
	}
	if err := os.Remove(b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("retired media remains recoverable at %s: %w", b.Path, err)
	}
	if err := os.Remove(b.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	return backupUpgradeCandidate(*action.Replace)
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
		backup, err := backupUpgradeCandidate(candidate)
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

func preserveProducedOutput(path, recoveryPath string) (string, error) {
	if path == "" {
		return "", nil
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("inspect produced output %s: %w", path, err)
	}
	if recoveryPath == "" {
		return "", errors.New("produced output has no durable recovery path")
	}
	dir := filepath.Dir(filepath.Clean(recoveryPath))
	created := false
	if err := os.Mkdir(dir, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("create output recovery directory %s: %w", dir, err)
		}
		info, statErr := os.Lstat(dir)
		if statErr != nil || !info.IsDir() {
			return "", fmt.Errorf("output recovery path %s is occupied", dir)
		}
	} else {
		created = true
	}
	if _, err := os.Lstat(recoveryPath); err == nil {
		if created {
			_ = os.Remove(dir)
		}
		return "", fmt.Errorf("output recovery path %s is already occupied", recoveryPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		if created {
			_ = os.Remove(dir)
		}
		return "", fmt.Errorf("inspect output recovery path %s: %w", recoveryPath, err)
	}
	if err := os.Rename(path, recoveryPath); err != nil {
		if created {
			_ = os.Remove(dir)
		}
		return "", fmt.Errorf("move produced output to recovery path %s: %w", recoveryPath, err)
	}
	return filepath.Clean(recoveryPath), nil
}

func rollbackUpgradeLifecycle(exact *mediaRecoveryBackup, retire []*mediaRecoveryBackup, destination string) error {
	failures := restoreUpgradeBackups(retire)
	if exact != nil {
		if preserved, err := preserveProducedOutput(destination, filepath.Join(exact.Dir, "new-output")); err != nil {
			failures = append(failures, err.Error())
		} else if preserved != "" {
			failures = append(failures, "new output retained at "+preserved)
		}
		if err := exact.restore(); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return errors.New(strings.Join(failures, "; "))
}

func recoverUpgradeCandidate(jobID string, candidate candidateIdentity, index int, exact bool) (string, error) {
	if candidate.RecoveryPath == "" {
		info, err := os.Lstat(candidate.Path)
		if err == nil && info.Mode().IsRegular() && sameOutputIdentity(candidate.Identity, outputFileIdentity(info)) {
			return "", nil
		}
		return "", fmt.Errorf("candidate %q has no durable recovery mapping; original media cannot be located safely", candidate.Path)
	}
	if candidate.RecoveryPath != upgradeCandidateRecoveryPath(jobID, candidate, index) {
		return "", fmt.Errorf("candidate %q recovery mapping does not match job %s", candidate.Path, jobID)
	}
	backupPath := filepath.Clean(candidate.RecoveryPath)
	backupInfo, err := os.Lstat(backupPath)
	if errors.Is(err, os.ErrNotExist) {
		originalInfo, originalErr := os.Lstat(candidate.Path)
		if originalErr == nil && originalInfo.Mode().IsRegular() && sameOutputIdentity(candidate.Identity, outputFileIdentity(originalInfo)) {
			return "", nil
		}
		return "", fmt.Errorf("candidate %q and its matching job recovery copy are unavailable", candidate.Path)
	}
	if err != nil {
		return "", fmt.Errorf("inspect job recovery copy %s: %w", backupPath, err)
	}
	if !backupInfo.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(backupInfo)) {
		return "", fmt.Errorf("job recovery copy %s no longer matches candidate %q; it was left untouched", backupPath, candidate.Path)
	}
	dir := filepath.Dir(backupPath)
	if originalInfo, originalErr := os.Lstat(candidate.Path); originalErr == nil {
		if !originalInfo.Mode().IsRegular() {
			return "", fmt.Errorf("cannot preserve non-regular occupant at %s; prior media remains at %s", candidate.Path, backupPath)
		}
		if !exact {
			return "", fmt.Errorf("cannot restore prior media to occupied path %s; recovery copy remains at %s", candidate.Path, backupPath)
		}
		if os.SameFile(originalInfo, backupInfo) {
			if err := os.Remove(backupPath); err != nil {
				return "", fmt.Errorf("prior media already exists at %s but duplicate recovery copy remains at %s: %w", candidate.Path, backupPath, err)
			}
			if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				newOutput := filepath.Join(dir, "new-output")
				if _, statErr := os.Lstat(newOutput); statErr == nil {
					return newOutput, nil
				}
				return "", fmt.Errorf("prior media already exists at %s but recovery directory remains at %s: %w", candidate.Path, dir, err)
			}
			return "", nil
		}
		newOutput := filepath.Join(dir, "new-output")
		if _, err := os.Lstat(newOutput); err == nil {
			return "", fmt.Errorf("cannot preserve output at %s because recovery path %s is occupied; prior media remains at %s", candidate.Path, newOutput, backupPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect output recovery path %s: %w", newOutput, err)
		}
		if err := os.Rename(candidate.Path, newOutput); err != nil {
			return "", fmt.Errorf("preserve output at %s: %w; prior media remains at %s", candidate.Path, err, backupPath)
		}
	} else if !errors.Is(originalErr, os.ErrNotExist) {
		return "", fmt.Errorf("inspect restore path %s: %w; prior media remains at %s", candidate.Path, originalErr, backupPath)
	}
	if err := os.Link(backupPath, candidate.Path); err != nil {
		return "", fmt.Errorf("restore prior media to %s: %w; recovery copy remains at %s", candidate.Path, err, backupPath)
	}
	if err := os.Remove(backupPath); err != nil {
		return "", fmt.Errorf("prior media restored to %s but recovery copy remains at %s: %w", candidate.Path, backupPath, err)
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		newOutput := filepath.Join(dir, "new-output")
		if _, statErr := os.Lstat(newOutput); statErr == nil {
			return newOutput, nil
		}
		return "", fmt.Errorf("prior media restored to %s but recovery directory remains at %s: %w", candidate.Path, dir, err)
	}
	return "", nil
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
	for i := len(action.Retire) - 1; i >= 0; i-- {
		path, err := recoverUpgradeCandidate(jobID, action.Retire[i], i+1, false)
		if path != "" {
			notes = append(notes, "new output retained at "+path)
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	if action.Replace != nil {
		path, err := recoverUpgradeCandidate(jobID, *action.Replace, 0, true)
		if path != "" {
			notes = append(notes, "new output retained at "+path)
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
	// exact prior file to restore. If the process stopped before the success
	// transaction, the new output is still there, and no other recovery path
	// names it. Report it so the orphan sweep leaves its location visible.
	if ran && action.Replace == nil && action.DestinationPath != "" {
		recoveryExists := false
		if action.OutputRecoveryPath != "" {
			if _, err := os.Lstat(action.OutputRecoveryPath); err == nil {
				recoveryExists = true
			}
		}
		if !recoveryExists {
			if info, err := os.Lstat(action.DestinationPath); err == nil && info.Mode().IsRegular() {
				notes = append(notes, "produced output retained at "+action.DestinationPath)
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
		if !info.Mode().IsRegular() || !sameOutputIdentity(candidate.Identity, outputFileIdentity(info)) {
			return fmt.Errorf("retired media at %s no longer matches candidate %q; it was left untouched", candidate.RecoveryPath, candidate.Path)
		}
		backup := &mediaRecoveryBackup{Original: candidate.Path, Dir: filepath.Dir(candidate.RecoveryPath), Path: candidate.RecoveryPath}
		if err := backup.retire(); err != nil {
			return err
		}
	}
	return nil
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
