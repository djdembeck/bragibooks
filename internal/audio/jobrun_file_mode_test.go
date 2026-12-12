package audio

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newFileModeProcessor builds a processor wired to the fake job-protocol
// engine (writeJobProtocolBinary) with the given output file mode. The fake
// engine publishes <root>/Author/Title.m4b with the bytes "book" and never
// touches its inputs — so every non-copy-mode test creates a REAL source
// file with distinct bytes and names it in the job file's inputs, modeling
// the engine's no-transcode single-input publication.
func newFileModeProcessor(t *testing.T, mode string) (*Processor, string) {
	t.Helper()
	dir := t.TempDir()
	bin := writeJobProtocolBinary(t, dir, "4")
	proc := NewProcessor(bin, "", "", 1, "{author}/{title}", "info", mode)
	return proc, bin
}

// runFileModeJob runs a job whose input is a single real source file with
// the given extension and bytes under the processor's mode. Returns the
// result and the source path.
func runFileModeJob(t *testing.T, proc *Processor, srcName, srcBytes string) (*JobRunResult, string) {
	t.Helper()
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, srcName)
	if err := os.WriteFile(src, []byte(srcBytes), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	// Keep the output parent private regardless of the engine's inherited
	// umask, so these success cases also exercise recovery cleanup.
	if err := os.Mkdir(filepath.Join(root, "Author"), 0o700); err != nil {
		t.Fatal(err)
	}
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	return res, src
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// TestFileModeMoveConsumesSource: move renames the source over the
// engine's published output; the output ends with the SOURCE's bytes.
func TestFileModeMoveConsumesSource(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	res, src := runFileModeJob(t, proc, "a.m4a", "source-bytes")

	if res.MovedSourcePath != res.PrimaryOutput {
		t.Errorf("moved source path = %q; want the published output %q", res.MovedSourcePath, res.PrimaryOutput)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source %s still exists after move (err %v)", src, err)
	}
	if _, err := os.Stat(res.PrimaryOutput); err != nil {
		t.Fatalf("primary output missing: %v", err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Errorf("output bytes = %q, want the source's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "applied") {
		t.Errorf("warnings = %v, want the single applied-note", res.Warnings)
	}
}

// TestFileModeHardlinkSharesInode: hardlink leaves the source in place and
// the output is the SAME inode as the source.
func TestFileModeHardlinkSharesInode(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "hardlink")
	res, src := runFileModeJob(t, proc, "a.m4a", "source-bytes")

	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatalf("source %s gone after hardlink: %v", src, err)
	}
	outInfo, err := os.Stat(res.PrimaryOutput)
	if err != nil {
		t.Fatalf("primary output missing: %v", err)
	}
	if !os.SameFile(srcInfo, outInfo) {
		t.Error("os.SameFile(src, out) = false, want true")
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Errorf("output bytes = %q, want the source's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "applied") {
		t.Errorf("warnings = %v, want the single applied-note", res.Warnings)
	}
}

// TestFileModeSymlinkResolvesToSource: symlink leaves the source in place
// and the output is a symlink resolving to it.
func TestFileModeSymlinkResolvesToSource(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	res, src := runFileModeJob(t, proc, "a.m4a", "source-bytes")

	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "applied") {
		t.Fatalf("warnings = %v; want the symlink mode applied", res.Warnings)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source %s gone after symlink: %v", src, err)
	}
	st, err := os.Lstat(res.PrimaryOutput)
	if err != nil {
		t.Fatalf("lstat output: %v", err)
	}
	if st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("output %s is not a symlink (mode %v)", res.PrimaryOutput, st.Mode())
	}
	if resolved, err := filepath.EvalSymlinks(res.PrimaryOutput); err != nil || resolved != src {
		t.Errorf("EvalSymlinks(out) = %q, %v; want %q", resolved, err, src)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Errorf("output bytes = %q, want the source's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "applied") {
		t.Errorf("warnings = %v, want the single applied-note", res.Warnings)
	}
}

// TestFileModeSymlinkedSourceFallsBackToCopy: a source reached through a
// file symlink must not be moved or hard-linked (os.Rename moves the link
// itself; os.Link hard-links the link, not its target) — the mode falls
// back to copy with a warning and the processed output stays.
func TestFileModeSymlinkedSourceFallsBackToCopy(t *testing.T) {
	for _, mode := range []string{"move", "hardlink"} {
		t.Run(mode, func(t *testing.T) {
			proc, _ := newFileModeProcessor(t, mode)
			srcDir := t.TempDir()
			real := filepath.Join(srcDir, "real.m4a")
			if err := os.WriteFile(real, []byte("source-bytes"), 0o644); err != nil {
				t.Fatalf("write source: %v", err)
			}
			link := filepath.Join(srcDir, "a.m4a")
			if err := os.Symlink(real, link); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			jf := jobFileForRunTest()
			jf.Inputs = []string{link}
			root := t.TempDir()
			jf.OutputRoot = root
			res, err := proc.RunJob(context.Background(), "filemode-srclink", jf, JobRunOptions{
				OutputRoot:  root,
				Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
				SourceRoots: []string{srcDir},
			})
			if err != nil {
				t.Fatalf("RunJob: %v", err)
			}
			if _, err := os.Stat(link); err != nil {
				t.Errorf("source symlink gone after %s: %v", mode, err)
			}
			if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
				t.Errorf("output bytes = %q, want the engine's bytes (processed copy kept)", got)
			}
			if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "not a regular file") {
				t.Errorf("warnings = %v, want the single symlink-source fallback warning", res.Warnings)
			}
		})
	}
}

