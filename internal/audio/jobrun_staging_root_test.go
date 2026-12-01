package audio

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveStagingSiblingsAtSkipsDirectories(t *testing.T) {
	rootPath := t.TempDir()
	outputRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outputRoot.Close()

	directory := filepath.Join(rootPath, stagingSiblingPrefix+"4242-dir")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	preExisting, complete := existingStagingSiblingsAt(outputRoot)
	if !complete {
		t.Fatal("staging baseline was incomplete")
	}
	file := filepath.Join(rootPath, stagingSiblingPrefix+"4242-new.m4b")
	if err := os.WriteFile(file, []byte("staging"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStagingSiblingsAt(outputRoot, 4242, preExisting, complete); err != nil {
		t.Fatalf("remove staging siblings: %v", err)
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		t.Fatalf("matching directory = %v, %v; want it preserved", info, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("new staging file remains: %v", err)
	}
}
