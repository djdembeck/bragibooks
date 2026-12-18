package audio

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeFailedGroupEngine writes an executable that speaks the structured job
// protocol up to the point the engine gives up: it signs up for the protocol,
// stages the output under the final artifact's own directory (named with its
// own pid, like the real engine), then reports the configured status and
// diagnosis and exits with the configured code. It never publishes an
// artifact, which is the shape of a Tagging-stage refusal. status, exitCode,
// killReport, and holdPipes let a test model an unconfirmed outcome too.
func writeFailedGroupEngine(t *testing.T, dir, diagnosis, status string, exitCode int, killReport, holdPipes bool) string {
	t.Helper()
	p := filepath.Join(dir, "failed-group-engine")
	stop := "sys.exit(" + strconv.Itoa(exitCode) + ")"
	if killReport {
		stop = "sys.stdout.flush()\nimport signal\nos.kill(os.getpid(), signal.SIGKILL)"
	}
	hold := ""
	if holdPipes {
		// A descendant that inherits both streams outlives the engine's own
		// exit, so Bragi's bounded drain times out and force-kills the tree.
		hold = "\nimport subprocess\nsubprocess.Popen([sys.executable, \"-c\", \"import time; time.sleep(30)\"])\n"
	}
	script := `#!/usr/bin/env python3
import json, os, sys

if "--version" in sys.argv:
    print("m4b-merge 2.3.2")
    sys.exit(0)
if "--capabilities" in sys.argv:
    print(json.dumps({"schema_version": 2, "resolver_version": "4",
        "default_path_format": "{author}/{title}",
        "path_tokens": [{"name": "metadata_id", "value": "m", "example": "M"},
            {"name": "book_id", "value": "b", "example": "B"},
            {"name": "authors", "value": "a", "example": "A"},
            {"name": "narrators", "value": "n", "example": "N"},
            {"name": "asin", "value": "s", "example": "B08XYZ1234"},
            {"name": "release_id", "value": "r", "example": "rel123abc456"},
            {"name": "title", "value": "t", "example": "T"}],
        "field_policies": {"values": ["write", "preserve", "clear"],
            "scalar_fields": ["title", "subtitle", "authors", "narrators",
                "series", "description", "genres", "year", "publisher", "language", "isbn"]},
        "cover_policies": {"constraint": "str", "variants": ["write_url", "preserve", "clear"]},
        "chapter_policies": {"constraint": "str", "variants": ["write", "preserve", "clear"]},
        "extra_atom_policies": {"constraint": "str", "variants": ["preserve", "clear"]}}))
    sys.exit(0)
job = None
for i, a in enumerate(sys.argv):
    if a == "--job" and i + 1 < len(sys.argv):
        job = sys.argv[i + 1]
with open(job) as f:
    jf = json.load(f)
book_dir = os.path.join(jf["output_root"], "Michael Dalton")
os.makedirs(book_dir, exist_ok=True)
staging = os.path.join(book_dir, ".m4b-merge-staging-%d-%d-0.m4b" % (os.getpid(), 1796424727896641087))
with open(staging, "wb") as f:
    f.write(b"staged output")
` + hold + `print(json.dumps({
    "schema_version": 2,
    "resolver_version": "4",
    "status": ` + pyQuote(status) + `,
    "pid": os.getpid(),
    "error": None,
    "groups": [{
        "group": "main",
        "outcome": "failed",
        "artifacts": [],
        "files_moved": False,
        "error": ` + pyQuote(diagnosis) + `
    }]
}))
` + stop + `
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write failed-group engine: %v", err)
	}
	return p
}

// pyQuote renders s as a Python string literal.
func pyQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

// TestRunJobFailedGroupCleansOnlyItsOwnStaging pins issue #611: a group the
// engine refuses (the reported Tagging-stage subtitle refusal) must not leave
// its staging sibling in the book directory. Every retry stages under a fresh
// <pid>-<nanos> name, so the success-only cleanup leaked one full-size file
// per attempt. The removed file is THIS run's own (pid-scoped, absent from
// the pre-run baseline): a previous failed attempt's staging stays untouched.
// The engine's diagnosed group error must also reach the returned error, which
// the worker stores as books.status_message and jobs.error.
func TestRunJobFailedGroupCleansOnlyItsOwnStaging(t *testing.T) {
	const diagnosis = "Tagging error: cannot preserve 'subtitle' for book.m4b: the preserved component cannot be established from the existing \u00a9nam/\u00a9alb atoms; refusing to mutate. Use an explicit write with the known value."
	bin := writeFailedGroupEngine(t, t.TempDir(), diagnosis, "failed", 1, false, false)
	proc := NewProcessor(bin, t.TempDir(), "", 1, "{author}/{title}", "info", "")
	root := t.TempDir()

	previous := filepath.Join(root, stagingSiblingPrefix+"4242-1-0.m4b")
	if err := os.WriteFile(previous, []byte("previous attempt"), 0o600); err != nil {
		t.Fatal(err)
	}

	jf := jobFileForRunTest()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "failed-group", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	})
	if err == nil {
		t.Fatal("RunJob = nil error; want the group failure")
	}
	if res == nil {
		t.Fatal("RunJob returned a nil result; want the failure outcome")
	}
	if res.Status != "failed" {
		t.Errorf("status = %q; want failed", res.Status)
	}

	var staging []string
	if walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), stagingSiblingPrefix) {
			staging = append(staging, path)
		}
		return nil
	}); walkErr != nil {
		t.Fatalf("walk output root: %v", walkErr)
	}
	if len(staging) != 1 || staging[0] != previous {
		t.Fatalf("staging siblings after the failed run = %v; want only the previous attempt's %q", staging, previous)
	}
	if _, statErr := os.Stat(previous); statErr != nil {
		t.Fatalf("a previous failed attempt's staging was removed: %v", statErr)
	}
	if !strings.Contains(err.Error(), diagnosis) {
		t.Fatalf("error = %q; want the engine's diagnosed group error (%q)", err, diagnosis)
	}
	if res.StagingPreserved != "" {
		t.Errorf("StagingPreserved = %q; want empty after this run's staging was removed", res.StagingPreserved)
	}
}

// TestRunJobUnconfirmedOutcomePreservesStaging pins the confirmation gate: a
// non-succeeded document alone does not authorize staging deletion.
// parseMachineResult only unmarshals JSON, so a missing or unknown status is
// not a failure report; a zero exit contradicts a failure document; and a
// process killed while reporting has no confirmed outcome. Each case must
// leave the run's own staging in place and name the preserved root.
func TestRunJobUnconfirmedOutcomePreservesStaging(t *testing.T) {
	const diagnosis = "Tagging error: cannot preserve 'subtitle'; refusing to mutate."
	cases := []struct {
		name       string
		status     string
		exitCode   int
		killReport bool
	}{
		{name: "unknown-status", status: "exploded", exitCode: 1},
		{name: "missing-status", exitCode: 1},
		{name: "failure-with-zero-exit", status: "failed", exitCode: 0},
		{name: "signal-translated-exit", status: "failed", exitCode: 137},
		{name: "killed-while-reporting", status: "failed", killReport: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeFailedGroupEngine(t, t.TempDir(), diagnosis, tc.status, tc.exitCode, tc.killReport, false)
			proc := NewProcessor(bin, t.TempDir(), "", 1, "{author}/{title}", "info", "")
			root := t.TempDir()
			// RunJob reports the symlink-resolved root (macOS /var ->
			// /private/var), so compare against that form.
			canonicalRoot, symErr := filepath.EvalSymlinks(root)
			if symErr != nil {
				t.Fatalf("resolve output root: %v", symErr)
			}
			jf := jobFileForRunTest()
			jf.OutputRoot = root
			res, err := proc.RunJob(context.Background(), "unconfirmed-"+tc.name, jf, JobRunOptions{
				OutputRoot: root,
				Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
			})
			if err == nil {
				t.Fatal("RunJob = nil error; want the non-success outcome")
			}
			if res == nil {
				t.Fatal("RunJob returned a nil result")
			}
			if res.StagingPreserved != canonicalRoot {
				t.Errorf("StagingPreserved = %q; want %q (an unconfirmed outcome must preserve staging)", res.StagingPreserved, canonicalRoot)
			}
			if !strings.Contains(err.Error(), "recoverable staging preserved under "+canonicalRoot) {
				t.Errorf("error = %q; want the preserved root named", err)
			}
			var staging []string
			if walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if !d.IsDir() && strings.HasPrefix(d.Name(), stagingSiblingPrefix) {
					staging = append(staging, path)
				}
				return nil
			}); walkErr != nil {
				t.Fatalf("walk output root: %v", walkErr)
			}
			if len(staging) != 1 {
				t.Fatalf("staging siblings = %v; want the unconfirmed run's own sibling preserved", staging)
			}
			if !strings.Contains(err.Error(), diagnosis) {
				t.Errorf("error = %q; want the engine's diagnosed group error", err)
			}
		})
	}
}

// TestRunJobCancelledFailurePreservesStaging pins cancellation as an
// unconfirmed outcome even when the launched process reports a plain engine
// failure: cmd.Cancel kills the process tree, and a wrapper can translate
// that kill into a positive status that describes the wrapper, not the engine.
func TestRunJobCancelledFailurePreservesStaging(t *testing.T) {
	root := t.TempDir()
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve output root: %v", err)
	}
	outputRoot, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		t.Fatalf("open output root: %v", err)
	}
	defer outputRoot.Close()

	res, runErr := (&Processor{}).finishJobRun(
		&JobRunResult{ExitCode: 1},
		machineResult{
			SchemaVersion:   JobSchemaVersion,
			ResolverVersion: PinnedEngineResolverVersion,
			Status:          "failed",
			Groups:          []mGroup{{Group: "main", Outcome: "failed"}},
		},
		JobRunOptions{Identity: EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion}},
		canonicalRoot, outputRoot, 4242, true, map[string]bool{}, true, "", nil, "", true, false,
	)
	if runErr == nil {
		t.Fatal("finishJobRun = nil error; want the failure outcome")
	}
	if res.StagingPreserved != canonicalRoot {
		t.Errorf("StagingPreserved = %q; want %q (a cancelled run must preserve staging)", res.StagingPreserved, canonicalRoot)
	}
	if !strings.Contains(runErr.Error(), "recoverable staging preserved under "+canonicalRoot) {
		t.Errorf("error = %q; want the preserved root named", runErr)
	}
}

// TestRunJobDrainTimeoutFailurePreservesStaging pins the bounded-drain kill as
// an interrupted outcome: the launched process can exit with a plain failure
// code while a descendant still holds the pipes, forcing Bragi's drain bound
// to kill the tree. The engine's own exit was never observed there, so the
// exit code cannot confirm a failure.
func TestRunJobDrainTimeoutFailurePreservesStaging(t *testing.T) {
	const diagnosis = "Tagging error: cannot preserve 'subtitle'; refusing to mutate."
	bin := writeFailedGroupEngine(t, t.TempDir(), diagnosis, "failed", 1, false, true)
	proc := NewProcessor(bin, t.TempDir(), "", 1, "{author}/{title}", "info", "")
	root := t.TempDir()
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve output root: %v", err)
	}

	start := time.Now()
	jf := jobFileForRunTest()
	jf.OutputRoot = root
	res, runErr := proc.RunJob(context.Background(), "draintimeout", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	})
	if runErr == nil {
		t.Fatal("RunJob = nil error; want the failure")
	}
	if elapsed := time.Since(start); elapsed < drainTimeout {
		t.Fatalf("run finished in %v; want the bounded drain to time out (drainTimeout %v)", elapsed, drainTimeout)
	}
	if res == nil {
		t.Fatal("RunJob returned a nil result")
	}
	if res.StagingPreserved != canonicalRoot {
		t.Errorf("StagingPreserved = %q; want %q (a drain-timeout kill must preserve staging)", res.StagingPreserved, canonicalRoot)
	}
	if !strings.Contains(runErr.Error(), "recoverable staging preserved under "+canonicalRoot) {
		t.Errorf("error = %q; want the preserved root named", runErr)
	}
	var staging []string
	if walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), stagingSiblingPrefix) {
			staging = append(staging, path)
		}
		return nil
	}); walkErr != nil {
		t.Fatalf("walk output root: %v", walkErr)
	}
	if len(staging) != 1 {
		t.Fatalf("staging siblings = %v; want the interrupted run's own sibling preserved", staging)
	}
}