// TestFileModeMultiInputFallsBackToCopy: a multi-input run transcodes/
// merges (new bytes), so the mode falls back to copy with a warning and
// the engine's output stays.
func TestFileModeMultiInputFallsBackToCopy(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	srcDir := t.TempDir()
	src1 := filepath.Join(srcDir, "a.m4a")
	src2 := filepath.Join(srcDir, "b.m4a")
	for _, s := range []string{src1, src2} {
		if err := os.WriteFile(s, []byte("source-bytes"), 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src1, src2}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-multi", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	for _, s := range []string{src1, src2} {
		if _, err := os.Stat(s); err != nil {
			t.Errorf("source %s missing after fallback: %v", s, err)
		}
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "single") {
		t.Errorf("warnings = %v, want one naming the single-input requirement", res.Warnings)
	}
}

// TestFileModeTranscodeFallsBackToCopy: a single .mp3 transcodes (new
// bytes), so the mode falls back to copy with a warning.
func TestFileModeTranscodeFallsBackToCopy(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	res, src := runFileModeJob(t, proc, "a.mp3", "source-bytes")

	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source %s missing after fallback: %v", src, err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "transcode") {
		t.Errorf("warnings = %v, want one naming the transcode", res.Warnings)
	}
}

// TestFileModeSourceMissingFallsBackToCopy: the source is gone by
// replacement time (e.g. completed_dir moved it), so the mode falls back
// to copy with a warning.
func TestFileModeSourceMissingFallsBackToCopy(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	missing := filepath.Join(t.TempDir(), "a.m4a")
	jf := jobFileForRunTest()
	jf.Inputs = []string{missing}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-missing", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "cannot be resolved") {
		t.Errorf("warnings = %v, want one naming the unresolved source", res.Warnings)
	}
}

// TestFileModeEmptyIsCopyDefault: the zero value behaves exactly like
// copy — the engine's output stays, the source is untouched, no warning.
func TestFileModeEmptyIsCopyDefault(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "")
	res, src := runFileModeJob(t, proc, "a.m4a", "source-bytes")

	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatalf("source %s missing under the copy default: %v", src, err)
	}
	outInfo, err := os.Stat(res.PrimaryOutput)
	if err != nil {
		t.Fatalf("primary output missing: %v", err)
	}
	if os.SameFile(srcInfo, outInfo) {
		t.Error("os.SameFile(src, out) = true, want false (the engine's output is a distinct file)")
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes", got)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", res.Warnings)
	}
}

// TestFileModeHardlinkFailureKeepsOutput: the fake engine chmods the
// artifact's directory read-only right after publishing, so
// applyFileMode's os.MkdirTemp fails and the processed copy survives
// with a warning (no data loss on the failure path).
func TestFileModeHardlinkFailureKeepsOutput(t *testing.T) {
	skipIfRoot(t)
	t.Setenv("BRAGI_TEST_CHMOD_OUT", "500")
	proc, _ := newFileModeProcessor(t, "hardlink")
	res, _ := runFileModeJob(t, proc, "a.m4a", "source-bytes")
	t.Cleanup(func() { os.Chmod(filepath.Dir(res.PrimaryOutput), 0o755) })

	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes (processed copy kept)", got)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one failure warning", res.Warnings)
	}
}

