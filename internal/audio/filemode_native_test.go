package audio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileModeNativeDirectoryMutations(t *testing.T) {
	sourceDirPath := t.TempDir()
	destDirPath := t.TempDir()
	sourcePath := filepath.Join(sourceDirPath, "source.m4a")
	if err := os.WriteFile(sourcePath, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceDir, err := os.Open(sourceDirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sourceDir.Close()
	destDir, err := os.Open(destDirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer destDir.Close()

	if err := os.Mkdir(filepath.Join(destDirPath, "staging"), 0o700); err != nil {
		t.Fatal(err)
	}
	staging, err := openStagingDirectoryAt(destDir, "staging")
	if err != nil {
		t.Fatalf("openStagingDirectoryAt: %v", err)
	}
	if !stagingDirectoryTrusted(staging) {
		_ = staging.Close()
		t.Fatal("stagingDirectoryTrusted rejected a private native staging directory")
	}
	if err := os.Rename(filepath.Join(destDirPath, "staging"), filepath.Join(destDirPath, "staging-original")); err != nil {
		_ = staging.Close()
		t.Fatalf("rename staging directory: %v", err)
	}
	if err := os.Mkdir(filepath.Join(destDirPath, "staging"), 0o700); err != nil {
		_ = staging.Close()
		t.Fatalf("replace staging directory: %v", err)
	}
	if err := removeDirectoryAt(destDir, "staging", staging); err == nil || !strings.Contains(err.Error(), "changed before removal") {
		_ = staging.Close()
		t.Fatalf("removeDirectoryAt replacement error = %v; want identity-mismatch refusal", err)
	}
	if info, err := os.Stat(filepath.Join(destDirPath, "staging")); err != nil || !info.IsDir() {
		_ = staging.Close()
		t.Fatalf("replacement staging entry was removed: stat = %v, %v", info, err)
	}
	if err := staging.Close(); err != nil {
		t.Fatalf("close staging directory handle: %v", err)
	}
	if err := os.Remove(filepath.Join(destDirPath, "staging-original")); err != nil {
		t.Fatalf("remove original staging fixture: %v", err)
	}
	if err := os.Remove(filepath.Join(destDirPath, "staging")); err != nil {
		t.Fatalf("remove replacement staging directory: %v", err)
	}

	if err := linkFileAt(sourceDir, "source.m4a", destDir, "linked.m4a"); err != nil {
		t.Fatalf("linkFileAt: %v", err)
	}
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	linkedInfo, err := os.Stat(filepath.Join(destDirPath, "linked.m4a"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(sourceInfo, linkedInfo) {
		t.Fatal("hardlink does not name the checked source file")
	}

	if err := renameFileAt(sourceDir, "source.m4a", destDir, "moved.m4a", true); err != nil {
		t.Fatalf("renameFileAt no-replace: %v", err)
	}
	if _, err := os.Stat(sourcePath); !os.IsNotExist(err) {
		t.Fatalf("source remains after move: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(destDirPath, "moved.m4a")); err != nil || string(got) != "source" {
		t.Fatalf("moved file = %q, %v; want source bytes", got, err)
	}

	replacementPath := filepath.Join(sourceDirPath, "replacement.m4a")
	existingPath := filepath.Join(destDirPath, "existing.m4a")
	if err := os.WriteFile(replacementPath, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renameFileAt(sourceDir, "replacement.m4a", destDir, "existing.m4a", true); err == nil {
		t.Fatal("no-replace rename overwrote an existing destination")
	}
	if got, err := os.ReadFile(replacementPath); err != nil || string(got) != "replacement" {
		t.Fatalf("source after refused rename = %q, %v; want it retained", got, err)
	}
	if got, err := os.ReadFile(existingPath); err != nil || string(got) != "keep" {
		t.Fatalf("destination after refused rename = %q, %v; want it unchanged", got, err)
	}
}
