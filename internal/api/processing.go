package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/models"
)

// ProcessingService manages background audiobook processing jobs.
type ProcessingService struct {
	db             *sql.DB
	proc           *audio.Processor
	outputIndexSvc *OutputIndexService
	workers        int
	jobs           map[string]*jobState
	mu             sync.RWMutex
	workerCh       chan *models.ProcessingJob
	wg             sync.WaitGroup
	// dispatching is the set of job IDs already handed to a worker (on
	// workerCh or being processed), so the dispatcher never sends the same
	// job twice. Guarded by mu.
	dispatching map[string]struct{}
	// dispatchSig wakes the dispatcher (one slot coalesces bursts).
	dispatchSig chan struct{}
	// dispatchOnce ensures a single dispatcher goroutine even if
	// RunWorkers is called more than once.
	dispatchOnce   sync.Once
	jobRunDeadline time.Duration
	// workerStartHook (test-only, production nil) runs after the worker
	// dequeues its first job and before processing, pinning the
	// enqueue-then-reconfigure window for snapshot tests.
	workerStartHook func(jobID string)
	// runJobHook (test-only, production nil) can inject deterministic engine
	// results into the worker's normal success/failure persistence path.
	runJobHook func(context.Context, string, audio.JobFile, audio.JobRunOptions) (*audio.JobRunResult, error)
	// bookCoversMu serializes, PER BOOK, the enqueue's snapshot read against
	// a capture's snapshot write + superseded-cover prune: without it a
	// capture could prune the cover file in the gap between the enqueue's
	// loadSnapshotForQueue and its job-row insert, and the job would then
	// name a file that is gone.
	bookCoversMu sync.Map // bookID (int64) -> *sync.Mutex
	// bookCoverLockFn (test-only, production nil) lets a test wrap the
	// per-book lock acquisition (e.g. to hold the lock past a capture's
	// upsert+prune and pin the enqueue serialization). Nil = the direct
	// mutex lock below.
	bookCoverLockFn func(bookID int64) (unlock func())
}

// lockBookCover returns unlock, the per-book lock that pairs a capture's
// write+prune with the enqueue's snapshot read (finding: prune-vs-enqueue
// gap). The mutex is held for the whole critical section and is never
// reused after the first unlock, so a second call for the same book
// re-locks the same mutex instance.
func (s *ProcessingService) lockBookCover(bookID int64) (unlock func()) {
	if s.bookCoverLockFn != nil {
		return s.bookCoverLockFn(bookID)
	}
	return s.lockBookCoverDirect(bookID)
}

// lockBookCoverDirect is the per-book mutex acquisition the hook wraps.
func (s *ProcessingService) lockBookCoverDirect(bookID int64) (unlock func()) {
	v, _ := s.bookCoversMu.LoadOrStore(bookID, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// tryLockBookCover acquires the per-book mutex without blocking: it returns
// ok=false when the lock is already held, so a caller that cannot afford to
// wait (the pending-cover reaper) can defer that book to a later sweep
// instead of deadlocking against a concurrent reaper holding the same set
// of book locks. A failed attempt locks nothing.
func (s *ProcessingService) tryLockBookCover(bookID int64) (unlock func(), ok bool) {
	v, _ := s.bookCoversMu.LoadOrStore(bookID, &sync.Mutex{})
	m := v.(*sync.Mutex)
	if !m.TryLock() {
		return nil, false
	}
	return m.Unlock, true
}

type jobState struct {
	job models.ProcessingJob
	// progressSubs is the per-connection lifecycle-event fan-out: every
	// open SSE stream registers a one-slot channel before its select loop.
	// sendProgress (and finalize) fan the event out to ALL of them, so two
	// tabs streaming the same job both see "running"/"started processing"
	// — a single shared channel was single-consumer, so a second tab saw
	// nothing. Each wake is non-blocking: a slow reader is dropped, never
	// stalling the worker. Buffered one slot coalesces, and a dropped
	// terminal event is recovered by the stream's done-sync clone.
	progressSubs map[chan string]struct{}
	// progressMu guards progressSubs and closed and serializes sends against
	// finalize's channel closes.
	progressMu sync.Mutex
	// closed marks that finalize has closed every progress subscriber.
	closed bool
	// doneSync is the terminal-result broadcast that every open SSE stream
	// reads after its progress loop ends. It is a condition variable, not a
	// buffered channel, because a channel's value is single-reader: with two
	// tabs streaming one job, the first stream to finish would eat the done
	// value and the second would block. finalize reports exactly once; any
	// number of streams may await it. Pointer: a doneSync contains a
	// sync.Mutex (via its Cond) and must never be copied.
	doneSync *doneSync
	// jobCtx/cancel let the API kill the job's m4b-merge process mid-run.
	jobCtx context.Context
	cancel context.CancelFunc
	// finalized ensures the terminal progress/done signal is sent exactly once,
	// no matter how many components (cancel request, worker, timeout) finalize.
	finalized sync.Once
	// outputMu guards liveOutput/outputOffset and outputSubs. The buffer
	// holds m4b-merge stdout for an active job so a reconnecting stream can
	// recover lines it missed; the terminal row still persists the complete
	// output.
	outputMu     sync.Mutex
	liveOutput   string
	outputOffset int
	// outputSubs is the per-connection wake set: every open SSE stream
	// registers a one-slot channel before its select loop. appendOutput fans
	// the wake out to ALL of them, so two tabs streaming the same job both
	// see live output. The buffered one slot coalesces wakes — each wake
	// makes the reader resend the current full state, so a dropped
	// notification loses nothing, and a slow reader can never stall the
	// child's stdout drain.
	outputSubs map[chan struct{}]struct{}
}

// NewProcessingService creates a ProcessingService backed by the given database
// and audio processor, with the specified number of concurrent workers.
// On startup it sweeps jobs left active by a previous run: they are marked
// error and their books reset to 'pending' so they can be re-queued.
func NewProcessingService(db *sql.DB, proc *audio.Processor, numWorkers int) *ProcessingService {
	s := &ProcessingService{
		db:             db,
		proc:           proc,
		workers:        numWorkers,
		jobs:           make(map[string]*jobState),
		workerCh:       make(chan *models.ProcessingJob, 100),
		dispatching:    make(map[string]struct{}),
		dispatchSig:    make(chan struct{}, 1),
		jobRunDeadline: 4 * time.Hour,
	}
	s.sweepOrphans()
	return s
}

func (s *ProcessingService) setOutputIndexService(index *OutputIndexService) {
	s.mu.Lock()
	s.outputIndexSvc = index
	s.mu.Unlock()
}

func (s *ProcessingService) outputIndexService() *OutputIndexService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outputIndexSvc
}

// signalDispatcher wakes the dispatcher if one is running. The one-slot
// buffer coalesces bursts: a pending signal already means the dispatcher
// will rescan the DB queue, so additional enqueues need not each wake it.
// A signal sent before RunWorkers is a harmless no-op (nobody reads the
// slot yet); the dispatcher's initial scan on startup catches those jobs.
func (s *ProcessingService) signalDispatcher() {
	select {
	case s.dispatchSig <- struct{}{}:
	default:
	}
}

// sweepOrphans marks jobs that were queued/running when the service last
// exited as error, and resets their stuck 'processing' books back to the
// status the book had when the (latest) job was queued — the same
// pre-queue-status contract as the cancel path (finding: F28: one
// consistent answer across cancel and orphan-sweep). A book whose job
// predates the book_pre_status column, or that was 'pending' when queued,
// lands on 'pending' as before.
func (s *ProcessingService) recoverPersistedUpgradeJobs() {
	rows, err := s.db.Query(`
		SELECT id, COALESCE(m4b_merge_args, ''), status, COALESCE(output, '')
		FROM processing_jobs
		WHERE status IN (?, ?, ?, ?, ?)
		  AND (m4b_merge_args LIKE '%"recovery_path"%' OR m4b_merge_args LIKE '%"output_recovery_path"%')`,
		jobStatusQueued, jobStatusRunning, jobStatusError, jobStatusCancelled, jobStatusDone,
	)
	if err != nil {
		log.Printf("orphan media recovery: query jobs: %v", err)
		return
	}
	type recoveryJob struct {
		id, args, status, output string
	}
	var jobs []recoveryJob
	for rows.Next() {
		var job recoveryJob
		if err := rows.Scan(&job.id, &job.args, &job.status, &job.output); err != nil {
			log.Printf("orphan media recovery: read job: %v", err)
			rows.Close()
			return
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Printf("orphan media recovery: iterate jobs: %v", err)
		return
	}
	if err := rows.Close(); err != nil {
		log.Printf("orphan media recovery: close jobs: %v", err)
		return
	}
	for _, job := range jobs {
		var args jobArgs
		if err := json.Unmarshal([]byte(job.args), &args); err != nil {
			log.Printf("orphan media recovery: decode job %s: %v", job.id, err)
			continue
		}
		if args.Upgrade == nil {
			continue
		}
		if job.status == jobStatusDone {
			if err := retireUpgradeJobBackups(job.id, &args); err != nil {
				log.Printf("orphan media recovery: retire completed job %s: %v", job.id, err)
			}
			continue
		}
		note, recoverErr := recoverUpgradeJobMedia(job.id, &args, job.status == jobStatusRunning)
		if job.status != jobStatusQueued && job.status != jobStatusRunning {
			if recoverErr != nil {
				log.Printf("orphan media recovery: retry job %s: %v", job.id, recoverErr)
			}
			continue
		}
		var details []string
		if note != "" {
			details = append(details, note)
		}
		if recoverErr != nil {
			details = append(details, recoverErr.Error())
		}
		if len(details) == 0 {
			continue
		}
		output := strings.TrimRight(job.output, "\n") + "\n\nMedia recovery: " + strings.Join(details, "; ")
		if _, err := s.db.Exec("UPDATE processing_jobs SET output = ? WHERE id = ? AND status IN (?, ?)", output, job.id, jobStatusQueued, jobStatusRunning); err != nil {
			log.Printf("orphan media recovery: record job %s: %v", job.id, err)
		}
	}
}

func (s *ProcessingService) sweepOrphans() {
	s.recoverPersistedUpgradeJobs()
	res, err := s.db.Exec(
		"UPDATE processing_jobs SET status = ?, error = ?, completed_at = datetime('now') WHERE status IN (?, ?)",
		jobStatusError, "orphaned: service restarted while job was active", jobStatusQueued, jobStatusRunning,
	)
	if err != nil {
		log.Printf("orphan job sweep: %v", err)
		return
	}
	n, _ := res.RowsAffected()
	// (book, pre-queue status) pairs of the swept jobs, so only their stuck
	// books are reset — to the status the newest swept job recorded.
	type bookReset struct {
		bookID int64
		pre    string
	}
	var resets []bookReset
	// rowid (monotonic insert order) picks the NEWEST swept job per book;
	// queue_seq is NULL for pre-dispatcher rows, so it cannot order them.
	rows, err := s.db.Query(`
		SELECT j.book_id, j.book_pre_status
		FROM processing_jobs j
		JOIN (
			SELECT book_id, MAX(rowid) AS newest
			FROM processing_jobs
			WHERE status = ? AND book_id IS NOT NULL AND error = ?
			GROUP BY book_id
		) l ON l.book_id = j.book_id AND l.newest = j.rowid
		WHERE j.status = ? AND j.book_id IS NOT NULL AND j.error = ?`,
		jobStatusError, "orphaned: service restarted while job was active",
		jobStatusError, "orphaned: service restarted while job was active",
	)
	if err == nil {
		for rows.Next() {
			var r bookReset
			var pre sql.NullString
			if rows.Scan(&r.bookID, &pre); err != nil {
				log.Printf("orphan job sweep: read reset: %v", err)
				break
			}
			if pre.Valid && pre.String != "" {
				r.pre = pre.String
			} else {
				// Pre-column row (or empty pre-status): keep the historic
				// behavior for books stuck in 'processing' after a restart.
				r.pre = "pending"
			}
			resets = append(resets, r)
		}
		rows.Close()
	}
	for _, r := range resets {
		s.db.Exec("UPDATE books SET status = ?, status_message = '' WHERE id = ? AND status = 'processing'", r.pre, r.bookID)
	}
	if n > 0 {
		log.Printf("orphan job sweep: marked %d job(s) as error, reset %d stuck book(s) to their pre-queue status", n, len(resets))
	}
}

// RunWorkers starts the dispatcher and the worker goroutines. The dispatcher
// is the SOLE producer of workerCh (finding: F7): it pulls 'queued' jobs from
// the durable DB queue in queue_seq order and hands each to a free worker, so
// QueueJob never blocks on a full channel and a large bulk action enqueues
// instantly. numWorkers < 1 (the "use all cores" convention for m4b-merge)
// would otherwise spawn no workers and leave every job queued forever, so it
// is clamped to at least one.
func (s *ProcessingService) RunWorkers(ctx context.Context, numWorkers int) {
	if numWorkers < 1 {
		numWorkers = 1
	}

	// One dispatcher per service, even if RunWorkers is called twice.
	s.dispatchOnce.Do(func() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.dispatch(ctx)
		}()
	})

	for range numWorkers {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for {
				select {
				case job, ok := <-s.workerCh:
					if !ok {
						return
					}
					// Skip jobs cancelled while still queued: the per-job
					// context is already done and the cancel request set the
					// terminal status in the DB. Finalize so any open stream
					// closes, then drop the in-memory state (terminal jobs are
					// readable from the DB).
					if st := s.GetJob(job.ID); st != nil && st.jobCtx != nil && st.jobCtx.Err() != nil {
						st.finalize(cancelledProgressMsg, nil)
						s.forgetJob(job.ID)
						s.signalDispatcher()
						continue
					}
					if s.workerStartHook != nil {
						s.workerStartHook(job.ID)
					}
					s.processJob(ctx, job)
					// The job is terminal: forgetJob cleared the in-flight
					// set; wake the dispatcher to pull the next job (if any).
					s.signalDispatcher()
				case <-ctx.Done():
					return
				}
			}
		}()
	}
}

