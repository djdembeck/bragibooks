package audio

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// drainTimeout bounds the post-exit wait for the stdout and stderr
// readers: a background descendant that inherits a pipe's write side can
// hold it open long after the direct child exits, and an unbounded drain
// would stall the job worker on the inherited descriptor. After the bound,
// the process group is killed (the inherited-fd holder dies with it) AND
// the read ends are closed, so each reader's copy errors out even when the
// holder escaped the group (a descendant that started its own session):
// each reader is stoppable on its own, so the drain can never outlive the
// bound.
const drainTimeout = 2 * time.Second

// onceClose wraps f.Close so a pair of callers (a reader's deferred close
// and a drain-timeout close) can both call it without double-closing the
// fd: the second call is a no-op, not an EBADF.
func onceClose(f *os.File) func() {
	var once sync.Once
	return func() { once.Do(func() { _ = f.Close() }) }
}

// newEngineCommand builds the m4b-merge child for a structured job file.
// preview selects --job-preview (non-mutating) vs. execution. ctx must come
// from the run's request context: cmd.Cancel (the process-group kill) is
// only legal on a CommandContext child. numCPUs is the configured engine CPU
// limit, forwarded as a standalone flag (the engine's Job struct is
// deny_unknown_fields, so it has no in-file field); 0 is not forwarded, in
// which case the engine applies its own available-parallelism default.
func newEngineCommand(ctx context.Context, binary, jobFile, logLevel string, numCPUs int, preview bool) *exec.Cmd {
	verb := "--machine"
	if preview {
		verb = "--job-preview"
	}
	args := []string{"--job", jobFile, verb, "--log-level", logLevel}
	if numCPUs > 0 {
		args = append(args, "--num-cpus", strconv.Itoa(numCPUs))
	}
	return exec.CommandContext(ctx, binary, args...)
}

// RunJob executes the engine's structured job protocol and consumes its
// single machine result.
//
//	m4b-merge --job <job-owned file> --machine
//
// stdout carries exactly one machine document; stderr carries the engine's
// log/progress stream (routed to OnOutput). The engine OWNS publication: it
// writes each artifact directly to its final location under the job's
// OutputRoot via a staging sibling in the FINAL file's own directory, then an
// atomic no-replace link. Because the staging sibling and the final file are
// in the same directory, publication is same-device by construction and the
// engine's atomic link is the no-clobber guarantee — a collision (the name
// appeared after the engine checked) refuses with exit 1 and leaves the
// existing file untouched. Bragi therefore never relocates, copies, or
// guesses: it validates the machine result and cleans up.
//
// Bragi's responsibilities, in order:
//  1. Write the job file to a job-owned temp name inside OutputRoot (the
//     engine's claim root), so the job's own tree holds it; delete it after.
//  2. Run the engine; capture stdout (machine doc) and stderr (progress).
//  3. Verify the result's schema/resolver identity matches the job's captured
//     identity. A mismatch means the engine changed under the job: refuse,
//     preserve the staging tree, and surface a re-preview/requeue message.
//  4. On "succeeded": validate every artifact through an opened OutputRoot
//     handle, then remove this run's staging siblings through that handle.
//     Non-copy finalization uses the validated relative artifact path and
//     checks the source identity captured before the engine started. A
//     symlink is published only when its authorized target path cannot be
//     changed by less-trusted writers.
//  5. On a CONFIRMED failure (status "failed"/"partial_failure", a plain
//     nonzero engine exit, a pid that provably belongs to this run, and no
//     interruption), remove this run's staging siblings with the same
//     pid/baseline scoping as success: the failed group published nothing and
//     its sources stay in place, so the staged copy is dead bytes no retry
//     reuses. On an unconfirmed outcome (unknown or missing status,
//     contradictory or signal-translated exit, unverified engine pid, changed
//     engine identity, cancellation or a drain-timeout kill) or a run killed
//     before it reported a result, PRESERVE the staging tree and surface the
//     diagnosed errors.
//
// Cancellation is the caller's job (the context kills the process tree); a run
// killed before it reports a machine document returns without touching the
// staging the engine left mid-write.
type JobRunResult struct {
	// Status is the engine's top-level status: "succeeded",
	// "partial_failure", or "failed".
	Status string
	// OutputFiles are the final validated artifact paths. Non-copy modes omit
	// the release chapter sidecar when they replace the audio bytes.
	OutputFiles []string
	// PrimaryOutput is the audio artifact's final path ("" if none), for the
	// book's output_file column.
	PrimaryOutput string
	// PrimaryOutputInfo is the stat identity of the primary output entry as
	// validated during finalization (the entry RunJob verified through the
	// opened output-root handle). The worker records the publication evidence
	// from this identity instead of a fresh os.Lstat of the path, so a
	// concurrent same-path replacement after finalization is not recorded as
	// this job's own output (D3). Nil when the run did not reach a validated
	// publication.
	PrimaryOutputInfo os.FileInfo
	// PrimaryOutputIdentity is the NATIVE identity of the primary output
	// entry, captured through the same anchored rooted walk that validates
	// it (fileIdentityFromRoot). The worker's publication evidence uses this
	// instead of a stat-derived FileID: on Windows the basic stat
	// (Win32FileAttributeData) carries no FileIndexHigh/Low, so a
	// stat-derived FileID would be EMPTY and a same-size same-time
	// replacement could be mistaken for the job's output during
	// rollback/restart recovery (F-39). It is also set in symlink mode,
	// where the published entry is a symlink the regular-file-only stat
	// check would otherwise leave the evidence without an identity (F-45).
	// Zero-value with OK=false when the run did not reach a validated
	// publication or the platform does not expose the identity.
	PrimaryOutputIdentity   FileIdentity
	PrimaryOutputIdentityOK bool
	// MovedSourcePath is set when move mode consumed its input.
	MovedSourcePath string
	// MovedSourceRoot and MovedSourceRelative identify the canonical output
	// root and entry that were verified during move finalization.
	MovedSourceRoot       string
	MovedSourceRelative   string
	MovedSourceIdentity   FileIdentity
	MovedSourceIdentityOK bool
	// GroupErrors carries the engine's diagnosed per-group error(s).
	GroupErrors []string
	// MachineJSON is the raw stdout document, persisted to the job log.
	MachineJSON string
	// Stderr is the stripped progress stream (the job log body).
	Stderr string
	// StagingPreserved is the OutputRoot when a non-success left recoverable
	// staging behind because cleanup could not run or the outcome could not be
	// verified ("" on a clean success, or after a reported failure whose
	// staging Bragi removed).
	StagingPreserved string
	// ExitCode is the engine's process exit code (0 success, nonzero failure).
	ExitCode int
	// Warnings carries non-fatal notices from the run (e.g. a file-mode
	// fallback from move/hardlink/symlink to copy). The worker appends
	// these to the job's output log so the operator sees them in the
	// job detail.
	Warnings []string
	// RestoredProcessingStamps reports that the file mode was expected to
	// replace the engine output with the captured source bytes, but
	// applyFileMode fell back to keeping the processed copy, so the
	// engine-written stamps (requested in the job file, never suppressed)
	// are still in the published bytes and the job record must claim them.
	RestoredProcessingStamps bool
}

