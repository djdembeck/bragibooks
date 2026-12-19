//go:build windows

package audio

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWindowsFileModeFinalizesSymlink exercises final validation against an
// installed real symlink. The ACL policy itself is covered by
// TestWindowsACLTrustPolicy; overriding only the per-run trust decision here
// keeps the fixture independent of the hosted runner's inherited ACLs.
func TestWindowsFileModeFinalizesSymlink(t *testing.T) {
	base := t.TempDir()
	sourceRoot := filepath.Join(base, "source")
	if err := os.Mkdir(sourceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(sourceRoot, "source.m4a")
	const sourceBytes = "verified native source bytes"
	if err := os.WriteFile(sourcePath, []byte(sourceBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	source, warning := captureFileModeSource([]string{sourcePath}, []string{sourceRoot}, "")
	if source == nil || warning != "" {
		t.Fatalf("captureFileModeSource = %v, %q; want a captured source", source, warning)
	}
	defer source.close()

	rootPath := filepath.Join(base, "output")
	if err := os.Mkdir(rootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	rootPath, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	outputDir := filepath.Join(rootPath, "Author")
	if err := os.Mkdir(outputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const relative = "Author/Title.m4b"
	if err := os.WriteFile(filepath.Join(rootPath, relative), []byte("processed engine bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	outputRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outputRoot.Close()

	result := &JobRunResult{ExitCode: 0}
	opts := JobRunOptions{
		Identity: EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		fileModeHooks: fileModeHooks{
			symlinkTargetTrusted: func(string, fileID) bool { return true },
		},
	}
	got, err := (&Processor{}).finishJobRun(result, machineResult{
		SchemaVersion:   JobSchemaVersion,
		ResolverVersion: PinnedEngineResolverVersion,
		Status:          "succeeded",
		Groups: []mGroup{{
			Group:   "main",
			Outcome: "succeeded",
			Artifacts: []mArtifact{{
				RelativePath: relative,
				Kind:         "audio",
				Exists:       true,
			}},
			FilesMoved: true,
		}},
	}, opts, rootPath, outputRoot, 0, true, map[string]bool{}, true, "symlink", source, "", false, false)
	if err != nil {
		t.Fatalf("finishJobRun: %v", err)
	}
	if got.Status != "succeeded" || got.PrimaryOutput != filepath.Join(rootPath, relative) {
		t.Fatalf("finishJobRun result = %+v; want successful finalization of output", got)
	}
	outputPath := got.PrimaryOutput
	outputInfo, err := os.Lstat(outputPath)
	if err != nil {
		t.Fatalf("lstat output: %v", err)
	}
	if outputInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("output %q mode = %v; want a symlink", outputPath, outputInfo.Mode())
	}
	resolvedOutput, err := filepath.EvalSymlinks(outputPath)
	if err != nil {
		t.Fatalf("resolve output symlink: %v", err)
	}
	resolvedSource, err := filepath.EvalSymlinks(sourcePath)
	if err != nil {
		t.Fatalf("resolve source path: %v", err)
	}
	if resolvedOutput != resolvedSource {
		t.Fatalf("output resolves to %q; want verified source %q", resolvedOutput, resolvedSource)
	}
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatalf("stat source: %v", err)
	}
	targetInfo, err := os.Stat(outputPath)
	if err != nil {
		t.Fatalf("stat symlink target: %v", err)
	}
	if !os.SameFile(sourceInfo, targetInfo) {
		t.Fatal("output symlink target is not the verified source file")
	}
	if got := string(readBytes(t, outputPath)); got != sourceBytes {
		t.Fatalf("output reads %q; want original source bytes %q", got, sourceBytes)
	}
}
