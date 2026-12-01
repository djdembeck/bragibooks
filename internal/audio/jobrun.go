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
//  4. On "succeeded": validate every artifact (relative, no "..", no symlink
//     escape out of OutputRoot, regular file, present) and remove the engine's
//     leftover staging siblings, then report the final paths. Sanctioned
//     exception: in symlink file mode the final PrimaryOutput is itself a
//     symlink whose target (the source) lives outside OutputRoot. That swap
//     happens AFTER this validation step, so the contained engine artifact is
//     what was validated; the replacement is the documented file-mode
//     outcome, not an engine escape. Re-validation of a stored dest_path must
//     special-case symlink mode (the target is trusted by construction).
//  5. On any non-success: PRESERVE the staging tree (the engine retained its
//     recoverable staged entry) and surface the diagnosed group errors.
//
// Cancellation is the caller's job (the context kills the process tree); on a
// cancelled run the engine dies mid-staging and the preserved siblings are
// what recovery reads.
type JobRunResult struct {
	// Status is the engine's top-level status: "succeeded",
	// "partial_failure", or "failed".
	Status string
	// OutputFiles are the final, validated produced paths (audio + any
	// sidecars), present only when every group succeeded. In symlink file
	// mode the audio path is a symlink to the (trusted) source outside
	// OutputRoot — see RunJob step 4's sanctioned exception.
	OutputFiles []string
	// PrimaryOutput is the audio artifact's final path ("" if none), for the
	// book's output_file column.
	PrimaryOutput string
	// GroupErrors carries the engine's diagnosed per-group error(s).
	GroupErrors []string
	// MachineJSON is the raw stdout document, persisted to the job log.
	MachineJSON string
	// Stderr is the stripped progress stream (the job log body).
	Stderr string
	// StagingPreserved is the OutputRoot when a non-success left recoverable
	// staging behind ("" on a clean success, where Bragi removed it).
	StagingPreserved string
	// ExitCode is the engine's process exit code (0 success, nonzero failure).
	ExitCode int
	// Warnings carries non-fatal notices from the run (e.g. a file-mode
	// fallback from move/hardlink/symlink to copy). The worker appends
	// these to the job's output log so the operator sees them in the
	// job detail.
	Warnings []string
}

// JobRunOptions carries per-run inputs. OutputRoot is the engine's claim root
// AND the final destination: the engine publishes under it. Identity is the
// schema/resolver pair the job was captured under; the result must report it.
// OnOutput, when set, receives stripped engine stderr lines as they arrive.
type JobRunOptions struct {
	OutputRoot string
	Identity   EngineIdentity
	OnOutput   func(line string)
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
	if caps, err := p.ProbeCapabilitiesFor(ctx, binary); err != nil {
		return nil, fmt.Errorf("pre-launch engine gate: probe capabilities: %w", err)
	} else if caps.SchemaVersion != opts.Identity.SchemaVersion || caps.ResolverVersion != opts.Identity.ResolverVersion {
		return nil, fmt.Errorf("pre-launch engine gate: engine reports schema %d / resolver %s, job was captured under schema %d / resolver %s; re-preview and requeue the book under the current engine",
			caps.SchemaVersion, caps.ResolverVersion, opts.Identity.SchemaVersion, opts.Identity.ResolverVersion)
	} else if _, err := p.validateCapabilities(caps); err != nil {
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
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create output root %s: %w", absRoot, err)
	}

	data, err := JobFileJSON(jf)
	if err != nil {
		return nil, fmt.Errorf("serialize job: %w", err)
	}

	// Baseline of staging that pre-dates THIS run (any pid): the engine
	// names its staging siblings with its own process pid, which the OS
	// recycles, so cleanup must not treat a recycled pid's name as this
	// run's residue (see removeStagingSiblings).
	preExisting := existingStagingSiblings(absRoot)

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
			return nil, fmt.Errorf("job file vanished before launch: %w", lerr)
		}
		if launched.Size() != created.Size() || !launched.ModTime().Equal(created.ModTime()) {
			return nil, fmt.Errorf("job file %q was modified between write and launch", jobFile)
		}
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
	select {
	case <-drainDone:
	case <-time.After(drainTimeout):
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
	// chain on unix); anything else falls back to the known child pid
	// rather than deleting siblings it does not own. The verification
	// happened in the reader goroutine at document-read time (earlyPID) —
	// while the process tree is still alive — because a wrapped run's
	// wrapper reaps the engine before it exits, so a post-Wait /proc read
	// would find the engine gone and fall back to the wrapper's pid.
	// earlyPID already carries the verified pid, or 0 when the document
	// reported none / it was unverifiable (the child-pid fallback).
	engPID := cmd.Process.Pid
	if early := int(earlyPID.Load()); early > 0 {
		engPID = early
	}
	return p.finishJobRun(result, doc, opts, absRoot, engPID, preExisting, fileMode, jf.Inputs)
}

