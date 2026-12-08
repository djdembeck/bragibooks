package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
)

// canonicalTempDir resolves a temp-directory path through its symlinked
// ancestors so a t.TempDir() path (which can sit under a symlinked ancestor,
// e.g. macOS /var -> /private/var) matches the symlink-resolved paths the
// scanner stores. The scanner records root paths via EvalSymlinks; comparing
// an unresolved fixture path against a resolved stored path would mismatch.
func canonicalTempDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve temp dir %s: %v", dir, err)
	}
	return resolved
}

func newOutputIndexTestService(t *testing.T, root, ffprobe string) *OutputIndexService {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "output-index.db")
	dbh, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbpkg.RunMigrations(dbh); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	cfg := config.NewConfigManager()
	live := cfg.Config()
	live.Directories.OutputDir = root
	live.Directories.OutputIndexingEnabled = true
	cfg.Store(live)
	return NewOutputIndexService(dbh, cfg, ffprobe)
}

func outputIndexProbeStub(t *testing.T, responsePath string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	quoted := "'" + strings.ReplaceAll(responsePath, "'", "'\"'\"'") + "'"
	script := "#!/bin/sh\ncat " + quoted + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write ffprobe stub: %v", err)
	}
	return path
}

func writeOutputIndexProbe(t *testing.T, path, title, asin string) {
	t.Helper()
	doc := fmt.Sprintf(`{"format":{"duration":"38.5","tags":{"title":%q,"album_artist":"Suzanne Collins","narratedby":"Tatiana Maslany","audible_asin":%q,"audiobookdb_book_id":"adb-book-1","audiobookdb_release_id":"adb-release-1"}},"streams":[{"codec_type":"audio","codec_name":"aac","bit_rate":"62794","tags":{}}]}`, title, asin)
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatalf("write probe response: %v", err)
	}
}

func scanOutputIndexForTest(t *testing.T, svc *OutputIndexService) OutputIndexStatus {
	t.Helper()
	roots, err := svc.configuredRoots()
	if err != nil {
		t.Fatalf("configuredRoots: %v", err)
	}
	for _, root := range roots {
		svc.scanRoot(context.Background(), root, 1)
	}
	return svc.Status()
}

func TestSimilarOutputTitleKeepsEditionSuggestionsButNotSeriesSiblings(t *testing.T) {
	if !similarOutputTitle("The Hunger Games", "The Hunger Games Special Edition") {
		t.Fatal("edition subtitle should remain a title suggestion")
	}
	if similarOutputTitle("The Hunger Games: Catching Fire", "The Hunger Games: Mockingjay") {
		t.Fatal("different books in the same series must not match by shared series words")
	}
}