// dispatch is the worker-refill loop (finding: F7). It is the only code that
// sends on workerCh. It runs continuously (no drain-and-stop, which would
// re-introduce the blocking-send problem when the queue is deep), pulling
// the oldest queued DB job that has not already been handed to a worker and
// sending it — blocking only while a worker is busy, which is exactly the
// case where a slot is about to free.
func (s *ProcessingService) dispatch(ctx context.Context) {
	// The initial scan covers jobs queued before RunWorkers started.
	s.pump(ctx)
	for {
		select {
		case <-s.dispatchSig:
			s.pump(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// pump moves as many queued DB jobs onto workerCh as there are free slots,
// oldest (queue_seq) first. It blocks on the channel send only when every
// worker is busy — the normal, expected case — and re-scans on each delivery
// so a burst of free slots drains the backlog in order.
func (s *ProcessingService) pump(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		job := s.nextQueuedJob()
		if job == nil {
			return
		}
		s.markDispatched(job.ID)
		select {
		case s.workerCh <- job:
		case <-ctx.Done():
			s.markUndispatched(job.ID)
			return
		}
	}
}

// nextQueuedJob returns the oldest 'queued' job not already dispatched, or
// nil when the backlog is empty. The NOT IN dispatching set is enforced in
// Go (the set is small: at most workers + in-flight channel depth) so the
// query stays a plain indexed ORDER BY.
func (s *ProcessingService) nextQueuedJob() *models.ProcessingJob {
	s.mu.RLock()
	seen := make(map[string]struct{}, len(s.dispatching))
	for id := range s.dispatching {
		seen[id] = struct{}{}
	}
	s.mu.RUnlock()

	rows, err := s.db.Query(
		"SELECT id, book_id, m4b_merge_args, status, action, detail, output, error, output_file, started_at, completed_at, created_at, COALESCE(book_pre_status, '') FROM processing_jobs WHERE status = ? ORDER BY queue_seq ASC",
		jobStatusQueued,
	)
	if err != nil {
		log.Printf("dispatcher: query queued jobs: %v", err)
		return nil
	}
	defer rows.Close()

	for rows.Next() {
		var job models.ProcessingJob
		var mergeArgs, preStatus sql.NullString
		if err := rows.Scan(&job.ID, &job.BookID, &mergeArgs, &job.Status, &job.Action,
			&job.Detail, &job.Output, &job.Error, &job.OutputFile, &job.StartedAt,
			&job.CompletedAt, &job.CreatedAt, &preStatus); err != nil {
			log.Printf("dispatcher: scan queued job: %v", err)
			return nil
		}
		if _, ok := seen[job.ID]; ok {
			continue
		}
		job.M4bMergeArgs = mergeArgs.String
		if preStatus.Valid {
			job.BookPreStatus = preStatus
		}
		return &job
	}
	if err := rows.Err(); err != nil {
		log.Printf("dispatcher: queued rows: %v", err)
		return nil
	}
	return nil
}

// markDispatched records that jobID has been handed to a worker.
func (s *ProcessingService) markDispatched(id string) {
	s.mu.Lock()
	s.dispatching[id] = struct{}{}
	s.mu.Unlock()
}

// markUndispatched removes jobID from the in-flight set so the dispatcher
// may hand it to a worker again.
func (s *ProcessingService) markUndispatched(id string) {
	s.mu.Lock()
	delete(s.dispatching, id)
	s.mu.Unlock()
}

// errActiveJobForBook is returned when the book already has a queued or
// running job, so the client gets a 409 instead of a duplicate process.
var (
	errActiveJobForBook            = errors.New("book already has an active job")
	errUpgradeReviewStale          = errors.New("upgrade review inputs changed; review the updated candidates")
	errUpgradeDestinationCollision = errors.New("selected books resolve to the same output destination")
)

// queueDestination carries a request's resolved per-queue destination
// overrides into QueueJob. Both fields are the EFFECTIVE value for this
// request (a profile already resolved against the globals, or an explicit
// override): blank means "inherit the live global at enqueue time", and
// QueueJob freezes the final triple into the job args.
type queueDestination struct {
	OutputDirOverride  string
	PathFormatOverride string
	InputRootOverride  string
	ReprocessInput     *movedSourceProvenance
	// OutputProfileID/OutputProfileName are the request's selected output
	// profile frozen for the webhook binding (issue #541): nil/"" for
	// global and explicit-override jobs.
	OutputProfileID   *int64
	OutputProfileName string
	// ArchivedInputs carries the verified completed-directory inputs for a
	// queue request whose source path no longer held audio (#593). It is
	// per-book provenance, not a destination: QueueBatch sets it from the
	// request's own pre-pass.
	ArchivedInputs *archivedInputs
}

// archivedInputs is a queue fallback's frozen record: the request's source
// path and the rooted, identity-verified completed-directory location of
// every input it resolved. SourcePath binds the record to that source so a
// later queue attempt for the same source can reuse it instead of trusting a
// fresh basename match; the worker re-verifies every identity before the
// engine runs.
type archivedInputs struct {
	SourcePath string                  `json:"source_path"`
	Inputs     []movedSourceProvenance `json:"inputs"`
}

// jobArgs is the typed payload stored in a job's m4b_merge_args. The
// destination fields are a fully-resolved queue-time snapshot for EVERY job
// (profile-backed, explicitly overridden, AND plain global jobs: effective
// directory + format + completed directory, blank overrides inherited from
// the globals at queue time) — no job runs on worker-time global settings.
type jobArgs struct {
	SrcPaths []string `json:"src_paths"`
	// ReprocessInput records the verified moved output used as this job's input.
	// It is separate from MovedSource, which records this job's new output.
	ReprocessInput *movedSourceProvenance `json:"reprocess_input,omitempty"`
	// MovedSource records this job's moved output for the next reprocess.
	MovedSource *movedSourceProvenance `json:"moved_source,omitempty"`
	// ArchivedInputs records that this job's inputs were resolved from a
	// completed directory rather than the request's source path (queue
	// fallback, #593): the source they were resolved for and each verified
	// input location. The worker re-verifies every input identity, and a
	// later queue attempt for the same source reuses the record.
	ArchivedInputs *archivedInputs `json:"archived_inputs,omitempty"`
	// InputRoot freezes the configured source tree that authorizes non-copy
	// finalization for this job.
	InputRoot string `json:"input_root,omitempty"`
	// MovedSourcePath is retained for path-only rows written by earlier branch builds.
	MovedSourcePath string `json:"moved_source_path,omitempty"`
	// OutputDir is the effective absolute output root FROZEN AT ENQUEUE
	// TIME: the global value is resolved and serialized here for every
	// job, so a settings change after enqueue cannot redirect a queued
	// job. No omitempty: a post-cutover row always carries the resolved
	// value ("" only ever means a pre-cutover legacy row, which the
	// worker refuses before running).
	OutputDir string `json:"output_dir"`
	// OutputScheme is the effective relative path format frozen at
	// enqueue time ("" = pre-cutover legacy row only).
	OutputScheme string `json:"output_scheme"`
	// OutputProfileID is the saved output profile the job was queued
	// with (issue #541): the webhook binding an outbox event carries.
	// Nil for global and explicit-override jobs, and for rows queued
	// before this change (treated as global).
	OutputProfileID *int64 `json:"output_profile_id,omitempty"`
	// OutputProfileName is the frozen profile name for the event payload.
	OutputProfileName string `json:"output_profile_name,omitempty"`
	// CompletedDir is the engine's move-on-success source directory,
	// frozen at enqueue time ("" = disabled).
	CompletedDir string `json:"completed_dir,omitempty"`
	// Snapshot is the authoritative capture the job runs on: the effective
	// metadata, the engine identity it was captured under, and the immutable
	// chapter/artwork references. Non-nil for jobs queued after the
	// cutover; nil (snapshot_version 0) for legacy rows, which the worker
	// refuses with an explicit re-preview/requeue path rather than guessing.
	Snapshot *snapshotJSON     `json:"snapshot,omitempty"`
	Upgrade  *upgradeJobAction `json:"upgrade,omitempty"`
}

func (a *jobArgs) outputDestination() (dir, scheme string) {
	dir, scheme = a.OutputDir, a.OutputScheme
	if a.Upgrade != nil {
		if a.Upgrade.OutputRootOverride != "" {
			dir = a.Upgrade.OutputRootOverride
		}
		if a.Upgrade.PathFormatOverride != "" {
			scheme = a.Upgrade.PathFormatOverride
		}
	}
	return dir, scheme
}

// errNoSnapshotForBook is the pre-enqueue refusal for a book that has no
// authoritative capture row. The operator path is re-match (or re-save) the
// book so its selection is captured; the message says exactly that.
var errNoSnapshotForBook = errors.New("book has no captured metadata snapshot; re-match the book before processing")

// snapshotVersionCurrent is the durable snapshot schema version written at
// queue time. v1 is the authoritative-snapshot shape (effective metadata +
// engine identity + chapter/cover references).
const snapshotVersionCurrent = 1

// loadSnapshotForQueue reads the book's authoritative capture and pairs it
// with the CURRENT engine identity — the identity the job must report back,
// and the gate the worker re-checks before execution. A missing engine
// identity (capabilities not verified) is a hard error: a job captured under
// an unknown resolver must not queue.
//
// The write-selection half of the freeze comes from que, the caller's ONE
// atomic settings read (write selection AND destination globals): freezing
// the two halves from separate reads would let a settings save land between
// them and tear the job into a mixed generation. The caller (QueueJob)
// takes the single read and uses it for BOTH the selection freeze here and
// the destination freeze in the job args.
func (s *ProcessingService) loadSnapshotForQueue(bookID int64, que audio.QueueSnapshot) (*snapshotJSON, error) {
	caps := s.proc.Capabilities()
	if caps == nil {
		return nil, errors.New("engine capabilities not verified; cannot capture a job snapshot")
	}
	snap, err := loadBookSnapshot(s.db, bookID)
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, nil
	}
	// The per-book manual overrides (B3) layer ON TOP of the catalog
	// capture at queue time: the job's effective metadata is the capture
	// with the operator's edited values / cleared fields / custom
	// cover / chapter list applied, and the policies the override forces
	// (explicit clears, the cover/chapter pins) freeze into the frozen
	// write selection so a queued job's intent cannot drift under a later
	// edit, catalog re-match, or settings change. The CATALOG ROW itself
	// is untouched (it stays the pure capture, re-taken on match/save).
	ov, err := loadBookMetadataOverride(s.db, bookID)
	if err != nil {
		return nil, err
	}
	eff, pins := applyMetadataOverride(snap, ov)
	snap = &eff
	// The book's per-book upstream override (2e) freezes onto the job's
	// write selection BEFORE the settings-derived selection is built: a
	// non-NULL override wins over the global setting; NULL falls back to
	// it. The override column is read once here so the freeze and the
	// settings freeze below share one value.
	var bookUpstream *bool
	var up sql.NullInt64
	if err := s.db.QueryRow("SELECT upstream_override FROM books WHERE id = ?", bookID).Scan(&up); err != nil {
		// A query/scan failure is NOT the same as SQL NULL: a book that
		// explicitly opted out must not silently queue under the global
		// default-on policy. Stop the enqueue and report the read failure.
		return nil, fmt.Errorf("read upstream override for book %d: %w", bookID, err)
	}
	if up.Valid {
		b := up.Int64 != 0
		bookUpstream = &b
	}
	// The per-field write selection is FROZEN AT QUEUE TIME (#518): the
	// saved operator preference at this instant becomes part of the job's
	// immutable snapshot, exactly like the output destination. A settings
	// change after enqueue cannot alter this job's writes; the next job
	// picks up the new selection. A nil (default) selection is omitted so
	// legacy and default jobs stay byte-identical to the pre-selection
	// shape, and the worker derives the all-supported-available baseline.
	// The selection AND the destination globals both come from the ONE
	// atomic read above (que): freezing the two halves from separate
	// reads would let a settings save tear the pair into a mixed
	// generation.
	fields, chapters := que.Fields, que.Chapters
	out := &snapshotJSON{
		Version:  snapshotVersionCurrent,
		Engine:   audio.EngineIdentity{SchemaVersion: caps.SchemaVersion, ResolverVersion: caps.ResolverVersion},
		Snapshot: *snap,
	}
	if fields != nil {
		// The frozen list is NORMALIZED (trimmed, blank entries dropped,
		// de-duped) BEFORE the none-selected and cover derivations: a
		// legacy or hand-written row with padded names (" title ") or an
		// all-blank list would otherwise freeze the wrong policy, while
		// the worker's buildEngineJob normalizes again and honors the
		// trimmed names. Normalizing here keeps queue-time policy and
		// run-time policy derived from the same effective list.
		frozen, nerr := audio.NormalizeSelectableFields(*fields)
		if nerr != nil {
			return nil, nerr
		}
		// Cover and chapters follow the frozen selection: an explicit
		// selection is the operator's per-field decision, and a none
		// selection (empty list) means NO embedded tag/cover/chapter
		// mutation — preserve on both non-scalar paths, no generated
		// chapter sidecar. The freeze records that INTENT; buildEngineJob
		// degrades a preserve the engine cannot honor (any merge or
		// transcode) to clear when the job is assembled.
		// Naming is unaffected: the engine always
		// resolves the effective metadata for the path.
		noneSelected := len(frozen) == 0
		cover := audio.WritePolicyValueWrite
		if noneSelected || !slicesContains(frozen, audio.FieldCover) {
			cover = audio.WritePolicyValuePreserve
		}
		jobChapters := chapters
		if noneSelected {
			jobChapters = audio.ChaptersPolicyValuePreserve
		}
		// frozen must stay NON-NIL for the none-selected case: the empty
		// selection ("write nothing") is load-bearing, and
		// append([]string(nil)) of an empty source yields a nil slice
		// that marshals to JSON null — which the worker then reads back
		// as the default all-supported-available baseline, silently
		// writing every field. NormalizeSelectableFields returns a fresh
		// (non-nil, possibly empty) slice, and the copy below keeps a
		// later mutation of the live selection away from the frozen job.
		frozenCopy := make([]string, len(frozen))
		copy(frozenCopy, frozen)
		out.Selection = &WriteSelection{
			Fields:   frozenCopy,
			Cover:    cover,
			Chapters: jobChapters,
		}
	} else if chapters != audio.ChaptersPolicyValueWrite {
		// The chapter policy is an independent setting (#518): a non-
		// default chapter policy must freeze into the job even when the
		// scalar fields use the default (nil) selection. Fields stays nil
		// (the all-supported-available scalar baseline) and the cover
		// keeps its default write policy; only the chapter policy is
		// pinned to the saved preference. A default-chapters nil selection
		// stays omitted so legacy and default jobs keep their pre-
		// selection shape.
		out.Selection = &WriteSelection{
			Fields:   nil,
			Cover:    audio.WritePolicyValueWrite,
			Chapters: chapters,
		}
	}
	// Upstream-only and extra atoms are global settings that must freeze
	// into the job even when the scalar fields use the default (nil)
	// selection: with upstream-only defaulting ON, an omitted Selection
	// would leave buildEngineJob unable to see the frozen policy, and an
	// unavailable subtitle would stay preserve instead of being cleared.
	// A non-nil UpstreamOnly (even an explicit false) or a non-default
	// ExtraAtoms materializes a Selection, keeping Fields nil so the
	// all-supported-available scalar baseline still applies. Already-
	// queued jobs carry no upstream_only key, so they keep deriving their
	// policy the old way — a deployment does not change a queued job's
	// behavior.
	// The per-book override wins; otherwise the frozen setting from the
	// ONE atomic read (que). A settings save that lands between the
	// snapshot capture and this freeze must not alter the job: the nil
	// resolution reads ONLY que, never the live processor — reading the
	// live value here would let a save landing in that window freeze a
	// newer setting than the captured snapshot generation.
	upstream := bookUpstream
	if upstream == nil {
		upstream = que.UpstreamOnly
	}
	// The documented default is ON: a nil setting (no per-book override
	// and no frozen value) means the effective default, which is true.
	// Freeze it explicitly so buildEngineJob sees the frozen policy and
	// an unavailable subtitle is cleared, not preserved.
	if upstream == nil {
		t := true
		upstream = &t
	}
	extraClear := que.ExtraAtoms == "clear"
	if upstream != nil || extraClear {
		if out.Selection == nil {
			out.Selection = &WriteSelection{
				Fields:   nil,
				Cover:    audio.WritePolicyValueWrite,
				Chapters: audio.ChaptersPolicyValueWrite,
			}
		}
		out.Selection.UpstreamOnly = upstream
		if que.ExtraAtoms == "clear" {
			out.Selection.ExtraAtoms = "clear"
		}
	}
	// The editor's per-book pins (B3) override the settings-derived
	// selection on the frozen job: a cleared scalar runs under "clear"
	// regardless of the selection, a custom cover/chapter list forces its
	// policy, and a pin can FORCE a selection the settings default would
	// omit (a nil selection gains a Selection just to carry the pins —
	// the pins are the operator's explicit per-book intent and must
	// survive the job's lifetime).
	if pins != nil {
		if out.Selection == nil {
			out.Selection = &WriteSelection{
				Fields:   nil,
				Cover:    audio.WritePolicyValueWrite,
				Chapters: audio.ChaptersPolicyValueWrite,
			}
		}
		if pins.Cover != nil {
			out.Selection.Cover = *pins.Cover
			if *pins.Cover == "write_url" {
				out.Selection.CoverURL = ov.CoverURL
			}
		}
		if pins.Chapters != nil {
			out.Selection.Chapters = *pins.Chapters
		}
		if pins.Scalars != nil {
			s := *pins.Scalars
			put := func(key, val string) {
				if out.Selection.ScalarPins == nil {
					out.Selection.ScalarPins = map[string]string{}
				}
				out.Selection.ScalarPins[key] = val
			}
			if s.Title != "" {
				put("title", s.Title)
			}
			if s.Subtitle != "" {
				put("subtitle", s.Subtitle)
			}
			if s.Authors != "" {
				put("authors", s.Authors)
			}
			if s.Narrators != "" {
				put("narrators", s.Narrators)
			}
			if s.Series != "" {
				put("series", s.Series)
			}
			if s.Description != "" {
				put("description", s.Description)
			}
			if s.Genres != "" {
				put("genres", s.Genres)
			}
			if s.Year != "" {
				put("year", s.Year)
			}
			if s.Publisher != "" {
				put("publisher", s.Publisher)
			}
		}
	}
	return out, nil
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// buildQueueArgs performs the per-book queue-time work — input validation,
// the authoritative snapshot load, the active-job fast-path guard, and the
// destination freeze — without touching the DB, so QueueJob and QueueBatch
// share it and a batch freezes every job from ONE settings instant.
// bookQue is the caller's atomic settings read (queue-time selection and
// destination globals).
func (s *ProcessingService) buildQueueArgs(bookID int64, srcPaths []string, opts queueDestination, bookQue audio.QueueSnapshot) (*snapshotJSON, *jobArgs, sql.NullString, error) {
	// Queue-time validation: m4b-merge only accepts .mp3/.m4a/.m4b. The
	// broader IsAudioFile set (covers, discovery, browsing) must not feed a
	// job the engine would reject mid-run, so unsupported containers are
	// refused here with a clear message (finding: F22).
	if unsupported := firstUnsupportedMergePath(srcPaths); unsupported != "" {
		return nil, nil, sql.NullString{}, fmt.Errorf("unsupported input format %q: m4b-merge accepts .mp3, .m4a, .m4b only", unsupported)
	}

	// The authoritative snapshot is a HARD prerequisite: a job runs on the
	// operator's captured selection, never on a worker-time lookup. A book
	// with no capture row (a historical row not yet matched/edited through
	// the new flow) is refused here with an explicit re-match/re-preview
	// path — never guessed, never silently run under a guessed schema.
	var snap *snapshotJSON
	if bookID > 0 {
		captured, err := s.loadSnapshotForQueue(bookID, bookQue)
		if err != nil {
			return nil, nil, sql.NullString{}, fmt.Errorf("load snapshot for queue: %w", err)
		}
		if captured == nil {
			return nil, nil, sql.NullString{}, errNoSnapshotForBook
		}
		snap = captured
	}

	// The active-job guard is the advisory fast path (a clean 409 with no
	// wasted UUID); the atomic INSERT is the authoritative one, so two
	// concurrent enqueues for the same book cannot BOTH pass and both insert.
	if bookID > 0 && s.hasActiveJobForBook(bookID) {
		return nil, nil, sql.NullString{}, errActiveJobForBook
	}

	// The book's pre-queue status, stored on the job so a RUNNING-job cancel
	// can restore it instead of hard-coding 'matched' (finding: F28).
	var bookPreStatus sql.NullString
	if bookID > 0 {
		if err := s.db.QueryRow("SELECT status FROM books WHERE id = ?", bookID).Scan(&bookPreStatus); err != nil {
			bookPreStatus = sql.NullString{}
		}
	}

	// Freeze the COMPLETE destination at enqueue time for every job —
	// profile-backed, explicitly overridden, AND plain global jobs: the
	// effective output root, relative path format, and completed directory
	// are resolved NOW (override/profile wins, blank inherits the live
	// global) and serialized into the job args. processJob consumes only
	// these queued values, never the live SettingsSnapshot, so a settings
	// change after enqueue cannot redirect, reformat, or re-complete a job
	// that is already in the queue. An empty effective destination is a
	// misconfiguration the operator must fix, so it is refused here with a
	// clear message instead of surfacing deep in a worker.
	args := &jobArgs{SrcPaths: srcPaths, Snapshot: snap, InputRoot: strings.TrimSpace(bookQue.InputRoot), ReprocessInput: opts.ReprocessInput, ArchivedInputs: opts.ArchivedInputs}
	if override := strings.TrimSpace(opts.InputRootOverride); override != "" {
		args.InputRoot = override
	}
	effRoot := strings.TrimSpace(opts.OutputDirOverride)
	if effRoot == "" {
		effRoot = strings.TrimSpace(bookQue.OutputDir)
	}
	if effRoot == "" {
		return nil, nil, sql.NullString{}, errors.New("output directory is not set (set the global output directory)")
	}
	if abs, aerr := filepath.Abs(effRoot); aerr == nil {
		effRoot = abs
	}
	effFormat := strings.TrimSpace(opts.PathFormatOverride)
	if effFormat == "" {
		effFormat = strings.TrimSpace(bookQue.PathFormat)
	}
	if effFormat == "" {
		return nil, nil, sql.NullString{}, errors.New("output path format is not set (set the global path format)")
	}
	// The INHERITED global format is validated here too, not only an
	// explicit override: a stored {asin} (global or inherited) must fail
	// at enqueue with a clear diagnosis, never only deep in a job run.
	if err := audio.ValidateRelativePathFormat(effFormat); err != nil {
		return nil, nil, sql.NullString{}, fmt.Errorf("output path format: %w", err)
	}
	args.OutputDir = effRoot
	args.OutputScheme = effFormat
	args.OutputProfileID = opts.OutputProfileID
	args.OutputProfileName = opts.OutputProfileName
	args.CompletedDir = strings.TrimSpace(bookQue.CompletedDir)
	return snap, args, bookPreStatus, nil
}

// QueueJob creates a processing job, persists it to the DB, and enqueues it.
// opts carries the resolved destination snapshot for profile-backed
// requests; the zero value preserves the global-settings behavior.
// batchID is the queue request's identity ("" for callers that enqueue
// without one, e.g. pre-batch tests): every job one request enqueues
// shares it, so the queue page can report one request's outcome as one
// batch even when the next request lands before this one's rows separate.
func (s *ProcessingService) QueueJob(ctx context.Context, bookID int64, srcPaths []string, opts queueDestination, batchID string) (string, error) {
	// queueQue is the ONE atomic settings read (write selection +
	// destination globals) the job freezes from: both halves must come
	// from the same instant, so a settings save landing between two
	// separate reads can never tear the frozen pair into a mixed
	// generation.
	queueQue := s.proc.QueueSnapshot()
	// Per-book lock held across the read→insert critical section (defer
	// runs at function end, past the atomic INSERT below): a capture's
	// snapshot write + superseded-cover prune must not interleave here,
	// or it could delete the cover file this job is about to name while
	// the active-job count is still zero (finding: prune vs enqueue).
	if bookID > 0 {
		defer s.lockBookCover(bookID)()
	}
	snap, args, bookPreStatus, err := s.buildQueueArgs(bookID, srcPaths, opts, queueQue)
	if err != nil {
		return "", err
	}
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("serialize job args: %w", err)
	}

	id := uuid.New().String()
	job := &models.ProcessingJob{
		ID:            id,
		BookID:        sql.NullInt64{Int64: bookID, Valid: true},
		M4bMergeArgs:  string(argsJSON),
		Action:        "merge",
		Status:        "queued",
		Error:         nil,
		OutputFile:    nil,
		StartedAt:     nil,
		CompletedAt:   nil,
		BookPreStatus: bookPreStatus,
	}
	if batchID != "" {
		job.BatchID = &batchID
	}

	snapshotVersion := 0
	if snap != nil {
		snapshotVersion = snap.Version
	}

	// Atomic enqueue: the INSERT only lands when the book has no queued/
	// running job (finding: F5). RowsAffected()==0 means a concurrent
	// enqueue won the race — translate the losing write to the same 409 the
	// fast path returns, so the HTTP contract is identical.
	res, err := s.db.Exec(
		`INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, action, book_pre_status, batch_id, queue_seq, snapshot_version)
		 SELECT ?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(queue_seq), 0) + 1 FROM processing_jobs), ?
		 WHERE ? = 0 OR NOT EXISTS (
		     SELECT 1 FROM processing_jobs
		     WHERE book_id = ? AND status IN (?, ?))`,
		job.ID, job.BookID.Int64, job.M4bMergeArgs, job.Status, job.Action, job.BookPreStatus, job.BatchID,
		snapshotVersion, bookID, job.BookID.Int64, jobStatusQueued, jobStatusRunning,
	)
	if err != nil {
		return "", fmt.Errorf("insert processing job: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errActiveJobForBook
	}

	// The per-job context is cancelable from the API (POST /jobs/:id/cancel)
	// so a running m4b-merge process can be killed mid-flight. It is derived
	// from Background, not the request context, because the job outlives the
	// request that queued it.
	jobCtx, jobCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.jobs[id] = &jobState{
		job:          *job,
		progressSubs: make(map[chan string]struct{}),
		doneSync:     newDoneSync(),
		jobCtx:       jobCtx,
		cancel:       jobCancel,
		outputSubs:   make(map[chan struct{}]struct{}),
	}
	s.mu.Unlock()

	// The book is intentionally NOT flipped to 'processing' here: the
	// transition happens when a worker starts the job (processJob). A queued
	// job is a promise, not work — cancelling it then requires no book
	// status rollback, and the UI never shows a book as 'processing' while
	// the job is still queued. (Pre-queued status 'matched'/'pending' is
	// captured above on the job for the cancel-restore path.)
	//
	// Enqueue is NON-blocking (finding: F7): the DB queue is the backlog.
	// The dispatcher (started by RunWorkers) is the sole producer of
	// workerCh — it pulls 'queued' rows in queue_seq order as slots free,
	// so a 1000-book bulk action returns job IDs immediately instead of
	// blocking the HTTP request until workers drain. Signalling is
	// non-blocking (one slot coalesces a burst of enqueues).
	s.signalDispatcher()
	return id, nil
}

// queueBatchItem is one book's entry in a QueueBatch request: the source
// paths the caller's pre-pass already resolved to a non-empty audio list.
type queueBatchItem struct {
	BookID   int64
	SrcPaths []string
	// ArchivedInputs is the verified completed-directory record for an item
	// whose inputs the pre-pass resolved after the source path stopped
	// holding audio (#593). Nil for an ordinary queue item.
	ArchivedInputs *archivedInputs
	Source         string
	ExpectedArgs   *jobArgs
	Upgrade        *upgradeJobAction
}

// QueueBatch enqueues every (bookID, srcPaths) pair as ONE request's batch:
// all inserts AND the batch closure (batch_closed = 1) land in a single
// transaction, so the dispatcher can never observe a partial batch — no
// request's work is half-visible to workers, and a mid-batch failure rolls
// the whole request back with zero accepted jobs.
//
// Visibility order: the rows are committed together with the closure, and
// the dispatcher signal is sent only AFTER the commit, so the dispatcher's
// queue scan cannot run ahead of the closure write (finding: partial batch).
//
// The caller performs the pre-pass that determines the item list (input
// files, unsupported formats); the per-book checks QueueJob runs (snapshot
// load, active-job guard, destination freeze) run here for EVERY item,
// before ANY insert, from ONE settings instant (queueQue) and under each
// book's per-book lock (the same prune-vs-enqueue contract as QueueJob).
// The per-item INSERT is the same atomic statement QueueJob uses, so the
// authoritative active-job guard (RowsAffected()==0) still catches a
// concurrent enqueue that lands between the pre-pass and this transaction
// — that book's whole request is rejected, never half-queued.
func (s *ProcessingService) QueueBatch(ctx context.Context, batchID string, opts queueDestination, queueQue audio.QueueSnapshot, items []queueBatchItem) ([]string, error) {
	ids := make([]string, len(items))
	// A batchless call (an empty batchID) queues one-off jobs without a
	// request identity, matching the single-job QueueJob row shape. Reprocess
	// uses it so a reviewed single job keeps its NULL batch_id.
	var batchRef *string
	if batchID != "" {
		batchRef = &batchID
	}

	// Prepare every job BEFORE opening the transaction: the snapshot reads,
	// the active-job fast path, and the destination freeze are the checks a
	// per-item QueueJob would run, and a failure rejects the whole request
	// with zero rows written.
	type prepared struct {
		id      string
		args    string
		bookID  int64
		batchID *string
		pre     sql.NullString
		ver     int
	}
	preparedJobs := make([]prepared, 0, len(items))
	// Per-book locks are held for the whole prepare→insert critical section
	// (released in reverse order when this function returns), so a capture's
	// snapshot write + superseded-cover prune cannot interleave per book.
	// They are acquired in SORTED id order (not request order): two
	// concurrent batches naming the same book ids in opposite request
	// orders would otherwise take the same locks in opposite orders and
	// deadlock.
	bookIDs := make([]int64, 0, len(items))
	seen := make(map[int64]struct{}, len(items))
	for i := range items {
		id := items[i].BookID
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		bookIDs = append(bookIDs, id)
	}
	sort.Slice(bookIDs, func(i, j int) bool { return bookIDs[i] < bookIDs[j] })
	unlocks := make([]func(), 0, len(bookIDs))
	for _, id := range bookIDs {
		unlocks = append(unlocks, s.lockBookCover(id))
	}
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()

	for i := range items {
		item := &items[i]
		itemOpts := opts
		if item.ArchivedInputs != nil {
			itemOpts.ArchivedInputs = item.ArchivedInputs
		}
		snap, args, bookPreStatus, err := s.buildQueueArgs(item.BookID, item.SrcPaths, itemOpts, queueQue)
		if err != nil {
			return nil, err
		}
		if item.ExpectedArgs != nil {
			expectedJSON, err := json.Marshal(item.ExpectedArgs)
			if err != nil {
				return nil, fmt.Errorf("serialize reviewed job args: %w", err)
			}
			currentJSON, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("serialize current job args: %w", err)
			}
			if string(expectedJSON) != string(currentJSON) {
				return nil, errUpgradeReviewStale
			}
		}
		id := uuid.New().String()
		args.Upgrade = item.Upgrade
		if args.Upgrade != nil {
			assignUpgradeRecoveryPaths(id, args.Upgrade)
		}
		argsJSON, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("serialize job args: %w", err)
		}
		ver := 0
		if snap != nil {
			ver = snap.Version
		}
		preparedJobs = append(preparedJobs, prepared{
			id:      id,
			args:    string(argsJSON),
			bookID:  item.BookID,
			batchID: batchRef,
			pre:     bookPreStatus,
			ver:     ver,
		})
	}

	// Register the in-memory job state (progress/cancel fan-out) for every
	// job BEFORE the rows become claimable: a row is claimable the instant
	// the transaction commits, and the dispatcher pump may claim it in the
	// same instant. A claimed job whose state is not yet registered would
	// run without a cancellation context (a cancel could not then stop its
	// engine process), and a job that finishes before registration would
	// leave a stale map entry after forgetJob. The same ordering the
	// single-job QueueJob path uses (state registered, THEN the row
	// becomes claimable) is what a batch must preserve — so the map write
	// lands UNDER s.mu before tx.Commit, and a failed commit removes the
	// registrations again (unregisterStates).
	states := make(map[string]*jobState, len(preparedJobs))
	for _, p := range preparedJobs {
		job := &models.ProcessingJob{
			ID:            p.id,
			BookID:        sql.NullInt64{Int64: p.bookID, Valid: true},
			M4bMergeArgs:  p.args,
			Action:        "merge",
			Status:        jobStatusQueued,
			BookPreStatus: p.pre,
			BatchID:       p.batchID,
		}
		jobCtx, jobCancel := context.WithCancel(context.Background())
		states[p.id] = &jobState{
			job:          *job,
			progressSubs: make(map[chan string]struct{}),
			doneSync:     newDoneSync(),
			jobCtx:       jobCtx,
			cancel:       jobCancel,
			outputSubs:   make(map[chan struct{}]struct{}),
		}
	}
	// unregisterStates removes the batch's state registrations under the
	// service mutex and cancels their per-job contexts: a worker never runs
	// a job whose row was not committed, so nothing would ever forgetJob
	// the entries and they (and their contexts) would stay in the map for
	// the process's lifetime.
	unregisterStates := func() {
		s.mu.Lock()
		for id, st := range states {
			delete(s.jobs, id)
			st.cancel()
		}
		s.mu.Unlock()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin batch enqueue: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Publish the pre-built states atomically under the service mutex
	// BEFORE the commit: from this lock release on, a row is claimable
	// only once the transaction lands, and by then every state it maps to
	// already exists in s.jobs. (Publishing AFTER the commit — the old
	// order — let a dispatcher pump claim a committed row whose state
	// entry had not landed yet: a worker with no cancellation context,
	// and a job that finished before publication left a stale map entry
	// after forgetJob.)
	s.mu.Lock()
	for id, st := range states {
		s.jobs[id] = st
	}
	s.mu.Unlock()

	// One statement per job, in item order: queue_seq stays contiguous for
	// the batch (the MAX+1 subquery re-reads the in-transaction rows), so
	// back-to-back requests remain separable by the banner's ordering.
	for i, p := range preparedJobs {
		res, err := tx.Exec(
			`INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, action, book_pre_status, batch_id, queue_seq, snapshot_version)
			 SELECT ?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(queue_seq), 0) + 1 FROM processing_jobs), ?
			 WHERE ? = 0 OR NOT EXISTS (
			     SELECT 1 FROM processing_jobs
			     WHERE book_id = ? AND status IN (?, ?))`,
			p.id, p.bookID, p.args, jobStatusQueued, "merge", p.pre, p.batchID,
			p.ver, p.bookID, p.bookID, jobStatusQueued, jobStatusRunning,
		)
		if err != nil {
			unregisterStates()
			return nil, fmt.Errorf("insert batch job %d: %w", i, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			unregisterStates()
			return nil, errActiveJobForBook
		}
		ids[i] = p.id
	}

	// The closure commits with the inserts: a mid-enqueue aggregate read
	// (rows present but batch_closed = 0) reports the batch as in-flight
	// until the transaction lands, so the completion banner never counts a
	// partial batch as terminal. A batchless call has no closure: its rows
	// carry NULL, exactly like QueueJob rows.
	if batchID != "" {
		if _, err := tx.Exec(
			"UPDATE processing_jobs SET batch_closed = 1 WHERE batch_id = ?",
			batchID,
		); err != nil {
			unregisterStates()
			return nil, fmt.Errorf("close batch: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		// The rows were not committed (nothing is claimable): roll back the
		// state registrations (unregisterStates).
		unregisterStates()
		return nil, fmt.Errorf("commit batch enqueue: %w", err)
	}
	committed = true

	// Wake the dispatcher ONCE for the whole batch. The signal after the
	// commit is what makes the rows visible to workers only after the
	// batch is whole.
	s.signalDispatcher()
	return ids, nil
}

// RecordBookAction writes a terminal-only audit row for a non-processing book
// action (import, metadata update). status is always jobStatusDone: the row is
// history, not a worker job, so it never touches queuing (hasActiveJobForBook
// counts only queued/running) and never the orphan sweep (which updates only
// queued/running). m4b_merge_args stays NULL — the column holds serialized
// CLI args ({"src_paths": [...]}) that processJob decodes, and audit rows are
// not worker jobs; the detail (import path, book title) lives in the dedicated
// detail column instead. Best-effort: a write failure is logged ("record book
// action") — a stuck audit row must not sink the book operation it decorates,
// matching the existing best-effort auxiliary writes (attachSourceCover); the
// failure stays operator-visible via the missing history row plus the log
// line.
func (s *ProcessingService) RecordBookAction(bookID int64, action, detail string) {
	if s == nil {
		return
	}
	_, err := s.db.Exec(
		`INSERT INTO processing_jobs (id, book_id, status, action, detail, started_at, completed_at, queue_seq)
		 VALUES (?, ?, 'done', ?, ?, datetime('now'), datetime('now'), (SELECT COALESCE(MAX(queue_seq), 0) + 1 FROM processing_jobs))`,
		uuid.New().String(), bookID, action, detail,
	)
	if err != nil {
		log.Printf("record book action: insert: %v", err)
	}
}

// hasActiveJobForBook reports whether the book already has a job that has
// not finished, guarding against duplicate queued runs of the same source.
func (s *ProcessingService) hasActiveJobForBook(bookID int64) bool {
	var n int
	err := s.db.QueryRow(
		"SELECT COUNT(*) FROM processing_jobs WHERE book_id = ? AND status IN (?, ?)",
		bookID, jobStatusQueued, jobStatusRunning,
	).Scan(&n)
	return err == nil && n > 0
}

// forgetJob removes a job's in-memory state under the service mutex. Terminal
// job state remains readable from the DB (ListJobs/GetJobStatus read SQL), so
// dropping the map entry frees memory without losing information. The job is
// terminal, so it also leaves the dispatcher's in-flight set (otherwise that
// set grows one entry per job for the process's lifetime).
func (s *ProcessingService) forgetJob(id string) {
	s.mu.Lock()
	delete(s.jobs, id)
	delete(s.dispatching, id)
	s.mu.Unlock()
}

// GetJob returns the in-memory state for a job, or nil if not found.
func (s *ProcessingService) GetJob(jobID string) *jobState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.jobs[jobID]
}

// Terminal job statuses. Cancelled is a first-class terminal state: the DB may
// hold it, and ListJobs/GetJobStatus pass it through as-is.
const (
	jobStatusQueued    = "queued"
	jobStatusRunning   = "running"
	jobStatusDone      = "done"
	jobStatusError     = "error"
	jobStatusCancelled = "cancelled"
)

// terminalWrite describes one terminal transition of a processing job:
// the status to write, which columns to set (nil leaves the column
// untouched), and the optional guard status the UPDATE is conditional on.
type terminalWrite struct {
	Status        string
	SetError      *string // nil leaves the error column untouched
	SetOutput     *string // nil leaves output untouched
	SetOutputFile *string // nil leaves output_file untouched
	SetArgs       *string // nil leaves m4b_merge_args untouched
	FromStatus    string  // "" = unconditional; else the UPDATE is conditional on the current status
	// BookStatus is the winner-only books.status write applied INSIDE the
	// same transaction after the guarded job UPDATE ("" = no book write).
	BookStatus string
	// BookStatusMessage is the books.status_message written with BookStatus
	// ("" = clear the message, the default for done/cancel restores).
	BookStatusMessage string
}

// writeTerminalStatus runs the terminal UPDATE and the shared post-update
// read + insertTerminalOutbox in ONE transaction, so the job's terminal
// state and its webhook event commit atomically. The UPDATE is guarded on
// FromStatus when set, so a concurrent transition that already moved the
// row makes RowsAffected 0. When RowsAffected > 0 it reads the post-update
// row (book_id, output_file, error, m4b_merge_args) inside the same
// transaction to build the event, so the event reflects the row that
// transitioned, not a pre-read snapshot.
//
// The enqueue is the LAST statement in the transaction and its error is
// checked separately: the terminal UPDATE is the authoritative write, so
// an enqueue error is logged and the transaction still attempts Commit —
// the event is an accepted, operator-visible loss (a log line), not a
// retryable delivery and not a failed job. Caveat (SQLite): some statement
// errors roll back the ENTIRE transaction, which logging cannot undo, so
// the Commit result distinguishes an accepted event loss (terminal state
// committed) from a failed terminal write (commit failed).
//
// It returns (rowsAffected, error). The caller gates the winner-only book
// write and terminal progress on rowsAffected > 0 — a lost transition must
// not overwrite the winner nor enqueue a second event.
//
// Two sites emit NOTHING, deliberately: sweepOrphans (startup crash
// recovery — a swept job's real outcome is unknown) and RecordBookAction
// audit rows (action import/metadata_update — not merge jobs).
func (s *ProcessingService) writeTerminalStatus(job *models.ProcessingJob, w terminalWrite) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	rows, err := terminalUpdateExec(tx, job, w)
	if err != nil {
		return 0, err
	}
	if rows == 0 {
		// A concurrent transition already moved the row: commit nothing
		// (the deferred Rollback discards the no-op tx) and report 0.
		return 0, nil
	}

	// Winner-only book write, INSIDE the same transaction AFTER the
	// guarded job UPDATE: a loser must not write the book, and moving it
	// after the helper returns would let a new job claim the book in the
	// gap (admission only checks queued/running).
	if w.BookStatus != "" && job.BookID.Valid {
		if _, err := tx.Exec("UPDATE books SET status = ?, status_message = ? WHERE id = ?", w.BookStatus, w.BookStatusMessage, job.BookID.Int64); err != nil {
			return 0, err
		}
	}

	// Build the event from the row that ACTUALLY transitioned.
	var row webhookJobRow
	if err := tx.QueryRow(
		"SELECT id, book_id, m4b_merge_args, error, output_file FROM processing_jobs WHERE id = ?",
		job.ID,
	).Scan(&row.ID, &row.BookID, &row.M4bMergeArgs, &row.Error, &row.OutputFile); err != nil {
		// The row exists (we just updated it); a read failure here loses
		// the event only.
		log.Printf("webhook: read terminal row %s: %v", job.ID, err)
	} else {
		ev := webhookEventForJob(row, w.Status)
		if enqueueErr := s.insertTerminalOutbox(tx, job, ev); enqueueErr != nil {
			log.Printf("webhook: enqueue terminal event for job %s: %v", job.ID, enqueueErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return rows, nil
}

// writeErrorPath persists a worker error terminal for a job the helper
// still owns (guard = running): the guarded job UPDATE commits with its
// webhook event in one transaction, and the book is marked error only when
// the transition was won (a loser must not write the book). When the
// transition is lost, finalize is skipped — another owner already finalized.
func (s *ProcessingService) writeErrorPath(job *models.ProcessingJob, state *jobState, err error, output string) {
	errStr := err.Error()
	w := terminalWrite{Status: jobStatusError, SetError: &errStr, FromStatus: jobStatusRunning}
	if output != "" {
		w.SetOutput = &output
	}
	// The book write rides the SAME transaction as the guarded job UPDATE
	// (winner-only): a post-commit book write could land after a new job
	// claimed the book, leaving a running job with an error-status book.
	if job.BookID.Valid {
		w.BookStatus = jobStatusError
		w.BookStatusMessage = errStr
	}
	rows, dbErr := s.writeTerminalStatus(job, w)
	if dbErr != nil {
		log.Printf("mark job %s failed: %v", job.ID, dbErr)
	}
	if dbErr != nil || rows > 0 {
		if state != nil {
			state.finalize(`{"status":"error","message":"`+escapeJSON(errStr)+`"}`, err)
		}
		s.forgetJob(job.ID)
	}
}

// mergeSupportedExts are the ONLY containers m4b-merge accepts as input.
// The broader audio.IsAudioFile set (cover detection, folder discovery,
// library browsing) deliberately stays wide, but processing must refuse to
// queue a job the engine would reject (finding: F22).
var mergeSupportedExts = map[string]bool{
	".mp3": true, ".m4a": true, ".m4b": true,
}

// firstUnsupportedMergePath returns the first source path whose extension
// m4b-merge cannot handle, or "" when every path is queueable.
func firstUnsupportedMergePath(srcPaths []string) string {
	for _, p := range srcPaths {
		if !mergeSupportedExts[strings.ToLower(filepath.Ext(p))] {
			return filepath.Base(p)
		}
	}
	return ""
}

var errJobNotFound = errors.New("job not found")

var errJobTerminal = errors.New("job already finished")

const cancelledProgressMsg = `{"status":"cancelled","message":"job cancelled"}`

// sendProgress fans a lifecycle event out to EVERY open stream (finding:
// F8). A single shared channel was single-consumer: with two tabs streaming
// one job, only one saw "running"/"started processing". Each delivery is
// non-blocking — a slow reader drops the event and recovers it from the
// terminal clone after the loop (or keeps polling the DB, which the page
// does for status), so a sick subscriber can never stall the worker. After
// finalize runs, late sends (e.g. a worker reaching the "running" step
// milliseconds after a queued cancel) must be dropped.
func (st *jobState) sendProgress(msg string) {
	st.progressMu.Lock()
	defer st.progressMu.Unlock()
	if st.closed {
		return
	}
	for ch := range st.progressSubs {
		select {
		case ch <- msg:
		default: // Wake already pending; the terminal clone covers the loss.
		}
	}
}

// registerProgressSubscriber subscribes ch to lifecycle-event wakes and
// returns a deregister function. A one-slot buffer coalesces bursts; the
// reader re-reads the DB status on every wake, so a dropped non-terminal
// event loses nothing the page does not already recover.
func (st *jobState) registerProgressSubscriber(ch chan string) (deregister func()) {
	st.progressMu.Lock()
	if st.closed {
		// Finalized while the stream was connecting: close immediately so
		// the stream's loop exits and it reaches the done sync (which
		// already carries the terminal result) instead of waiting for a
		// terminal event that will never come.
		st.progressMu.Unlock()
		close(ch)
		return func() {}
	}
	st.progressSubs[ch] = struct{}{}
	st.progressMu.Unlock()
	return func() {
		st.progressMu.Lock()
		delete(st.progressSubs, ch)
		st.progressMu.Unlock()
	}
}

// appendOutputFn adapts the job state's line sink to the worker's callback
// surface; nil when the job has no in-memory state (a restarted process).
func appendOutputFn(st *jobState) func(line string) {
	if st == nil {
		return nil
	}
	return st.appendOutput
}

// appendOutput adds one stripped m4b-merge stdout line to the live buffer and
// wakes every open stream. Each wake send is non-blocking: a missing or slow
// reader must never stall the child's stdout drain.
func (st *jobState) appendOutput(line string) {
	st.outputMu.Lock()
	st.liveOutput += line + "\n"
	st.outputOffset = len(st.liveOutput)
	subscribers := make([]chan struct{}, 0, len(st.outputSubs))
	for ch := range st.outputSubs {
		subscribers = append(subscribers, ch)
	}
	st.outputMu.Unlock()
	for _, ch := range subscribers {
		select {
		case ch <- struct{}{}:
		default: // Wake already pending; the reader resends full state on each.
		}
	}
}

// outputSnapshot returns the live stdout accumulated so far, plus the byte
// offset the next suffix starts at — the reconnect/initial payload shape.
func (st *jobState) outputSnapshot() (string, int) {
	st.outputMu.Lock()
	defer st.outputMu.Unlock()
	return st.liveOutput, st.outputOffset
}

// outputFrom returns the live stdout appended after startOffset, i.e. the
// suffix since this stream was connected, plus the buffer's current end
// offset. A startOffset past the end never grows the buffer: it yields an
// empty suffix (coalesced wakes are safe). The full-buffer re-scan here is
// bounded by the coalescing above — each wake costs O(unread) bytes, not the
// whole accumulated log.
func (st *jobState) outputFrom(startOffset int) (string, int) {
	st.outputMu.Lock()
	defer st.outputMu.Unlock()
	if startOffset > len(st.liveOutput) {
		startOffset = len(st.liveOutput)
	}
	return st.liveOutput[startOffset:], st.outputOffset
}

// registerOutputSubscriber subscribes ch to output wakes (one slot is enough
// — wakes coalesce) and returns a deregister function.
func (st *jobState) registerOutputSubscriber(ch chan struct{}) (deregister func()) {
	st.outputMu.Lock()
	st.outputSubs[ch] = struct{}{}
	st.outputMu.Unlock()
	return func() {
		st.outputMu.Lock()
		delete(st.outputSubs, ch)
		st.outputMu.Unlock()
	}
}

// doneSync implements "wait until the job is terminal, then read its result"
// for an unlimited number of concurrent readers. It also carries the
// terminal progress message so a stream that observes the progress channel's
// close BEFORE the terminal value (a concurrent reader grabbed it) can still
// write the terminal SSE line itself from the broadcast — a closed channel
// yields its buffer first, so no drain of it can ever recover the message.
type doneSync struct {
	mu       sync.Mutex
	cond     *sync.Cond
	reported bool
	msg      string
	err      error
}

// newDoneSync returns an addressable doneSync: the Cond is bound to this
// instance's own mutex, which must never be copied out.
func newDoneSync() *doneSync {
	ds := &doneSync{}
	ds.cond = sync.NewCond(&ds.mu)
	return ds
}

func (ds *doneSync) report(msg string, err error) {
	ds.mu.Lock()
	ds.reported = true
	ds.msg = msg
	ds.err = err
	ds.cond.Broadcast()
	ds.mu.Unlock()
}

// await blocks until reported and returns the stored terminal progress
// message and error.
func (ds *doneSync) await() (string, error) {
	ds.mu.Lock()
	for !ds.reported {
		ds.cond.Wait()
	}
	msg, err := ds.msg, ds.err
	ds.mu.Unlock()
	return msg, err
}

// finalize ends every open stream's lifecycle loop and reports the terminal
// result (message plus error) on the done sync — exactly once, so the SSE
// streams detect termination (a closed progress subscription ends their
// loops; without it they would keep heartbeating after the terminal event)
// and the done awaiters unblock, regardless of which component (worker,
// timeout, or cancel request) won.
//
// The terminal PROGRESS line is broadcast to every subscriber (non-blocking,
// same fan-out as lifecycle events) BEFORE the channels close: the progress
// channel is the single source of the terminal progress message, so a
// single-consumer design would let one stream's read starve every other
// connected tab (finding: F8 part a). After the loop, every stream writes
// the terminal STATUS line from the done sync, which carries the TRUE
// terminal status (finding: F8 part b — a cancelled job ends with
// {"status":"cancelled"}, never a spurious {"status":"done"}). Subscribers
// registered AFTER finalize observes closed get their channel closed
// immediately, so a late stream exits its loop and reaches the done sync
// (which already has the result) rather than waiting for a terminal event
// that will never come.
func (st *jobState) finalize(msg string, doneErr error) {
	st.finalized.Do(func() {
		st.progressMu.Lock()
		if !st.closed {
			st.closed = true
			for ch := range st.progressSubs {
				select {
				case ch <- msg:
				default:
				}
				close(ch)
			}
			st.progressSubs = make(map[chan string]struct{})
		}
		st.progressMu.Unlock()
		st.doneSync.report(msg, doneErr)
	})
}

// CancelJob cancels a processing job and returns the job's book_id.
//
// Behavior by current DB status:
//   - queued:  the job is marked 'cancelled' in the DB immediately. The book
//     normally remains in its pre-queue state; a conditional restore covers a
//     worker-start interleaving that already moved it to 'processing'. The
//     worker will dequeue the job and skip it.
//   - running: the per-job context is cancelled so m4b-merge is killed via its
//     context; the worker's finalizeCancelled then writes the terminal
//     'cancelled' status and restores the book. CancelJob does not touch the
//     book itself here, so a job that finishes successfully in the race window
//     ends up consistently 'done'.
//   - done/error/cancelled: errJobTerminal is returned.
func (s *ProcessingService) CancelJob(jobID string) (sql.NullInt64, error) {
	var status string
	var bookID sql.NullInt64
	var bookPreStatus sql.NullString
	var mergeArgs string
	err := s.db.QueryRow(
		"SELECT status, book_id, book_pre_status, m4b_merge_args FROM processing_jobs WHERE id = ?", jobID,
	).Scan(&status, &bookID, &bookPreStatus, &mergeArgs)
	if err == sql.ErrNoRows {
		return sql.NullInt64{}, errJobNotFound
	}
	if err != nil {
		return sql.NullInt64{}, fmt.Errorf("query job for cancel: %w", err)
	}
	if status != jobStatusQueued && status != jobStatusRunning {
		return sql.NullInt64{}, errJobTerminal
	}

	state := s.GetJob(jobID)
	if state != nil && state.cancel != nil {
		state.cancel()
	}

	if status == jobStatusQueued {
		// Conditional on the read status (finding: F9): an unconditional
		// UPDATE would overwrite a worker that won the queued->running
		// race milliseconds after our read, leaving the book 'done' and
		// the job 'cancelled'. When 0 rows were affected the job already
		// transitioned — the cancel is a no-op and we report the terminal
		// state the worker will own.
		job := &models.ProcessingJob{ID: jobID, BookID: bookID, M4bMergeArgs: mergeArgs}
		w := terminalWrite{Status: jobStatusCancelled, FromStatus: jobStatusQueued}
		if bookID.Valid {
			pre := bookPreStatus.String
			if pre == "" {
				pre = s.bookPreStatus(jobID)
			}
			w.BookStatus = pre
		}
		rows, err := s.writeTerminalStatus(job, w)
		if err != nil {
			return sql.NullInt64{}, fmt.Errorf("cancel queued job: %w", err)
		}
		if rows == 0 {
			return bookID, nil // the worker claimed the job and owns book restoration
		}
		// Close any open progress stream; the worker's skip path finalizes
		// idempotently via sync.Once.
		if state != nil {
			state.finalize(cancelledProgressMsg, nil)
		}
	} else if status == jobStatusRunning && state == nil {
		// Running job with no in-memory state (the process restarted while
		// the job was running): no worker owns it, so nobody would observe
		// the cancelled context. Persist the terminal state directly and
		// restore the book to its PRE-QUEUE status (finding: F28) — not a
		// hard-coded 'matched', which would demote a reprocessed 'done'
		// book or promote a 'pending' one.
		job := &models.ProcessingJob{ID: jobID, BookID: bookID, M4bMergeArgs: mergeArgs}
		cancelMsg := "cancelled by user"
		w := terminalWrite{Status: jobStatusCancelled, SetError: &cancelMsg, FromStatus: jobStatusRunning}
		if bookID.Valid {
			w.BookStatus = s.bookPreStatus(jobID)
		}
		rows, err := s.writeTerminalStatus(job, w)
		if err != nil {
			return sql.NullInt64{}, fmt.Errorf("cancel running job: %w", err)
		}
		if rows == 0 {
			return bookID, nil
		}
	}
	return bookID, nil
}

// bookPreStatus reads the job's stored pre-queue book status (v13), falling
// back to 'matched' for jobs queued before the column existed.
func (s *ProcessingService) bookPreStatus(jobID string) string {
	var pre sql.NullString
	if err := s.db.QueryRow(
		"SELECT book_pre_status FROM processing_jobs WHERE id = ?", jobID,
	).Scan(&pre); err == nil && pre.Valid && pre.String != "" {
		return pre.String
	}
	return "matched"
}

// restoreBookOnCancel resets a cancelled job's book from 'processing' back
// to preStatus, the status it had when the job was queued (finding: F28).
// A failed restore is logged, not swallowed: when the job is already
// terminal, the orphan sweep (which only touches active jobs) can never
// recover a book stranded in 'processing', so the failure must be visible.
func (s *ProcessingService) restoreBookOnCancel(bookID int64, preStatus string) {
	if _, err := s.db.Exec(
		"UPDATE books SET status = ?, status_message = '' WHERE id = ? AND status = 'processing'",
		preStatus, bookID,
	); err != nil {
		log.Printf("restore book %d to %q after cancel: %v", bookID, preStatus, err)
	}
}

func requestUpgradeScanAfterMediaAction(indexSvc *OutputIndexService, releaseMediaAction *func()) {
	// The coverage invalidation MUST land while the media action gate is
	// still held (D1/4848470573): releasing first would let a waiting
	// retirement worker acquire the gate, see no pending scan and still
	// complete coverage from before the previous job changed the tree, and
	// start a destructive action on stale coverage. Queue the refresh scan
	// first (non-blocking, no gate), then release.
	if indexSvc != nil && indexSvc.Enabled() {
		indexSvc.RequestScan()
	}
	if releaseMediaAction != nil && *releaseMediaAction != nil {
		release := *releaseMediaAction
		*releaseMediaAction = nil
		release()
	}
}

func (s *ProcessingService) processJob(ctx context.Context, job *models.ProcessingJob) {
	state := s.GetJob(job.ID)

	// The per-job context (created in QueueJob) is the cancel surface: the
	// API's CancelJob cancels it to kill m4b-merge via its exec ctx. A
	// 4-hour timeout is layered on top so a stuck process still terminates.
	var runCtx context.Context
	var runCancel context.CancelFunc
	if state != nil && state.jobCtx != nil {
		runCtx, runCancel = context.WithTimeout(state.jobCtx, s.jobRunDeadline)
		defer runCancel()
	} else {
		runCtx = ctx
	}

	if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
		// Cancelled between dequeue and here; the cancel request already set
		// the terminal status.
		state.finalize(cancelledProgressMsg, nil)
		s.forgetJob(job.ID)
		return
	}

	// Claim the job before moving its book to processing. This conditional
	// transition arbitrates against queued cancellation: only the winner of
	// queued -> running may proceed to processing.
	res, err := s.db.Exec(
		"UPDATE processing_jobs SET status = ?, started_at = datetime('now') WHERE id = ? AND status = ?",
		jobStatusRunning, job.ID, jobStatusQueued,
	)
	if err != nil {
		log.Printf("start processing job %s: %v", job.ID, err)
		s.forgetJob(job.ID)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A queued cancellation won before this worker claimed the job. Restore
		// defensively in case the book was already marked processing by an older
		// worker path; the conditional restore cannot overwrite a newer status.
		if job.BookID.Valid {
			pre := ""
			if job.BookPreStatus.Valid {
				pre = job.BookPreStatus.String
			}
			if pre == "" {
				pre = s.bookPreStatus(job.ID)
			}
			s.restoreBookOnCancel(job.BookID.Int64, pre)
		}
		if state != nil {
			state.finalize(cancelledProgressMsg, nil)
		}
		s.forgetJob(job.ID)
		return
	}

	// Claiming the job first closes the queued-cancel race: cancellation can
	// only win before this transition, in which case the book was never moved
	// to processing; or after it, in which case the running cancel path owns
	// restoring the pre-queue status.
	if job.BookID.Valid {
		s.db.Exec(
			"UPDATE books SET status = 'processing', status_message = '' WHERE id = ?",
			job.BookID.Int64,
		)
	}
	if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
		s.finalizeCancelled(job, "")
		return
	}

	if state != nil {
		state.sendProgress(`{"status":"running","message":"started processing"}`)
	}

	// Parse the stored typed args
	var args jobArgs
	argsErr := fmt.Errorf("failed to parse args")
	if err := json.Unmarshal([]byte(job.M4bMergeArgs), &args); err == nil {
		if len(args.SrcPaths) == 0 {
			argsErr = fmt.Errorf("invalid args: no src_paths")
		} else {
			argsErr = nil
		}
	}
	if argsErr != nil {
		s.writeErrorPath(job, state, argsErr, "")
		return
	}

	// The destination snapshot, when present, is the fully-resolved
	// queue-time profile pair persisted in the job args — it is NOT re-read
	// from any persisted setting, so the job keeps the destination the
	// requester selected even if the profile or globals change after
	// enqueueing. The authoritative snapshot is embedded the same way: the
	// engine runs on the operator's captured selection, never a worker-time
	// lookup.
	if args.Snapshot == nil {
		// A job captured before the authoritative cutover carries no
		// snapshot. It must NOT run under a guessed schema or the live
		// globals: mark it an explicit error with the re-preview/requeue
		// path, preserving the original source and any prior output.
		legacyErr := fmt.Errorf("this job predates the authoritative processing snapshot and will not run automatically; re-preview and requeue the book to process it under the current engine")
		s.writeErrorPath(job, state, legacyErr, "")
		return
	}

	// Build the structured engine job from the authoritative snapshot. The
	// destination is the COMPLETE frozen queue-time triple (output root,
	// relative path format, completed directory) persisted in the job args
	// — it is NOT re-read from any persisted setting, so a settings change
	// after enqueue cannot redirect, reformat, or re-complete a queued job.
	// Re-validate the stored format as worker-side defense before authored
	// data can steer file writes.
	failBeforeEngine := func(err error) {
		s.writeErrorPath(job, state, err, "")
	}
	failInvalidStored := func(err error) {
		failBeforeEngine(fmt.Errorf("invalid stored output snapshot: %w", err))
	}
	effRoot := strings.TrimSpace(args.OutputDir)
	if args.Upgrade != nil && args.Upgrade.OutputRootOverride != "" {
		effRoot = args.Upgrade.OutputRootOverride
		resolved, rootErr := filepath.EvalSymlinks(effRoot)
		info, statErr := os.Stat(effRoot)
		if rootErr != nil || statErr != nil || !info.IsDir() || resolved != effRoot {
			failInvalidStored(errors.New("the selected output folder changed after confirmation; re-preview and requeue the book"))
			return
		}
	}
	if effRoot == "" || !filepath.IsAbs(effRoot) {
		failInvalidStored(errors.New("job carries no valid output directory"))
		return
	}
	// An upgrade job publishes into its frozen output root. If that folder is
	// gone after enqueue, audio.RunJob's MkdirAll would recreate it and the
	// job would publish into a folder the operator no longer has: refuse the
	// upgrade before execution instead (N11). Ordinary jobs keep their
	// existing behavior (the root is created on demand).
	if args.Upgrade != nil {
		if info, statErr := os.Stat(effRoot); statErr != nil || !info.IsDir() {
			failInvalidStored(errors.New("the frozen output directory no longer exists; re-preview and requeue the book"))
			return
		}
	}
	effFormat := strings.TrimSpace(args.OutputScheme)
	if effFormat == "" {
		failInvalidStored(errors.New("job carries no frozen path format (row predates the frozen-destination schema); requeue the book"))
		return
	}
	if args.Upgrade != nil && args.Upgrade.PathFormatOverride != "" {
		effFormat = args.Upgrade.PathFormatOverride
		err = audio.ValidateRelativeOutputOverride(effFormat)
	} else {
		err = audio.ValidateRelativePathFormat(effFormat)
	}
	if err != nil {
		failInvalidStored(err)
		return
	}
	completedDir := strings.TrimSpace(args.CompletedDir)

	// A frozen write selection that names an unknown field or an out-of
	// vocabulary cover/chapter policy is a corrupted stored row: fail with a
	// clear re-queue instruction rather than run under a guessed policy.
	if err := validateWriteSelection(args.Snapshot.Selection); err != nil {
		failInvalidStored(err)
		return
	}

	var reprocessEvidence reprocessContentEvidence
	var completedBefore completedEntryProbe
	if args.ReprocessInput != nil {
		if len(args.SrcPaths) != 1 {
			failInvalidStored(errors.New("moved-source provenance requires exactly one input"))
			return
		}
		if args.ReprocessInput.Identity == (audio.FileIdentity{}) {
			failInvalidStored(errors.New("reprocess input has no verified file identity"))
			return
		}
		// Capture content before the engine can archive the input by copying it.
		path, identity, evidence, err := verifyMovedSourceContent(runCtx, *args.ReprocessInput, completedDir != "")
		if ctxErr := runCtx.Err(); ctxErr != nil {
			if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
				s.finalizeCancelled(job, "")
			} else {
				failBeforeEngine(fmt.Errorf("reprocess input verification interrupted: %w", ctxErr))
			}
			return
		}
		if err != nil || filepath.Clean(path) != filepath.Clean(args.SrcPaths[0]) {
			if err == nil {
				err = errors.New("moved-source path does not match the queued input")
			}
			failInvalidStored(fmt.Errorf("reprocess input is no longer valid: %w", err))
			return
		}
		args.ReprocessInput.Identity = identity
		reprocessEvidence = evidence
	}

	// A queue fallback resolved this job's inputs from a completed directory
	// the job no longer names as its destination. Re-verify every recorded
	// identity before the engine consumes the files (a changed or substituted
	// archive entry fails closed), and authorize their roots for file-mode
	// finalization — the same rooted guarantees as reprocess provenance. The
	// digest and destination probe are captured from the SAME verified
	// handle, so a successful relocation can be reconciled afterwards.
	type archivedRunInput struct {
		in       movedSourceProvenance
		evidence reprocessContentEvidence
		before   completedEntryProbe
	}
	archiveRoots := make([]string, 0, 1)
	var archivedRun []archivedRunInput
	if args.ArchivedInputs != nil {
		if len(args.ArchivedInputs.Inputs) != len(args.SrcPaths) {
			failInvalidStored(errors.New("archived inputs do not match the queued inputs"))
			return
		}
		archivedRun = make([]archivedRunInput, 0, len(args.ArchivedInputs.Inputs))
		for i, in := range args.ArchivedInputs.Inputs {
			if in.Identity == (audio.FileIdentity{}) {
				failInvalidStored(errors.New("archived input has no verified file identity"))
				return
			}
			path, _, evidence, err := verifyMovedSourceContent(runCtx, in, completedDir != "")
			if err != nil {
				failInvalidStored(fmt.Errorf("archived input is no longer valid: %w", err))
				return
			}
			if filepath.Clean(path) != filepath.Clean(args.SrcPaths[i]) {
				failInvalidStored(errors.New("archived input path does not match the queued input"))
				return
			}
			archivedRun = append(archivedRun, archivedRunInput{
				in:       in,
				evidence: evidence,
				before:   probeCompletedEntry(completedDir, filepath.Base(args.SrcPaths[i])),
			})
			archiveRoots = append(archiveRoots, in.Root)
		}
	}

	// runCtx (the per-job cancellation context, not the worker's): the
	// write_url cover fetch is the only network step in the build, and a
	// cancel must stop it — the worker context outlives every job.
	jf, stagedCover, err := buildEngineJob(runCtx, args, job.ID, args.Snapshot.Snapshot, effRoot, effFormat)
	// The staged cover is Bragi's own input staging: the engine copies its
	// bytes into the output on success, so it is residue after RunJob in
	// every case (success, failure, cancellation). Removed best-effort in a
	// defer covering the whole run; on a build failure the run never
	// started, so the same removal applies before returning.
	if stagedCover != "" {
		defer os.Remove(stagedCover)
	}
	if err != nil {
		// A cancellation during build (MkdirAll, cover staging, policy
		// encoding) is 'cancelled', not 'error': the engine never
		// started, so finalizeCancelled with an empty stdout matches the
		// run-time cancel path. (The write_url cover fetch degrades
		// rather than fails, so it is not a cancel source here.)
		if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
			s.finalizeCancelled(job, "")
			return
		}
		failBeforeEngine(fmt.Errorf("build engine job: %v", err))
		return
	}

	if reprocessEvidence.Valid {
		completedBefore = probeCompletedEntry(completedDir, filepath.Base(args.SrcPaths[0]))
	}

	// A completed directory, when the job was captured with one, is passed to
	// the engine so it moves the (validated) sources there only on a fully
	// successful group — the no-loss invariant: a failed run leaves the
	// sources in place and the recoverable staging behind.
	if completedDir != "" {
		jf.CompletedDir = &completedDir
	}

	var exactBackup *mediaRecoveryBackup
	indexSvc := s.outputIndexService()
	var releaseMediaAction func()
	requestUpgradeScan := func() {
		requestUpgradeScanAfterMediaAction(indexSvc, &releaseMediaAction)
	}
	var mediaGateErr error
	// gateHeld records whether the media action gate is already held for this
	// run, so the exceptional wrong-path branch below knows whether it must
	// acquire it before relocating (finding 4849278910).
	gateHeld := false
	if args.Upgrade != nil && len(args.Upgrade.Retire) > 0 {
		if indexSvc == nil || !indexSvc.Enabled() {
			mediaGateErr = errors.New("cannot retire separate copies because output index is unavailable")
		} else {
			var status OutputIndexStatus
			var complete bool
			releaseMediaAction, status, complete = indexSvc.BeginCompleteMediaAction()
			if !complete {
				mediaGateErr = fmt.Errorf("cannot retire separate copies because output scan coverage is %s", status.Status)
			} else {
				gateHeld = true
			}
		}
	} else if args.Upgrade != nil && (args.Upgrade.Replace != nil || len(args.Upgrade.Retire) > 0) && indexSvc != nil && indexSvc.Enabled() {
		// D1: only a CONFIRMED action that REPLACES or RETIRES media mutates
		// the output tree (the exact backup, the retirement, or the
		// replace's occupant relocation), so only it takes the media action
		// gate. A plain job (including a no-match upgrade that only publishes
		// a new file) just publishes, which a read-only scan tolerates, so it
		// deliberately does NOT take the gate: holding it across a plain run
		// blocked a second, unrelated book (and every scan/request) behind
		// that run. Residual: two concurrent REPLACE/RETIRE upgrade jobs still
		// serialize on the gate, because the complete-coverage retirement
		// contract requires it.
		releaseMediaAction = indexSvc.BeginMediaAction()
		gateHeld = true
	}
	if mediaGateErr != nil {
		s.failWorkerJob(job, state, fmt.Errorf("confirmed existing-media action: %w", mediaGateErr), "")
		requestUpgradeScan()
		return
	}
	if args.Upgrade != nil {
		// Re-verify the reviewed source identity before the engine runs
		// (finding 9). A source file replaced at the same path after review
		// passes the path-only confirmation check, so the worker re-stats the
		// current inputs and refuses the job when the identity no longer
		// matches: the reviewed source is the one the operator approved.
		if err := verifySourceIdentitiesBeforeRun(args.Upgrade, args.SrcPaths); err != nil {
			requestUpgradeScan()
			s.writeErrorPath(job, state, err, "")
			return
		}
		exactBackup, err = prepareUpgradeLifecycle(runCtx, indexSvc, job.ID, args.Upgrade, args.SrcPaths)
		if err != nil {
			if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
				requestUpgradeScan()
				s.finalizeCancelled(job, "")
				return
			}
			upgradeErr := fmt.Errorf("confirmed existing-media action: %w", err)
			requestUpgradeScan()
			s.writeErrorPath(job, state, upgradeErr, "")
			return
		}
	}
	if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
		if err := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); err != nil {
			log.Printf("restore confirmed media for cancelled job %s: %v", job.ID, err)
		}
		requestUpgradeScan()
		s.finalizeCancelled(job, "")
		return
	}

	runJob := s.proc.RunJob
	if s.runJobHook != nil {
		runJob = s.runJobHook
	}
	sourceRoots := []string{args.InputRoot, completedDir}
	sourceRoots = append(sourceRoots, archiveRoots...)
	if args.ReprocessInput != nil {
		sourceRoots = append(sourceRoots, args.ReprocessInput.Root)
	}
	// The engine opens its inputs by pathname, so the reviewed source
	// identities must stay bound THROUGH the engine's read (finding
	// 4849278899): the preflight check above only stats the paths before
	// prepareUpgradeLifecycle and RunJob setup run. The bindings are passed
	// into RunJob, which verifies them AT THE POINT OF OPENING (immediately
	// before the engine child is launched) — the engine cannot read a file
	// that changed after review without the run refusing. Each binding's
	// identity is the NATIVE identity derived from the review's captured
	// identity (the same stat the worker re-verified in the preflight check),
	// so the point-of-opening check compares the entry the engine is about to
	// read against the entry the review bound to.
	var inputBindings []audio.InputBinding
	if args.Upgrade != nil && len(args.Upgrade.SourceIdentities) == len(args.SrcPaths) {
		inputBindings = make([]audio.InputBinding, len(args.SrcPaths))
		for i, path := range args.SrcPaths {
			reviewed := args.Upgrade.SourceIdentities[i]
			inputBindings[i] = audio.InputBinding{Path: path, Identity: audio.ReviewedInputIdentity{
				Size:    reviewed.Size,
				ModTime: reviewed.ModTime,
				FileID:  reviewed.FileID,
			}}
		}
	}
	result, err := runJob(runCtx, job.ID, jf, audio.JobRunOptions{
		OutputRoot:    effRoot,
		Identity:      args.Snapshot.Engine,
		SourceRoots:   sourceRoots,
		OnOutput:      appendOutputFn(state),
		Upgrade:       args.Upgrade != nil,
		InputBindings: inputBindings,
	})
	if err != nil {
		// A cancellation during the run kills m4b-merge via its context;
		// that is 'cancelled', not 'error'.
		if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil {
			stdout := ""
			if result != nil {
				stdout = result.Stderr
			}
			if rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rollbackErr != nil {
				stdout = strings.TrimRight(stdout, "\n") + "\n\nMedia recovery: " + rollbackErr.Error()
			}
			requestUpgradeScan()
			s.finalizeCancelled(job, stdout)
			return
		}
		if rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rollbackErr != nil {
			err = fmt.Errorf("%w; media recovery: %v", err, rollbackErr)
		}
		requestUpgradeScan()
		output := ""
		if result != nil {
			output = result.Stderr
			if result.MachineJSON != "" {
				output = strings.TrimRight(output, "\n") + "\n\n" + result.MachineJSON
			}
		}
		s.writeErrorPath(job, state, err, output)
		return
	}
	// Success: the engine has published the validated artifacts under the
	// output root. Confirmed upgrade actions are applied only after this point;
	// their recovery copies remain available until the durable job result is
	// written.
	outputFile := result.PrimaryOutput
	if result.MovedSourcePath != "" && result.MovedSourceRoot != "" && result.MovedSourceRelative != "" && result.MovedSourceIdentityOK {
		args.MovedSourcePath = result.MovedSourcePath
		args.MovedSource = &movedSourceProvenance{
			Root: result.MovedSourceRoot, Relative: result.MovedSourceRelative, Identity: result.MovedSourceIdentity,
		}
	}
	// Publication evidence for the confirmed action: the engine published
	// at outputFile. Recorded on the action so a later cancel/recovery can
	// identify the destination occupant as this job's output (C03, C31).
	//
	// D2: this capture runs BEFORE the post-success cancellation branch
	// below. A cancellation that lands after the engine published still has
	// the evidence on the action, so the rollback can move the published
	// file aside instead of reporting an unverified occupant. The evidence
	// is captured from the run result (D3) while the published file is still
	// in place; persistence on the running job row (D18) follows once the
	// cancellation branch has passed, so a cancel does not race a half
	// written row.
	if args.Upgrade != nil && outputFile != "" {
		args.Upgrade.PublishedOutput = outputFile
		// D3: bind the evidence to the entry RunJob validated (the stat the
		// engine captured through the opened output-root handle during
		// finalization), NOT a fresh os.Lstat of the path. A concurrent
		// writer that replaces the entry after finalization would otherwise
		// be recorded as this job's own output. The run result carries the
		// validated identity; a hook that does not provide one (or a
		// non-regular entry) leaves the evidence without an identity, and
		// the rollback/restart recovery then refuses to relocate the
		// occupant — the safe direction.
		if result.PrimaryOutputInfo != nil && result.PrimaryOutputInfo.Mode().IsRegular() {
			identity := outputFileIdentity(result.PrimaryOutputInfo)
			args.Upgrade.PublishedIdentity = &identity
		}
	}

	// A cancellation that lands after the run published: the evidence is
	// already on the action (D2), so the rollback below can move the
	// published file aside instead of leaving it as an unverified occupant.
	if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil && exactBackup != nil {
		stdout := result.Stderr
		if rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rollbackErr != nil {
			stdout = strings.TrimRight(stdout, "\n") + "\n\nMedia recovery: " + rollbackErr.Error()
		}
		requestUpgradeScan()
		s.finalizeCancelled(job, stdout)
		return
	}

	// Persist the publication evidence on the running job row as part of
	// publication (D18): a crash after publication would otherwise leave the
	// row without identity, and the restart recovery could not distinguish
	// this job's output from a later occupant.
	//
	// A failed evidence persistence aborts the job (failWorkerJob) before
	// retirement or terminal writes. Continuing is not safe: the restart
	// recovery refuses to relocate the published occupant without the
	// identity evidence on this row, so a crash before the terminal write
	// would leave the prior audiobook stranded in its recovery copy. The
	// published output is retained and reported instead.
	if args.Upgrade != nil && args.Upgrade.PublishedOutput != "" {
		argsJSON, marshalErr := json.Marshal(args)
		if marshalErr != nil {
			requestUpgradeScan()
			s.failWorkerJob(job, state, fmt.Errorf("serialize publication evidence for %s: %w", args.Upgrade.PublishedOutput, marshalErr), result.Stderr)
			return
		}
		if err := persistPublicationEvidence(s.db, job.ID, argsJSON); err != nil {
			// The publication identity is already in memory (D2), so the
			// evidence-bound rollback can move the published file aside and
			// restore the prior audiobook instead of leaving the job's output
			// as an unverified occupant. The database error stays the cause;
			// any recovery path or rollback error is reported separately.
			//
			// The abort message must name where the output ACTUALLY is after
			// the rollback, not where it was published: a successful evidence-
			// bound relocation moves the published file out of PublishedOutput,
			// so saying it "remains at PublishedOutput" would report the OLD
			// path (finding 4849278865). The rollback's own failure lines name
			// the retained artifact location; this message only claims the
			// published path remains when the rollback did NOT relocate it.
			var rollbackErr error
			relocated := false
			if exactBackup != nil || len(args.Upgrade.Retire) > 0 {
				if rerr := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rerr != nil {
					rollbackErr = rerr
					relocated = strings.Contains(rerr.Error(), "new output retained at ")
				}
			}
			requestUpgradeScan()
			abortErr := err
			if relocated {
				abortErr = fmt.Errorf("%w; the job aborted before completion and the published output was relocated during media recovery; see the recovery report above for its location", err)
			} else {
				abortErr = fmt.Errorf("%w; the job aborted before completion and the published output remains at %s; restart recovery cannot relocate it without the recorded evidence", err, args.Upgrade.PublishedOutput)
			}
			if rollbackErr != nil {
				abortErr = fmt.Errorf("%w; media recovery: %v", abortErr, rollbackErr)
			}
			s.failWorkerJob(job, state, abortErr, result.Stderr)
			return
		}
	}
	if args.Upgrade != nil && !sameUpgradePath(outputFile, args.Upgrade.DestinationPath) {
		recoveryRoot := strings.TrimSpace(args.Upgrade.OutputRootOverride)
		if recoveryRoot == "" {
			recoveryRoot = effRoot
		}
		// A destination-only upgrade normally just publishes and never takes
		// the media action gate (D1), but THIS exceptional branch relocates a
		// published entry out of the scanned tree, so the gate MUST be held
		// before the relocation (finding 4849278910). When the run already
		// holds the gate (a confirmed replace/retire action), it is held for
		// the relocation too; when the run did NOT take the gate (a plain
		// publish-only upgrade), the gate is acquired here — before the
		// relocation, not after the run — so a concurrent scan or retirement
		// cannot race it. The normal engine run stays ungated.
		var releaseExceptionalGate func()
		if !gateHeld && indexSvc != nil && indexSvc.Enabled() {
			releaseExceptionalGate = indexSvc.BeginMediaAction()
		}
		recovery, recoveryErr := preserveProducedOutput(outputFile, args.Upgrade.OutputRecoveryPath, recoveryRoot, publishedIdentity(args.Upgrade))
		pathErr := fmt.Errorf("engine published %s instead of the confirmed destination %s", outputFile, args.Upgrade.DestinationPath)
		if recoveryErr != nil {
			pathErr = fmt.Errorf("%w; output recovery: %v", pathErr, recoveryErr)
		} else if recovery != "" {
			pathErr = fmt.Errorf("%w; unexpected output retained at %s", pathErr, recovery)
		}
		// The engine published, so the destination occupant is this job's
		// own output: pass the verified publication evidence into the
		// rollback so the post-success path restores the prior audiobook
		// instead of treating the job's output as an unverified occupant (N01).
		if rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, nil, args.Upgrade.DestinationPath, publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rollbackErr != nil {
			pathErr = fmt.Errorf("%w; media recovery: %v", pathErr, rollbackErr)
		}
		requestUpgradeScanAfterMediaAction(indexSvc, &releaseExceptionalGate)
		output := result.Stderr
		if result.MachineJSON != "" {
			output = strings.TrimRight(output, "\n") + "\n\n" + result.MachineJSON
		}
		s.failWorkerJob(job, state, pathErr, output)
		return
	}

	var retiredBackups []*mediaRecoveryBackup
	if args.Upgrade != nil {
		retiredBackups, err = retireUpgradeCopies(runCtx, indexSvc, args.Upgrade)
		if err != nil {
			// The engine already published before retirement ran, so the
			// destination occupant is this job's own output: pass the
			// verified publication evidence into the rollback so the
			// retire-failure branch restores the prior audiobook instead of
			// refusing on an "unverified" occupant (N01).
			rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, retiredBackups, args.Upgrade.DestinationPath, publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade))
			if rollbackErr != nil {
				err = fmt.Errorf("%w; media recovery: %v", err, rollbackErr)
			}
			requestUpgradeScan()
			if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil && (exactBackup != nil || len(retiredBackups) > 0) {
				output := result.Stderr
				if rollbackErr != nil {
					output = strings.TrimRight(output, "\n") + "\n\nMedia recovery: " + rollbackErr.Error()
				}
				s.finalizeCancelled(job, output)
				return
			}
			output := result.Stderr
			if result.MachineJSON != "" {
				output = strings.TrimRight(output, "\n") + "\n\n" + result.MachineJSON
			}
			s.failWorkerJob(job, state, fmt.Errorf("retire confirmed existing media: %w", err), output)
			return
		}
	}
	if state != nil && state.jobCtx != nil && state.jobCtx.Err() != nil && (exactBackup != nil || len(retiredBackups) > 0) {
		stdout := result.Stderr
		if rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, retiredBackups, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade)); rollbackErr != nil {
			stdout = strings.TrimRight(stdout, "\n") + "\n\nMedia recovery: " + rollbackErr.Error()
		}
		// A retire-only job publishes at its destination with no exact
		// backup to restore: the published file stays there, so record the
		// verified output on the cancelled job instead of leaving the media
		// with no job artifact (C31). The write rides the finalizeCancelled
		// guarded UPDATE (SetOutputFile) — never a separate pre-read write.
		retainOutput := ""
		if exactBackup == nil && len(retiredBackups) > 0 && args.Upgrade != nil && args.Upgrade.PublishedOutput != "" {
			retainOutput = args.Upgrade.PublishedOutput
			stdout = strings.TrimRight(stdout, "\n") + "\n\nPublished output retained at " + args.Upgrade.PublishedOutput
		}
		requestUpgradeScan()
		s.finalizeCancelledWithOutputFile(job, stdout, retainOutput)
		return
	}
	// The engine archives a successful input in the job's frozen completed
	// directory, and no file mode rewrites the retained ReprocessInput. When
	// this reprocess's verified input now lives only as the identity matching
	// completed entry (or, after a cross-device copy, as an entry whose
	// content matches the digest captured from the input handle), persist that
	// verified location (and the src path it is bound to) so the next
	// reprocess resolves it instead of reporting the old path missing. A
	// missing, unreadable, or changed entry leaves the record untouched and
	// the next reprocess fails closed.
	if args.ReprocessInput != nil {
		if reconciled, paths, ok := reconcileReprocessInputAfterRun(*args.ReprocessInput, args.SrcPaths, completedDir, reprocessEvidence, completedBefore); ok {
			args.ReprocessInput = &reconciled
			args.SrcPaths = paths
		}
	}
	// A successful run may have moved an archived input into THIS job's
	// completed directory. Re-point the archive record at the verified new
	// location (an identity-matched rename, or a copy whose digest matches the
	// bytes captured from the verified handle) so the next queue or reprocess
	// attempt re-verifies the same file instead of failing closed. A changed,
	// unreadable, or ambiguous entry leaves the record untouched.
	if args.ArchivedInputs != nil && completedDir != "" && len(archivedRun) == len(args.SrcPaths) {
		inputs := append([]movedSourceProvenance(nil), args.ArchivedInputs.Inputs...)
		paths := append([]string(nil), args.SrcPaths...)
		for i, run := range archivedRun {
			reconciled, moved, ok := reconcileReprocessInputAfterRun(run.in, []string{paths[i]}, completedDir, run.evidence, run.before)
			if !ok || len(moved) != 1 {
				continue
			}
			inputs[i] = reconciled
			paths[i] = moved[0]
		}
		args.ArchivedInputs = &archivedInputs{SourcePath: args.ArchivedInputs.SourcePath, Inputs: inputs}
		args.SrcPaths = paths
	}
	// A file-mode move consumes the single archived input and publishes those
	// bytes at the output path, even with completion disabled. The verified
	// move result is then the only authoritative location: re-point the
	// archive record at it (keeping the source binding) so a queue retry or an
	// explicit reprocess re-verifies the moved file instead of failing closed
	// on the consumed path.
	if args.ArchivedInputs != nil && args.MovedSource != nil &&
		len(args.ArchivedInputs.Inputs) == 1 && len(args.SrcPaths) == 1 {
		if movedPath, _, err := verifyMovedSource(*args.MovedSource); err == nil {
			args.ArchivedInputs = &archivedInputs{
				SourcePath: args.ArchivedInputs.SourcePath,
				Inputs:     []movedSourceProvenance{*args.MovedSource},
			}
			args.SrcPaths = []string{movedPath}
		}
	}
	argsJSON, argsJSONErr := json.Marshal(args)
	txErr := argsJSONErr
	output := result.Stderr
	if result.MachineJSON != "" {
		output = strings.TrimRight(output, "\n") + "\n\n" + result.MachineJSON
	}
	for _, warning := range result.Warnings {
		output = strings.TrimRight(output, "\n") + "\n\n⚠ " + warning
	}
	var tx *sql.Tx
	var successRows int64
	argsJSONStr := string(argsJSON)
	if txErr == nil {
		tx, txErr = s.db.Begin()
	}
	if txErr == nil {
		// The guarded job row transitions FIRST: a concurrent transition
		// that already moved the row (a cancel won the race) makes
		// RowsAffected 0, and the loser must NOT write the book, enqueue
		// an event, or finalize success — the job stays cancelled.
		successRows, txErr = terminalUpdateExec(tx, job, terminalWrite{
			Status:        jobStatusDone,
			SetArgs:       &argsJSONStr,
			SetOutput:     &output,
			SetOutputFile: &outputFile,
			FromStatus:    jobStatusRunning,
		})
	}
	if txErr == nil && successRows > 0 {
		if job.BookID.Valid {
			_, txErr = tx.Exec(
				"UPDATE books SET status = 'done', status_message = '', dest_path = ?, format_type = ? WHERE id = ?",
				outputFile, outputFormat(outputFile), job.BookID.Int64,
			)
		}
		if txErr == nil {
			// The outbox enqueue is the LAST statement in the transaction
			// (see writeTerminalStatus for the loss semantics).
			var row webhookJobRow
			if err := tx.QueryRow(
				"SELECT id, book_id, m4b_merge_args, error, output_file FROM processing_jobs WHERE id = ?",
				job.ID,
			).Scan(&row.ID, &row.BookID, &row.M4bMergeArgs, &row.Error, &row.OutputFile); err != nil {
				log.Printf("webhook: read terminal row %s: %v", job.ID, err)
			} else {
				ev := webhookEventForJob(row, jobStatusDone)
				if enqueueErr := s.insertTerminalOutbox(tx, job, ev); enqueueErr != nil {
					log.Printf("webhook: enqueue terminal event for job %s: %v", job.ID, enqueueErr)
				}
			}
		}
		if txErr == nil {
			txErr = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	} else if txErr == nil {
		// Lost the transition: the row already moved to a terminal state.
		// Commit nothing (discard the no-op tx); the job stays cancelled.
		_ = tx.Rollback()
		tx = nil
		successRows = 0
	}
	if txErr != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		persistErr := fmt.Errorf("persist completed job: %v", txErr)
		rollbackErr := rollbackUpgradeLifecycleWithEvidence(exactBackup, retiredBackups, upgradeDestination(args.Upgrade), publishedEvidence(args.Upgrade), publishedIdentity(args.Upgrade))
		if rollbackErr != nil {
			persistErr = fmt.Errorf("%w; media recovery: %v", persistErr, rollbackErr)
		}
		// The success transaction failed but the engine already published:
		// keep the verified output discoverable on the failed job so the
		// media is not left at the destination with no job artifact (C31).
		// A rollback that restored prior media over the destination owns the
		// destination again; only a retire-only rollback leaves the published
		// output in place. The write rides the persist-failure guarded
		// UPDATE (SetOutputFile) — never a separate pre-read write.
		retainOutput := ""
		if args.Upgrade != nil && args.Upgrade.PublishedOutput != "" && outputFile != "" && exactBackup == nil && rollbackErr == nil {
			retainOutput = outputFile
		}
		requestUpgradeScan()
		// The rollback may have moved the consumed input back (restore of a
		// retired candidate or the exact prior file). The recovery record
		// serialized before the rollback then names a stale identity and
		// the next reprocess fails closed: re-verify and re-serialize the
		// recovery provenance AFTER the rollback so the record matches the
		// restored state (C29).
		if rollbackErr == nil && args.Upgrade != nil {
			if reconciled, paths, ok := reconcileRecoveredUpgradeArgs(&args); ok {
				args = reconciled
				args.SrcPaths = paths
				if reSerialized, err := json.Marshal(args); err == nil {
					argsJSON = reSerialized
					argsJSONErr = nil
				}
			}
		}
		recoveryPath := ""
		if args.MovedSource != nil {
			recoveryPath = filepath.Join(args.MovedSource.Root, args.MovedSource.Relative)
			persistErr = fmt.Errorf("%w; moved source remains at %s", persistErr, recoveryPath)
		}
		log.Printf("%v", persistErr)
		persistErrStr := persistErr.Error()
		w := terminalWrite{Status: jobStatusError, SetError: &persistErrStr, FromStatus: jobStatusRunning}
		if retainOutput != "" {
			w.SetOutputFile = &retainOutput
		}
		// The guarded terminal UPDATE runs FIRST and arbitrates against a
		// concurrent transition (a cancel won the race): a lost transition
		// means another owner already finalized, so the recovery provenance,
		// the book error write, and the progress/finalize must NOT run.
		rows, dbErr := s.writeTerminalStatus(job, w)
		if dbErr != nil {
			log.Printf("mark job %s persist-failed: %v", job.ID, dbErr)
		}
		if dbErr != nil || rows > 0 {
			// Recovery provenance and the book error write ride with the won
			// transition. A lost transition leaves the winner's row, output,
			// and book status untouched.
			if argsJSONErr == nil {
				if _, recoveryErr := s.db.Exec("UPDATE processing_jobs SET m4b_merge_args = ?, output = ? WHERE id = ?", string(argsJSON), output, job.ID); recoveryErr != nil {
					log.Printf("persist recovery provenance for job %s at %s: %v", job.ID, recoveryPath, recoveryErr)
				} else if recoveryPath != "" {
					log.Printf("job %s failed its success transaction; moved source recovery location: %s", job.ID, recoveryPath)
				}
			}
			if job.BookID.Valid {
				s.db.Exec("UPDATE books SET status = 'error', status_message = ? WHERE id = ?", persistErr.Error(), job.BookID.Int64)
			}
			if state != nil {
				state.finalize(`{"status":"error","message":"`+escapeJSON(persistErrStr)+`"}`, persistErr)
			}
			s.forgetJob(job.ID)
		}
		return
	}
	if successRows > 0 {
		for _, warning := range finishUpgradeLifecycle(exactBackup, retiredBackups) {
			log.Printf("upgrade job %s: %s", job.ID, warning)
		}
		requestUpgradeScan()
		if state != nil {
			state.finalize(`{"status":"done","message":"processing complete"}`, nil)
		}
		s.forgetJob(job.ID)
		return
	}
	// The success transition LOST (a cancel won the race): the job stays
	// cancelled and the book keeps its restore. Release the media-action
	// gate the upgrade worker may hold by queueing the refresh, but do NOT
	// finish the upgrade lifecycle and do NOT report success.
	requestUpgradeScan()
	return
}