// JobRunOptions carries per-run inputs. OutputRoot is the engine's claim root
// AND the final destination: the engine publishes under it. Identity is the
// schema/resolver pair the job was captured under; the result must report it.
// OnOutput, when set, receives stripped engine stderr lines as they arrive.
type JobRunOptions struct {
	OutputRoot  string
	Identity    EngineIdentity
	SourceRoots []string
	OnOutput    func(line string)
	// Upgrade marks an upgrade job publishing into its FROZEN output root:
	// the run must not recreate that root when it is absent at execution
	// start (D30). Ordinary jobs keep the existing create-on-demand
	// behavior.
	Upgrade bool
	// InputBindings are the reviewed input identities the engine must read:
	// the engine opens its inputs by pathname, so the identities are verified
	// AT THE POINT OF OPENING (immediately before the engine child is
	// launched), not only in the worker's preflight check. A mismatch refuses
	// the run before the engine can read a file that changed after review
	// (finding 4849278899). Empty for jobs without a reviewed identity.
	InputBindings []InputBinding
	fileModeHooks fileModeHooks
}

func completedDirectory(jf JobFile) string {
	if jf.CompletedDir == nil {
		return ""
	}
	return strings.TrimSpace(*jf.CompletedDir)
}

func (p *Processor) RunJob(ctx context.Context, jobID string, jf JobFile, opts JobRunOptions) (*JobRunResult, error) {
	binary, _, _, _, logLevel, numCPUs, fileMode := p.snapshot()

	if opts.OutputRoot == "" {
		return nil, errors.New("RunJob: output root is empty")
	}
	// Fail-closed gates on the EXACT executable this run will launch, BEFORE
	// the mutating command starts: the startup gate covers first boot; these
	// catch a binary that was swapped, removed, re-pointed, or re-built after
	// startup. The same snapshot call that produced `binary` above is used
	// throughout, so a single job observes one consistent executable,
	// destination, and format (AGENTS: one settings snapshot per run).
	//
	// 1. Version floor: the binary is at least the minimum protocol build.
	if _, err := p.CheckVersionFor(ctx, binary); err != nil {
		return nil, fmt.Errorf("pre-launch engine gate: %w", err)
	}
	// 2. Captured schema/resolver identity: the job was captured under a
	// specific naming-identity pair, and the binary about to run it must
	// REPORT that exact pair. A changed resolver (engine re-pointed to a new
	// build between capture and run) must be refused before media/source
	// mutation, not only after the engine has already published: the
	// post-result identity check below stays as the defense against the
	// engine lying in its result document.
	launchCaps, err := p.ProbeCapabilitiesFor(ctx, binary)
	if err != nil {
		return nil, fmt.Errorf("pre-launch engine gate: probe capabilities: %w", err)
	}
	if launchCaps.SchemaVersion != opts.Identity.SchemaVersion || launchCaps.ResolverVersion != opts.Identity.ResolverVersion {
		return nil, fmt.Errorf("pre-launch engine gate: engine reports schema %d / resolver %s, job was captured under schema %d / resolver %s; re-preview and requeue the book under the current engine",
			launchCaps.SchemaVersion, launchCaps.ResolverVersion, opts.Identity.SchemaVersion, opts.Identity.ResolverVersion)
	}
	if _, err := p.validateCapabilities(launchCaps); err != nil {
		// The identity check above is only the schema/resolver pair; the
		// FULL capability contract (every path token, scalar field, and
		// cover/chapter policy variant Bragi emits) is re-asserted against
		// THIS binary before it runs. A binary swapped in after startup
		// that keeps its identity but drops a required token or policy
		// variant would otherwise pass the gate and only fail at run time,
		// with the job already mutating media.
		return nil, fmt.Errorf("pre-launch engine gate: %w", err)
	}

	absRoot, err := filepath.Abs(opts.OutputRoot)
	if err != nil {
		return nil, fmt.Errorf("abs output root: %w", err)
	}
	if opts.Upgrade {
		// An upgrade job publishes into its FROZEN output root (D30): the
		// root was verified to exist at execution start, and a job whose
		// root is removed between that check and this run must NOT have the
		// folder recreated — the engine would publish into a folder the
		// operator no longer has. Fail before the engine starts instead.
		if info, statErr := os.Stat(absRoot); statErr != nil || !info.IsDir() {
			return nil, fmt.Errorf("frozen output root %s no longer exists; re-preview and requeue the book", absRoot)
		}
	} else if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create output root %s: %w", absRoot, err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve output root: %w", err)
	}
	outputRoot, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return nil, fmt.Errorf("open output root: %w", err)
	}
	defer outputRoot.Close()
	rootInfo, err := outputRoot.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("stat output root: %w", err)
	}
	pathInfo, err := os.Stat(canonicalRoot)
	if err != nil || !os.SameFile(rootInfo, pathInfo) {
		if err != nil {
			return nil, fmt.Errorf("output root changed while opening: %w", err)
		}
		return nil, errors.New("output root changed while opening")
	}

	// Capture the file-mode source BEFORE the job file is serialized: the
	// stamp decision below depends on whether the source was captured, and
	// the engine's own staging baseline must pre-date the capture's reads.
	//
	// Baseline of staging that pre-dates THIS run (any pid): the engine
	// names its staging siblings with its own process pid, which the OS
	// recycles, so cleanup must not treat a recycled pid's name as this
	// run's residue (see removeStagingSiblings).
	preExisting, preExistingComplete := existingStagingSiblingsAt(outputRoot)

	var source *fileModeSource
	var sourceWarning string
	if fileMode != "" && fileMode != "copy" {
		switch {
		case len(jf.Inputs) != 1:
			sourceWarning = fmt.Sprintf("applies only to a single .m4a/.m4b input; this run has %d inputs", len(jf.Inputs))
		case !NativeCopySingleInput(jf.Inputs):
			sourceWarning = fmt.Sprintf("input %s is not a native .m4a/.m4b (it transcodes)", jf.Inputs[0])
		default:
			source, sourceWarning = captureFileModeSource(jf.Inputs, opts.SourceRoots, completedDirectory(jf))
		}
	}
	if source != nil {
		defer source.close()
	}

	// Request the provenance stamps for this execution's engine output. They
	// are ALWAYS sent in the serialized job file: whether they survive in the
	// published bytes depends on what the file mode does AFTER the run, and
	// that is only known at finalization:
	//   - when the mode actually replaces the engine output with the captured
	//     source bytes (move/hardlink/symlink on a single native-copy input),
	//     the engine-written stamps are replaced along with the bytes, so the
	//     published output carries no stamp — this is the C10 invariant
	//     (stamps suppressed ONLY when the mode actually replaces the engine
	//     output), achieved by the replacement itself;
	//   - every other outcome keeps the engine output (copy mode, a non-native
	//     request, a source capture failure, or an applyFileMode fallback), so
	//     the requested stamps remain in the published bytes.
	// Pre-emptively suppressing the stamps when the source was captured was a
	// bug: source capture does not guarantee the replacement succeeds, so an
	// applyFileMode fallback would keep a processed output with no stamps, and
	// re-applying them to the local job file after the run cannot change the
	// already-serialized job file or the published output. Passing false here
	// tells withProcessingStamps not to pre-emptively suppress.
	jf = withProcessingStamps(jf, launchCaps, fileMode, false)
	data, err := JobFileJSON(jf)
	if err != nil {
		return nil, fmt.Errorf("serialize job: %w", err)
	}

	// Job-owned manifest in a job-scoped 0700 directory under the
	// system temp root, OUT of the shared writable claim root: a
	// principal with write (rename) rights on the claim root could
	// replace the directory the engine later opens by pathname — 0700
	// protects the directory's contents, not the directory entry itself.
	// The system temp root is not writable by the output root's
	// principals, so the entry sits behind a directory they cannot
	// rename. The directory is removed in a defer on every path.
	jobDir := filepath.Join(os.TempDir(), "bragi-job-"+jobID)
	if err := os.Mkdir(jobDir, 0o700); err != nil {
		if os.IsExist(err) {
			// Residue from a crashed run: the directory is named by
			// jobID, so removing and recreating cannot touch a live
			// run's manifest. os.Remove fails on a non-empty directory,
			// keeping the check fail-closed.
			if rerr := os.Remove(jobDir); rerr != nil {
				return nil, fmt.Errorf("create job dir %s: %w", jobDir, rerr)
			}
			if err = os.Mkdir(jobDir, 0o700); err != nil {
				return nil, fmt.Errorf("create job dir %s: %w", jobDir, err)
			}
		} else {
			return nil, fmt.Errorf("create job dir %s: %w", jobDir, err)
		}
	}
	defer os.Remove(jobDir)

	// O_EXCL on the create is the symlink guard: a pre-existing path at
	// this name (regular file OR symlink) makes the open fail instead of
	// letting a write follow the link to a target outside the job dir --
	// 0o600 only protects a file Bragi itself created.
	jobFile := filepath.Join(jobDir, ".bragi-job-"+jobID+".json")
	jobFileHandle, err := os.OpenFile(jobFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("write job file: %w", err)
	}
	if _, werr := jobFileHandle.Write(data); werr != nil {
		jobFileHandle.Close()
		os.Remove(jobFile)
		return nil, fmt.Errorf("write job file: %w", werr)
	}
	created, statErr := jobFileHandle.Stat()
	if cerr := jobFileHandle.Close(); cerr != nil {
		os.Remove(jobFile)
		return nil, fmt.Errorf("write job file: %w", cerr)
	}
	defer os.Remove(jobFile)

	// Same-uid re-check against the entry Bragi just created: the 0700
	// directory excludes other principals, and this closes the residual
	// same-user window between close and the engine's open of --job.
	if statErr == nil {
		launched, lerr := os.Stat(jobFile)
		if lerr != nil {
			return nil, fmt.Errorf("job file vanished before launch: %s", jobFile)
		}
		if launched.Size() != created.Size() || !launched.ModTime().Equal(created.ModTime()) {
			return nil, fmt.Errorf("job file %q was modified between write and launch", jobFile)
		}
	}

	// The engine opens its inputs by pathname. The reviewed input identities
	// (opts.InputBindings) are verified HERE — at the point of the engine's
	// open, immediately before the child is launched — so the binding is
	// kept THROUGH the engine's read, not just through the worker's preflight
	// check (finding 4849278899). A source file replaced at the same path
	// after review refuses the run before the engine can read it.
	if err := verifyInputIdentities(opts.InputBindings); err != nil {
		return nil, err
	}

	cmd := newEngineCommand(ctx, binary, jobFile, logLevel, numCPUs, false)
	tree, err := newProcessTree(cmd)
	if err != nil {
		return nil, fmt.Errorf("confine process tree: %w", err)
	}
	// Cancel only kills: the child is confined to the tree the moment
	// Start returns (below), so by cancel time the whole tree is already
	// inside it.
	cmd.Cancel = func() error {
		return tree.kill()
	}
	// os/exec enforces WaitDelay as an I/O-completion bound measured from
	// the child's exit: a background descendant holding an inherited
	// stream's write side can push the I/O copy past a too-short bound and
	// cmd.Wait returns "WaitDelay expired before I/O complete" (not an
	// exit outcome). Both streams are Bragi-owned pipes (no exec copier
	// goroutines) and the bounded drain below kills the group up to
	// drainTimeout after the child exits, so the bound must outlive it.
	cmd.WaitDelay = 5*time.Second + drainTimeout

	var stdoutBuf, stderrBuf bytes.Buffer
	// Machine mode: stdout is the result document, stderr is the log/progress
	// stream. This is the inverse of the legacy CLI invocation, where stdout
	// carried human progress.
	//
	// stdout is a pipe drained by a reader goroutine launched AFTER
	// cmd.Start, not a buffer: the reader parses the machine document the
	// moment its first line is available and, if it carries a pid,
	// verifies that pid against the direct child's LIVE /proc ppid chain
	// (unix) and stores the verified pid in earlyPID. The verification is
	// BEST-EFFORT and runs as early as the pid is readable — on the first
	// complete document line (ReadString on '\n'), not at document EOF —
	// so it lands while the engine is still observable. This is what lets
	// a wrapped (non-exec) run keep its engine's staging files: with a
	// wrapper the wrapper reaps the engine before the wrapper itself
	// exits, so a verification after cmd.Wait cannot read the engine's
	// /proc entry and falls back to the wrapper's pid — leaving the
	// engine's staging siblings behind. The RESIDUAL RACE IS ACCEPTED:
	// if the wrapper reaps the engine before the reader runs the
	// verification, the /proc chain is already gone and the fallback to
	// the wrapper PID is the correct degraded behavior (a pid that cannot
	// be proven to belong to this run's tree must not authorize cleanup).
	// The post-Wait drain wait is bounded (drainTimeout) precisely to give
	// the reader its one chance to verify before that fallback is
	// committed. earlyPID stays 0 when the document reports no pid or the
	// pid cannot be proven to belong to this run's tree; the post-Wait
	// resolution then falls back to the known child pid.
	//
	// stderr is a pipe too, drained by its own reader into stderrBuf (and
	// the on-output stream, when set): with a Go writer on cmd.Stderr,
	// os/exec would spawn a copier goroutine of its own and cmd.Wait would
	// block on it (bounded only by cmd.WaitDelay), so a background child
	// inheriting both descriptors would make Wait report an I/O-completion
	// failure before the bounded drain below ever ran. Owning the pipe
	// puts stderr's drain under the same bound as stdout's.
	stdoutRead, stdoutWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		// The child never started and the readers are not running; finish
		// releases the tree's job object (windows) so a repeated pipe
		// failure does not leak the handle.
		tree.finish()
		return nil, fmt.Errorf("stdout pipe: %w", pipeErr)
	}
	cmd.Stdout = stdoutWrite
	stderrRead, stderrWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		tree.finish()
		_ = stdoutWrite.Close()
		_ = stdoutRead.Close()
		return nil, fmt.Errorf("stderr pipe: %w", pipeErr)
	}
	cmd.Stderr = stderrWrite
	var stream *lineStreamWriter
	if opts.OnOutput != nil {
		stream = &lineStreamWriter{onLine: opts.OnOutput}
	}
	// onceClose closes a pipe's read end exactly once: the reader's
	// deferred close and the drain-timeout close share it, so a timeout
	// that lands while the reader is still in flight never double-closes
	// the fd (a second Close would only return EBADF, but the fd is then
	// gone from the process's table regardless of which caller asked).
	closeStdoutRead := onceClose(stdoutRead)
	closeStderrRead := onceClose(stderrRead)
	// 0 = the read-time verification found nothing usable (the post-Wait
	// resolution falls back to the known child pid).
	var earlyPID atomic.Int64

	if err := cmd.Start(); err != nil {
		tree.finish()
		// The child never ran and never inherited the write sides; the
		// readers are not started until Start succeeds, so closing both
		// ends releases the pipes.
		_ = stdoutWrite.Close()
		_ = stdoutRead.Close()
		_ = stderrWrite.Close()
		_ = stderrRead.Close()
		return nil, fmt.Errorf("m4b-merge start: %w", err)
	}
	// The direct child's pid, captured ONCE at Start: the stdout reader
	// verifies the document's pid against it, and the post-Wait resolution
	// falls back to it. Capturing it here keeps the readers off the
	// Process field.
	childPID := cmd.Process.Pid
	// Both readers are stoppable: each closes its own read end on return,
	// and the drain-timeout close below forces a return when an inherited
	// write side survives the group kill.
	var drainWG sync.WaitGroup
	drainWG.Add(2)
	go func() {
		defer drainWG.Done()
		defer closeStdoutRead()
		r := bufio.NewReader(stdoutRead)
		// Read the machine document (one line of JSON) as it streams in and
		// verify its pid against the LIVE tree the moment the line is
		// complete. ReadString returns the partial line on EOF, so a
		// document written without a trailing newline is still parsed.
		line, lerr := r.ReadString('\n')
		if doc, perr := parseMachineResult([]byte(strings.TrimSpace(line))); perr == nil && doc.Pid != nil && *doc.Pid > 0 {
			earlyPID.Store(int64(verifyEnginePID(childPID, *doc.Pid)))
		}
		stdoutBuf.WriteString(line)
		if lerr == nil || lerr == io.EOF {
			// Drain anything after the document line (a clean document
			// writes nothing more), then let the pipe close normally.
			if _, derr := io.Copy(&stdoutBuf, r); derr != nil && derr != io.EOF {
				_ = derr
			}
		}
	}()
	go func() {
		defer drainWG.Done()
		defer closeStderrRead()
		sink := io.Writer(&stderrBuf)
		if stream != nil {
			sink = io.MultiWriter(&stderrBuf, stream)
		}
		if _, derr := io.Copy(sink, stderrRead); derr != nil && derr != io.EOF {
			_ = derr
		}
	}()
	// Constrain the child to the tree NOW, before it can spawn
	// descendants that would escape a cancel-time assignment. A failed
	// confinement aborts the run: an unconfined m4b-merge tree must not
	// run.
	if err := tree.start(cmd); err != nil {
		tree.finish()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		// The killed child released its write sides; close ours too and
		// drain the readers before returning.
		_ = stdoutWrite.Close()
		_ = stderrWrite.Close()
		drainWG.Wait()
		return nil, fmt.Errorf("confine process tree: %w", err)
	}
	waitErr := cmd.Wait()
	// Close the write sides so the readers see EOF: a run that exits
	// without writing a document (crash, OOM, kill before output) would
	// otherwise leave a reader blocked in ReadString forever. cmd.Wait has
	// reaped the child, so no further writes from the direct child are
	// possible.
	_ = stdoutWrite.Close()
	_ = stderrWrite.Close()
	// Bounded drain for BOTH readers: the pid verification is best-effort,
	// so the stdout reader gets its one chance to parse the document line
	// and run it before the fallback is committed — but an INHERITED write
	// side held by a background descendant (the direct child exits without
	// killing its group) must not stall the worker, on stdout or stderr.
	// On the bound, kill the process group: the holder dies with it, the
	// readers see EOF, and a document without a trailing newline is still
	// parsed from the partial line.
	drainDone := make(chan struct{})
	go func() { drainWG.Wait(); close(drainDone) }()
	// drainTimedOut records that Bragi force-terminated the tree AFTER the
	// launched process exited. That end state was never observed, so a
	// failure document it reported cannot confirm a normal engine failure
	// (see finishJobRun's confirmation gate).
	drainTimedOut := false
	select {
	case <-drainDone:
	case <-time.After(drainTimeout):
		drainTimedOut = true
		// Kill the group first (the primary release: the inherited-fd
		// holder dies with it). Then close the read ends: a holder that
		// escaped the group (its own session, SIGKILL ignored) keeps the
		// write side open, so without this a reader would sit in its
		// copy until that holder exits — the <drainDone> below would
		// block past the bound. The closes make the copies error and the
		// readers return; the onceClose wrappers are idempotent with the
		// readers' own deferred closes.
		_ = tree.kill()
		closeStdoutRead()
		closeStderrRead()
		<-drainDone
	}
	tree.finish()
	if stream != nil {
		stream.Flush()
	}

	result := &JobRunResult{
		MachineJSON: stdoutBuf.String(),
		Stderr:      stripEscapeSequences(stderrBuf.String()),
	}

	var execErr *exec.ExitError
	if waitErr != nil {
		if !errors.As(waitErr, &execErr) {
			// Not a run outcome: a start/pipe failure.
			return result, fmt.Errorf("m4b-merge: %w", waitErr)
		}
		result.ExitCode = execErr.ExitCode()
	}

	if strings.TrimSpace(result.MachineJSON) == "" {
		// No machine document at all (crash, OOM, kill before output).
		return result, fmt.Errorf("m4b-merge exited %d without a machine result: %s", result.ExitCode, result.Stderr)
	}
	doc, perr := parseMachineResult([]byte(result.MachineJSON))
	if perr != nil {
		return result, fmt.Errorf("m4b-merge exited %d with an unreadable machine result: %w", result.ExitCode, perr)
	}
	// Staging siblings are named with the ENGINE process's pid; the pid
	// plus the pre-run snapshot (preExisting) are what scope cleanup to
	// this run (see removeStagingSiblings). With a wrapper (non-exec)
	// command, cmd.Process.Pid is the WRAPPER's pid, so the engine's own
	// pid (reported by the machine document) is what the staging naming
	// used — a success scan by the wrapper pid would miss the engine's
	// siblings. Fall back to the direct child's pid when the document
	// does not report one (a bare engine IS the direct child).
	//
	// The reported pid authorizes deletion, so it is ownership-verified:
	// it must be this run's child or a verified descendant (the /proc ppid
	// chain on unix), otherwise verifyEnginePID falls back to the child
	// pid. The verification happened in the reader goroutine at
	// document-read time (earlyPID) — while the process tree is still
	// alive — because a wrapped run's wrapper reaps the engine before it
	// exits, so a post-Wait /proc read would find the engine gone.
	engPID := childPID
	enginePIDOwned := true
	if doc.Pid != nil && *doc.Pid > 0 && *doc.Pid != childPID {
		// The document claims a pid for a WRAPPED engine. Cleanup may scan
		// under it only when the read-time check proved it belongs to this
		// run's tree; the fallback (the wrapper's pid) cannot reach the
		// engine's staging, so a failure under it must report preservation
		// instead of a clean scan of a prefix the engine never used.
		if int(earlyPID.Load()) == *doc.Pid {
			engPID = *doc.Pid
		} else {
			enginePIDOwned = false
		}
	}
	// Cancellation is an ambiguous outcome regardless of what the launched
	// process reports: cmd.Cancel kills the process tree, and a non-exec
	// wrapper can translate that kill into a positive status (a shell exits
	// 128+signal; the Windows tree kill uses TerminateProcess(..., 1)). The
	// post-exit drain bound is the same case WITHOUT a cancelled context: it
	// force-kills the tree when a descendant still holds the pipes, so the
	// engine's own exit was never observed. Either way the exit status
	// describes an interrupted tree, not a normal engine failure, so it
	// cannot confirm one.
	runInterrupted := ctx.Err() != nil || drainTimedOut
	// The stamps were requested (never pre-emptively suppressed) in the
	// serialized job file above. When the source was captured, the file mode
	// was EXPECTED to replace the engine output with the source bytes; if it
	// instead fell back to keeping the processed copy, the engine-written
	// stamps are still in the published bytes, so finishJobRun reports that
	// and the job record's provenance is restored below (C10).
	stampsSuppressed := source != nil
	finalResult, finishErr := p.finishJobRun(result, doc, opts, canonicalRoot, outputRoot, engPID, enginePIDOwned, preExisting, preExistingComplete, fileMode, source, sourceWarning, runInterrupted, stampsSuppressed)
	if finishErr == nil && stampsSuppressed && finalResult.RestoredProcessingStamps {
		// The run kept the engine output (its stamps are in the published
		// bytes): the job record claims the provenance the bytes carry.
		jf = withProcessingStamps(jf, launchCaps, fileMode, false)
	}
	return finalResult, finishErr
}

