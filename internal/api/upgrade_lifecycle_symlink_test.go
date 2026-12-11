package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestPreserveProducedOutputCompletesRebasedSymlinkRecovery reproduces the
// symlink preservation path: the published output is a symlink whose RELATIVE
// target is rebased into the recovery directory, staged there, installed on
// the recovery path, and only then is the original entry removed. The staging
// names are root-relative, so the install and verification must use the
// root-handle primitives; the rooted wrappers accept absolute paths only and
// abort the install after the original link has already been moved.
func TestPreserveProducedOutputCompletesRebasedSymlinkRecovery(t *testing.T) {
	root := t.TempDir()
	outputDir := filepath.Join(root, "output")
	sourceDir := filepath.Join(root, "source")
	for _, dir := range []string{outputDir, sourceDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	source := filepath.Join(sourceDir, "book.m4a")
	if err := os.WriteFile(source, []byte("audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	published := filepath.Join(outputDir, "Book.m4b")
	relativeTarget, err := filepath.Rel(outputDir, source)
	if err != nil {
		t.Fatalf("compute relative target: %v", err)
	}
	if err := os.Symlink(relativeTarget, published); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	info, err := os.Lstat(published)
	if err != nil {
		t.Fatalf("stat published link: %v", err)
	}
	identity := outputFileIdentity(published, info)
	recoveryPath := filepath.Join(outputDir, ".bragibooks-upgrade-recovery", "media")

	got, err := preserveProducedOutput(published, recoveryPath, root, nil, &identity)
	if err != nil {
		t.Fatalf("preserve published symlink: %v", err)
	}
	if got != filepath.Clean(recoveryPath) {
		t.Fatalf("recovery path = %q, want %q", got, filepath.Clean(recoveryPath))
	}
	recovered, err := os.Lstat(recoveryPath)
	if err != nil || recovered.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("recovery entry = %v, %v; want a symlink", recovered, err)
	}
	if data, err := os.ReadFile(recoveryPath); err != nil || string(data) != "audio" {
		t.Fatalf("recovery link resolves to %q, %v; want the published source audio", data, err)
	}
	if _, err := os.Lstat(published); !os.IsNotExist(err) {
		t.Fatalf("published link remained at %s (stat error %v)", published, err)
	}
}

// TestUpgradeRestartRecoveryCompletesPublishedSymlink exercises restart
// recovery for a Replace job that published a symlink: the verified link is
// relocated to the job's new-output path and the prior media is restored.
// The relocation goes through preserveProducedOutput, so recovery only
// completes when the rebased link can be installed and verified from its
// root-relative staging names.
func TestUpgradeRestartRecoveryCompletesPublishedSymlink(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	root := fx.index.outputRootForPath(args.Upgrade.Replace.Path)
	if _, err := backupUpgradeCandidate(root, *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	// Simulate the job publishing a symlink at the exact destination: the
	// link's target lives inside the authorized output root, so recovery can
	// rebase it into the recovery directory.
	source := filepath.Join(root, "published-source.m4a")
	if err := os.WriteFile(source, []byte("new audio"), 0o644); err != nil {
		t.Fatalf("write published source: %v", err)
	}
	relativeTarget, err := filepath.Rel(filepath.Dir(fx.exact), source)
	if err != nil {
		t.Fatalf("compute relative target: %v", err)
	}
	if err := os.Symlink(relativeTarget, fx.exact); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	pubInfo, err := os.Lstat(fx.exact)
	if err != nil {
		t.Fatalf("stat published link: %v", err)
	}
	pubIdentity := outputFileIdentity(fx.exact, pubInfo)
	args.Upgrade.PublishedOutput = fx.exact
	args.Upgrade.PublishedIdentity = &pubIdentity
	reSerialized, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("re-marshal job arguments: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); err != nil {
		t.Fatalf("persist publication evidence: %v", err)
	}

	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)

	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior output after restart = %q, %v; want %q", got, err, before)
	}
	newOutput := filepath.Join(filepath.Dir(args.Upgrade.Replace.RecoveryPath), "new-output")
	preserved, err := os.Lstat(newOutput)
	if err != nil || preserved.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("published link after restart = %v, %v; want a symlink at %s", preserved, err, newOutput)
	}
	if got, err := os.ReadFile(newOutput); err != nil || string(got) != "new audio" {
		t.Fatalf("relocated link resolves to %q, %v; want the published source audio", got, err)
	}
}