func (s *ProcessingService) failWorkerJob(job *models.ProcessingJob, state *jobState, err error, output string) {
	s.writeErrorPath(job, state, err, output)
}

// finalizeCancelled marks a running job cancelled in the DB after its
// m4b-merge process was killed via the job context, persists the stdout the
// killed run had already produced, restores the book to its PRE-QUEUE status
// (only if it is still 'processing'), and emits the terminal progress
// signal. The queued-cancel path leaves the book untouched (it never left
// its pre-queue state); this is the running path. Restoring the stored
// pre-queue status — not a hard-coded 'matched' — keeps a reprocessed
// 'done' book at 'done' and a 'pending' book at 'pending' (finding: F28).
func (s *ProcessingService) finalizeCancelled(job *models.ProcessingJob, stdout string) {
	s.finalizeCancelledWithOutputFile(job, stdout, "")
}

// finalizeCancelledWithOutputFile is finalizeCancelled with an optional
// verified retained-output path folded into the same guarded UPDATE (never
// a separate pre-read write).
func (s *ProcessingService) finalizeCancelledWithOutputFile(job *models.ProcessingJob, stdout, outputFile string) {
	// Conditional on the job still being 'running': a run that finished
	// successfully in the kill window owns the terminal 'done' state.
	cancelMsg := "cancelled by user"
	w := terminalWrite{
		Status:     jobStatusCancelled,
		SetError:   &cancelMsg,
		SetOutput:  &stdout,
		FromStatus: jobStatusRunning,
	}
	if outputFile != "" {
		w.SetOutputFile = &outputFile
	}
	// The book restore rides the SAME transaction as the guarded job UPDATE
	// (winner-only): a post-commit restore could land after a new job claimed
	// the book, leaving a running job with a restored-status book.
	if job.BookID.Valid {
		pre := ""
		if job.BookPreStatus.Valid {
			pre = job.BookPreStatus.String
		}
		if pre == "" {
			pre = s.bookPreStatus(job.ID)
		}
		w.BookStatus = pre
	}
	if _, err := s.writeTerminalStatus(job, w); err != nil {
		log.Printf("finalize cancelled job %s: %v", job.ID, err)
	}
	if state := s.GetJob(job.ID); state != nil {
		state.finalize(cancelledProgressMsg, nil)
	}
	s.forgetJob(job.ID)
}