// finishJobRun validates a parsed machine document and reports the outcome.
// A CONFIRMED failure removes this run's own staging (scoped by engine pid and
// the pre-run baseline); it never deletes a previous or concurrent run's
// staging, the staging of an outcome it cannot verify, or a published tree.
func (p *Processor) finishJobRun(result *JobRunResult, doc machineResult, opts JobRunOptions, root string, outputRoot *os.Root, engPID int, enginePIDOwned bool, preExisting map[string]bool, preExistingComplete bool, fileMode string, source *fileModeSource, sourceWarning string, runInterrupted bool, stampsSuppressed bool) (*JobRunResult, error) {
	result.Status = doc.Status
	for _, g := range doc.Groups {
		if g.Error != nil && *g.Error != "" {
			result.GroupErrors = append(result.GroupErrors, *g.Error)
		}
		// The group's non-fatal notices (e.g. a degraded preserved
		// subtitle) ride into the job's warning list so the operator
		// sees the diagnosis in the job detail.
		result.Warnings = append(result.Warnings, g.Warnings...)
	}
	if doc.Error != nil && *doc.Error != "" {
		result.GroupErrors = append([]string{*doc.Error}, result.GroupErrors...)
	}
	if doc.SchemaVersion != opts.Identity.SchemaVersion || doc.ResolverVersion != opts.Identity.ResolverVersion {
		result.StagingPreserved = root
		return result, fmt.Errorf(
			"engine resolver changed (result schema %d / resolver %q, job captured %d / %q); re-preview and requeue",
			doc.SchemaVersion, doc.ResolverVersion, opts.Identity.SchemaVersion, opts.Identity.ResolverVersion,
		)
	}
	if doc.Status != "succeeded" {
		// The group failed before publication. The engine keeps its staged
		// sibling as a "recoverable" entry, but nothing in Bragi reads it and
		// every retry stages under a fresh <pid>-<nanos> name, so retaining
		// it leaked one full-size file per failed attempt in the book's own
		// directory (issue #611). This run published nothing for the failed
		// group and the engine leaves the sources in place on failure, so
		// removing THIS run's staging loses no recoverable output. The scan is
		// scoped exactly like the success path: this run's engine pid and
		// absent from the pre-run baseline, so a concurrent run or a previous
		// failed attempt is never touched.
		//
		// Cleanup runs only for an outcome that CONFIRMS the run stopped
		// before publishing: a recognized failure status, a plain nonzero
		// exit from the launched process, an engine pid that provably belongs
		// to this run, and no interruption. parseMachineResult only
		// unmarshals JSON, so a missing or unknown status is not a failure
		// report; a zero exit contradicts a failure document; an exit above
		// 128 is the shell convention for a signalled child (a wrapper
		// translating a killed engine) and -1 is Bragi's own kill; both are
		// ambiguous termination, not an engine exit. A cancelled context and
		// the post-exit drain bound both force-kill the tree, so an exit
		// recorded there describes an interrupted tree rather than a normal
		// engine failure. An unverified wrapped engine pid leaves the scan
		// under the wrapper's pid, where a clean result would falsely claim
		// the engine's staging was removed. Each of those preserves the tree,
		// and the error names the preserved root.
		confirmedFailure := (doc.Status == "failed" || doc.Status == "partial_failure") &&
			result.ExitCode > 0 && result.ExitCode < 129 && enginePIDOwned && !runInterrupted
		if !confirmedFailure {
			result.StagingPreserved = root
		} else if err := removeStagingSiblingsAt(outputRoot, engPID, preExisting, preExistingComplete); err != nil {
			log.Printf("remove failed-run staging siblings under %s: %v", root, err)
			result.StagingPreserved = root
		}
		diagnosis := result.GroupErrors
		if len(diagnosis) == 0 {
			result.GroupErrors = []string{result.Stderr}
		}
		return result, failedRunError(doc.Status, result.ExitCode, diagnosis, result.StagingPreserved)
	}
	if result.ExitCode != 0 {
		result.StagingPreserved = root
		if len(result.GroupErrors) == 0 {
			result.GroupErrors = []string{result.Stderr}
		}
		return result, fmt.Errorf("engine exited %d with a succeeded document", result.ExitCode)
	}

	var audioPath, audioRelative string
	var audioParentInfo os.FileInfo
	var audioIdentity fileID
	var audioIdentityOK bool
	var chapterSidecars []string
	for _, g := range doc.Groups {
		for _, a := range g.Artifacts {
			var entryInfo os.FileInfo
			final, parentInfo, verr := validatePublishedArtifactAtEntry(a, outputRoot, root, &entryInfo)
			if verr != nil {
				result.StagingPreserved = root
				return result, fmt.Errorf("validate artifact %q: %w", a.RelativePath, verr)
			}
			result.OutputFiles = append(result.OutputFiles, final)
			relative := filepath.FromSlash(a.RelativePath)
			if a.Kind == "audio" && audioPath == "" {
				audioPath = final
				audioRelative = relative
				audioParentInfo = parentInfo
				audioIdentity, audioIdentityOK = fileIdentity(final, entryInfo)
				if !audioIdentityOK && fileIdentitySupported() {
					result.StagingPreserved = root
					return result, errors.New("validated audio entry identity could not be established")
				}
			}
			if strings.HasSuffix(strings.ToLower(a.RelativePath), ".chapters.txt") {
				chapterSidecars = append(chapterSidecars, relative)
			}
		}
	}
	if audioPath == "" {
		result.StagingPreserved = root
		return result, errors.New("engine succeeded but enumerated no audio artifact")
	}
	result.PrimaryOutput = audioPath
	if hooks := opts.fileModeHooks; hooks.afterArtifactValidation != nil {
		hooks.afterArtifactValidation()
	}

	var finalMode fileModeOutcome
	if fileMode != "copy" && fileMode != "" {
		outcome, err := applyFileMode(outputRoot, root, audioRelative, audioIdentity, audioIdentityOK, audioParentInfo, source, sourceWarning, fileMode, chapterSidecars, opts.fileModeHooks)
		if err != nil {
			result.PrimaryOutput = ""
			result.OutputFiles = nil
			result.StagingPreserved = root
			return result, err
		}
		if outcome.warning != "" {
			result.Warnings = append(result.Warnings, outcome.warning)
		}
		finalMode = outcome
		if outcome.applied {
			result.MovedSourcePath = outcome.movedSourcePath
			if len(outcome.removedSidecars) > 0 {
				removed := make(map[string]struct{}, len(outcome.removedSidecars))
				for _, rel := range outcome.removedSidecars {
					removed[filepath.Join(root, rel)] = struct{}{}
				}
				kept := result.OutputFiles[:0]
				for _, path := range result.OutputFiles {
					if _, drop := removed[path]; !drop {
						kept = append(kept, path)
					}
				}
				result.OutputFiles = kept
			}
		}
	}

	if hooks := opts.fileModeHooks; hooks.afterFileModeApply != nil {
		hooks.afterFileModeApply(audioPath)
	}

	failFinal := func(err error) (*JobRunResult, error) {
		if finalMode.transaction != nil {
			rollbackWarning, rollbackErr := finalMode.transaction.rollback()
			if rollbackErr != nil {
				err = fmt.Errorf("%w; %v", err, rollbackErr)
			}
			if rollbackWarning != "" {
				result.Warnings = append(result.Warnings, rollbackWarning)
				err = fmt.Errorf("%w; %s", err, rollbackWarning)
			}
		}
		result.PrimaryOutput = ""
		result.OutputFiles = nil
		result.PrimaryOutputInfo = nil
		result.PrimaryOutputIdentity = FileIdentity{}
		result.PrimaryOutputIdentityOK = false
		result.MovedSourcePath = ""
		result.MovedSourceRoot = ""
		result.MovedSourceRelative = ""
		result.MovedSourceIdentity = FileIdentity{}
		result.MovedSourceIdentityOK = false
		result.StagingPreserved = root
		return result, err
	}

	entryInfo, err := outputRoot.Lstat(audioRelative)
	if err != nil {
		return failFinal(fmt.Errorf("final audio entry changed after validation: %w", err))
	}
	symlinkMode := finalMode.applied && fileMode == "symlink"
	regularInfo := entryInfo
	if entryInfo.Mode()&os.ModeSymlink != 0 && !symlinkMode {
		regularInfo, err = outputRoot.Stat(audioRelative)
	}
	if !symlinkMode && (err != nil || !regularInfo.Mode().IsRegular()) {
		if err != nil {
			return failFinal(fmt.Errorf("final audio target is not contained in OutputRoot: %w", err))
		}
		return failFinal(errors.New("final audio target is not a regular file"))
	}
	if symlinkMode && entryInfo.Mode()&os.ModeSymlink == 0 {
		return failFinal(errors.New("published symlink changed after verification"))
	}
	if finalMode.applied && !symlinkMode && entryInfo.Mode()&os.ModeSymlink != 0 {
		return failFinal(errors.New("final audio entry changed to a symlink after validation"))
	}
	// Capture the entry's stat identity through the SAME anchored rooted walk
	// that validates it (fileIdentityFromRoot -> openOutputParent ->
	// fileIdentityAt), and keep the returned stat result. A detached Lstat
	// (regularInfo above) and this identity check resolved the entry through
	// two separate pathname lookups: a concurrent writer that temporarily
	// replaced the entry with a different file could make the anchored check
	// pass for the restored file while regularInfo still describes the
	// replacement. Recording the identity's own stat result as the
	// publication evidence (below) binds the evidence to the entry the
	// anchored check actually validated.
	actualID, actualInfo, actualIDOK, identityErr := fileIdentityFromRoot(outputRoot, root, audioRelative, audioParentInfo)
	if identityErr != nil {
		return failFinal(fmt.Errorf("final audio directory changed after validation: %w", identityErr))
	}
	expectedID, expectedIDOK := audioIdentity, audioIdentityOK
	if finalMode.applied {
		expectedID, expectedIDOK = finalMode.outputIdentity, finalMode.outputIDOK
	}
	if fileIdentitySupported() && (!expectedIDOK || !actualIDOK || !actualID.equal(expectedID)) {
		return failFinal(errors.New("final audio entry changed after file-mode verification"))
	}
	if actualInfo != nil {
		// Bind the publication evidence to the anchored stat result, not the
		// detached regularInfo: a temporary same-path replacement can make
		// the detached Lstat and the anchored identity check observe
		// different files, so the evidence must describe the entry the
		// anchored check validated. This applies in ALL modes, including
		// symlink mode: on Windows the anchored walk opens the LINK itself
		// (OBJ_DONT_REPARSE) and returns the LINK's stat, so binding to
		// actualInfo keeps the evidence consistent with actualID (both
		// describe the LINK). On Unix symlink mode the anchored open
		// (O_NOFOLLOW) refuses the link, so fileIdentityFromRoot falls back
		// to the anchored fstatat and returns the no-follow stat WITH the
		// identity it names (finding #10) — the evidence's size/mtime and its
		// FileID describe the SAME entry from ONE observation, so a
		// concurrent writer that substitutes one entry for another cannot
		// record the replacement's mtime against the restored link's identity
		// (which would make rollback reject an unchanged published link).
		regularInfo = actualInfo
	}
	if symlinkMode {
		if source == nil {
			return failFinal(errors.New("published symlink has no validated source"))
		}
		// The published link targets the source location applyFileMode
		// verified at finalization time (stagingSource), which may be the
		// engine's CompletedDir entry when the engine moved the input.
		// The trust and containment checks must cover THAT location, not
		// only the original input path the engine may no longer occupy.
		staged := finalMode.stagingSource
		if staged.absolute == "" {
			staged = source.input
		}
		trustSource := opts.fileModeHooks.symlinkTargetTrusted
		if trustSource == nil {
			trustSource = trustedSymlinkTarget
		}
		if !trustSource(staged.absolute, source.identity) {
			return failFinal(errors.New("published symlink source is no longer trusted"))
		}
		canonicalRoot, rootErr := filepath.EvalSymlinks(staged.rootPath)
		canonicalSource, sourceErr := filepath.EvalSymlinks(staged.absolute)
		publishedTarget, targetErr := filepath.EvalSymlinks(audioPath)
		if rootErr != nil || sourceErr != nil || targetErr != nil ||
			!filepath.IsAbs(canonicalRoot) || !withinRoot(canonicalRoot, canonicalSource) ||
			!filepath.IsAbs(publishedTarget) || !withinRoot(canonicalRoot, publishedTarget) {
			return failFinal(errors.New("published symlink no longer resolves to its authorized source"))
		}
		targetID, targetIDOK := targetIdentity(audioPath)
		if !targetIDOK || !targetID.equal(source.identity) {
			return failFinal(errors.New("published symlink target changed after verification"))
		}
	}

	if !rootPathMatchesHandle(root, outputRoot) {
		return failFinal(errors.New("output root changed after artifact validation; the job was not marked complete"))
	}
	// Record the stat identity of the entry this run validated (D3): the
	// worker binds its publication evidence to THIS entry, not to a fresh
	// path lookup that a concurrent same-path replacement could slip into.
	result.PrimaryOutputInfo = regularInfo
	// Record the NATIVE identity captured through the same anchored rooted
	// walk (F-39, F-45): on Windows the basic stat carries no file-index
	// fields, so the worker's evidence must use this handle-derived identity
	// instead of a stat-derived FileID; in symlink mode the published entry
	// is a symlink, and the anchored identity (fileIdentityFromRoot reads it
	// through the opened descriptor / anchored fstatat) is the identity the
	// publication evidence must carry so Replace rollback can verify and
	// relocate the published symlink.
	result.PrimaryOutputIdentity = persistedFileIdentity(actualID)
	result.PrimaryOutputIdentityOK = actualIDOK
	if finalMode.transaction != nil {
		if warning := finalMode.transaction.commit(); warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
	}
	if finalMode.applied && fileMode == "move" {
		result.MovedSourceRoot = root
		result.MovedSourceRelative = audioRelative
		result.MovedSourceIdentity = persistedFileIdentity(actualID)
		result.MovedSourceIdentityOK = actualIDOK
	}
	// The stamps were suppressed at launch because the file mode was
	// expected to replace the engine output with the source bytes. When
	// applyFileMode instead fell back to keeping the processed copy, the
	// engine-written stamps are still in the published bytes: report that so
	// the caller can restore the job record's provenance instead of losing
	// it (C10).
	if stampsSuppressed && !finalMode.applied {
		result.RestoredProcessingStamps = true
	}
	if err := removeStagingSiblingsAt(outputRoot, engPID, preExisting, preExistingComplete); err != nil {
		log.Printf("remove staging siblings under %s: %v", root, err)
	}
	return result, nil
}