// resumeSourceState selects what happens to the published link's referent
// while the service is stopped.
type resumeSourceState int

const (
	resumeSourcePresent resumeSourceState = iota
	resumeSourceRemoved
	resumeSourceDanglingInTree
	resumeSourceRedirectedOutside
	resumeSourceLexicalEscape
)

// TestUpgradeRestartRecoveryResumesInstalledSymlinkRelocation covers the state
// a stop between the artifact install and the published-link move leaves
// behind: the rebased link is already installed at new-output while the
// published link still occupies the destination. Recovery must adopt the
// installed artifact, retire the published link, and restore the prior media
// instead of reporting the recovery path as occupied. Adoption must not
// depend on the referent still resolving, but a target that now resolves
// outside the authorized trees must still be refused.
func TestUpgradeRestartRecoveryResumesInstalledSymlinkRelocation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state resumeSourceState
	}{
		{name: "source present"},
		{name: "source removed during downtime", state: resumeSourceRemoved},
		{name: "source left as an in-tree dangling link", state: resumeSourceDanglingInTree},
		{name: "source redirected outside during downtime", state: resumeSourceRedirectedOutside},
		{name: "source redirected outside behind a lexically cleaned path", state: resumeSourceLexicalEscape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testResumeInstalledSymlinkRelocation(t, tc.state)
		})
	}
}

