//go:build !windows

package api

import (
	"crypto/sha256"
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
		evidence, err := digestVerifiedInput(rootHandle, absolute, rel, identity)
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
	path, id, evidence, err := verifyMovedSourceContent(movedSourceProvenance{Root: root, Relative: rel, Identity: identity}, true)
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
