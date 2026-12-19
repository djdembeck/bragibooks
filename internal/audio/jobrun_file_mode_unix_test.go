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

// runFileModeJobWithModeParent runs a single-input move job whose output
// parent directory is created with the exact given mode (chmod'd so the
// result is independent of the process umask), and with the given per-run
// file-mode hooks. This models a valid group-writable output layout (umask
// 0002 + Rust create_dir_all) and lets a test inject a deterministic late
// failure.
func runFileModeJobWithModeParent(t *testing.T, proc *Processor, srcName, srcBytes string, outMode os.FileMode, hooks fileModeHooks) (*JobRunResult, string) {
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
	outParent := filepath.Join(root, "Author")
	if err := os.Mkdir(outParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outParent, outMode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outParent, 0o755) })
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-gw", jf, JobRunOptions{
		OutputRoot:    root,
		Identity:      EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots:   []string{srcDir},
		fileModeHooks: hooks,
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	return res, src
}

// TestFileModeMoveLinkDeniedFallsBackToCopyRecovery: the filesystem refuses
// the recovery hard link (link(2) EPERM — unsupported filesystem /
// protected_hardlinks). The move must still be applied via a descriptor-bound
// recovery copy, so the output carries the source's bytes (NOT the engine's
// processed copy, which is what a plain fallback would keep). A cross-device
// (EXDEV) refusal, by contrast, is NOT a copy candidate and falls back to
// the processed copy.
func TestFileModeMoveLinkDeniedFallsBackToCopyRecovery(t *testing.T) {
	// EPERM: link unsupported -> descriptor-bound copy, move applied.
	t.Run("link_unsupported_copies", func(t *testing.T) {
		proc, _ := newFileModeProcessor(t, "move")
		res, src := runFileModeJobWithModeParent(t, proc, "a.m4a", "source-bytes", 0o700, fileModeHooks{
			moveRecoveryLink: func(*os.File, *os.File, string) error { return unix.EPERM },
		})
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("source %s still exists after move (err %v)", src, err)
		}
		if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
			t.Errorf("output bytes = %q, want the source's bytes (the move applied via the recovery copy)", got)
		}
		if !appliedNote(res.Warnings) {
			t.Errorf("warnings = %v; want the move to be applied, not a copy fallback", res.Warnings)
		}
	})
	// EXDEV: link refused for an unrelated reason -> NOT a copy candidate,
	// the processed copy is kept and the source is left in place.
	t.Run("cross_device_falls_back", func(t *testing.T) {
		proc, _ := newFileModeProcessor(t, "move")
		res, src := runFileModeJobWithModeParent(t, proc, "a.m4a", "source-bytes", 0o700, fileModeHooks{
			moveRecoveryLink: func(*os.File, *os.File, string) error { return unix.EXDEV },
		})
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("source %s missing after a non-copy fallback (err %v); want it left in place", src, err)
		}
		if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
			t.Errorf("output bytes = %q, want the engine's processed copy", got)
		}
		if appliedNote(res.Warnings) {
			t.Errorf("warnings = %v; want a copy fallback, not an applied move", res.Warnings)
		}
	})
}

// TestFileModeMoveGroupWritableOutputCleanupWarning: a group-writable output
// directory (valid under umask 0002) makes the empty recovery directory
// removal refuse. With all verified media restored, that refusal is a
// cleanup-only condition — it must surface as a warning, NOT a job error.
func TestFileModeMoveGroupWritableOutputCleanupWarning(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "move")
	res, src := runFileModeJobWithModeParent(t, proc, "a.m4a", "source-bytes", 0o775, fileModeHooks{
		recoveryDirRemove: func(*os.File, string) error { return unix.EACCES },
	})

	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source %s still exists after move (err %v)", src, err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "source-bytes" {
		t.Fatalf("output bytes = %q, want the source's bytes", got)
	}
	var cleanupWarning string
	for _, w := range res.Warnings {
		if strings.Contains(w, "empty recovery directory remains") {
			cleanupWarning = w
		}
	}
	if cleanupWarning == "" {
		t.Errorf("warnings = %v; want the empty-recovery-directory cleanup warning", res.Warnings)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "recovery files remain") {
			t.Errorf("warnings = %v; an empty-directory refusal must not be reported as retained files", res.Warnings)
		}
	}
}

