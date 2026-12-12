//go:build linux || darwin

package audio

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func canonicalFileModeTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

// TestFileModeSymlinkChecksCompletedDirSource covers r4752338463: when the
// engine moves its single input into the completed directory, the published
// symlink targets that completed-dir entry, not the original input path.
// The final trust and containment checks must cover the ACTUAL source
// location (the completed entry), and the job must still succeed with the
// output resolving to it.
func TestFileModeSymlinkChecksCompletedDirSource(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	completedDir := filepath.Join(srcDir, "completed")

	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	jf.CompletedDir = &completedDir
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Author"), 0o700); err != nil {
		t.Fatal(err)
	}
	jf.OutputRoot = root
	// The fake engine moves its input into the completed directory, the way
	// the real engine does on a successful single-input run.
	t.Setenv("BRAGI_TEST_MOVE_SOURCE", "1")
	t.Cleanup(func() { _ = os.Unsetenv("BRAGI_TEST_MOVE_SOURCE") })

	res, err := proc.RunJob(context.Background(), "filemode-completed-symlink", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
	})
	if err != nil {
		t.Fatalf("RunJob: %v (warnings = %v)", err, res.Warnings)
	}
	if !appliedNote(res.Warnings) {
		t.Fatalf("warnings = %v; want the symlink mode applied against the completed-dir source", res.Warnings)
	}
	// The original input path is gone; the engine moved it.
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source %s still exists after the engine move (err %v)", src, err)
	}
	moved := filepath.Join(completedDir, "a.m4a")
	if _, err := os.Stat(moved); err != nil {
		t.Fatalf("completed-dir source %s missing: %v", moved, err)
	}
	st, err := os.Lstat(res.PrimaryOutput)
	if err != nil {
		t.Fatalf("lstat output: %v", err)
	}
	if st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("output %s is not a symlink (mode %v)", res.PrimaryOutput, st.Mode())
	}
	// The published link must resolve to the completed-dir entry, the
	// location the engine actually left the source in.
	if resolved, err := filepath.EvalSymlinks(res.PrimaryOutput); err != nil || resolved != canonicalFileModeTestPath(t, moved) {
		t.Errorf("EvalSymlinks(out) = %q, %v; want the completed-dir source %q", resolved, err, moved)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Errorf("output bytes = %q, want the source's bytes", got)
	}
}

// TestFileModeGroupWritableSidecarCleanupWarning covers r4752338521 and the
// group-write sidecar fallback: a group-writable output parent (valid under
// umask 0002) makes the empty sidecar recovery directory removal refuse.
// With every verified media file restored, that refusal is a cleanup-only
// condition — a warning, NOT a job error.
func TestFileModeGroupWritableSidecarCleanupWarning(t *testing.T) {
	t.Setenv("BRAGI_TEST_WRITE_CHAPTERS", "1")
	proc, _ := newFileModeProcessor(t, "move")
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	outParent := filepath.Join(root, "Author")
	if err := os.Mkdir(outParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outParent, 0o775); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outParent, 0o755) })
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-gw-sidecar", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
		fileModeHooks: fileModeHooks{
			// Refuse the empty sidecar recovery directory removal, the way
			// a group-writable parent without the sticky bit would.
			sidecarCleanupRemove: func(*sidecarBackup) error { return unix.EACCES },
		},
	})
	if err != nil {
		t.Fatalf("RunJob: %v; an empty-sidecar-directory refusal must not fail the job", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source %s still exists after move (err %v)", src, err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Errorf("output bytes = %q, want the source's bytes", got)
	}
	if _, err := os.Stat(res.PrimaryOutput + ".chapters.txt"); !os.IsNotExist(err) {
		t.Errorf("chapter sidecar still exists after the source bytes replaced the audio: %v", err)
	}
	var cleanupWarning string
	for _, w := range res.Warnings {
		if strings.Contains(w, "empty sidecar recovery directory remains") {
			cleanupWarning = w
		}
	}
	if cleanupWarning == "" {
		t.Errorf("warnings = %v; want the empty-sidecar-directory cleanup warning", res.Warnings)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "chapter sidecar recovery files remain") {
			t.Errorf("warnings = %v; an empty-directory refusal must not be reported as retained files", res.Warnings)
		}
	}
}