// TestFileModeSymlinkSourceVanishesKeepsOutput: the fake engine deletes
// the source after publishing, so the source is gone when applyFileMode
// runs. The pre-rename re-stat must catch it: the processed copy stays
// (no dangling link in `out`'s place) with a warning.
func TestFileModeSymlinkSourceVanishesKeepsOutput(t *testing.T) {
	t.Setenv("BRAGI_TEST_DELETE_SOURCE", "1")
	proc, _ := newFileModeProcessor(t, "symlink")
	res, _ := runFileModeJob(t, proc, "a.m4a", "source-bytes")

	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes (processed copy kept)", got)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one vanished-source warning", res.Warnings)
	}
	if fi, err := os.Lstat(res.PrimaryOutput); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("output is a symlink (dangling link installed); want the regular processed file: %v %v", fi, err)
	}
}

// TestFileModeSymlinkFailureKeepsOutput: same failure-injection shape for
// symlink — the unwritable output directory makes MkdirTemp fail and the
// processed copy survives with a warning.
func TestFileModeSymlinkFailureKeepsOutput(t *testing.T) {
	skipIfRoot(t)
	t.Setenv("BRAGI_TEST_CHMOD_OUT", "500")
	proc, _ := newFileModeProcessor(t, "symlink")
	res, _ := runFileModeJob(t, proc, "a.m4a", "source-bytes")
	t.Cleanup(func() { os.Chmod(filepath.Dir(res.PrimaryOutput), 0o755) })

	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes (processed copy kept)", got)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one failure warning", res.Warnings)
	}
}

func TestFileModeMoveSourceReplacementKeepsProcessedCopy(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	sourceRoot := t.TempDir()
	src := filepath.Join(sourceRoot, "a.m4a")
	replacement := filepath.Join(sourceRoot, "replacement")
	if err := os.WriteFile(src, []byte("captured source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, []byte("replacement source"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRAGI_TEST_REPLACE_SOURCE", replacement)

	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-replaced-source", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{sourceRoot},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if got := string(readBytes(t, res.PrimaryOutput)); got != "book" {
		t.Errorf("output = %q; want the engine's processed copy", got)
	}
	if got := string(readBytes(t, src)); got != "replacement source" {
		t.Errorf("source = %q; want the replacement left untouched", got)
	}
	if res.MovedSourcePath != "" || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "source changed") {
		t.Errorf("result = %+v; want a copy fallback for the changed source", res)
	}
}

