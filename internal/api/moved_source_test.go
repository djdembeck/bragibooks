//go:build !windows

package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
)

// TestVerifyMovedSourceContentFIFORefusedNonblocking pins the rooted
// nonblocking open in the digest step: a FIFO swapped in at the verified
// location must be refused by the opened descriptor's own type, not left to
// block the reprocess worker on a read open no writer will satisfy (neither
// job cancellation nor the engine timeout can interrupt a blocking open).
func TestVerifyMovedSourceContentFIFORefusedNonblocking(t *testing.T) {
	root := t.TempDir()
	rel := "book.m4b"
	absolute := filepath.Join(root, rel)
	if err := os.WriteFile(absolute, []byte("source"), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		t.Fatalf("lstat source: %v", err)
	}
	identity, ok := audio.FileIdentityFor(absolute, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	if err := os.Remove(absolute); err != nil {
		t.Fatalf("remove source: %v", err)
	}
	if err := syscall.Mkfifo(absolute, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootHandle.Close()
	type result struct {
		evidence reprocessContentEvidence
		err      error
	}
	done := make(chan result, 1)
	go func() {
		evidence, err := digestVerifiedInput(context.Background(), rootHandle, absolute, rel, identity)
		done <- result{evidence, err}
	}()
	select {
	case got := <-done:
		if got.err == nil || got.evidence.Valid {
			t.Fatal("digest accepted a FIFO instead of refusing it")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("verification blocked on a FIFO; want a prompt nonblocking refusal")
	}
}

// TestVerifyMovedSourceContentRegularFileCaptures pins the control side: an
// ordinary regular file at the verified location still opens through the
// nonblocking rooted open and yields a valid digest bound to the recorded
// identity.
func TestVerifyMovedSourceContentRegularFileCaptures(t *testing.T) {
	root := t.TempDir()
	rel := "book.m4b"
	absolute := filepath.Join(root, rel)
	content := []byte("source")
	if err := os.WriteFile(absolute, content, 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		t.Fatalf("lstat source: %v", err)
	}
	identity, ok := audio.FileIdentityFor(absolute, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	path, id, evidence, err := verifyMovedSourceContent(context.Background(), movedSourceProvenance{Root: root, Relative: rel, Identity: identity}, true)
	if err != nil {
		t.Fatalf("regular file refused: %v", err)
	}
	if path != absolute || !id.Equal(identity) {
		t.Fatalf("verified = %q id=%+v; want %q id=%+v", path, id, absolute, identity)
	}
	if !evidence.Valid || evidence.Size != int64(len(content)) {
		t.Fatalf("evidence = %+v; want valid digest of %d bytes", evidence, len(content))
	}
	sum := sha256.Sum256(content)
	if evidence.Digest != sum {
		t.Fatalf("digest = %x; want %x", evidence.Digest, sum)
	}
}

func TestDigestVerifiedInputHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "book.m4b")
	if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(path, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootHandle.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := digestVerifiedInput(ctx, rootHandle, path, "book.m4b", identity); !errors.Is(err, context.Canceled) {
		t.Fatalf("digest error = %v; want context.Canceled", err)
	}
}

func TestReconcileCopiedRelocationUsesDigest(t *testing.T) {
	sourceDir, completedDir := t.TempDir(), filepath.Join(t.TempDir(), "completed")
	source := filepath.Join(sourceDir, "book.m4b")
	candidate := filepath.Join(completedDir, "book.m4b")
	content := []byte("copied source bytes")
	if err := os.WriteFile(source, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(source)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(source, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	evidence := reprocessContentEvidence{Digest: sha256.Sum256(content), Size: int64(len(content)), Valid: true}
	before := probeCompletedEntry(completedDir, filepath.Base(source))
	if err := os.Mkdir(completedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	got, paths, adopted := reconcileReprocessInputAfterRun(
		movedSourceProvenance{Root: sourceDir, Relative: filepath.Base(source), Identity: identity},
		[]string{source}, completedDir, evidence, before,
	)
	if !adopted || paths[0] != candidate || got.Root != completedDir {
		t.Fatalf("adoption = %v, paths=%v provenance=%+v; want copied candidate %q", adopted, paths, got, candidate)
	}
}

func TestReconcileDoesNotAdoptUnchangedPreexistingCandidate(t *testing.T) {
	sourceDir, completedDir := t.TempDir(), t.TempDir()
	source := filepath.Join(sourceDir, "book.m4b")
	candidate := filepath.Join(completedDir, "book.m4b")
	content := []byte("same bytes")
	if err := os.WriteFile(source, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(source)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(source, info)
	if !ok {
		t.Fatal("source identity unavailable")
	}
	before := probeCompletedEntry(completedDir, filepath.Base(source))
	if !before.Known || !before.Present {
		t.Fatalf("pre-run candidate probe = %+v; want existing identity", before)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	evidence := reprocessContentEvidence{Digest: sha256.Sum256(content), Size: int64(len(content)), Valid: true}
	got, paths, adopted := reconcileReprocessInputAfterRun(
		movedSourceProvenance{Root: sourceDir, Relative: filepath.Base(source), Identity: identity},
		[]string{source}, completedDir, evidence, before,
	)
	if adopted || got.Root != sourceDir || paths[0] != source {
		t.Fatalf("unchanged candidate adopted=%v paths=%v provenance=%+v", adopted, paths, got)
	}
	for _, tc := range []struct {
		name  string
		probe completedEntryProbe
	}{
		{"unknown directory", completedEntryProbe{}},
		{"different directory", probeCompletedEntry(t.TempDir(), filepath.Base(source))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, paths, adopted := reconcileReprocessInputAfterRun(
				movedSourceProvenance{Root: sourceDir, Relative: filepath.Base(source), Identity: identity},
				[]string{source}, completedDir, evidence, tc.probe,
			)
			if adopted || got.Root != sourceDir || paths[0] != source {
				t.Fatalf("candidate adopted=%v paths=%v provenance=%+v", adopted, paths, got)
			}
		})
	}
}

func TestReconcileRejectsPhysicalParentAlias(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	source := filepath.Join(root, "book.m4b")
	content := []byte("source bytes")
	if err := os.WriteFile(source, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(source)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(source, info)
	if !ok {
		t.Fatal("source identity unavailable")
	}
	before := probeCompletedEntry(alias, filepath.Base(source))
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(alias, filepath.Base(source))
	if err := os.WriteFile(candidate, content, 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := reprocessContentEvidence{Digest: sha256.Sum256(content), Size: int64(len(content)), Valid: true}
	got, paths, adopted := reconcileReprocessInputAfterRun(
		movedSourceProvenance{Root: root, Relative: filepath.Base(source), Identity: identity},
		[]string{source}, alias, evidence, before,
	)
	if adopted || got.Root != root || paths[0] != source {
		t.Fatalf("physical alias adopted=%v paths=%v provenance=%+v", adopted, paths, got)
	}
}