func TestOutputIndexFindsIdentityAndSuggestionWithQuality(t *testing.T) {
	// H2: resolve the temp root through its symlinked ancestors so the
	// fixture paths match the symlink-resolved paths the scanner stores.
	root := canonicalTempDir(t, t.TempDir())
	album := filepath.Join(root, "Suzanne Collins", "The Hunger Games Special Edition")
	if err := os.MkdirAll(album, 0o755); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(album, "The Hunger Games.m4b")
	if err := os.WriteFile(mediaPath, []byte("existing audiobook"), 0o644); err != nil {
		t.Fatal(err)
	}
	responsePath := filepath.Join(t.TempDir(), "probe.json")
	writeOutputIndexProbe(t, responsePath, "The Hunger Games Special Edition", "B012345678")
	ffprobe := outputIndexProbeStub(t, responsePath)
	svc := newOutputIndexTestService(t, root, ffprobe)

	// A profile beneath the global output root is covered by the same scan.
	profileRoot := filepath.Join(root, "Suzanne Collins")
	if _, err := svc.db.Exec(`INSERT INTO output_profiles(name, output_dir, output_scheme) VALUES('Shelf', ?, '')`, profileRoot); err != nil {
		t.Fatal(err)
	}
	// Recoverable hidden staging media is not indexed. Symlinked media makes
	// coverage incomplete; that rule has its own scan test.
	if err := os.WriteFile(filepath.Join(root, ".m4b-merge-staging-42.m4b"), []byte("staging"), 0o644); err != nil {
		t.Fatal(err)
	}

	status := scanOutputIndexForTest(t, svc)
	if status.Status != "complete" {
		t.Fatalf("status = %q, want complete: %+v", status.Status, status)
	}
	if len(status.Roots) != 1 {
		t.Fatalf("coverage roots = %d, want 1 after deduplicating nested profile root", len(status.Roots))
	}
	if status.Roots[0].Entries != 1 {
		t.Fatalf("indexed entries = %d, want only the regular audiobook file", status.Roots[0].Entries)
	}

	result, err := svc.FindCandidates(context.Background(), OutputIndexQuery{
		DestinationPath:       filepath.Join(root, "planned", "incoming.m4b"),
		ASINs:                 []string{"b012345678"},
		AudiobookDBBookIDs:    []string{"adb-book-1"},
		AudiobookDBReleaseIDs: []string{"adb-release-1"},
		Titles:                []string{"The Hunger Games"},
		Authors:               []string{"Suzanne Collins"},
		Narrators:             []string{"Tatiana Maslany"},
	})
	if err != nil {
		t.Fatalf("FindCandidates: %v", err)
	}
	if len(result.Candidates) != 1 {
		t.Fatalf("candidate count = %d, want 1", len(result.Candidates))
	}
	candidate := result.Candidates[0]
	if candidate.ID == "" || candidate.Path != mediaPath || candidate.Root != root || candidate.Identity.Size != int64(len("existing audiobook")) {
		t.Fatalf("candidate identity = %+v", candidate)
	}
	if candidate.Codec != "aac" || candidate.AudioBitrateBPS != 62794 || candidate.DurationSeconds == nil || *candidate.DurationSeconds != 38.5 {
		t.Fatalf("candidate quality = codec %q, bitrate %d, duration %v", candidate.Codec, candidate.AudioBitrateBPS, candidate.DurationSeconds)
	}
	if candidate.Metadata == nil || len(candidate.Metadata.RawTags) != 0 {
		t.Fatalf("candidate metadata is missing or exposes raw tags: %+v", candidate.Metadata)
	}
	evidence := make(map[string]bool)
	for _, item := range candidate.Evidence {
		evidence[item.Type] = true
	}
	for _, kind := range []string{"asin", "audiobookdb_book_id", "audiobookdb_release_id", "title_author_suggestion", "title_narrator_suggestion"} {
		if !evidence[kind] {
			t.Errorf("candidate evidence missing %q: %+v", kind, candidate.Evidence)
		}
	}

	if _, err := svc.RevalidateCandidate(context.Background(), candidate.ID); err != nil {
		t.Fatalf("RevalidateCandidate before a change: %v", err)
	}
	// A metadata change with the same path and stat must still fail closed.
	writeOutputIndexProbe(t, responsePath, "A Different Book", "B099999999")
	if _, err := svc.RevalidateCandidate(context.Background(), candidate.ID); !errors.Is(err, ErrOutputCandidateChanged) {
		t.Fatalf("metadata change revalidation error = %v, want ErrOutputCandidateChanged", err)
	}
	// Restore the probe output, then replace the media with a different-size
	// file. The indexed identity must be rejected even when the path is same.
	writeOutputIndexProbe(t, responsePath, "The Hunger Games Special Edition", "B012345678")
	if err := os.WriteFile(mediaPath, []byte("replacement media with a different size"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RevalidateCandidate(context.Background(), candidate.ID); !errors.Is(err, ErrOutputCandidateChanged) {
		t.Fatalf("stat change revalidation error = %v, want ErrOutputCandidateChanged", err)
	}
}

func TestOutputIndexIncompleteCoverageDoesNotLookEmpty(t *testing.T) {
	root := t.TempDir()
	mediaPath := filepath.Join(root, "existing.m4b")
	if err := os.WriteFile(mediaPath, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newOutputIndexTestService(t, root, "")
	status := scanOutputIndexForTest(t, svc)
	if status.Status != "incomplete" || len(status.Roots) != 1 || status.Roots[0].Status != "incomplete" {
		t.Fatalf("coverage = %+v, want incomplete", status)
	}
	result, err := svc.FindCandidates(context.Background(), OutputIndexQuery{DestinationPath: mediaPath})
	if err != nil {
		t.Fatalf("FindCandidates: %v", err)
	}
	if result.Status.Status != "incomplete" {
		t.Fatalf("candidate coverage status = %q, want incomplete", result.Status.Status)
	}
	if len(result.Candidates) != 1 || len(result.Candidates[0].Evidence) != 1 || result.Candidates[0].Evidence[0].Type != "destination_path" {
		t.Fatalf("exact destination candidate = %+v, want path-only evidence under incomplete coverage", result.Candidates)
	}
}

func TestOutputIndexMixedCoverageReportsIncomplete(t *testing.T) {
	got := summarizeOutputRootStatuses([]OutputIndexRootStatus{
		{Root: "/out/a", Status: "stale"},
		{Root: "/out/b", Status: "incomplete"},
	})
	if got != "incomplete" {
		t.Fatalf("mixed root coverage status = %q, want incomplete", got)
	}
}

func TestUpgradeScanHandoffInvalidatesCoverageBeforeReleasingMediaAction(t *testing.T) {
	root := t.TempDir()
	svc := newOutputIndexTestService(t, root, "")
	if status := scanOutputIndexForTest(t, svc); status.Status != "complete" {
		t.Fatalf("initial output coverage = %+v; want complete", status)
	}
	release, _, complete := svc.BeginCompleteMediaAction()
	if !complete {
		t.Fatal("could not begin a destructive action with complete coverage")
	}
	releaseMediaAction := release
	requestUpgradeScanAfterMediaAction(svc, &releaseMediaAction)
	if releaseMediaAction != nil {
		t.Fatal("media action gate was not released after scan handoff")
	}
	secondRelease, status, secondComplete := svc.BeginCompleteMediaAction()
	if secondComplete {
		secondRelease()
		t.Fatalf("second destructive action started against stale coverage: %+v", status)
	}
	if status.Status != "queued" {
		t.Fatalf("coverage after handoff = %+v; want queued", status)
	}
}

func TestOutputIndexScansSavedProfilesWithoutGlobalRoot(t *testing.T) {
	// H2: resolve the temp root through its symlinked ancestors so the
	// stored root path and the fixture path agree on both sides.
	root := canonicalTempDir(t, t.TempDir())
	mediaPath := filepath.Join(root, "profile-book.m4b")
	if err := os.WriteFile(mediaPath, []byte("profile audiobook"), 0o644); err != nil {
		t.Fatal(err)
	}
	responsePath := filepath.Join(t.TempDir(), "probe.json")
	writeOutputIndexProbe(t, responsePath, "Profile Book", "B012345678")
	svc := newOutputIndexTestService(t, "", outputIndexProbeStub(t, responsePath))
	if _, err := svc.db.Exec(`INSERT INTO output_profiles(name, output_dir, output_scheme) VALUES('Profile only', ?, '')`, root); err != nil {
		t.Fatal(err)
	}

	status := scanOutputIndexForTest(t, svc)
	if status.Status != "complete" || len(status.Roots) != 1 || status.Roots[0].Root != root {
		t.Fatalf("profile-only coverage = %+v, want complete coverage for %s", status, root)
	}
	result, err := svc.FindCandidates(context.Background(), OutputIndexQuery{DestinationPath: mediaPath})
	if err != nil {
		t.Fatalf("FindCandidates: %v", err)
	}
	if result.Status.Status != "complete" || len(result.Candidates) != 1 {
		t.Fatalf("profile-only candidates = %+v, want one exact destination match with complete coverage", result)
	}
}

func TestOutputIndexStatusMarksStaleAndFailedRoots(t *testing.T) {
	// H2: resolve the temp root through its symlinked ancestors so the
	// stored root path and the fixture path agree on both sides.
	root := canonicalTempDir(t, t.TempDir())
	mediaPath := filepath.Join(root, "existing.m4b")
	if err := os.WriteFile(mediaPath, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := newOutputIndexTestService(t, root, "")
	status := scanOutputIndexForTest(t, svc)
	if status.Status != "incomplete" {
		t.Fatalf("initial status = %q, want incomplete", status.Status)
	}
	staleAt := time.Now().Add(-outputIndexFreshFor - time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := svc.db.Exec(`UPDATE output_index_state SET status='complete', last_run_at=? WHERE root=?`, staleAt, root); err != nil {
		t.Fatal(err)
	}
	if got := svc.Status(); got.Status != "stale" || got.Roots[0].Status != "stale" {
		t.Fatalf("stale status = %+v, want stale", got)
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	roots, err := svc.configuredRoots()
	if err != nil {
		t.Fatal(err)
	}
	svc.scanRoot(context.Background(), roots[0], 2)
	if got := svc.Status(); got.Status != "failed" || got.Roots[0].Status != "failed" {
		t.Fatalf("missing-root status = %+v, want failed", got)
	}
}

func TestLoadIndexSnapshotExcludesRowsOutsideConfiguredRoots(t *testing.T) {
	root := t.TempDir()
	profileDir := t.TempDir()
	// H2: t.TempDir() can return a path with a symlinked ancestor (e.g. on
	// macOS where /var is a symlink to /private/var). The scanner stores
	// symlink-resolved paths while the fixture paths are unresolved, so the
	// comparison must canonicalize BOTH sides. Resolve the temp roots once so
	// every fixture path below is already canonical.
	root = canonicalTempDir(t, root)
	profileDir = canonicalTempDir(t, profileDir)
	mediaPath := filepath.Join(root, "Author", "Title.m4b")
	profileMediaPath := filepath.Join(profileDir, "Shelf", "Profile Title.m4b")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, []byte("existing audiobook"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(profileMediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profileMediaPath, []byte("profile audiobook"), 0o644); err != nil {
		t.Fatal(err)
	}
	responsePath := filepath.Join(t.TempDir(), "probe.json")
	writeOutputIndexProbe(t, responsePath, "Title", "B012345678")
	svc := newOutputIndexTestService(t, root, outputIndexProbeStub(t, responsePath))
	if _, err := svc.db.Exec(`INSERT INTO output_profiles(name, output_dir, output_scheme) VALUES('Shelf', ?, '')`, profileDir); err != nil {
		t.Fatal(err)
	}
	status := scanOutputIndexForTest(t, svc)
	if status.Status != "complete" {
		t.Fatalf("status = %q, want complete: %+v", status.Status, status)
	}

	// Both roots are configured: the snapshot must carry a row for EACH
	// root's indexed file (D28). Asserting both before the deletion proves
	// the filter is not silently dropping every row.
	snapshot, err := svc.loadIndexSnapshot(context.Background())
	if err != nil {
		t.Fatalf("loadIndexSnapshot: %v", err)
	}
	if len(snapshot.rows) != 2 {
		t.Fatalf("snapshot rows = %d, want one row per configured root: %+v", len(snapshot.rows), snapshot.rows)
	}
	paths := map[string]bool{}
	for _, row := range snapshot.rows {
		paths[row.row.Path] = true
	}
	if !paths[mediaPath] || !paths[profileMediaPath] {
		t.Fatalf("snapshot row paths = %v, want both %q and %q", paths, mediaPath, profileMediaPath)
	}

	// A deleted profile leaves its row behind; the snapshot must exclude it
	// while the configured roots still resolve (N10). The profile's row is
	// still in the DB, but only the global-root row appears in the snapshot.
	if _, err := svc.db.Exec(`DELETE FROM output_profiles WHERE name = 'Shelf'`); err != nil {
		t.Fatal(err)
	}
	var profileRowExists bool
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM output_index WHERE root = ?`, profileDir).Scan(&profileRowExists); err != nil {
		t.Fatal(err)
	}
	if !profileRowExists {
		t.Fatal("profile root row was removed from the DB; the snapshot filter must exclude it, not the scan")
	}
	snapshot, err = svc.loadIndexSnapshot(context.Background())
	if err != nil {
		t.Fatalf("loadIndexSnapshot after profile delete: %v", err)
	}
	if len(snapshot.rows) != 1 {
		t.Fatalf("snapshot rows after delete = %d, want only the configured-root row", len(snapshot.rows))
	}
	if snapshot.rows[0].row.Path != mediaPath {
		t.Fatalf("snapshot row path after delete = %q, want %q", snapshot.rows[0].row.Path, mediaPath)
	}

	// Clearing the configured global root leaves no configured root: the
	// snapshot is empty, matching FindCandidates' empty-root behavior.
	live := svc.cfg.Config()
	live.Directories.OutputDir = ""
	svc.cfg.Store(live)
	snapshot, err = svc.loadIndexSnapshot(context.Background())
	if err != nil {
		t.Fatalf("loadIndexSnapshot with no configured root: %v", err)
	}
	if len(snapshot.rows) != 0 {
		t.Fatalf("snapshot rows with no configured root = %d, want 0", len(snapshot.rows))
	}
}