// finishJobRun validates a parsed machine document and reports the outcome.
// It never deletes recoverable staging on a non-success.
func (p *Processor) finishJobRun(result *JobRunResult, doc machineResult, opts JobRunOptions, root string, engPID int, preExisting map[string]bool, fileMode string, inputs []string) (*JobRunResult, error) {
	result.Status = doc.Status
	for _, g := range doc.Groups {
		if g.Error != nil && *g.Error != "" {
			result.GroupErrors = append(result.GroupErrors, *g.Error)
		}
	}
	// A setup-level diagnosed error (the run failed before any group ran) is
	// the most useful thing the operator can have; surface it first.
	if doc.Error != nil && *doc.Error != "" {
		result.GroupErrors = append([]string{*doc.Error}, result.GroupErrors...)
	}

	// Identity gate: the result must report the protocol the job was captured
	// under. A mismatch means the engine changed under the job; a stale
	// snapshot must never run under new naming semantics. Preserve staging.
	if doc.SchemaVersion != opts.Identity.SchemaVersion || doc.ResolverVersion != opts.Identity.ResolverVersion {
		result.StagingPreserved = root
		return result, fmt.Errorf(
			"engine resolver changed (result schema %d / resolver %q, job captured %d / %q); re-preview and requeue",
			doc.SchemaVersion, doc.ResolverVersion, opts.Identity.SchemaVersion, opts.Identity.ResolverVersion,
		)
	}

	if doc.Status != "succeeded" {
		// partial_failure and failed both preserve recoverable staging and
		// surface the diagnosed errors; the engine already retained them.
		result.StagingPreserved = root
		if len(result.GroupErrors) == 0 {
			result.GroupErrors = []string{result.Stderr}
		}
		return result, fmt.Errorf("engine run %s (exit %d)", doc.Status, result.ExitCode)
	}
	if result.ExitCode != 0 {
		// The machine document says succeeded but the process exited
		// nonzero: a contradiction the document alone cannot settle. Treat
		// it as a failure (the artifact stays recoverable in staging).
		result.StagingPreserved = root
		if len(result.GroupErrors) == 0 {
			result.GroupErrors = []string{result.Stderr}
		}
		return result, fmt.Errorf("engine exited %d with a succeeded document", result.ExitCode)
	}

	// Success: validate every artifact, then remove leftover staging siblings.
	var audioPath string
	for _, g := range doc.Groups {
		for _, a := range g.Artifacts {
			final, verr := validatePublishedArtifact(a, root)
			if verr != nil {
				return result, fmt.Errorf("validate artifact %q: %w", a.RelativePath, verr)
			}
			result.OutputFiles = append(result.OutputFiles, final)
			if a.Kind == "audio" && audioPath == "" {
				audioPath = final
			}
		}
	}
	if audioPath == "" {
		return result, fmt.Errorf("engine succeeded but enumerated no audio artifact")
	}
	result.PrimaryOutput = audioPath

	// File mode (#523): non-copy modes replace the engine's published
	// output with the source file (move/hardlink/symlink), keeping the
	// source's bytes. The engine's fetched metadata (cover, chapters,
	// corrected tags) is NOT applied — the output carries the source's
	// own tags (upstream: m4b-merge#487). Non-copy modes apply only to
	// single native-copy runs; any other case falls back to copy (the
	// engine's output stays) with a visible warning.
	if fileMode != "copy" && fileMode != "" {
		if w := applyFileMode(result, inputs, fileMode); w != "" {
			result.Warnings = append(result.Warnings, w)
		}
	}

	// On a clean success the engine's staging siblings are pure residue (the
	// final files are already claimed); remove them so the output tree stays
	// clean. Cleanup is scoped to THIS engine process's staging prefix: the
	// pid in the name is what separates this run's residue from a
	// concurrently running job's in-flight staging in the same root.
	// Best-effort, Bragi's own claim root only.
	if err := removeStagingSiblings(root, engPID, preExisting); err != nil {
		// Cleanup failure after a validated success is logged, not fatal:
		// the output is already published and correct.
		log.Printf("remove staging siblings under %s: %v", root, err)
	}
	return result, nil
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

// applyFileMode replaces the engine's published output at
// result.PrimaryOutput with the source file (move/hardlink/symlink).
// Returns a warning string when a fallback to copy occurred (the
// engine's output stays), or "" when the mode applied cleanly.
//
// No data loss on any failure path: the engine's output is already at
// `out` before this runs, and every failure branch leaves `out` in
// place (the processed copy) and returns a warning. move uses
// os.Rename (atomic, same-filesystem; EXDEV fails before touching
// `out`). hardlink/symlink create the link in a unique temp dir under
// `out`'s directory, then os.Rename it over `out` — `out` is never
// removed first, so a link-creation failure (e.g. EXDEV on the
// hardlink) leaves the processed output untouched.
func applyFileMode(result *JobRunResult, inputs []string, mode string) string {
	out := result.PrimaryOutput
	if out == "" {
		return ""
	}

	// Single native-copy input only: a single .m4a/.m4b is copied
	// byte-for-byte by the engine (no transcode), so the source is a
	// 1:1 stand-in for the output. A single .mp3 (or any multi-input
	// run) transcodes/merges — new bytes — so the source is not a
	// stand-in and the mode falls back to copy.
	if !NativeCopySingleInput(inputs) {
		if len(inputs) != 1 {
			return fmt.Sprintf("file mode %q: applies only to a single .m4a/.m4b input; this run has %d inputs — kept the processed copy", mode, len(inputs))
		}
		return fmt.Sprintf("file mode %q: input %s is not a native .m4a/.m4b (it transcodes) — kept the processed copy", mode, inputs[0])
	}
	// Resolve to an absolute path: the symlink target is computed
	// relative to `out`'s directory, and filepath.Rel needs both ends
	// absolute (queued inputs may be relative).
	src, err := filepath.Abs(inputs[0])
	if err != nil {
		return fmt.Sprintf("file mode %q: cannot resolve source path: %v — kept the processed copy", mode, err)
	}

	// The source must still exist. With completed_dir set, the engine
	// moves the source in Stage 5, so by replacement time the original
	// path is gone — fall back to copy.
	if _, err := os.Stat(src); err != nil {
		return fmt.Sprintf("file mode %q: source %s no longer exists (moved by completed directory?) — kept the processed copy", mode, src)
	}
	// A symlinked source must not be moved or linked: os.Rename moves
	// the link itself and os.Link hard-links the link (not its target),
	// so a relative file symlink can install a broken link over the
	// processed output. Lstat rejects anything but a regular file. The
	// inode identity is captured here so the symlink mode can later
	// confirm the installed target is THIS file, not a same-named
	// replacement (EvalSymlinks compares pathnames, not inodes).
	var srcID fileID
	srcIdentified := false
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		return fmt.Sprintf("file mode %q: source %s is not a regular file (symlink?) — kept the processed copy", mode, src)
	} else if id, ok := fileIdentity(src, fi); ok {
		// Identity captured from the SAME Lstat that validated the
		// regular file — no second lookup a concurrent same-path
		// replacement could slip between.
		srcID, srcIdentified = id, true
	}

	switch mode {
	case "move":
		// os.Rename overwrites `out` atomically on the same
		// filesystem; the engine's output at `out` is consumed by the
		// rename. On EXDEV (different filesystems) the rename fails
		// before touching `out` — keep the processed copy and warn.
		if err := os.Rename(src, out); err != nil {
			if os.IsNotExist(err) {
				// Source vanished between Stat and Rename (concurrent
				// completed-dir move): the engine's output is already
				// at `out`, so the copy fallback is a no-op.
				return "file mode move: source vanished before rename — kept the processed copy"
			}
			return fmt.Sprintf("file mode move: %v — kept the processed copy", err)
		}
	case "hardlink":
		// Create the hardlink in a unique temp dir under `out`'s
		// directory (same filesystem as `out`), then atomically
		// rename it over `out`. `out` is never removed first: a
		// link failure (e.g. EXDEV — `src` on a different filesystem
		// than `out`) leaves the processed output untouched.
		tmp, err := os.MkdirTemp(filepath.Dir(out), ".bragi-filemode-*")
		if err != nil {
			return fmt.Sprintf("file mode hardlink: %v — kept the processed copy", err)
		}
		defer os.RemoveAll(tmp)
		linkPath := filepath.Join(tmp, "link")
		if err := os.Link(src, linkPath); err != nil {
			return fmt.Sprintf("file mode hardlink: %v — kept the processed copy", err)
		}
		if err := os.Rename(linkPath, out); err != nil {
			return fmt.Sprintf("file mode hardlink: %v — kept the processed copy", err)
		}
	case "symlink":
		// If the source identity could not be captured (e.g. a Windows
		// sharing violation on the identity lookup), the installed link
		// cannot be verified against the original source — keep the
		// processed copy rather than publish an unverified link. (On
		// Unix the identity is always available, so this is a no-op
		// there.)
		if !srcIdentified {
			return "file mode symlink: source identity unavailable — kept the processed copy"
		}
		// Relative target so the library survives a mount rename.
		// Compute the target relative to `out`'s RESOLVED final
		// directory: an intermediate directory symlink at a different
		// depth would make the kernel resolve the lexical target to the
		// wrong file.
		finalDir, err := filepath.EvalSymlinks(filepath.Dir(out))
		if err != nil {
			return fmt.Sprintf("file mode symlink: cannot resolve the output directory: %v — kept the processed copy", err)
		}
		rel, err := filepath.Rel(finalDir, src)
		if err != nil {
			return fmt.Sprintf("file mode symlink: cannot compute relative target: %v — kept the processed copy", err)
		}
		tmp, merr := os.MkdirTemp(filepath.Dir(out), ".bragi-filemode-*")
		if merr != nil {
			return fmt.Sprintf("file mode symlink: %v — kept the processed copy", merr)
		}
		// The backup is the recovery copy once the link replaces
		// `out`; a failed rollback must not let the deferred cleanup
		// delete it.
		keepTmp := false
		defer func() {
			if !keepTmp {
				os.RemoveAll(tmp)
			}
		}()
		// Keep the processed output's inode alive under the temp dir
		// (a hardlink, not a second full copy — same filesystem, no
		// extra space, permissions intact) so a failed install or
		// verification can restore it.
		backupPath := filepath.Join(tmp, "backup")
		if err := os.Link(out, backupPath); err != nil {
			return fmt.Sprintf("file mode symlink: %v — kept the processed copy", err)
		}
		linkPath := filepath.Join(tmp, "link")
		if err := os.Symlink(rel, linkPath); err != nil {
			return fmt.Sprintf("file mode symlink: %v — kept the processed copy", err)
		}
		// Pre-check: resolve the target from finalDir — the directory
		// the link will land in — not from the temp dir where linkPath
		// sits (the target is relative to finalDir, so the kernel
		// resolves it from there after the rename). This keeps a
		// lexically-wrong target from ever being published.
		want, werr := filepath.EvalSymlinks(src)
		if werr != nil {
			return "file mode symlink: source vanished before install — kept the processed copy"
		}
		if got, gerr := filepath.EvalSymlinks(filepath.Join(finalDir, rel)); gerr != nil || got != want {
			return "file mode symlink: target does not resolve to the source — kept the processed copy"
		}
		if err := os.Rename(linkPath, out); err != nil {
			return fmt.Sprintf("file mode symlink: %v — kept the processed copy", err)
		}
		// Post-install check: the source can still move between the
		// pre-check above and the rename (the rename itself cannot
		// fail, since it only replaces a regular file with a link in
		// the same directory). Verify the INSTALLED link resolves to
		// the source AND is the same inode that passed the initial
		// regular-file check — EvalSymlinks compares pathnames, so a
		// source replaced in place by a different file would pass the
		// path check alone. On mismatch restore the processed copy
		// from the backup hardlink, which is why the backup is kept
		// until this point.
		got, gerr := filepath.EvalSymlinks(out)
		var tgtID fileID
		tgtIdentified := false
		if gerr == nil {
			// Read the identity through the INSTALLED link (out), not
			// through the EvalSymlinks snapshot (got): got is a point-in-
			// time resolution, and a path change after the snapshot could
			// let the check pass against the original file even though
			// out now resolves elsewhere.
			tgtID, tgtIdentified = targetIdentity(out)
		}
		// Restore the processed copy when the link's target is not the
		// validated source: the path check failed, the identity differs,
		// OR the target identity could not be determined at all (an
		// unverified link should not discard the backup).
		if gerr != nil || got != want || (srcIdentified && !tgtIdentified) ||
			(srcIdentified && tgtIdentified && !srcID.equal(tgtID)) {
			if rerr := os.Rename(backupPath, out); rerr != nil {
				// The backup is the only recovery copy left; retain
				// it (skip the temp cleanup) and report its path so
				// the processed output stays recoverable.
				keepTmp = true
				return fmt.Sprintf("file mode symlink: installed link does not resolve to the source, and the processed copy could not be restored (%v) — the processed output is retained at %s", rerr, backupPath)
			}
			return "file mode symlink: installed link does not resolve to the source — restored the processed copy"
		}
		// The installed link is verified; drop the recovery backup.
		// The backup is a hardlink, so RemoveAll(tmp) would have kept
		// the output alive anyway — an explicit remove keeps `out`'s
		// inode count at one.
		_ = os.Remove(backupPath)
	default:
		// Defensive: startup validation (main.go) refuses unknown
		// values, so this is reachable only for a value that changed
		// under a live process without a restart. Leave the engine's
		// output intact and warn.
		return fmt.Sprintf("file mode %q: unknown mode — kept the processed copy", mode)
	}
	// The mode applied: the output now carries the source's bytes. The
	// engine's fetched metadata (cover, chapters, corrected tags) was
	// written into the processed copy, which was replaced — so the
	// operator should see that tradeoff in the job log (the fallback
	// paths above warn the same way; a silent success would hide it).
	return fmt.Sprintf("file mode %q applied — the output carries the source's own bytes; fetched metadata (cover, chapters, corrected tags) was not applied", mode)
}