func TestFileModeRejectsOutputParentSwap(t *testing.T) {
	rootPath := t.TempDir()
	authorDir := filepath.Join(rootPath, "Author")
	if err := os.Mkdir(authorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join("Author", "Title.m4b")
	if err := os.WriteFile(filepath.Join(rootPath, relative), []byte("processed"), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceRoot := t.TempDir()
	sourcePath := filepath.Join(sourceRoot, "a.m4a")
	if err := os.WriteFile(sourcePath, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	source, warning := captureFileModeSource([]string{sourcePath}, []string{sourceRoot}, "")
	if source == nil || warning != "" {
		t.Fatalf("capture source = %v, %q", source, warning)
	}
	defer source.close()
	outputRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outputRoot.Close()
	outputInfo, err := outputRoot.Lstat(relative)
	if err != nil {
		t.Fatal(err)
	}
	outputID, outputIDOK := fileIdentity(filepath.Join(rootPath, relative), outputInfo)
	parentInfo, err := outputRoot.Stat("Author")
	if err != nil {
		t.Fatal(err)
	}

	movedAuthor := filepath.Join(rootPath, "Author-original")
	if err := os.Rename(authorDir, movedAuthor); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "Title.m4b")
	if err := os.WriteFile(outsideFile, []byte("outside sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, authorDir); err != nil {
		t.Fatal(err)
	}

	outcome, err := applyFileMode(outputRoot, rootPath, relative, outputID, outputIDOK, parentInfo, source, "", "move", nil, fileModeHooks{})
	if err == nil || outcome.applied {
		t.Fatalf("applyFileMode = %+v, %v; want a rooted-path failure without publication", outcome, err)
	}
	if got := string(readBytes(t, sourcePath)); got != "source" {
		t.Errorf("source = %q; want source untouched", got)
	}
	if got := string(readBytes(t, outsideFile)); got != "outside sentinel" {
		t.Errorf("outside file = %q; want sentinel untouched", got)
	}
	if got := string(readBytes(t, filepath.Join(movedAuthor, "Title.m4b"))); got != "processed" {
		t.Errorf("processed copy = %q; want it retained", got)
	}
}

func TestRunJobRejectsPostValidationArtifactReplacement(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "copy")
	root := t.TempDir()
	jf := jobFileForRunTest()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "artifact-replaced-after-validation", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		fileModeHooks: fileModeHooks{afterArtifactValidation: func() {
			dir := filepath.Join(root, "Author")
			output := filepath.Join(dir, "Title.m4b")
			replacement := filepath.Join(dir, "replacement.m4b")
			if err := os.WriteFile(replacement, []byte("replacement output"), 0o644); err != nil {
				t.Errorf("write replacement artifact: %v", err)
				return
			}
			if err := os.Rename(replacement, output); err != nil {
				if removeErr := os.Remove(output); removeErr != nil {
					t.Errorf("remove validated artifact: %v", removeErr)
					return
				}
				if renameErr := os.Rename(replacement, output); renameErr != nil {
					t.Errorf("replace validated artifact: %v (initial rename: %v)", renameErr, err)
				}
			}
		}},
	})
	if err == nil {
		t.Fatal("RunJob succeeded after the validated artifact was replaced")
	}
	if res.PrimaryOutput != "" || len(res.OutputFiles) != 0 || res.StagingPreserved != root {
		t.Errorf("result = %+v; want no published output and preserved staging", res)
	}
	if got := string(readBytes(t, filepath.Join(root, "Author", "Title.m4b"))); got != "replacement output" {
		t.Errorf("replacement artifact = %q; want the replacement left untouched", got)
	}
}