// failedRunError reports a failed engine run with the cause the engine already
// diagnosed, so books.status_message and jobs.error name it instead of only
// the coarse exit status. The stderr fallback stays out of the message: it is
// the job log body (already persisted to jobs.output) and would bury the
// diagnosis. stagingRoot is set only when this run's staging could not be
// removed and was therefore preserved.
func failedRunError(status string, exitCode int, diagnosed []string, stagingRoot string) error {
	label := status
	if label == "" {
		label = "unknown"
	}
	msg := fmt.Sprintf("engine run %s (exit %d)", label, exitCode)
	var parts []string
	for _, e := range diagnosed {
		if trimmed := strings.TrimSpace(e); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if len(parts) > 0 {
		msg += ": " + strings.Join(parts, "; ")
	}
	if stagingRoot != "" {
		msg += fmt.Sprintf("; recoverable staging preserved under %s", stagingRoot)
	}
	return errors.New(msg)
}

func rootPathMatchesHandle(path string, root *os.Root) bool {
	want, err := root.Stat(".")
	if err != nil {
		return false
	}
	got, err := os.Stat(path)
	return err == nil && os.SameFile(want, got)
}

// withProcessingStamps requests provenance stamps for this run's engine
// output, unless the published bytes are guaranteed to be the ORIGINAL
// source instead: sourceCaptured reports whether captureFileModeSource
// captured a single native-copy input that a move/hardlink/symlink mode can
// replace the engine output with. When the source was captured, the engine
// output is replaced and no engine-written stamp can survive, so the stamps
// are suppressed; when it was not (a non-native input, an unauthorized root,
// an unreadable source), the engine output is kept and the stamps remain
// accurate. applyFileMode's fallback outcomes keep the engine output too, so
// suppression only happens when the mode will actually replace the output.
func withProcessingStamps(jf JobFile, caps *Capabilities, fileMode string, sourceCaptured bool) JobFile {
	jf.EngineStamp = false
	jf.CustomStamps = nil
	jf.ProcessingStamp = ""
	if caps == nil || (fileMode != "" && fileMode != "copy" && sourceCaptured && NativeCopySingleInput(jf.Inputs)) {
		return jf
	}
	jf.EngineStamp = caps.EngineStamp
	if caps.CustomStamps {
		jf.CustomStamps = []CustomStamp{{
			Namespace: "com.bragibooks",
			Name:      "BRAGIBOOKS_CALLER",
			Value:     "BragiBooks",
		}}
	} else if containsString(caps.ProcessingStamps, "bragibooks_v1") {
		jf.ProcessingStamp = "bragibooks_v1"
	}
	return jf
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// NativeCopySingleInput reports whether the engine handles these inputs as a
// native copy: exactly one .m4a/.m4b file. The engine's merge mode is Copy
// only when every input is m4a/m4b, and its strict "preserve" policies
// (cover, chapters) additionally require a single input — so this is exactly
// the shape a preserve promise can be honored on. Any other run (a
// multi-input merge, or a single mp3/flac/wav that transcodes) is rejected
// by the engine with a diagnosed "requires a single natively-copyable input
// file" error before any output is created.
func NativeCopySingleInput(inputs []string) bool {
	if len(inputs) != 1 {
		return false
	}
	switch strings.ToLower(filepath.Ext(inputs[0])) {
	case ".m4a", ".m4b":
		return true
	}
	return false
}

// validatePublishedArtifact is the path-based test helper. Production
// finalization keeps the root handle open and calls validatePublishedArtifactAt.
func validatePublishedArtifact(a mArtifact, rootPath string) (string, error) {
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return "", err
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("output root does not resolve: %w", err)
	}
	root, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return "", err
	}
	defer root.Close()
	final, _, err := validatePublishedArtifactAt(a, root, canonicalRoot)
	return final, err
}