func testResumeInstalledSymlinkRelocation(t *testing.T, state resumeSourceState) {
	t.Helper()
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	root := fx.index.outputRootForPath(args.Upgrade.Replace.Path)
	if _, err := backupUpgradeCandidate(root, *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	sourceDir := filepath.Join(root, "resume-source")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatalf("create published source directory: %v", err)
	}
	source := filepath.Join(sourceDir, "book.m4a")
	if err := os.WriteFile(source, []byte("new audio"), 0o644); err != nil {
		t.Fatalf("write published source: %v", err)
	}
	relativeTarget, err := filepath.Rel(filepath.Dir(fx.exact), source)
	if err != nil {
		t.Fatalf("compute relative target: %v", err)
	}
	if state == resumeSourceLexicalEscape {
		// The target spells an in-tree symlinked directory followed by "..":
		// filesystem lookup follows the link first, while lexical cleaning
		// collapses the pair to <root>/sub/book.m4a, which is the referent
		// the install records.
		sub := filepath.Join(root, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("create target subdirectory: %v", err)
		}
		if err := os.Symlink(sub, filepath.Join(sub, "link")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		source = filepath.Join(sub, "book.m4a")
		if err := os.WriteFile(source, []byte("new audio"), 0o644); err != nil {
			t.Fatalf("write published source: %v", err)
		}
		relativeTarget = "../sub/link/../book.m4a"
	}
	if err := os.Symlink(relativeTarget, fx.exact); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	pubInfo, err := os.Lstat(fx.exact)
	if err != nil {
		t.Fatalf("stat published link: %v", err)
	}
	pubIdentity := outputFileIdentity(fx.exact, pubInfo)
	args.Upgrade.PublishedOutput = fx.exact
	args.Upgrade.PublishedIdentity = &pubIdentity
	reSerialized, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("re-marshal job arguments: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); err != nil {
		t.Fatalf("persist publication evidence: %v", err)
	}
	// Simulate the stop after the rebased artifact was installed at
	// new-output and before the published link was moved out of the
	// destination.
	dir := filepath.Dir(args.Upgrade.Replace.RecoveryPath)
	newOutput := filepath.Join(dir, "new-output")
	rebasedTarget, err := rebaseSymlinkTargetForRecovery(fx.exact, dir, root, jobSourceRoots(args))
	if err != nil {
		t.Fatalf("compute rebased target: %v", err)
	}
	handle, err := openLifecycleRoot(root)
	if err != nil {
		t.Fatalf("open output root: %v", err)
	}
	dstName, err := rootedName(root, newOutput)
	if err != nil {
		handle.Close()
		t.Fatalf("bind new-output name: %v", err)
	}
	symlinkErr := handle.Symlink(rebasedTarget, dstName)
	handle.Close()
	if symlinkErr != nil {
		t.Fatalf("install rebased artifact: %v", symlinkErr)
	}
	switch state {
	case resumeSourceRemoved:
		// The referent disappears during downtime: the installed artifact
		// and the published link both become dangling, but their link text
		// and the publication identity are unchanged.
		if err := os.Remove(source); err != nil {
			t.Fatalf("remove published source: %v", err)
		}
	case resumeSourceDanglingInTree:
		// The source's old name becomes a symlink to a missing location that
		// is still inside the authorized output root: the referent remains
		// authorized, so recovery must resume and restore the prior media.
		if err := os.RemoveAll(sourceDir); err != nil {
			t.Fatalf("remove published source directory: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "moved-source"), sourceDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	case resumeSourceRedirectedOutside:
		// The referent's ancestor is retargeted outside the authorized tree
		// during downtime: the link entries and the publication identity are
		// unchanged, but the target now resolves outside the roots.
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "book.m4a"), []byte("outside audio"), 0o644); err != nil {
			t.Fatalf("write outside target: %v", err)
		}
		if err := os.RemoveAll(sourceDir); err != nil {
			t.Fatalf("remove published source directory: %v", err)
		}
		if err := os.Symlink(outside, sourceDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	case resumeSourceLexicalEscape:
		// Remove the lexically cleaned referent and retarget the in-tree link
		// to an out-of-tree directory whose "../book.m4a" does not exist: the
		// strict (cleaned) resolution reports a missing referent, while
		// filesystem order resolves the raw target outside the roots.
		if err := os.Remove(source); err != nil {
			t.Fatalf("remove published source: %v", err)
		}
		link := filepath.Join(root, "sub", "link")
		outside := t.TempDir()
		if err := os.Remove(link); err != nil {
			t.Fatalf("remove in-tree link: %v", err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)

	if state == resumeSourceLexicalEscape {
		// Recovery must refuse: the referent resolves outside the authorized
		// trees once the component ahead of ".." is followed, so the
		// published link and the prior recovery copy stay in place.
		if info, err := os.Lstat(fx.exact); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("published link after refused recovery = %v, %v; want it left in place", info, err)
		}
		if got, err := os.ReadFile(args.Upgrade.Replace.RecoveryPath); err != nil || !bytes.Equal(got, before) {
			t.Fatalf("prior media after refused recovery = %q, %v; want it left at %s", got, err, args.Upgrade.Replace.RecoveryPath)
		}
		return
	}

	if state == resumeSourceRedirectedOutside {
		// Recovery must refuse: the published link and the prior recovery
		// copy stay where they are, and the published link still resolves
		// through the redirected ancestor.
		if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "outside audio" {
			t.Fatalf("published link after restart resolves to %q, %v; want the redirected target left in place", got, err)
		}
		if got, err := os.ReadFile(args.Upgrade.Replace.RecoveryPath); err != nil || !bytes.Equal(got, before) {
			t.Fatalf("prior media after refused recovery = %q, %v; want it left at %s", got, err, args.Upgrade.Replace.RecoveryPath)
		}
		return
	}

	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior output after restart = %q, %v; want %q", got, err, before)
	}
	info, err := os.Lstat(newOutput)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("relocated link after restart = %v, %v; want a symlink at %s", info, err, newOutput)
	}
	if target, err := os.Readlink(newOutput); err != nil || target != rebasedTarget {
		t.Fatalf("relocated link target after restart = %q, %v; want %q", target, err, rebasedTarget)
	}
	if state == resumeSourceRemoved || state == resumeSourceDanglingInTree {
		if _, err := os.Stat(newOutput); !os.IsNotExist(err) {
			t.Fatalf("relocated link still resolves though its referent is gone (stat error %v)", err)
		}
		return
	}
	if got, err := os.ReadFile(newOutput); err != nil || string(got) != "new audio" {
		t.Fatalf("relocated link after restart resolves to %q, %v; want the published source audio", got, err)
	}
}