// TestFileModeMoveOccupiedSourcePathRetainsRecovery: after the move installs
// the source at the output, the source path is occupied by a different file
// and the output is removed, so the job must roll the move back. The rollback
// cannot restore the secured moved-source recovery to the occupied path, so
// it retains it, restores the processed output to the destination, and FAILS
// the job (a genuine failure the group-writable condition must not mask). The
// retained recovery file must be named and intact.
func TestFileModeMoveOccupiedSourcePathRetainsRecovery(t *testing.T) {
	t.Setenv("BRAGI_TEST_WRITE_CHAPTERS", "1")
	proc, _ := newFileModeProcessor(t, "move")
	srcDir := t.TempDir()
	if err := os.Chmod(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatal(err)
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
	res, err := proc.RunJob(context.Background(), "filemode-occupied-source", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
		fileModeHooks: fileModeHooks{
			sidecarCleanupRemove: func(*sidecarBackup) error { return unix.EACCES },
			// Occupy the source path with a DIFFERENT file just after the
			// move installs the source at the output. The rollback then
			// cannot rename the staged source (which IS the original
			// source's inode) back to the occupied path, so it retains it —
			// a genuine failure the group-writable condition must not mask.
			movePostInstall: func(tx *fileModeTransaction) {
				_ = os.Remove(src)
				if err := os.WriteFile(src, []byte("replacement after install"), 0o644); err != nil {
					t.Errorf("write replacement source: %v", err)
				}
			},
			// Remove the just-installed output so the post-apply final
			// verification fails and the job must roll the move back.
			afterFileModeApply: func(path string) {
				_ = os.Remove(path)
			},
		},
	})
	if err == nil {
		t.Fatalf("RunJob succeeded; want the genuine rollback failure (warnings = %v)", res.Warnings)
	}
	var cleanupWarning string
	for _, warning := range res.Warnings {
		if strings.Contains(warning, "empty sidecar recovery directory remains") {
			cleanupWarning = warning
		}
	}
	if cleanupWarning == "" || !strings.Contains(err.Error(), cleanupWarning) {
		t.Errorf("warnings = %v; error = %v; want the cleanup notice in failed job details", res.Warnings, err)
	}
	if res.PrimaryOutput != "" || res.StagingPreserved != root {
		t.Errorf("result = %+v; want no published output and preserved staging", res)
	}
	const retainedMarker = "moved source recovery remains at "
	if !strings.Contains(err.Error(), retainedMarker) {
		t.Fatalf("error %q does not name the retained moved-source recovery", err)
	}
	if strings.Contains(err.Error(), "empty recovery directory remains") {
		t.Errorf("error %q reports the empty-directory cleanup, which must not mask the retained file", err)
	}
	// The retained moved-source recovery must be the ORIGINAL source's bytes
	// (a hard link carries the source's own inode, so the bytes are intact).
	// The message is "<marker><path> (reason)", so cut at the reason paren.
	start := strings.Index(err.Error(), retainedMarker)
	recoveryPath, _, _ := strings.Cut(err.Error()[start+len(retainedMarker):], " (")
	if got := string(readBytes(t, strings.TrimSpace(recoveryPath))); got != "source-bytes" {
		t.Errorf("retained moved-source recovery = %q; want the original source's bytes", got)
	}
	// The processed output must be restored at the destination.
	if got := string(readBytes(t, filepath.Join(outParent, "Title.m4b"))); got != "book" {
		t.Errorf("restored output = %q; want the processed engine bytes", got)
	}
	// The source path is occupied by the replacement, not the original.
	if got := string(readBytes(t, src)); got != "replacement after install" {
		t.Errorf("source path = %q; want the replacement left in place", got)
	}
}

func appliedNote(warnings []string) bool {
	for _, w := range warnings {
		if strings.Contains(w, "applied") {
			return true
		}
	}
	return false
}
