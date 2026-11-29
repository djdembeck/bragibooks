package audio

import (
	"context"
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
	bin := writeJobProtocolBinary(t, dir, "2")
	proc := NewProcessor(bin, "", "", 1, "{author}/{title}", "info", mode)
	return proc, bin
}

// runFileModeJob runs a job whose input is a single real source file with
// the given extension and bytes under the processor's mode. Returns the
// result and the source path.
func runFileModeJob(t *testing.T, proc *Processor, srcName, srcBytes string) (*JobRunResult, string) {
	t.Helper()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, srcName)
	if err := os.WriteFile(src, []byte(srcBytes), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: 1, ResolverVersion: "2"},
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
				OutputRoot: root,
				Identity:   EngineIdentity{SchemaVersion: 1, ResolverVersion: "2"},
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
		Identity:   EngineIdentity{SchemaVersion: 1, ResolverVersion: "2"},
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
		Identity:   EngineIdentity{SchemaVersion: 1, ResolverVersion: "2"},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the engine's bytes", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "no longer exists") {
		t.Errorf("warnings = %v, want one naming the missing source", res.Warnings)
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