// StartProcessingRequest is the JSON body for POST /api/process.
type StartProcessingRequest struct {
	BookIDs []int64  `json:"book_ids"`
	SrcDirs []string `json:"src_dirs"`
	// OutputProfileID selects a saved output profile for this batch. Nil /
	// absent means global settings. The selection applies only to the jobs
	// created by THIS request, resolved once at queue time into a snapshot
	// stored in every job — it is never persisted on books and is not
	// reused by later queues.
	OutputProfileID    *int64            `json:"output_profile_id"`
	UpgradeReviewToken string            `json:"upgrade_review_token,omitempty"`
	UpgradeDecisions   []UpgradeDecision `json:"upgrade_decisions,omitempty"`
}

// ProcessingJobCreated is returned in the response of StartProcessing.
type ProcessingJobCreated struct {
	ID           string `json:"id"`
	BookID       int64  `json:"book_id"`
	OutputDir    string `json:"output_dir,omitempty"`
	OutputScheme string `json:"output_scheme,omitempty"`
}

// StartProcessingResponse is the JSON shape returned by StartProcessing:
// the created jobs, the request's batch identity, and the effective
// destination pair the batch was snapshotted under at queue time (both
// omitted for global-settings batches). The web derives each fresh job's
// Destination line from this pair instead of a client-cached profile,
// which may have been edited since the page loaded; it also stamps the
// fresh jobs with BatchID so the completion banner groups them as one
// run from the first paint.
type StartProcessingResponse struct {
	Jobs          []ProcessingJobCreated `json:"jobs"`
	BatchID       string                 `json:"batch_id,omitempty"`
	OutputDir     string                 `json:"output_dir,omitempty"`
	OutputScheme  string                 `json:"output_scheme,omitempty"`
	UpgradeReview *UpgradeReview         `json:"upgrade_review,omitempty"`
}