func validatePublishedArtifactAt(a mArtifact, root *os.Root, canonicalRoot string) (string, os.FileInfo, error) {
	return validatePublishedArtifactAtEntry(a, root, canonicalRoot, nil)
}

func validatePublishedArtifactAtEntry(a mArtifact, root *os.Root, canonicalRoot string, entryInfoOut *os.FileInfo) (string, os.FileInfo, error) {
	if a.RelativePath == "" {
		return "", nil, errors.New("empty relative path")
	}
	if filepath.IsAbs(a.RelativePath) {
		return "", nil, errors.New("absolute path from engine")
	}
	segments := strings.Split(filepath.ToSlash(a.RelativePath), "/")
	for _, segment := range segments {
		if segment == ".." {
			return "", nil, errors.New("path contains a '..' segment")
		}
	}
	relative := filepath.Clean(filepath.FromSlash(a.RelativePath))
	for i := range segments[:len(segments)-1] {
		prefix := filepath.Join(segments[:i+1]...)
		info, err := root.Lstat(prefix)
		if err != nil {
			return "", nil, fmt.Errorf("published path missing or escaped output root: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			info, err = root.Stat(prefix)
			if err != nil {
				return "", nil, fmt.Errorf("path component %q escapes output root: %w", segments[i], err)
			}
		}
		if !info.IsDir() {
			return "", nil, fmt.Errorf("path component %q is not a directory", segments[i])
		}
	}
	info, err := root.Lstat(relative)
	if err != nil {
		return "", nil, fmt.Errorf("published path missing or escaped output root: %w", err)
	}
	entryInfo := info
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = root.Stat(relative)
		if err != nil {
			return "", nil, fmt.Errorf("symlink escapes output root or does not resolve: %w", err)
		}
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New("not a regular file")
	}
	parentName := filepath.Dir(relative)
	parentInfo, err := root.Stat(parentName)
	if err != nil || !parentInfo.IsDir() {
		if err != nil {
			return "", nil, fmt.Errorf("published output directory missing or escaped output root: %w", err)
		}
		return "", nil, errors.New("published output parent is not a directory")
	}
	if entryInfoOut != nil {
		*entryInfoOut = entryInfo
	}
	return filepath.Join(canonicalRoot, relative), parentInfo, nil
}