func TestFileModeRejectsPostPublishSymlinkTargetReplacement(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	sourceRoot := t.TempDir()
	if err := os.Chmod(sourceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(sourceRoot, "a.m4a")
	replacement := filepath.Join(sourceRoot, "replacement.m4a")
	if err := os.WriteFile(src, []byte("source bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, []byte("replacement bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	jf.OutputRoot = root
	hookCalled := false
	res, err := proc.RunJob(context.Background(), "filemode-postpublish-source-swap", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{sourceRoot},
		fileModeHooks: fileModeHooks{afterFileModeApply: func(string) {
			hookCalled = true
			if err := os.Remove(src); err != nil {
				t.Errorf("remove source after publication: %v", err)
				return
			}
			if err := os.Rename(replacement, src); err != nil {
				t.Errorf("replace source after publication: %v", err)
			}
		}},
	})
	if !hookCalled {
		t.Fatalf("post-publish hook did not run; RunJob error = %v, result = %+v", err, res)
	}
	if err == nil {
		if len(res.Warnings) > 0 && !strings.Contains(res.Warnings[0], "applied") {
			t.Skipf("symlink mode is unavailable in this test environment: %s", res.Warnings[0])
		}
		t.Fatal("RunJob succeeded after the published symlink source was replaced")
	}
	if res.PrimaryOutput != "" || res.StagingPreserved != root {
		t.Errorf("result = %+v; want no published output and preserved staging", res)
	}
	output := filepath.Join(root, "Author", "Title.m4b")
	if info, err := os.Lstat(output); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("output = %v, %v; want the restored processed copy", info, err)
	}
	if got := string(readBytes(t, output)); got != "book" {
		t.Errorf("restored output = %q; want the processed engine bytes", got)
	}
	if got := string(readBytes(t, src)); got != "replacement bytes" {
		t.Errorf("source = %q; want the replacement left untouched", got)
	}
}

func TestFileModeSymlinkRollbackFailureReturnsRecoveryError(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	sourceRoot := t.TempDir()
	if err := os.Chmod(sourceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(sourceRoot, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-rollback-failure", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{sourceRoot},
		fileModeHooks: fileModeHooks{
			afterSymlinkInstall: func() {
				if err := os.Remove(src); err != nil {
					t.Errorf("remove source after symlink install: %v", err)
				}
			},
			restoreSymlink: func(_ *os.Root, _, _ string) error {
				return errors.New("injected rollback failure")
			},
		},
	})
	if err == nil {
		t.Fatal("RunJob succeeded after symlink rollback failed")
	}
	if res.PrimaryOutput != "" || res.StagingPreserved != root {
		t.Errorf("result = %+v; want no reported output and retained staging", res)
	}
	const marker = "recovery copy retained at "
	message := err.Error()
	start := strings.Index(message, marker)
	if start < 0 {
		t.Fatalf("error %q does not identify the recovery copy", message)
	}
	pathAndRest := message[start+len(marker):]
	recoveryPath, _, ok := strings.Cut(pathAndRest, ";")
	if !ok {
		t.Fatalf("error %q has no recovery-path boundary", message)
	}
	if got := string(readBytes(t, strings.TrimSpace(recoveryPath))); got != "book" {
		t.Errorf("recovery copy = %q; want the processed engine output", got)
	}
}

func TestFileModeDropsChapterSidecarWhenApplied(t *testing.T) {
	for _, mode := range []string{"move", "hardlink", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("BRAGI_TEST_WRITE_CHAPTERS", "1")
			proc, _ := newFileModeProcessor(t, mode)
			res, _ := runFileModeJob(t, proc, "a.m4a", "source-bytes")

			sidecar := res.PrimaryOutput + ".chapters.txt"
			applied := false
			for _, warning := range res.Warnings {
				if strings.Contains(warning, "applied") {
					applied = true
				}
			}
			if !applied {
				if mode != "symlink" || len(res.Warnings) != 1 {
					t.Fatalf("warnings = %v; want the mode applied or a documented symlink fallback", res.Warnings)
				}
				if _, err := os.Stat(sidecar); err != nil {
					t.Errorf("sidecar after copy fallback = %v; want it retained", err)
				}
				if got := string(readBytes(t, res.PrimaryOutput)); got != "book" {
					t.Errorf("fallback output = %q; want the engine's processed bytes", got)
				}
				return
			}
			if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
				t.Errorf("chapter sidecar still exists after source bytes replaced the audio: %v", err)
			}
			if len(res.OutputFiles) != 1 || res.OutputFiles[0] != res.PrimaryOutput {
				t.Errorf("output files = %v; want only the audio after sidecar removal", res.OutputFiles)
			}
			if got := string(readBytes(t, res.PrimaryOutput)); got != "source-bytes" {
				t.Errorf("output = %q; want source bytes", got)
			}
		})
	}
}

func TestFileModeSourceOutsideAuthorizedRootFallsBack(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	inputRoot := t.TempDir()
	outside := t.TempDir()
	src := filepath.Join(outside, "a.m4a")
	if err := os.WriteFile(src, []byte("outside source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(inputRoot, "alias")); err != nil {
		t.Fatal(err)
	}

	jf := jobFileForRunTest()
	jf.Inputs = []string{filepath.Join(inputRoot, "alias", "a.m4a")}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-outside-source", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{inputRoot},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if got := string(readBytes(t, res.PrimaryOutput)); got != "book" {
		t.Errorf("output = %q; want the processed copy", got)
	}
	if got := string(readBytes(t, src)); got != "outside source" {
		t.Errorf("outside source = %q; want it untouched", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "outside the authorized input roots") {
		t.Errorf("warnings = %v; want authorization fallback", res.Warnings)
	}
}

func TestFileModeSymlinkFallsBackForWritableSourceDirectory(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	sourceRoot := t.TempDir()
	if err := os.Chmod(sourceRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sourceRoot, 0o700) })
	src := filepath.Join(sourceRoot, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-untrusted-symlink", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{sourceRoot},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if got := string(readBytes(t, res.PrimaryOutput)); got != "book" {
		t.Errorf("output = %q; want the processed copy", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "not proven safe from less-trusted changes") {
		t.Errorf("warnings = %v; want the symlink trust fallback", res.Warnings)
	}
}