// sourceAudioPaths lists the audio inputs a queue request's source path
// names: a directory's audio entries, or the file itself. An absent path or
// a directory holding no audio yields no paths with a nil error; an
// unreadable location (permission, I/O) or a non-audio file returns an
// error, which the caller reports instead of redirecting the lookup.
func sourceAudioPaths(srcDir string) ([]string, error) {
	info, err := os.Stat(srcDir)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		entries, err := readDirectory(srcDir)
		if err != nil {
			return nil, err
		}
		paths := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Type == "file" && audio.IsAudioFile(e.Name) {
				paths = append(paths, e.Path)
			}
		}
		return paths, nil
	}
	if audio.IsAudioFile(srcDir) {
		return []string{srcDir}, nil
	}
	return nil, errors.New("not an audio file or directory")
}

// StartProcessing handles POST /api/process.
// Accepts {"book_ids": [1,2], "src_dirs": ["/input/dir1", "/input/dir2"]}.
// Each pair creates a ProcessingJob. Returns {"jobs": [{"id": "uuid", "book_id": 1}, ...]}.
func (h *Handler) StartProcessing(w http.ResponseWriter, r *http.Request) {
	var req StartProcessingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.UpgradeReviewToken != "" {
		h.confirmProcessing(w, r, req)
		return
	}
	if len(req.UpgradeDecisions) != 0 {
		writeError(w, http.StatusBadRequest, "upgrade_decisions require an upgrade_review_token")
		return
	}
	if len(req.BookIDs) == 0 {
		writeError(w, http.StatusBadRequest, "book_ids is required")
		return
	}
	if len(req.SrcDirs) == 0 {
		writeError(w, http.StatusBadRequest, "src_dirs is required")
		return
	}

	// One identity per request, shared by every job it enqueues: the queue
	// page's completion banner reports per request, and queue_seq alone
	// cannot separate two requests that land back to back.
	batchID := uuid.New().String()

	// Resolve the selected output profile (if any) ONCE, before any job is
	// created, against exactly one config snapshot: blank fields inherit
	// the current global values independently into the effective pair, and
	// the complete pair is snapshotted into every job this request creates.
	// Any resolution failure 400s/404s the whole request with zero jobs.
	runOpts, ok := h.resolveDestination(w, req.OutputProfileID, "", "")
	if !ok {
		return
	}
	if !h.probeDestinations(w, runOpts) {
		return
	}

	// Acceptance is atomic: EVERY book is validated before ANY job is
	// enqueued. A mid-batch failure used to 500 with the earlier books'
	// jobs already in the queue (some already running) while the response
	// carried no job ids — the queue page's error path never discovered
	// the work that had started. The pre-pass below performs exactly the
	// checks QueueJob would (input files, unsupported formats, snapshot,
	// active job) without inserting, so a failing book rejects the whole
	// request with zero jobs created.
	items := make([]queueBatchItem, 0, len(req.BookIDs))
	queueQue := h.svc.ProcessingSvc.proc.QueueSnapshot()
	seenBookID := make(map[int64]bool, len(req.BookIDs))
	for i, bookID := range req.BookIDs {
		// Use the corresponding src_dir (or wrap around if fewer dirs than books)
		srcDir := req.SrcDirs[i%len(req.SrcDirs)]
		if bookID > 0 {
			if seenBookID[bookID] {
				// A repeated ID would pass pre-validation (neither occurrence
				// is queued yet), then hit the active-job guard mid-batch and
				// return 409 with the first job already accepted. Reject the
				// whole request before any insert.
				writeError(w, http.StatusBadRequest, fmt.Sprintf("book %d appears more than once in the batch", bookID))
				return
			}
			seenBookID[bookID] = true
		}

		// Collect input file paths: a source is either a directory of
		// audio files (the folder route) or a bare audio file itself.
		inputPaths, readErr := sourceAudioPaths(srcDir)

		// A processed book's recorded src_path stops holding audio once its
		// run moved the files into the frozen completed directory (#593).
		// Resolve them there, exactly as the reprocess path does, before
		// treating the empty source as a missing-input failure. Only a
		// path that is absent or holds no audio qualifies: a read failure
		// keeps its cannot-read error, never a silent redirect.
		var archived *archivedInputs
		if len(inputPaths) == 0 && bookID > 0 && (readErr == nil || errors.Is(readErr, fs.ErrNotExist)) {
			if resolved, record, ok := h.queuedFallbackInputs(r.Context(), bookID, srcDir, queueQue.CompletedDir); ok {
				inputPaths = resolved
				archived = record
			}
		}

		if len(inputPaths) == 0 {
			if readErr != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot read src_dir %s: %v", srcDir, readErr))
				return
			}
			// A directory that exists but holds no audio, and whose book has
			// no inputs in the completed directory either, must reject the
			// whole request. Skipping it returned 200 with zero jobs for
			// that book, so the queue page cleared the selection as if the
			// batch had been accepted. Keep the book-scoped log line: the
			// 400 reaches the caller, not the server log.
			log.Printf("no audio files found in %q for book %d", srcDir, bookID)
			writeError(w, http.StatusBadRequest, fmt.Sprintf("no audio files found in %s: the directory contains no .mp3, .m4a, or .m4b files", srcDir))
			return
		}

		// Same checks QueueJob runs, before any insert: an unsupported
		// container and a missing snapshot are both per-book rejections
		// that would otherwise leave the batch half-queued.
		if unsupported := firstUnsupportedMergePath(inputPaths); unsupported != "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported input format %q: m4b-merge accepts .mp3, .m4a, .m4b only", unsupported))
			return
		}
		if bookID > 0 {
			captured, err := h.svc.ProcessingSvc.loadSnapshotForQueue(bookID, queueQue)
			if err != nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("load snapshot for queue: %v", err))
				return
			}
			if captured == nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("book %d has no captured snapshot: re-match or re-preview it before processing", bookID))
				return
			}
			if h.svc.ProcessingSvc.hasActiveJobForBook(bookID) {
				// The book already has a queued/running job: re-queuing
				// would double-process the same source, so refuse.
				writeError(w, http.StatusConflict, fmt.Sprintf("book %d already has an active processing job", bookID))
				return
			}
		}
		items = append(items, queueBatchItem{
			BookID:         bookID,
			SrcPaths:       inputPaths,
			Source:         srcDir,
			ArchivedInputs: archived,
		})
	}

	if h.svc.OutputIndexSvc != nil {
		h.svc.ProcessingSvc.setOutputIndexService(h.svc.OutputIndexSvc)
	}
	if h.svc.OutputIndexSvc != nil && h.svc.OutputIndexSvc.Enabled() {
		reviewState, review, err := h.prepareUpgradeReview(r.Context(), upgradeReviewScope{Binding: requestBinding(req)}, runOpts, queueQue, items, nil)
		if errors.Is(err, errUpgradeDestinationCollision) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, "prepare existing-media review: "+err.Error())
			return
		}
		if review != nil {
			token, err := h.storeUpgradeReview(reviewState)
			if errors.Is(err, errUpgradeReviewFull) {
				writeError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "store upgrade review: "+err.Error())
				return
			}
			review.Token = token
			writeJSON(w, http.StatusOK, StartProcessingResponse{
				Jobs: []ProcessingJobCreated{}, UpgradeReview: review,
			})
			return
		}
		if reviewState != nil {
			items = reviewState.Items
		}
	}

	// The batch is ONE transaction: every insert and the batch closure
	// commit together, and the dispatcher is woken only after the commit,
	// so workers never see a partial batch and a mid-batch failure rolls
	// the whole request back with zero accepted jobs (finding: atomic
	// batch enqueue).
	batchIDs, err := h.svc.ProcessingSvc.QueueBatch(r.Context(), batchID, runOpts, queueQue, items)
	switch {
	case errors.Is(err, errActiveJobForBook):
		// The active-job guard is the advisory fast path in the
		// pre-pass; the atomic INSERT is authoritative. A 409 after the
		// pre-pass means a concurrent enqueue won in the small window
		// between the check and the batch transaction — the whole request
		// is rejected, no job is accepted.
		writeError(w, http.StatusConflict, "book already has an active processing job")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("queue job: %v", err))
		return
	}

	jobs := make([]ProcessingJobCreated, 0, len(items))
	for i, item := range items {
		jobs = append(jobs, ProcessingJobCreated{
			ID:     batchIDs[i],
			BookID: item.BookID,
		})
	}

	writeJSON(w, http.StatusOK, StartProcessingResponse{
		Jobs:         jobs,
		BatchID:      batchID,
		OutputDir:    runOpts.OutputDirOverride,
		OutputScheme: runOpts.PathFormatOverride,
	})
}