// withinRoot reports whether resolved lies inside canonicalRoot (both
// absolute, both symlink-resolved).
func withinRoot(canonicalRoot, resolved string) bool {
	rel, err := filepath.Rel(canonicalRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// stagingSiblingPrefix matches the engine's per-run staging siblings
// (.m4b-merge-staging-<pid>-<nanos>-<n>.<ext>) left in the output tree. The
// pid is the engine process's own.
const stagingSiblingPrefix = ".m4b-merge-staging-"

// existingStagingSiblings records every staging-prefix file already under
// root (any pid): the set that pre-dates this run. The engine names staging
// with its own process pid, which the OS recycles — without this baseline,
// a fresh run whose pid was reused would destroy a previously FAILED run's
// recoverable staging in the same root during its success cleanup.
func existingStagingSiblings(root string) map[string]bool {
	existing := make(map[string]bool)
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		// A walk error (e.g. a permission failure on a subdirectory)
		// leaves the baseline INCOMPLETE: log it so an under-counted
		// baseline — which cleanup later treats as "not pre-existing" —
		// is observable rather than silently destructive.
		if err != nil {
			log.Printf("audio: staging baseline walk under %s: %v", root, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), stagingSiblingPrefix) {
			existing[path] = true
		}
		return nil
	})
	return existing
}