// validatePublishedArtifact enforces the containment contract for one
// machine-result artifact that the engine published under root: relative, no
// absolute path, no ".." segment, and a regular file on disk. The engine
// already validated its own paths, so this is a defense against a tampered or
// misreported document.
//
// Containment is checked COMPONENT BY COMPONENT: each directory segment
// between root and the file is lstat'd, and a symlinked component that
// resolves outside the canonical root is rejected. Checking only the final
// path is not sufficient — a symlinked intermediate directory makes the
// final path a regular file from Lstat's point of view while its bytes live
// outside the root.
func validatePublishedArtifact(a mArtifact, root string) (string, error) {
	if a.RelativePath == "" {
		return "", errors.New("empty relative path")
	}
	if filepath.IsAbs(a.RelativePath) {
		return "", errors.New("absolute path from engine")
	}
	segs := strings.Split(filepath.ToSlash(a.RelativePath), "/")
	for _, seg := range segs {
		if seg == ".." {
			return "", errors.New("path contains a '..' segment")
		}
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("output root does not resolve: %w", err)
	}

	// Walk every intermediate directory, rejecting any component that is a
	// symlink escaping the root.
	prefix := canonicalRoot
	for _, seg := range segs[:len(segs)-1] {
		prefix = filepath.Join(prefix, seg)
		info, err := os.Lstat(prefix)
		if err != nil {
			return "", fmt.Errorf("published path missing: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err != nil {
				return "", fmt.Errorf("symlink does not resolve: %w", err)
			}
			if !withinRoot(canonicalRoot, resolved) {
				return "", fmt.Errorf("path component %q escapes output root", seg)
			}
		} else if !info.IsDir() {
			return "", fmt.Errorf("path component %q is not a directory", seg)
		}
	}

	// Final component.
	final := filepath.Join(prefix, segs[len(segs)-1])
	info, err := os.Lstat(final)
	if err != nil {
		return "", fmt.Errorf("published path missing: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(final)
		if err != nil {
			return "", fmt.Errorf("symlink does not resolve: %w", err)
		}
		if !withinRoot(canonicalRoot, resolved) {
			return "", fmt.Errorf("symlink escapes output root: %s", resolved)
		}
		if info, err = os.Stat(resolved); err != nil {
			return "", err
		}
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	return final, nil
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