// resolveDestination validates profileID and the explicit overrides (exactly
// one of the two inputs may be present) and returns the resolved
// queueDestination: a profile resolves against one config snapshot with blank
// fields inheriting the globals independently; explicit overrides are
// validated field-by-field (a blank field omits that override, so each side
// may inherit independently). Writes the response on failure and returns ok
// false; runOpts is valid (zero = full globals) when ok is true.
func (h *Handler) resolveDestination(w http.ResponseWriter, profileID *int64, overrideDir, overrideFormat string) (runOpts queueDestination, ok bool) {
	// A field the client sent with ANY characters is an override, even
	// whitespace-only (which the empty-inherit branches below reject
	// explicitly): counting trimmed emptiness as "set" would let a sent
	// whitespace-only format slip past validation and inherit the global.
	overridesSet := overrideDir != "" || overrideFormat != ""
	if profileID != nil && overridesSet {
		writeError(w, http.StatusBadRequest, "Choose either an output profile or explicit output overrides, not both.")
		return queueDestination{}, false
	}
	if profileID != nil {
		if *profileID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid output profile id")
			return queueDestination{}, false
		}
		profile, err := h.getOutputProfile(*profileID)
		if err != nil {
			if errors.Is(err, errProfileNotFound) {
				writeError(w, http.StatusNotFound, "output profile not found")
			} else {
				writeError(w, http.StatusInternalServerError, "load output profile: "+err.Error())
			}
			return queueDestination{}, false
		}
		cm := h.svc.Config
		if cm == nil {
			writeError(w, http.StatusInternalServerError, "settings manager unavailable")
			return queueDestination{}, false
		}
		cfg := cm.Config()
		effDir := strings.TrimSpace(profile.OutputDir)
		if effDir == "" {
			effDir = strings.TrimSpace(cfg.Directories.OutputDir)
		}
		effFormat := strings.TrimSpace(profile.OutputScheme)
		if effFormat == "" {
			effFormat = strings.TrimSpace(cfg.Processing.PathFormat)
		}
		// An empty effective destination means the global value itself is
		// empty: refuse before any job exists. Never run filepath.Abs on ""
		// (it would silently substitute the process working directory).
		if effDir == "" {
			writeError(w, http.StatusBadRequest, "output directory is not set (set the profile override or the global output directory)")
			return queueDestination{}, false
		}
		if effFormat == "" {
			writeError(w, http.StatusBadRequest, "output path format is not set (set the profile format or the global path format)")
			return queueDestination{}, false
		}
		absDir, err := filepath.Abs(effDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot resolve output directory %s: %v", effDir, err))
			return queueDestination{}, false
		}
		// The relative-format validator is deliberately applied to the
		// effective format even when it was inherited from the global
		// setting: a profile-started job must land inside its root.
		if err := audio.ValidateRelativePathFormat(effFormat); err != nil {
			writeError(w, http.StatusBadRequest, "output path format: "+err.Error())
			return queueDestination{}, false
		}
		pid := profile.ID
		return queueDestination{OutputDirOverride: absDir, PathFormatOverride: effFormat, OutputProfileID: &pid, OutputProfileName: profile.Name}, true
	}
	if overridesSet {
		if dir := strings.TrimSpace(overrideDir); dir != "" {
			// An explicit dir is a destination root and must be absolute,
			// mirroring validateProfile's save-time rule (the queue page and
			// the record-page dialog copy it too). Empty dir is "inherit the
			// global", not an override. filepath.IsAbs is
			// platform-appropriate: C:\output and UNC roots on the Windows
			// build, /... on Unix.
			if !filepath.IsAbs(dir) {
				writeError(w, http.StatusBadRequest, "output directory must be an absolute path")
				return queueDestination{}, false
			}
			absDir, err := filepath.Abs(dir)
			if err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot resolve output directory %s: %v", dir, err))
				return queueDestination{}, false
			}
			runOpts.OutputDirOverride = absDir
		}
		// A field the client sent with any characters is an override — a
		// whitespace-only format is not blank, so it must not silently
		// inherit the global format.
		if overrideFormat != "" {
			format := strings.TrimSpace(overrideFormat)
			if format == "" {
				writeError(w, http.StatusBadRequest, "output path format is empty")
				return queueDestination{}, false
			}
			if err := audio.ValidateRelativePathFormat(format); err != nil {
				writeError(w, http.StatusBadRequest, "output path format: "+err.Error())
				return queueDestination{}, false
			}
			runOpts.PathFormatOverride = format
		}
		return runOpts, true
	}
	return queueDestination{}, true
}

// probeDestinations probes every directory this request's jobs will write to
// before the first job exists: a profile, explicit-override, or global
// destination whose mount changed after it was saved must 400 the request
// with zero jobs instead of queueing one that dies at run time. Save-time
// probing cannot cover a later remount, uid change, or env-var override, so
// this is the second, request-level gate.
func (h *Handler) probeDestinations(w http.ResponseWriter, runOpts queueDestination) (ok bool) {
	cm := h.svc.Config
	if cm == nil {
		return true
	}
	cfg := cm.Config()
	effDir := strings.TrimSpace(cfg.Directories.OutputDir)
	if runOpts.OutputDirOverride != "" {
		effDir = runOpts.OutputDirOverride
	}
	if effDir != "" {
		if err := audio.CheckDirWritable(effDir); err != nil {
			writeError(w, http.StatusBadRequest, "output directory "+err.Error())
			return false
		}
	}
	if completed := strings.TrimSpace(cfg.Directories.CompletedDir); completed != "" {
		if err := audio.CheckDirWritable(completed); err != nil {
			writeError(w, http.StatusBadRequest, "completed directory "+err.Error())
			return false
		}
	}
	return true
}

// errReprocessNoRun / errReprocessNoInputs are the two reprocess refusal
// states, mapped to their operator sentences by the handlers.
var (
	errReprocessNoRun    = errors.New("no recorded processing run")
	errReprocessNoInputs = errors.New("no recorded input files")
)

// latestMergeJob returns the book's newest action='merge' job row with its
// parsed jobArgs. Error classes: errReprocessNoRun (no merge job row),
// errReprocessNoInputs (row exists, args empty/unparseable/no src_paths).
// Malformed legacy args never surface as a server error.
func (h *Handler) latestMergeJob(bookID int64) (jobArgs, models.ProcessingJob, error) {
	var job models.ProcessingJob
	// Legacy merge rows predate the column and carry NULL: scan through a
	// nullable type so NULL maps to the no-inputs path, never to a 500.
	var argsJSON sql.NullString
	err := h.svc.DB.QueryRow(
		"SELECT id, m4b_merge_args, status, created_at FROM processing_jobs WHERE book_id = ? AND action = 'merge' ORDER BY created_at DESC, rowid DESC LIMIT 1",
		bookID,
	).Scan(&job.ID, &argsJSON, &job.Status, &job.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		job.M4bMergeArgs = ""
		return jobArgs{}, job, errReprocessNoRun
	}
	if err != nil {
		return jobArgs{}, job, err
	}
	job.M4bMergeArgs = argsJSON.String
	var args jobArgs
	if err := json.Unmarshal([]byte(job.M4bMergeArgs), &args); err != nil || len(args.SrcPaths) == 0 {
		return jobArgs{}, job, errReprocessNoInputs
	}
	return args, job, nil
}

// locateInputs resolves each recorded input path: preferred
// CompletedDir/<basename> (only when completedDir != ""), else the stored
// original path. It preserves srcPaths order and returns the resolved paths
// plus how many came from the completed dir vs. the original path and the
// basenames found in neither. A basename present in BOTH locations counts as
// completed (first candidate wins). Source files only, never the converted
// output (dest_path/output_file).
func locateInputs(srcPaths []string, completedDir string) (resolved []string, foundCompleted, foundOriginal int, missing []string) {
	resolved = make([]string, 0, len(srcPaths))
	for _, p := range srcPaths {
		base := filepath.Base(p)
		if completedDir != "" && isLocatedInput(filepath.Join(completedDir, base)) {
			resolved = append(resolved, filepath.Join(completedDir, base))
			foundCompleted++
			continue
		}
		if isLocatedInput(p) {
			resolved = append(resolved, p)
			foundOriginal++
			continue
		}
		missing = append(missing, base)
	}
	return resolved, foundCompleted, foundOriginal, missing
}