// removeStagingSiblings walks root (the job's claim root, never the source
// tree) and removes this run's leftover staging siblings: files named with
// the engine prefix followed by this run's engine pid AND absent from
// preExisting (the pre-run snapshot). The pid match keeps a concurrent
// run's in-flight staging untouched; the pre-run snapshot keeps a
// recycled-pid name from destroying an earlier failed run's recoverable
// staging in the same root. It only touches files matching this run's own
// prefix, so a user's real output can never be removed by cleanup.
func removeStagingSiblings(root string, engPID int, preExisting map[string]bool) error {
	prefix := stagingSiblingPrefix + strconv.Itoa(engPID) + "-"
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // best-effort
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), prefix) && !preExisting[path] {
			return os.Remove(path)
		}
		return nil
	})
}

func walkRootFiles(root *os.Root, dir string, visit func(string, os.FileInfo) error) error {
	f, err := root.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	entries, readErr := f.Readdir(-1)
	closeErr := f.Close()
	var failures []error
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		failures = append(failures, fmt.Errorf("read directory: %w", readErr))
	}
	if closeErr != nil {
		failures = append(failures, fmt.Errorf("close directory: %w", closeErr))
	}
	for _, entry := range entries {
		name := filepath.Join(dir, entry.Name())
		if err := visit(name, entry); err != nil {
			failures = append(failures, fmt.Errorf("visit %q: %w", name, err))
		}
		if entry.IsDir() {
			if err := walkRootFiles(root, name, visit); err != nil {
				failures = append(failures, fmt.Errorf("walk %q: %w", name, err))
			}
		}
	}
	return errors.Join(failures...)
}

func existingStagingSiblingsAt(root *os.Root) (map[string]bool, bool) {
	existing := make(map[string]bool)
	err := walkRootFiles(root, ".", func(path string, info os.FileInfo) error {
		if !info.IsDir() && strings.HasPrefix(info.Name(), stagingSiblingPrefix) {
			existing[path] = true
		}
		return nil
	})
	if err != nil {
		log.Printf("audio: staging baseline walk under %s: %v", root.Name(), err)
		return existing, false
	}
	return existing, true
}

func removeStagingSiblingsAt(root *os.Root, engPID int, preExisting map[string]bool, baselineComplete bool) error {
	if !baselineComplete {
		return errors.New("staging baseline was incomplete; cleanup skipped")
	}
	prefix := stagingSiblingPrefix + strconv.Itoa(engPID) + "-"
	return walkRootFiles(root, ".", func(path string, info os.FileInfo) error {
		if info.IsDir() || !strings.HasPrefix(info.Name(), prefix) || preExisting[path] {
			return nil
		}
		return root.Remove(path)
	})
}
