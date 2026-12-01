//go:build !windows

package audio

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestStagingCleanupSkipsIncompleteBaseline(t *testing.T) {
	if syscall.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	rootPath := t.TempDir()
	blocked := filepath.Join(rootPath, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := filepath.Join(blocked, stagingSiblingPrefix+"4242-previous.m4b")
	if err := os.WriteFile(previous, []byte("recoverable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatal(err)
	}

	outputRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outputRoot.Close()
	preExisting, complete := existingStagingSiblingsAt(outputRoot)
	if complete {
		t.Skip("the filesystem did not enforce the unreadable directory")
	}
	if err := os.Chmod(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(rootPath, stagingSiblingPrefix+"4242-new.m4b")
	if err := os.WriteFile(newFile, []byte("current run"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStagingSiblingsAt(outputRoot, 4242, preExisting, complete); err == nil {
		t.Fatal("cleanup accepted an incomplete baseline")
	}
	for _, path := range []string{previous, newFile} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("file %q was removed after an incomplete baseline: %v", filepath.Base(path), err)
		}
	}
}