// TestFileModeSidecarRestoreFailureStillFails is the contrast to the
// warning-only case above: a sidecar that cannot be RESTORED (its backup
// file is gone) is a genuine failure and must fail the job, not degrade to
// a warning.
func TestFileModeSidecarRestoreFailureStillFails(t *testing.T) {
	t.Setenv("BRAGI_TEST_WRITE_CHAPTERS", "1")
	proc, _ := newFileModeProcessor(t, "move")
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	outParent := filepath.Join(root, "Author")
	if err := os.Mkdir(outParent, 0o755); err != nil {
		t.Fatal(err)
	}
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-sidecar-restore-fail", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
		fileModeHooks: fileModeHooks{
			// Delete the sidecar's backup file right after it is secured, so
			// the rollback cannot restore it: a genuine restore failure.
			afterSidecarBackup: func(b *sidecarBackup) {
				_ = os.Remove(b.recoveryAt)
			},
			// Remove the just-installed output so the post-apply final
			// verification fails and the job must roll the move back.
			afterFileModeApply: func(path string) {
				_ = os.Remove(path)
			},
		},
	})
	if err == nil {
		t.Fatalf("RunJob succeeded; want the genuine sidecar restore failure (warnings = %v)", res.Warnings)
	}
	if res.PrimaryOutput != "" || res.StagingPreserved != canonicalFileModeTestPath(t, root) {
		t.Errorf("result = %+v; want no published output and preserved staging", res)
	}
	const marker = "chapter sidecar recovery files retained at "
	if !strings.Contains(err.Error(), marker) {
		t.Fatalf("error %q does not name the retained sidecar recovery", err)
	}
}

// TestFileModeNoReplaceInstallRefusesClobber covers r4752338482 for all
// three branches: after the processed output is claimed into staging, the
// output name is re-occupied by a different file. The install must use a
// no-replace rename and REFUSE, never overwriting the re-occupied entry.
// The job then fails (the processed copy cannot be restored over the
// occupied name) and the re-occupied file is left intact.
func TestFileModeNoReplaceInstallRefusesClobber(t *testing.T) {
	for _, mode := range []string{"move", "hardlink", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			proc, _ := newFileModeProcessor(t, mode)
			srcDir := t.TempDir()
			if err := os.Chmod(srcDir, 0o700); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(srcDir, "a.m4a")
			if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
				t.Fatalf("write source: %v", err)
			}
			jf := jobFileForRunTest()
			jf.Inputs = []string{src}
			root := t.TempDir()
			outParent := filepath.Join(root, "Author")
			if err := os.Mkdir(outParent, 0o755); err != nil {
				t.Fatal(err)
			}
			jf.OutputRoot = root
			output := filepath.Join(outParent, "Title.m4b")
			const sentinel = "re-occupied sentinel"
			res, err := proc.RunJob(context.Background(), "filemode-noreplace-"+mode, jf, JobRunOptions{
				OutputRoot:  root,
				Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
				SourceRoots: []string{srcDir},
				fileModeHooks: fileModeHooks{
					// Re-occupy the output name right after the claim, so
					// the no-replace install must refuse to clobber it.
					afterOutputClaim: func(tx *fileModeTransaction) {
						_ = os.Remove(output)
						if err := os.WriteFile(output, []byte(sentinel), 0o644); err != nil {
							t.Errorf("write re-occupied output: %v", err)
						}
					},
				},
			})
			if err == nil {
				t.Fatalf("RunJob succeeded; want the no-replace install to refuse the re-occupied name (warnings = %v)", res.Warnings)
			}
			// The re-occupied file must be left untouched: no overwrite.
			if got := readBytes(t, output); string(got) != sentinel {
				t.Errorf("output = %q; want the re-occupied sentinel left intact (no overwrite)", got)
			}
			if res.PrimaryOutput != "" || res.StagingPreserved != canonicalFileModeTestPath(t, root) {
				t.Errorf("result = %+v; want no published output and preserved staging", res)
			}
		})
	}
}

// TestFileModeStagingDirectoryNotPrivateFallsBack covers r4752338556: when
// the opened recovery staging directory is not proven private, no regular
// file is moved into it and the mode falls back to the processed copy. The
// source is left in place and the job succeeds.
func TestFileModeStagingDirectoryNotPrivateFallsBack(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Author"), 0o700); err != nil {
		t.Fatal(err)
	}
	jf.OutputRoot = root
	var rejectedDir string
	res, err := proc.RunJob(context.Background(), "filemode-untrusted-staging", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
		fileModeHooks: fileModeHooks{
			stagingDirectoryTrusted: func(dir *os.File) bool {
				rejectedDir = filepath.Join(root, "Author", dir.Name())
				return false
			},
		},
	})
	if info, err := os.Stat(rejectedDir); err != nil || !info.IsDir() {
		t.Fatalf("unverified staging directory %q was not left in place: %v", rejectedDir, err)
	}
	if err != nil {
		t.Fatalf("RunJob: %v; an untrusted staging directory must fall back, not fail", err)
	}
	if appliedNote(res.Warnings) {
		t.Fatalf("warnings = %v; want a copy fallback, not an applied move", res.Warnings)
	}
	var privateWarning string
	for _, w := range res.Warnings {
		if strings.Contains(w, "staging directory is not private") {
			privateWarning = w
		}
	}
	if privateWarning == "" {
		t.Errorf("warnings = %v; want the untrusted-staging fallback reason", res.Warnings)
	}
	// The source is left in place; nothing was staged or moved.
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source %s gone after fallback: %v", src, err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the processed copy", got)
	}
}
