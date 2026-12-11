package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeArchivedReviewItemsKeepsReviewedArchivedInput(t *testing.T) {
	archived := &archivedInputs{
		SourcePath: "/in/Hunger Games",
		Inputs:     []movedSourceProvenance{{Root: "/in/done", Relative: "source.m4b"}},
	}
	state := &upgradeReviewState{Items: []queueBatchItem{{
		BookID:         1,
		SrcPaths:       []string{"/in/done/source.m4b"},
		Source:         "/in/Hunger Games",
		ArchivedInputs: archived,
	}}}
	req := StartProcessingRequest{BookIDs: []int64{1}, SrcDirs: []string{"/in/Hunger Games"}}

	got := mergeArchivedReviewItems(req, nil, state)
	if len(got) != 1 || got[0].BookID != 1 || got[0].ArchivedInputs != archived {
		t.Fatalf("merged items = %+v; want the reviewed archived item", got)
	}
	if len(got[0].SrcPaths) != 1 || got[0].SrcPaths[0] != "/in/done/source.m4b" {
		t.Fatalf("merged paths = %v; want the verified completed input", got[0].SrcPaths)
	}

	fresh := []queueBatchItem{{BookID: 1, SrcPaths: []string{"/in/Hunger Games/new.m4b"}, Source: "/in/Hunger Games"}}
	got = mergeArchivedReviewItems(req, fresh, state)
	if len(got) != 1 || len(got[0].SrcPaths) != 1 || got[0].SrcPaths[0] != "/in/Hunger Games/new.m4b" {
		t.Fatalf("merged items = %+v; want the fresh source scan to win", got)
	}
}

func TestReprocessUpgradeItemsKeepsVerifiedMovedPath(t *testing.T) {
	moved := filepath.Join(t.TempDir(), "moved.m4b")
	if err := os.WriteFile(moved, []byte("audio"), 0o644); err != nil {
		t.Fatalf("write moved input: %v", err)
	}
	state := &upgradeReviewState{Reprocess: &upgradeReprocessState{
		BookID: 1, SrcPaths: []string{moved},
	}}
	items, status, message := reprocessUpgradeItems(state)
	if status != 0 || message != "" || len(items) != 1 || len(items[0].SrcPaths) != 1 || items[0].SrcPaths[0] != moved {
		t.Fatalf("reprocess items = %+v, status = %d, message = %q; want the verified moved path", items, status, message)
	}

	state.Reprocess.SrcPaths = []string{filepath.Join(t.TempDir(), "gone.m4b")}
	if _, status, message := reprocessUpgradeItems(state); status != 400 || !strings.Contains(message, "not found") {
		t.Fatalf("missing input status = %d, message = %q; want a 400", status, message)
	}
}

func TestOutputIndexScanMarksSkippedSymlinksIncomplete(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "linked.m4b")
	if err := os.WriteFile(target, []byte("audio"), 0o644); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(root, "linked.m4b")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(root, "second-link.m4b")); err != nil {
		t.Fatalf("write second symlink: %v", err)
	}
	probe := filepath.Join(t.TempDir(), "probe.json")
	writeOutputIndexProbe(t, probe, "Title", "B0TEST0000")
	svc := newOutputIndexTestService(t, root, outputIndexProbeStub(t, probe))

	status := scanOutputIndexForTest(t, svc)
	if status.Status != "incomplete" {
		t.Fatalf("scan status = %q; want incomplete after skipping a symlink", status.Status)
	}
	if len(status.Roots) != 1 || !strings.Contains(status.Roots[0].Detail, "symlinks") {
		t.Fatalf("root status = %+v; want the symlink detail", status.Roots)
	}
	if got := strings.Count(status.Roots[0].Detail, "symlinks are not indexed"); got != 1 {
		t.Fatalf("symlink detail count = %d in %q; want one aggregate note", got, status.Roots[0].Detail)
	}
	if status.Roots[0].Entries != 0 {
		t.Fatalf("indexed entries = %d; want no symlinked file", status.Roots[0].Entries)
	}
}

func TestRecoverUpgradeJobMediaReportsKeptDestination(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "The Hunger Games (new).m4b")
	if err := os.WriteFile(destination, []byte("new output"), 0o644); err != nil {
		t.Fatalf("write kept output: %v", err)
	}
	args := &jobArgs{Upgrade: &upgradeJobAction{DestinationPath: destination}}

	note, err := recoverUpgradeJobMedia("job-keep", args, true)
	if err != nil {
		t.Fatalf("recoverUpgradeJobMedia: %v", err)
	}
	if note != "unverified file at "+destination+"; the job has no publishing record" {
		t.Fatalf("recovery note = %q; want an unverified destination note", note)
	}

	note, err = recoverUpgradeJobMedia("job-queued", args, false)
	if err != nil {
		t.Fatalf("recoverUpgradeJobMedia queued: %v", err)
	}
	if note != "" {
		t.Fatalf("queued recovery note = %q; want no inferred output", note)
	}
}