func locateJobInputs(args jobArgs, completedDir string) (resolved []string, foundMoved, foundCompleted, foundOriginal int, missing []string, provenance *movedSourceProvenance, provenanceErr error) {
	if len(args.SrcPaths) == 1 && (args.MovedSource != nil || args.ReprocessInput != nil || args.MovedSourcePath != "") {
		provenance, movedPath, err := movedProvenanceForJob(args)
		if err != nil && (args.MovedSource != nil || args.ReprocessInput != nil) {
			return nil, 0, 0, 0, []string{filepath.Base(args.SrcPaths[0])}, nil, err
		}
		if err == nil && provenance != nil {
			return []string{movedPath}, 1, 0, 0, nil, provenance, nil
		}
	}
	resolved, foundCompleted, foundOriginal, missing = locateInputs(args.SrcPaths, completedDir)
	return resolved, 0, foundCompleted, foundOriginal, missing, nil, nil
}

// sourceInputsBelongTo reports whether every recorded input was consumed
// from srcDir: the file itself (single-file import) or a direct child of the
// imported directory (readDirectory is top-level only). It binds a run's
// history to the source the request names, so a run from a different source
// cannot supply audio after books.src_path was edited or the caller passed
// another directory.
func sourceInputsBelongTo(srcPaths []string, srcDir string) bool {
	if len(srcPaths) == 0 {
		return false
	}
	src := filepath.Clean(srcDir)
	for _, p := range srcPaths {
		clean := filepath.Clean(p)
		if clean != src && filepath.Clean(filepath.Dir(clean)) != src {
			return false
		}
	}
	return true
}

// verifyArchivedInputs re-verifies a frozen archive record: every recorded
// input must resolve under its recorded root (no-follow) with its recorded
// identity, at exactly the queued source path.
func verifyArchivedInputs(ctx context.Context, record *archivedInputs, srcPaths []string) bool {
	if record == nil || len(record.Inputs) == 0 || len(record.Inputs) != len(srcPaths) {
		return false
	}
	for i := range record.Inputs {
		in := record.Inputs[i]
		if in.Identity == (audio.FileIdentity{}) {
			return false
		}
		path, _, _, err := verifyMovedSourceContent(ctx, in, false)
		if err != nil || filepath.Clean(path) != filepath.Clean(srcPaths[i]) {
			return false
		}
	}
	return true
}

// archivedJobInputs resolves a recorded run's frozen archive association.
// present reports that the row was queued by the queue fallback; verified
// reports that every recorded input still matches its root and identity. A
// present-but-unverified record must be refused by the caller: falling back
// to a basename match could accept a substituted file.
func archivedJobInputs(ctx context.Context, args jobArgs) (paths []string, record *archivedInputs, present, verified bool) {
	record = args.ArchivedInputs
	if record == nil {
		return nil, nil, false, false
	}
	if len(record.Inputs) != len(args.SrcPaths) || !verifyArchivedInputs(ctx, record, args.SrcPaths) {
		return nil, record, true, false
	}
	return args.SrcPaths, record, true, true
}

// verifiedCompletedInput records a completed-directory entry as an archived
// input: it resolves the entry under a rooted, no-follow handle, refuses a
// symlink or non-regular file, and binds the CURRENT identity so the worker
// re-checks the same file before the engine runs.
func verifiedCompletedInput(ctx context.Context, root, base string) (movedSourceProvenance, string, bool) {
	p := movedSourceProvenance{Root: root, Relative: base}
	path, identity, _, err := verifyMovedSourceContent(ctx, p, false)
	if err != nil {
		return movedSourceProvenance{}, "", false
	}
	p.Identity = identity
	return p, path, true
}

// queuedFallbackInputs resolves a queue request's inputs from the completed
// directory recorded on the book's latest run, for a request whose source
// path no longer holds audio because that run moved the files (#593).
//
// It answers only when the request names the book's OWN recorded source path
// AND the history is bound to that source: an ordinary run must have consumed
// its inputs from srcDir, and a run this fallback already queued must carry
// the same source path. The returned record holds a rooted, identity-verified
// location per input, so the worker re-checks the same files and a later
// queue attempt for the same source reuses them instead of trusting a fresh
// basename match. ok is false whenever any input cannot be verified at a
// completed location, so the caller's missing-input path decides.
func (h *Handler) queuedFallbackInputs(ctx context.Context, bookID int64, srcDir, liveCompletedDir string) (paths []string, record *archivedInputs, ok bool) {
	var recorded string
	if err := h.svc.DB.QueryRow("SELECT COALESCE(src_path, '') FROM books WHERE id = ?", bookID).Scan(&recorded); err != nil {
		return nil, nil, false
	}
	if recorded == "" || filepath.Clean(recorded) != filepath.Clean(srcDir) {
		return nil, nil, false
	}
	args, _, err := h.latestMergeJob(bookID)
	if err != nil {
		return nil, nil, false
	}
	// The same frozen-completed-directory rule as reprocess: the run's own
	// value, with the live global only for a legacy row that predates the
	// freeze (a post-cutover row with completion deliberately disabled keeps
	// its frozen empty value).
	completedDir := args.CompletedDir
	if args.Snapshot == nil && completedDir == "" {
		completedDir = strings.TrimSpace(liveCompletedDir)
	}

	if prior := args.ArchivedInputs; prior != nil {
		// A run this fallback queued already carries its verified archive
		// association. Reuse it only for the same source and while every
		// recorded identity still matches. A failed check fails CLOSED: the
		// worker persists a verified relocation after a successful run, and a
		// fresh basename match here could re-pin a substituted file.
		if filepath.Clean(prior.SourcePath) != filepath.Clean(srcDir) {
			return nil, nil, false
		}
		if verifyArchivedInputs(ctx, prior, args.SrcPaths) {
			return args.SrcPaths, prior, true
		}
		return nil, nil, false
	}
	if !sourceInputsBelongTo(args.SrcPaths, srcDir) {
		return nil, nil, false
	}

	resolved, _, _, foundOriginal, missing, prov, provErr := locateJobInputs(args, completedDir)
	if provErr != nil || len(missing) > 0 || len(resolved) == 0 || foundOriginal > 0 {
		return nil, nil, false
	}
	if prov != nil {
		return resolved, &archivedInputs{SourcePath: filepath.Clean(srcDir), Inputs: []movedSourceProvenance{*prov}}, true
	}
	if completedDir == "" {
		return nil, nil, false
	}
	inputs := make([]movedSourceProvenance, 0, len(resolved))
	verified := make([]string, 0, len(resolved))
	for _, p := range resolved {
		in, path, ok := verifiedCompletedInput(ctx, completedDir, filepath.Base(p))
		if !ok {
			return nil, nil, false
		}
		inputs = append(inputs, in)
		verified = append(verified, path)
	}
	return verified, &archivedInputs{SourcePath: filepath.Clean(srcDir), Inputs: inputs}, true
}

// isLocatedInput reports whether path exists as a REGULAR FILE: a directory
// in the completed dir named like a recorded input must not shadow the
// original file (m4b-merge reads inputs as files), and a recorded path that
// now holds a directory is equally not an input.
func isLocatedInput(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// GetBookReprocess handles GET /api/books/{id}/reprocess — the preview the
// record-page dialog shows before the operator starts: latest merge run
// snapshot + where each recorded input file currently lives.
func (h *Handler) GetBookReprocess(w http.ResponseWriter, r *http.Request) {
	bookID := parseInt64Param(chiURLParam(r, "id"))
	if bookID == -1 {
		writeError(w, http.StatusBadRequest, "invalid book ID")
		return
	}
	// 404 for an unknown book (the record page only links here from an
	// existing book, but the endpoint stays correct standalone).
	var one int64
	if err := h.svc.DB.QueryRow("SELECT 1 FROM books WHERE id = ?", bookID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "book not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "book lookup: "+err.Error())
		return
	}

	resp := map[string]any{"available": true}
	// The live global is captured here (for the legacy-row fallback below)
	// but is NOT what the response ships: the response names the directory
	// the reprocess lookup actually searches (the run's frozen value), and
	// that is computed after latestMergeJob.
	liveCompletedDir := ""
	if h.svc.Config != nil {
		liveCompletedDir = strings.TrimSpace(h.svc.Config.Config().Directories.CompletedDir)
	}

	args, job, err := h.latestMergeJob(bookID)
	if err == errReprocessNoRun {
		writeJSON(w, http.StatusOK, reprocessUnavailable("No recorded processing run for this book — re-ingest the source to process it."))
		return
	}
	if err == errReprocessNoInputs {
		writeJSON(w, http.StatusOK, reprocessUnavailable("No original input files were recorded for this book — reprocess is not available."))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "latest merge job: "+err.Error())
		return
	}

	// Locate the run's inputs against the FROZEN completed directory recorded
	// on that job (finding: reprocess used only the live global, so a run whose
	// sources moved to its own completed dir — later cleared or re-pointed in
	// Settings — would report the inputs missing even though they remain in the
	// recorded job's directory). The live-global fallback is LEGACY-ROW ONLY
	// (args.Snapshot == nil): a post-cutover row with completion deliberately
	// disabled carries a frozen empty CompletedDir and must keep it — falling
	// back to the live global would locate an unrelated same-basename file in
	// a directory the run never used.
	completedDir := args.CompletedDir
	if args.Snapshot == nil && completedDir == "" {
		completedDir = liveCompletedDir
	}
	// The response names the directory THIS lookup searches (the frozen
	// value, or the live global for a legacy row), not the live global
	// itself: when the two differ and an input is missing, telling the
	// operator to restore it in the live directory would not satisfy a
	// lookup that keeps searching the frozen one.
	resp["completed_dir"] = completedDir
	var resolved []string
	var foundMoved, foundCompleted, foundOriginal int
	var missing []string
	if archivedPaths, _, present, verified := archivedJobInputs(r.Context(), args); present {
		// A queue-fallback run's archived record is the authoritative
		// association. A failed verification reports every recorded input
		// missing; re-resolving the same names could accept a substituted
		// file.
		if verified {
			resolved = archivedPaths
			foundCompleted = len(archivedPaths)
		} else {
			for _, p := range args.SrcPaths {
				missing = append(missing, filepath.Base(p))
			}
		}
	} else {
		resolved, foundMoved, foundCompleted, foundOriginal, missing, _, _ = locateJobInputs(args, completedDir)
	}
	found := len(resolved)
	// The wire contract is an array (possibly empty), never null: the dialog
	// reads missing.length directly.
	if missing == nil {
		missing = []string{}
	}

	outputDir, outputScheme := args.outputDestination()
	resp["last_run"] = map[string]any{
		"job_id":        job.ID,
		"created_at":    job.CreatedAt,
		"output_dir":    outputDir,
		"output_scheme": outputScheme,
	}
	resp["inputs"] = map[string]any{
		"total":                 len(args.SrcPaths),
		"found":                 found,
		"found_in_moved_output": foundMoved,
		"found_in_completed":    foundCompleted,
		"found_in_original":     foundOriginal,
		"missing":               missing,
	}
	writeJSON(w, http.StatusOK, resp)
}

// reprocessUnavailable shapes the available:false preview: the operator
// sentence in reason, last_run/inputs omitted entirely.
func reprocessUnavailable(reason string) map[string]any {
	return map[string]any{"available": false, "reason": reason}
}

// StartReprocessRequest is the JSON body for POST /api/process/reprocess.
// Only book_id is required; OutputProfileID and the blank-inherit overrides
// are the same edited-settings surface as the queue page (blanks inherit the
// current global settings at run time).
type StartReprocessRequest struct {
	BookID          int64  `json:"book_id"`
	OutputProfileID *int64 `json:"output_profile_id"`
	OutputDir       string `json:"output_dir"`
	PathFormat      string `json:"path_format"`
	// A reprocess that finds existing media returns an upgrade review. The
	// confirmation repeats this request and adds the review token and one
	// decision per reviewed book.
	UpgradeReviewToken string            `json:"upgrade_review_token,omitempty"`
	UpgradeDecisions   []UpgradeDecision `json:"upgrade_decisions,omitempty"`
}

// StartReprocess handles POST /api/process/reprocess — queues one reprocess
// job for a single book from located original input files.
func (h *Handler) StartReprocess(w http.ResponseWriter, r *http.Request) {
	var req StartReprocessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.BookID <= 0 {
		writeError(w, http.StatusBadRequest, "book_id is required")
		return
	}
	if req.UpgradeReviewToken != "" {
		h.confirmReprocess(w, r, req)
		return
	}
	if len(req.UpgradeDecisions) != 0 {
		writeError(w, http.StatusBadRequest, "upgrade_decisions require an upgrade_review_token")
		return
	}

	// Book row must exist. The endpoint does NOT gate on book status (same
	// as StartProcessing): the record page only offers the action on done
	// books, and the below active-job guard is the operative protection.
	var one int64
	if err := h.svc.DB.QueryRow("SELECT 1 FROM books WHERE id = ?", req.BookID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "book not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "book lookup: "+err.Error())
		return
	}

	if h.svc.ProcessingSvc.hasActiveJobForBook(req.BookID) {
		writeError(w, http.StatusConflict, fmt.Sprintf("book %d already has an active processing job", req.BookID))
		return
	}

	args, _, err := h.latestMergeJob(req.BookID)
	switch {
	case err == errReprocessNoRun:
		writeError(w, http.StatusBadRequest, "No recorded processing run for this book — re-ingest the source to process it.")
		return
	case err == errReprocessNoInputs:
		writeError(w, http.StatusBadRequest, "No original input files were recorded for this book — reprocess is not available.")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "latest merge job: "+err.Error())
		return
	}

	// Locate inputs against the FROZEN completed directory recorded on the run
	// (finding: the live global alone misses a run whose sources moved to its
	// own completed dir after the setting was cleared/re-pointed); a legacy row
	// (args.Snapshot == nil) with no frozen value falls back to the live
	// global. A post-cutover row with completion deliberately disabled carries
	// a frozen empty CompletedDir and must keep it — the live global would
	// locate an unrelated same-basename file in a directory the run never used.
	completedDir := args.CompletedDir
	if args.Snapshot == nil && completedDir == "" && h.svc.Config != nil {
		completedDir = strings.TrimSpace(h.svc.Config.Config().Directories.CompletedDir)
	}
	var resolved []string
	var foundMoved, foundCompleted int
	var missing []string
	var movedProvenance *movedSourceProvenance
	var archivedRecord *archivedInputs
	if archivedPaths, record, present, verified := archivedJobInputs(r.Context(), args); present {
		// A queue-fallback run's archived record is the authoritative
		// association; carry it so the worker re-verifies the same files
		// instead of consuming a basename match.
		if !verified {
			writeError(w, http.StatusBadRequest, "Archived input files could not be verified: the recorded files changed or are missing.")
			return
		}
		resolved, archivedRecord = archivedPaths, record
		foundCompleted = len(resolved)
	} else {
		var provenanceErr error
		resolved, foundMoved, foundCompleted, _, missing, movedProvenance, provenanceErr = locateJobInputs(args, completedDir)
		if provenanceErr != nil {
			writeError(w, http.StatusBadRequest, "Moved source could not be verified: "+provenanceErr.Error())
			return
		}
		if len(missing) > 0 {
			locations := "in the recorded source paths"
			if completedDir != "" {
				locations = fmt.Sprintf("looked in %s and the recorded source paths", completedDir)
			}
			writeError(w, http.StatusBadRequest, "Original input files not found: "+strings.Join(missing, ", ")+
				" ("+locations+")")
			return
		}
	}

	runOpts, ok := h.resolveDestination(w, req.OutputProfileID, req.OutputDir, req.PathFormat)
	if !ok {
		return
	}
	if movedProvenance != nil {
		runOpts.ReprocessInput = movedProvenance
	}
	runOpts.ArchivedInputs = archivedRecord
	if !h.probeDestinations(w, runOpts) {
		return
	}

	// No batch id: a reprocess is a single job, not a request batch. A
	// batch id here would make latestBatchID select this row as the newest
	// batch while batch_closed stays 0, so the batch aggregate could never
	// report it terminal and the process page's completion banner (and the
	// failed-run action it carries) would never appear (finding: reprocess
	// batch never closes).
	if h.svc.OutputIndexSvc != nil {
		h.svc.ProcessingSvc.setOutputIndexService(h.svc.OutputIndexSvc)
	}
	var jobID string
	if h.svc.OutputIndexSvc != nil && h.svc.OutputIndexSvc.Enabled() {
		items := []queueBatchItem{{
			BookID:   req.BookID,
			SrcPaths: resolved,
			Source:   completedDir,
		}}
		queueQue := h.svc.ProcessingSvc.proc.QueueSnapshot()
		scope := upgradeReviewScope{
			Binding: reprocessBinding(req),
			Reprocess: &upgradeReprocessState{
				BookID:       req.BookID,
				SrcPaths:     append([]string(nil), resolved...),
				CompletedDir: completedDir,
			},
		}
		reviewState, review, err := h.prepareUpgradeReview(r.Context(), scope, runOpts, queueQue, items, nil)
		if errors.Is(err, errUpgradeDestinationCollision) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, "prepare existing-media review: "+err.Error())
			return
		}
		if review != nil {
			token, err := h.storeUpgradeReview(reviewState)
			if errors.Is(err, errUpgradeReviewFull) {
				writeError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "store upgrade review: "+err.Error())
				return
			}
			review.Token = token
			writeJSON(w, http.StatusOK, StartProcessingResponse{
				Jobs:          []ProcessingJobCreated{},
				UpgradeReview: review,
				OutputDir:     runOpts.OutputDirOverride,
				OutputScheme:  runOpts.PathFormatOverride,
			})
			return
		}
		if reviewState != nil {
			items = reviewState.Items
		}
		ids, err := h.svc.ProcessingSvc.QueueBatch(r.Context(), "", runOpts, queueQue, items)
		switch {
		case errors.Is(err, errActiveJobForBook):
			writeError(w, http.StatusConflict, fmt.Sprintf("book %d already has an active processing job", req.BookID))
			return
		case errors.Is(err, errUpgradeReviewStale):
			writeError(w, http.StatusConflict, "review inputs changed; start processing again")
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("queue job: %v", err))
			return
		}
		jobID = ids[0]
	} else {
		jobID, err = h.svc.ProcessingSvc.QueueJob(r.Context(), req.BookID, resolved, runOpts, "")
		switch {
		case errors.Is(err, errActiveJobForBook):
			writeError(w, http.StatusConflict, fmt.Sprintf("book %d already has an active processing job", req.BookID))
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("queue job: %v", err))
			return
		}
	}

	// Keep the provenance of the run visible in the history row. The job is
	// already queued and may already be running: a detail-write failure is a
	// log line, not a 500 that would fake the run as failed.
	detail := "reprocess: inputs from original source paths"
	if foundCompleted > 0 {
		detail = fmt.Sprintf("reprocess: %d of %d inputs from completed directory", foundCompleted, len(args.SrcPaths))
	}
	if foundMoved > 0 {
		detail = "reprocess: input from the moved output file"
	}
	if _, err := h.svc.DB.Exec("UPDATE processing_jobs SET detail = ? WHERE id = ?", detail, jobID); err != nil {
		log.Printf("record reprocess provenance for job %s: %v", jobID, err)
	}

	writeJSON(w, http.StatusOK, StartProcessingResponse{
		Jobs:         []ProcessingJobCreated{{ID: jobID, BookID: req.BookID}},
		OutputDir:    runOpts.OutputDirOverride,
		OutputScheme: runOpts.PathFormatOverride,
	})
}

// jobResp converts a jobs-table row to its clean JSON shape, shared by the
// list and active endpoints so the two payloads stay identical. sql.Null* is
// what the columns carry, hence the per-field nil/unwrapping.
func jobResp(job models.ProcessingJob) map[string]any {
	resp := map[string]any{
		"id":           job.ID,
		"book_id":      nil,
		"status":       job.Status,
		"action":       job.Action,
		"detail":       nil,
		"output":       job.Output,
		"error":        nil,
		"output_file":  nil,
		"started_at":   nil,
		"completed_at": nil,
		"created_at":   job.CreatedAt,
		"queue_order":  job.QueueSeq,
	}
	// Present only for v15+ rows: pre-batch history has no request
	// identity, and the banner groups those by queue_seq adjacency.
	if job.BatchID != nil {
		resp["batch_id"] = *job.BatchID
	}
	if job.BookID.Valid {
		resp["book_id"] = job.BookID.Int64
	}
	if job.Detail != nil {
		resp["detail"] = *job.Detail
	}
	if job.Error != nil {
		resp["error"] = *job.Error
	}
	if job.OutputFile != nil {
		resp["output_file"] = *job.OutputFile
	}
	if job.StartedAt != nil {
		resp["started_at"] = *job.StartedAt
	}
	if job.CompletedAt != nil {
		resp["completed_at"] = *job.CompletedAt
	}
	// Decoding is best-effort: audit rows and legacy rows without merge args stay bare.
	if job.M4bMergeArgs != "" {
		var args jobArgs
		if err := json.Unmarshal([]byte(job.M4bMergeArgs), &args); err == nil {
			outputDir, outputScheme := args.outputDestination()
			if outputDir != "" {
				resp["output_dir"] = outputDir
			}
			if outputScheme != "" {
				resp["output_scheme"] = outputScheme
			}
		}
	}
	return resp
}

const jobsColumns = "id, book_id, status, action, detail, output, error, output_file, started_at, completed_at, created_at, m4b_merge_args, batch_id, COALESCE(queue_seq, rowid) AS queue_seq"

// BatchAggregate is the bounded latest-batch rollup in the /jobs response:
// the queue page's completion banner reads only this, so it must stay small
// and correct for a batch of any size. Per-status counts, the batch's wall
// clock, and its queue-order window (last_seq is the newest-batch marker
// the client derives its dismissal identity from). JobIDs carries the
// batch's row ids in queue order; the paged batch fetch (?batch_id=ID)
// serves the same order, so the client can merge pages into the list.
type BatchAggregate struct {
	BatchID     string   `json:"batch_id"`
	Total       int      `json:"total"`
	Done        int      `json:"done"`
	Failed      int      `json:"failed"`
	Cancelled   int      `json:"cancelled"`
	InFlight    int      `json:"in_flight"`
	AllTerminal bool     `json:"all_terminal"`
	StartedAt   *string  `json:"started_at,omitempty"`
	FinishedAt  *string  `json:"finished_at,omitempty"`
	LastSeq     int64    `json:"last_seq"`
	JobIDs      []string `json:"job_ids"`
}

// ListJobsResponse is the JSON shape returned by GET /api/jobs.
type ListJobsResponse struct {
	Jobs  []map[string]any `json:"jobs"`
	Batch *BatchAggregate  `json:"batch,omitempty"`
}

// ListJobs handles GET /api/jobs?limit=N&offset=O&book_id=B&batch_id=ID.
// Returns recent jobs newest-first with clean JSON matching the single-job
// contract. When book_id is present and positive, only that book's jobs are
// returned.
// Active (queued/running) jobs are appended after the capped recent history:
// a batch of audit rows (imports, metadata saves) must not push a running
// merge — the state the page's live counters and cancel action rely on — out
// of the limit window (the queue page derives its active set from this list).
// The response also carries a BOUNDED aggregate of the newest batch (the
// completion banner's subject): counts, wall clock, and row ids computed in
// SQL, so the banner stays whole for a batch of any size without shipping
// every full batch row (output logs included) on each call. The batch rows
// themselves are fetched on demand, bounded: ?batch_id=ID pages them with
// limit/offset in queue order (the page's "Show all" toggle).
// When batch_id is present the endpoint pages that batch's rows in queue
// order (offset is a plain row offset into the queue-ordered batch); the
// optional book scope still applies. No active append and no aggregate:
// the caller already has the aggregate from its /jobs call and is
// collecting the remaining rows.
func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQueryParam(r, "limit", 20)
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	offset := parseIntQueryParam(r, "offset", 0)
	if offset < 0 {
		offset = 0
	}

	var bookID int64
	if v, ok := r.URL.Query()["book_id"]; ok && len(v) > 0 {
		// Non-numeric values are treated as absent for tolerance.
		bookID, _ = strconv.ParseInt(v[0], 10, 64)
	}

	// Paged batch fetch: ?batch_id=ID returns only that batch's rows, in
	// queue order, bounded by limit/offset. No active append and no
	// aggregate: the caller already has the aggregate from its /jobs call
	// and is collecting the remaining rows.
	if batchParam, ok := r.URL.Query()["batch_id"]; ok && len(batchParam) > 0 && batchParam[0] != "" {
		query := "SELECT " + jobsColumns + " FROM processing_jobs WHERE batch_id = ?"
		args := []any{batchParam[0]}
		if bookID > 0 {
			query += " AND book_id = ?"
			args = append(args, bookID)
		}
		query += " ORDER BY queue_seq ASC LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
		jobs, err := h.queryJobs(query, args)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("query batch jobs: %v", err))
			return
		}
		response := make([]map[string]any, 0, len(jobs))
		for _, job := range jobs {
			response = append(response, jobResp(job))
		}
		writeJSON(w, http.StatusOK, ListJobsResponse{Jobs: response})
		return
	}

	recentQuery := "SELECT " + jobsColumns + " FROM processing_jobs"
	recentArgs := make([]any, 0, 3)
	if bookID > 0 {
		recentQuery += " WHERE book_id = ?"
		recentArgs = append(recentArgs, bookID)
	}
	recentQuery += " ORDER BY created_at DESC, queue_seq DESC LIMIT ?"
	recentArgs = append(recentArgs, limit)
	recent, err := h.queryJobs(recentQuery, recentArgs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query jobs: %v", err))
		return
	}

	// The active set honors the same book scope as the history, so a
	// book-scoped page only surfaces that book's live work.
	activeQuery := "SELECT " + jobsColumns + " FROM processing_jobs"
	activeArgs := make([]any, 0, 3)
	if bookID > 0 {
		activeQuery += " WHERE book_id = ? AND status IN (?, ?)"
		activeArgs = append(activeArgs, bookID)
	} else {
		activeQuery += " WHERE status IN (?, ?)"
	}
	activeQuery += " ORDER BY queue_seq ASC"
	activeArgs = append(activeArgs, jobStatusQueued, jobStatusRunning)
	active, err := h.queryJobs(activeQuery, activeArgs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query active jobs: %v", err))
		return
	}

	// The completion banner summarizes the LATEST batch: ship its bounded
	// aggregate (counts and wall clock, computed in SQL over the batch, no
	// row load) instead of the batch's rows. A probe failure degrades to
	// the pre-batch behavior (no aggregate; the banner groups the list by
	// queue-order adjacency), logged, not a 500.
	var batch *BatchAggregate
	batchID, err := h.latestBatchID(bookID)
	if err != nil {
		log.Printf("list jobs: latest batch probe: %v", err)
	} else if batchID != "" {
		batch, err = h.latestBatchAggregate(batchID, bookID)
		if err != nil {
			log.Printf("list jobs: latest batch aggregate: %v", err)
			batch = nil
		}
	}

	response := make([]map[string]any, 0, len(recent)+len(active))
	seen := make(map[string]bool, len(recent)+len(active))
	for _, job := range recent {
		seen[job.ID] = true
		response = append(response, jobResp(job))
	}
	for _, job := range active {
		if seen[job.ID] {
			continue
		}
		seen[job.ID] = true
		response = append(response, jobResp(job))
	}

	// Book-scoped history completeness: the book page renders its
	// response AS the book's full activity history (unscoped callers
	// fetch batch rows on demand via ?batch_id=), so re-include the rows
	// of the book's LATEST batch that the recent window no longer
	// reaches — otherwise a book whose newest merge is followed by more
	// audit rows than the limit loses its terminal merge row from the
	// list. Bounded like the aggregate: the probe already resolved the
	// latest batch id, and the rows come back through the
	// idx_processing_jobs_batch_id index (queue order, deduped against
	// the window).
	if bookID > 0 && batchID != "" {
		// queue_seq DESC (not ASC): the book page renders this list as
		// "Recorded activity, newest first". The recent window is already
		// newest-first and these rows are the batch rows it no longer
		// reaches (older), so the appended block must itself be newest-
		// first — ASC would put the batch's oldest merge after its newest.
		batchRows, err := h.queryJobs(
			"SELECT "+jobsColumns+" FROM processing_jobs WHERE batch_id = ? AND book_id = ? ORDER BY queue_seq DESC",
			[]any{batchID, bookID},
		)
		if err != nil {
			log.Printf("list jobs: latest batch rows: %v", err)
		} else {
			for _, job := range batchRows {
				if seen[job.ID] {
					continue
				}
				seen[job.ID] = true
				response = append(response, jobResp(job))
			}
		}
	}

	writeJSON(w, http.StatusOK, ListJobsResponse{Jobs: response, Batch: batch})
}

// latestBatchAggregate rolls up the newest batch in SQL: per-status counts,
// wall clock, last queue order, and the row ids. The aggregate is computed
// over the whole batch (COUNT/MIN/MAX, no row load, no output logs) so the
// banner stays whole for a batch of any size; only the row ids are carried,
// and they are what the paged batch fetch consumes. The counts use the
// same terminal-status convention as the client's rollup: done,
// error/failed, cancelled; everything else (queued, running) is in flight.
func (h *Handler) latestBatchAggregate(batchID string, bookID int64) (*BatchAggregate, error) {
	where := " WHERE batch_id = ?"
	args := []any{batchID}
	if bookID > 0 {
		where += " AND book_id = ?"
		args = append(args, bookID)
	}
	query := `
SELECT COUNT(*),
       SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END),
       SUM(CASE WHEN status IN ('error', 'failed') THEN 1 ELSE 0 END),
       SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END),
       SUM(CASE WHEN status IN ('queued', 'running') THEN 1 ELSE 0 END),
       MIN(COALESCE(started_at, created_at)),
       MAX(completed_at),
       MAX(queue_seq),
       MIN(COALESCE(batch_closed, 0))
FROM processing_jobs` + where
	// One read transaction: the count/rollup and the id list must see
	// the same snapshot. StartProcessing enqueues a batch's jobs
	// individually, so a request that lands mid-enqueue would otherwise
	// count N rows and return N+1 (or N-1) ids, and the client would
	// page the wrong number of rows.
	tx, err := h.svc.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // safe to call after Commit

	var total, done, failed, cancelled, inFlight int
	var startedAt, finishedAt sql.NullString
	var lastSeq int64
	// closed is 1 only when EVERY row in the batch carries the closure
	// marker (StartProcessing sets it after its final enqueue). 0 means the
	// request that created this batch has not finished enqueuing — a
	// mid-enqueue read — so the batch is not yet whole and must not report
	// as fully terminal even if the rows present so far are.
	var closed int
	if err := tx.QueryRow(query, args...).Scan(
		&total, &done, &failed, &cancelled, &inFlight,
		&startedAt, &finishedAt, &lastSeq, &closed,
	); err != nil {
		return nil, err
	}

	// Row ids in queue order, the order the paged batch fetch serves.
	// A batch's rows all carry the same batch_id; queue_seq is non-null
	// for every batched row (v11 backfilled it and every enqueue sets it).
	idsQuery := "SELECT id FROM processing_jobs WHERE batch_id = ?"
	idsArgs := []any{batchID}
	if bookID > 0 {
		idsQuery += " AND book_id = ?"
		idsArgs = append(idsArgs, bookID)
	}
	idsQuery += " ORDER BY queue_seq ASC"
	idRows, err := tx.Query(idsQuery, idsArgs...)
	if err != nil {
		return nil, err
	}
	defer idRows.Close()
	jobIDs := make([]string, 0, total)
	for idRows.Next() {
		var id string
		if err := idRows.Scan(&id); err != nil {
			// A row-read error means the id list is shorter than the
			// count: return it so ListJobs takes its degrade branch
			// (log + old behavior) instead of shipping an aggregate
			// whose total overstates its ids.
			return nil, err
		}
		jobIDs = append(jobIDs, id)
	}
	if err := idRows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	agg := &BatchAggregate{
		BatchID:   batchID,
		Total:     total,
		Done:      done,
		Failed:    failed,
		Cancelled: cancelled,
		InFlight:  inFlight,
		// The closure marker, not just the current rows: a mid-enqueue read
		// can have every present row terminal (early jobs finished, the rest
		// not yet inserted) while the batch is not yet whole.
		AllTerminal: inFlight == 0 && closed == 1,
		LastSeq:     lastSeq,
		JobIDs:      jobIDs,
	}
	if startedAt.Valid {
		agg.StartedAt = &startedAt.String
	}
	if finishedAt.Valid {
		agg.FinishedAt = &finishedAt.String
	}
	return agg, nil
}

// latestBatchID returns the batch_id of the newest batched job (highest
// durable queue order), honoring the optional book scope. Empty when no
// batched row exists (pre-batch history groups by queue-order adjacency on
// the client, so there is no request id to fetch by). Every batched row
// carries a non-null queue_seq (v11 backfilled the column; every enqueue
// sets it), so the probe orders by the plain column and the
// idx_processing_jobs_batch_id / idx_processing_jobs_queue_seq indexes can
// serve it (a COALESCE(queue_seq, rowid) expression cannot).
func (h *Handler) latestBatchID(bookID int64) (string, error) {
	query := "SELECT batch_id FROM processing_jobs WHERE batch_id IS NOT NULL AND queue_seq IS NOT NULL"
	args := make([]any, 0, 1)
	if bookID > 0 {
		query += " AND book_id = ?"
		args = append(args, bookID)
	}
	query += " ORDER BY queue_seq DESC LIMIT 1"
	var batchID string
	err := h.svc.DB.QueryRow(query, args...).Scan(&batchID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return batchID, err
}

// queryJobs runs a jobs SELECT over the shared column list, scanning every
// row with sql.Null*-safe destinations (active jobs carry several NULLs a
// plain string scan would reject).
func (h *Handler) queryJobs(query string, args []any) ([]models.ProcessingJob, error) {
	rows, err := h.svc.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	jobs := make([]models.ProcessingJob, 0, 10)
	for rows.Next() {
		var job models.ProcessingJob
		var mergeArgs sql.NullString
		var batchID sql.NullString
		err := rows.Scan(&job.ID, &job.BookID, &job.Status, &job.Action, &job.Detail,
			&job.Output, &job.Error, &job.OutputFile, &job.StartedAt, &job.CompletedAt, &job.CreatedAt, &mergeArgs, &batchID, &job.QueueSeq)
		if err != nil {
			continue
		}
		job.M4bMergeArgs = mergeArgs.String
		if batchID.Valid {
			job.BatchID = &batchID.String
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// GetJobStatus handles GET /api/jobs/:id.
func (h *Handler) GetJobStatus(w http.ResponseWriter, r *http.Request) {
	jobID := chiURLParam(r, "id")

	row := h.svc.DB.QueryRow(
		"SELECT id, book_id, m4b_merge_args, status, action, detail, output, error, output_file, started_at, completed_at, created_at, batch_id, COALESCE(queue_seq, rowid) FROM processing_jobs WHERE id = ?",
		jobID,
	)
	var job models.ProcessingJob
	var jobArgs sql.NullString // audit rows have no m4b-merge args (details live in the detail column)
	var batchID sql.NullString
	err := row.Scan(&job.ID, &job.BookID, &jobArgs, &job.Status, &job.Action, &job.Detail,
		&job.Output, &job.Error, &job.OutputFile, &job.StartedAt, &job.CompletedAt, &job.CreatedAt, &batchID, &job.QueueSeq)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query job: %v", err))
		return
	}
	job.M4bMergeArgs = jobArgs.String
	if batchID.Valid {
		job.BatchID = &batchID.String
	}
	// Clean JSON shared with the list endpoints (jobResp unwraps the
	// sql.NullXxx fields that would serialize as objects).
	writeJSON(w, http.StatusOK, jobResp(job))
}

// StreamJob handles GET /api/jobs/:id/stream (SSE endpoint).
// Streams processing progress as Server-Sent Events.
func (h *Handler) StreamJob(w http.ResponseWriter, r *http.Request) {
	jobID := chiURLParam(r, "id")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Send initial state from DB. Nullable columns scan into NullString:
	// active jobs have NULL output_file/started_at/completed_at, which a
	// plain string scan rejects (silently killing the stream previously).
	row := h.svc.DB.QueryRow(
		"SELECT status, output, error, output_file, started_at, completed_at FROM processing_jobs WHERE id = ?",
		jobID,
	)
	var status, output string
	var dbErr, dbOutputFile sql.NullString
	var dbStartedAt, dbCompletedAt sql.NullString
	if err := row.Scan(&status, &output, &dbErr, &dbOutputFile, &dbStartedAt, &dbCompletedAt); err != nil {
		if err == sql.ErrNoRows {
			fmt.Fprintf(w, "data: %s\n\n", json.RawMessage(`{"status":"error","message":"job not found"}`))
			flusher.Flush()
			return
		}
		log.Printf("stream job %s initial state: %v", jobID, err)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query job: %v", err))
		return
	}
	errStr := dbErr.String
	outputFile := dbOutputFile.String

	// Check if already done
	if status == "done" || status == "error" || status == "cancelled" {
		msg := map[string]string{
			"status":  status,
			"message": "job finished",
		}
		if status == "error" {
			msg["error"] = errStr
		}
		if status == "done" {
			msg["output_file"] = outputFile
		}
		b, _ := json.Marshal(msg)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
		return
	}

	// Get the in-memory job state and stream progress
	state := h.svc.ProcessingSvc.GetJob(jobID)
	if state == nil {
		// No in-memory state; stream DB state (including any output a
		// terminal-but-not-yet-polled row already has).
		initial := map[string]string{"status": status}
		if output != "" {
			initial["output"] = output
		}
		b, _ := json.Marshal(initial)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
		return
	}

	// A reconnecting client replaces its local log with the server's
	// accumulated stdout (full snapshot + the offset new lines start at),
	// then follows appended suffixes. Registration happens BEFORE the
	// initial snapshot: a line appended in between races into the snapshot
	// itself, so no output slot is ever lost.
	wake := make(chan struct{}, 1)
	defer state.registerOutputSubscriber(wake)()
	live, offset := state.outputSnapshot()
	initial := map[string]any{"status": status}
	if live != "" {
		initial["output"] = live
	}
	initial["output_offset"] = offset
	b, _ := json.Marshal(initial)
	fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()

	// Stream progress until finalize closes this stream's subscription
	// (finding: F8a). Every stream registers its OWN progress channel, so
	// lifecycle events ("running", "started processing") fan out to all
	// connected tabs — a shared single-consumer channel starved every
	// stream after the first. The terminal line is written after the loop
	// by EVERY stream from the done sync: that is the single source of the
	// true terminal status (e.g. "cancelled" for a cancelled job), so a
	// cancelled job can never end with a spurious {"status":"done"} frame.
	ctx := r.Context()
	progressChan := make(chan string, 4)
	defer state.registerProgressSubscriber(progressChan)()
	var lastProgress string
loop:
	for {
		select {
		case msg, ok := <-progressChan:
			if !ok {
				break loop
			}
			lastProgress = msg
			fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-wake:
			suffix, next := state.outputFrom(offset)
			if suffix == "" {
				// Coalesced wake whose bytes arrived with the snapshot, or a
				// heartbeat-shaped nudge: the reader state is already current.
				offset = next
				break
			}
			offset = next
			b, _ := json.Marshal(map[string]any{"output": suffix, "output_offset": offset})
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		case <-time.After(30 * time.Second):
			// Periodic heartbeat
			fmt.Fprintf(w, "data: %s\n\n", `{"status":"alive"}`)
			flusher.Flush()
		case <-ctx.Done():
			return
		}
	}

	// Drain the buffer before awaiting the terminal: a wake for the last
	// appended line may already be pending when select picks the closed
	// progress channel and breaks the loop — the connection must never end
	// mid-log, so emit whatever bytes were appended after this stream's
	// cursor before the terminal sequence starts.
	if suffix, next := state.outputFrom(offset); suffix != "" {
		b, _ := json.Marshal(map[string]any{"output": suffix, "output_offset": next})
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	// Write this stream's own terminal status line. Every concurrent
	// stream does this — the done sync is a broadcast, so each stream
	// waits its turn and never blocks on a peer consuming the value.
	// The line carries the TRUE terminal status parsed from the terminal
	// progress message (finding: F8b): a cancelled job ends with
	// {"status":"cancelled"}, never a spurious {"status":"done"}.
	doneMsg, doneErr := state.doneSync.await()
	// A stream that registered AFTER finalize (or whose buffered slot
	// dropped the fan-out) never saw the terminal PROGRESS line in the
	// loop: emit it from the done sync so every stream ends with the same
	// terminal progress + status pair. Streams that already consumed the
	// line in the loop are deduped by lastProgress.
	if doneMsg != "" && doneMsg != lastProgress {
		fmt.Fprintf(w, "data: %s\n\n", doneMsg)
		flusher.Flush()
	}
	final := map[string]any{}
	var terminal struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(doneMsg), &terminal) == nil && terminal.Status != "" {
		final["status"] = terminal.Status
	} else {
		final["status"] = jobStatusDone
	}
	if doneErr != nil {
		final["message"] = doneErr.Error()
	}
	b, _ = json.Marshal(final)
	fmt.Fprintf(w, "data: %s\n\n", b)
	flusher.Flush()
}

// outputFormat returns the container format of a produced output file, e.g.
// "m4b", for the book's FILE PATHS card. The engine publishes .m4b audio,
// so the extension is the real format rather than a guess from arbitrary
// user input.
func outputFormat(path string) string {
	if path == "" {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
}

// escapeJSON replaces characters that would break inline JSON construction.
func escapeJSON(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\\n`)
	s = strings.ReplaceAll(s, "\r", `\\r`)
	return s
}

// CancelJob handles POST /api/jobs/{id}/cancel.
//
//   - 200 {"id": "...", "book_id": N|null, "status": "cancelled"} on success
//   - 404 {"error": "job not found"} for an unknown id
//   - 409 {"error": "job already finished"} for a terminal job
func (h *Handler) CancelJob(w http.ResponseWriter, r *http.Request) {
	jobID := chiURLParam(r, "id")

	bookID, err := h.svc.ProcessingSvc.CancelJob(jobID)
	switch {
	case errors.Is(err, errJobNotFound):
		writeError(w, http.StatusNotFound, "job not found")
		return
	case errors.Is(err, errJobTerminal):
		writeError(w, http.StatusConflict, "job already finished")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("cancel job: %v", err))
		return
	}

	resp := map[string]any{
		"id":      jobID,
		"book_id": nil,
		"status":  jobStatusCancelled,
	}
	if bookID.Valid {
		resp["book_id"] = bookID.Int64
	}
	writeJSON(w, http.StatusOK, resp)
}
