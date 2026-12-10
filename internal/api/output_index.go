package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
)

const (
	outputIndexMaxDepth   = 30
	outputIndexMaxEntries = 20000
	outputIndexReadChunk  = 4096
	outputIndexWriteBatch = 500
	outputIndexScanBudget = 30 * time.Minute
	outputIndexFreshFor   = 24 * time.Hour
)

var (
	ErrOutputCandidateChanged  = errors.New("output candidate changed since indexing")
	ErrOutputCandidateNotFound = errors.New("output candidate is no longer indexed")

	// errUnreplaceableDestination marks a planned destination whose
	// occupant is a symlink or a non-regular file: the review stays
	// reachable, but the occupant can never be replaced (C24).
	errUnreplaceableDestination = errors.New("planned destination exists but is not a regular media file")
	// errDestinationOutsideRoots marks a planned destination no configured
	// output root covers: it is a direct collision the operator must
	// resolve, not a request error (C14).
	errDestinationOutsideRoots = errors.New("planned destination is outside configured output roots")
)

// OutputIndexQuery names the incoming book metadata and exact destination
// that Queue wants checked against the read-only output-media index.
type OutputIndexQuery struct {
	DestinationPath       string   `json:"destination_path"`
	ASINs                 []string `json:"asins"`
	AudiobookDBBookIDs    []string `json:"audiobookdb_book_ids"`
	AudiobookDBReleaseIDs []string `json:"audiobookdb_release_ids"`
	Titles                []string `json:"titles"`
	Authors               []string `json:"authors"`
	Narrators             []string `json:"narrators"`
}

// OutputFileIdentity is the stat snapshot captured during an output scan.
// FileID is an opaque device/inode or platform file-index pair when the OS
// exposes one; size and nanosecond mtime are retained on every platform.
type OutputFileIdentity struct {
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
	FileID  string `json:"file_id,omitempty"`
}

// OutputCandidateEvidence describes why an indexed file was returned.
// Identity types are explicit; title/credit matches are suggestions only.
type OutputCandidateEvidence struct {
	Type   string `json:"type"`
	Value  string `json:"value"`
	Detail string `json:"detail,omitempty"`
}

// OutputCandidate is a read-only view of one indexed audio file. Metadata
// and quality fields are optional so a degraded or older snapshot can be
// shown without treating unavailable measurements as an error.
type OutputCandidate struct {
	ID              string                    `json:"id"`
	Path            string                    `json:"path"`
	Root            string                    `json:"root"`
	Identity        OutputFileIdentity        `json:"identity"`
	Metadata        *audio.SourceMetadata     `json:"metadata,omitempty"`
	Size            int64                     `json:"size"`
	Codec           string                    `json:"codec,omitempty"`
	AudioBitrateBPS int64                     `json:"audio_bitrate_bps,omitempty"`
	DurationSeconds *float64                  `json:"duration_seconds,omitempty"`
	Evidence        []OutputCandidateEvidence `json:"evidence"`
}

// OutputIndexRootStatus reports coverage for one configured output root.
// A missing/failed/incomplete/stale root cannot establish that no match
// exists there.
type OutputIndexRootStatus struct {
	Root       string `json:"root"`
	Status     string `json:"status"`
	Entries    int    `json:"entries"`
	LastRunAt  string `json:"last_run_at,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Generation int64  `json:"generation"`
}

// OutputIndexStatus is returned by GET /api/output-index and accompanies
// every candidate query so callers can judge whether absence is meaningful.
type OutputIndexStatus struct {
	Enabled    bool                    `json:"enabled"`
	Status     string                  `json:"status"`
	Generation int64                   `json:"generation"`
	Detail     string                  `json:"detail,omitempty"`
	Roots      []OutputIndexRootStatus `json:"roots"`
}

// OutputCandidateResults couples suggestions with the root coverage that
// governs whether a missing candidate is meaningful.
type OutputCandidateResults struct {
	Status     OutputIndexStatus `json:"status"`
	Candidates []OutputCandidate `json:"candidates"`
}

type outputRoot struct {
	Path  string
	Error string
}

type outputIndexStateRow struct {
	Root       string
	Entries    int
	LastRunAt  string
	Status     string
	Detail     string
	Generation int64
}

type outputIndexFile struct {
	Path     string
	Info     fs.FileInfo
	Identity OutputFileIdentity
}

type storedOutputFile struct {
	ID       string
	Identity OutputFileIdentity
	Payload  string
}
type outputIndexWrite struct {
	ID       string
	Root     string
	Path     string
	Identity OutputFileIdentity
	Payload  string
}

// OutputIndexService incrementally indexes supported audio files under the
// global output directory and saved output-profile roots. It never mutates
// the filesystem; scans only open and probe media read-only.
type OutputIndexService struct {
	db      *sql.DB
	cfg     *config.ConfigManager
	ffprobe string

	// shutdownCtx is the worker's cancellation context, captured by Run.
	// Gate acquisitions observe it so a shutdown cannot block behind an
	// encode that holds the media action gate (C32).
	shutdownCtx context.Context

	mu              sync.Mutex
	mediaActionGate sync.RWMutex
	req             chan struct{}
	done            chan struct{}
	generation      int64
	queued          bool
	running         bool
	activeRootSet   string
}

// NewOutputIndexService creates the worker and seeds its generation counter
// from the persisted per-root state table.
func NewOutputIndexService(db *sql.DB, cfg *config.ConfigManager, ffprobe string) *OutputIndexService {
	s := &OutputIndexService{
		db:      db,
		cfg:     cfg,
		ffprobe: ffprobe,
		req:     make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	if err := db.QueryRow(`SELECT COALESCE(MAX(generation), 0) FROM output_index_state`).Scan(&s.generation); err != nil {
		log.Printf("output index: load generation: %v", err)
	}
	if _, err := db.Exec(`UPDATE output_index_state SET status = 'failed', detail = 'Scan interrupted by server restart' WHERE status IN ('queued', 'running')`); err != nil {
		log.Printf("output index: recover interrupted scans: %v", err)
	}
	return s
}

// Enabled reports the independent output-indexing preference.
func (s *OutputIndexService) Enabled() bool {
	return s.cfg.Config().Directories.OutputIndexingEnabled
}

// RequestScan schedules one incremental scan. Repeated requests coalesce
// while another scan is already queued; a request during an active scan
// schedules one follow-up so media published during the active pass is seen.
//
// The request path deliberately does NOT take the exclusive media action
// gate (D1): queueing a scan is a DB-only mutation guarded by s.mu, so a
// running job that holds the gate for its whole encode no longer blocks a
// scan request (and the profile-save/request endpoints behind it). The
// exclusive gate is taken only by the scan worker itself (scanRoot) and the
// complete-coverage retirement path (BeginCompleteMediaAction), which is
// where the coverage-generation invariant actually needs it.
func (s *OutputIndexService) RequestScan() OutputIndexStatus {
	if !s.Enabled() {
		return s.Status()
	}
	roots, err := s.configuredRoots()
	if err != nil {
		return OutputIndexStatus{Enabled: true, Status: "failed", Detail: err.Error(), Roots: []OutputIndexRootStatus{}}
	}
	s.queueScan(roots)
	return s.Status()
}

// queueScan marks the in-memory scan pending under s.mu and signals the
// scan worker. It is the non-blocking request-side entry point (no media
// action gate); complete-coverage actions hold the gate themselves before
// calling this through the scan worker's own path.
func (s *OutputIndexService) queueScan(roots []outputRoot) {
	s.mu.Lock()
	if s.queued {
		s.mu.Unlock()
		return
	}
	s.generation++
	generation := s.generation
	s.queued = true
	for _, root := range roots {
		if err := s.writeRootState(root.Path, generation, "queued", -1, "", ""); err != nil {
			log.Printf("output index: queue root %s: %v", root.Path, err)
		}
	}
	select {
	case s.req <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

// Status returns aggregate and per-root coverage. Completed scans older than
// outputIndexFreshFor are marked stale; a stale or partial scan never makes
// a missing candidate authoritative.
func (s *OutputIndexService) Status() OutputIndexStatus {
	status := OutputIndexStatus{Enabled: s.Enabled(), Roots: []OutputIndexRootStatus{}}
	if !status.Enabled {
		status.Status = "disabled"
		return status
	}
	roots, err := s.configuredRoots()
	if err != nil {
		status.Status = "failed"
		status.Detail = err.Error()
		return status
	}
	if len(roots) == 0 {
		status.Status = "failed"
		status.Detail = "no output roots are configured"
		return status
	}
	for _, root := range roots {
		rootStatus := OutputIndexRootStatus{Root: root.Path, Status: "incomplete", Detail: "No complete scan has been recorded."}
		if root.Error != "" {
			rootStatus.Status = "failed"
			rootStatus.Detail = root.Error
		} else {
			stored, found, readErr := s.readRootState(root.Path)
			if readErr != nil {
				rootStatus.Status = "failed"
				rootStatus.Detail = "Could not read scan state: " + readErr.Error()
			} else if found {
				rootStatus = OutputIndexRootStatus{
					Root: root.Path, Status: stored.Status, Entries: stored.Entries,
					LastRunAt: stored.LastRunAt, Detail: stored.Detail, Generation: stored.Generation,
				}
				if rootStatus.Status == "complete" && outputIndexStateIsStale(rootStatus.LastRunAt, time.Now()) {
					rootStatus.Status = "stale"
					rootStatus.Detail = "The last complete scan is more than 24 hours old."
				}
			}
		}
		status.Roots = append(status.Roots, rootStatus)
		if rootStatus.Generation > status.Generation {
			status.Generation = rootStatus.Generation
		}
	}
	status.Status = summarizeOutputRootStatuses(status.Roots)
	return status
}

// acquireMediaActionGate takes the exclusive media action gate while
// observing shutdown cancellation: once the worker context is done, the
// acquisition stops waiting so a shutdown join stays bounded even when an
// encode holds the gate for hours (C32). The returned release is nil when
// the acquisition was cancelled.
func (s *OutputIndexService) acquireMediaActionGate() (func(), bool) {
	ctx := s.shutdownCtx
	if ctx == nil {
		s.mediaActionGate.Lock()
		return s.mediaActionGate.Unlock, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	acquired := make(chan struct{})
	go func() {
		s.mediaActionGate.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return s.mediaActionGate.Unlock, true
	case <-ctx.Done():
		// The lock may still be granted after cancellation; drain it so
		// the gate is never left held by an abandoned acquisition.
		go func() { <-acquired; s.mediaActionGate.Unlock() }()
		return nil, false
	}
}

// BeginMediaAction takes the exclusive media action gate for one non-
// destructive media action. It reports ok=false when the acquisition was
// cancelled (shutdown): the caller MUST NOT proceed under the false
// assumption that the gate is held — a replacement that proceeds without
// exclusive media-tree ownership during shutdown is the shutdown-window
// gap (F-37). A nil release is returned alongside ok=false.
func (s *OutputIndexService) BeginMediaAction() (func(), bool) {
	release, ok := s.acquireMediaActionGate()
	if !ok {
		return nil, false
	}
	return release, true
}

// BeginCompleteMediaAction holds the output tree's coverage generation stable
// for one destructive media operation. A queued refresh takes the exclusive
// side before publishing queued coverage, so no retirement can start while a
// scan is already pending or begin midway through the operation.
//
// The running/queued verdict is re-read after acquisition (C08): a scan
// releases the gate before its terminal status write lands, so a stale flag
// read at acquisition time must not fail the waiting retirement job. The
// bounded re-check waits for the scan worker WITHOUT holding the gate
// (F-10): a scan needs that same gate to finish, so a re-check that held it
// would block the very scan it waits for — the retirement worker would win
// the gate ahead of a queued scan, prevent the scan from clearing the flags,
// and then fail the job on timeout. A second retirement can win the gate
// during the unlocked wait without harm: its own verdict gate (the status
// check below) still requires complete coverage, so it either proceeds with
// coverage that is current by then or refuses with the live status.
func (s *OutputIndexService) BeginCompleteMediaAction() (func(), OutputIndexStatus, bool) {
	release, ok := s.acquireMediaActionGate()
	if !ok {
		return nil, s.Status(), false
	}
	if running, queued := s.scanPendingFlags(); running || queued {
		// Release the gate BEFORE waiting (F-10): the scan worker needs
		// that same gate to finish, so a re-check that held it would
		// block the very scan it waits for — the retirement worker would
		// win the gate ahead of a queued scan, prevent the scan from
		// clearing the flags, and then fail the job on timeout.
		release()
		if running, queued = s.recheckScanPendingFlags(); running || queued {
			status := s.Status()
			if running {
				status.Status = "running"
			} else {
				status.Status = "queued"
			}
			status.Detail = "An output scan is pending."
			return nil, status, false
		}
		// The flags cleared while the gate was released: re-acquire the
		// gate and re-verify the coverage verdict before proceeding. A
		// scan that settles in the window must not fail this retirement
		// (C08); the re-acquisition is bounded by the same shutdown
		// cancellation as every other gate acquisition.
		release, ok = s.acquireMediaActionGate()
		if !ok {
			return nil, s.Status(), false
		}
	}
	status := s.Status()
	if status.Status != "complete" {
		release()
		return nil, status, false
	}
	return release, status, true
}

// scanPendingFlags reports whether a scan is queued or running under s.mu.
func (s *OutputIndexService) scanPendingFlags() (running, queued bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, s.queued
}

// recheckScanPendingFlags re-reads the pending flags after a short bounded
// wait. The flags are only cleared by the scan worker itself, so a settled
// worker clears them and the waiting retirement proceeds; a timeout keeps
// the stale verdict fail-closed.
func (s *OutputIndexService) recheckScanPendingFlags() (running, queued bool) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		running, queued = s.scanPendingFlags()
		if !running && !queued {
			return false, false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return s.scanPendingFlags()
}

// Run is the single scanner worker. Its context cancels directory walking
// and bounded ffprobe subprocesses; Wait joins the worker before DB shutdown.
func (s *OutputIndexService) Run(ctx context.Context) {
	s.shutdownCtx = ctx
	defer close(s.done)
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.queued = false
			s.mu.Unlock()
			s.failPendingOutputRoots("scan interrupted")
			return
		case <-s.req:
			// Consume the queued flag and capture the generation under
			// s.mu BEFORE resolving roots (C27): a profile refresh that
			// lands during root resolution sees the cleared flag, queues
			// a fresh generation, and its signal is not dropped against
			// a stale queued flag that would leave its root unscanned.
			s.mu.Lock()
			s.queued = false
			generation := s.generation
			s.running = true
			s.mu.Unlock()
			roots, err := s.configuredRoots()
			s.mu.Lock()
			rootSet := outputRootSetKey(roots)
			s.activeRootSet = rootSet
			s.mu.Unlock()
			if err != nil {
				log.Printf("output index: resolve roots: %v", err)
				s.failPendingOutputRoots("could not resolve output roots: " + err.Error())
			} else {
				for _, root := range roots {
					if ctx.Err() != nil {
						break
					}
					if err := s.writeRootState(root.Path, generation, "running", -1, "", ""); err != nil {
						log.Printf("output index: start root %s: %v", root.Path, err)
						continue
					}
					s.scanRoot(ctx, root, generation)
				}
			}
			s.mu.Lock()
			s.running = false
			s.activeRootSet = ""
			s.mu.Unlock()
		}
	}
}

// Wait blocks until Run has returned.
func (s *OutputIndexService) Wait() { <-s.done }

// FindCandidates returns exact destination collisions, identity matches, and
// conservative title/credit suggestions. Evidence types distinguish strong
// identity from suggestions; no confidence score is produced.
func (s *OutputIndexService) FindCandidates(ctx context.Context, query OutputIndexQuery) (OutputCandidateResults, error) {
	initialStatus := s.Status()
	result := OutputCandidateResults{Status: initialStatus, Candidates: []OutputCandidate{}}
	if !result.Status.Enabled {
		return result, nil
	}
	if query.DestinationPath != "" && !outputDestinationCovered(query.DestinationPath, result.Status.Roots) {
		root := filepath.Dir(resolveOutputPath(query.DestinationPath))
		result.Status.Roots = append(result.Status.Roots, OutputIndexRootStatus{
			Root: root, Status: "incomplete", Detail: "The planned destination is outside the indexed output roots.",
		})
	}
	roots := make([]string, 0, len(result.Status.Roots))
	for _, root := range result.Status.Roots {
		roots = append(roots, root.Root)
	}
	if len(roots) == 0 {
		return result, nil
	}
	// Invariant resolution runs ONCE per query, not per row: the
	// destination comparison paths and the normalized query values never
	// change inside the row loop (C12).
	comparable := comparableDestinationPaths(query.DestinationPath)
	normalized := normalizeQueryIdentityValues(query)
	rows, err := s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT candidate_id, root, path, size, modtime, file_identity, payload FROM output_index WHERE root IN (%s) ORDER BY path`, placeholders(len(roots))),
		toArgs(roots)...,
	)
	if err != nil {
		return result, fmt.Errorf("query output index: %w", err)
	}
	defer rows.Close()
	seenRoots := make(map[string]bool, len(result.Status.Roots))
	for _, root := range result.Status.Roots {
		seenRoots[root.Root] = false
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		var row outputIndexRow
		if err := rows.Scan(&row.ID, &row.Root, &row.Path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload); err != nil {
			return result, fmt.Errorf("read output index row: %w", err)
		}
		var metadata audio.SourceMetadata
		metadataOK := json.Unmarshal([]byte(row.Payload), &metadata) == nil
		var metadataPtr *audio.SourceMetadata
		if metadataOK {
			metadataPtr = compactOutputMetadata(&metadata)
		} else if !seenRoots[row.Root] {
			markOutputCoverageIncomplete(&result.Status, row.Root, "An indexed metadata snapshot could not be read.")
			seenRoots[row.Root] = true
		}
		candidate := outputCandidateFromRow(row, metadataPtr)
		evidence := outputCandidateEvidenceWith(query, candidate, metadataPtr, comparable, normalized)
		if len(evidence) == 0 {
			continue
		}
		candidate.Evidence = evidence
		result.Candidates = append(result.Candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("iterate output index rows: %w", err)
	}
	latestStatus := s.Status()
	if !reflect.DeepEqual(initialStatus, latestStatus) {
		if latestStatus.Status == "complete" {
			for i := range latestStatus.Roots {
				latestStatus.Roots[i].Status = "incomplete"
				latestStatus.Roots[i].Detail = "Output coverage changed during the candidate lookup. Retry the query."
			}
		}
		result.Status = latestStatus
		if query.DestinationPath != "" && !outputDestinationCovered(query.DestinationPath, result.Status.Roots) {
			root := filepath.Dir(resolveOutputPath(query.DestinationPath))
			result.Status.Roots = append(result.Status.Roots, OutputIndexRootStatus{
				Root: root, Status: "incomplete", Detail: "The planned destination is outside the indexed output roots.",
			})
		}
	}
	sort.Slice(result.Candidates, func(i, j int) bool {
		return result.Candidates[i].Path < result.Candidates[j].Path
	})
	result.Status.Status = summarizeOutputRootStatuses(result.Status.Roots)
	return result, nil
}

// outputIndexSnapshot is one batch's read of the indexed rows: loaded and
// decoded once, then matched against every book's query so a batch does not
// re-load and re-decode the whole table per book (C12). The decoded
// metadata and candidate view are kept per row so matching never re-parses
// or re-compacts the payload.
type outputIndexSnapshot struct {
	rows []outputIndexSnapshotRow
	// unreadableRoots lists the roots whose indexed payloads could not be
	// read (D29): their identity evidence is missing, so the batch coverage
	// must not treat those roots as complete.
	unreadableRoots []string
}

type outputIndexSnapshotRow struct {
	row       outputIndexRow
	metadata  *audio.SourceMetadata
	candidate OutputCandidate
}

// loadIndexSnapshot reads every indexed row once for the caller's batch,
// decoding each payload a single time. Rows whose root is not in the current
// configured root set are excluded, matching FindCandidates' root filter, so
// rows left behind by a deleted output profile are never offered as review
// candidates (N10).
func (s *OutputIndexService) loadIndexSnapshot(ctx context.Context) (*outputIndexSnapshot, error) {
	roots, err := s.configuredRoots()
	if err != nil {
		return nil, fmt.Errorf("resolve output roots: %w", err)
	}
	rootPaths := make([]string, 0, len(roots))
	for _, root := range roots {
		if root.Error == "" {
			rootPaths = append(rootPaths, root.Path)
		}
	}
	var rows *sql.Rows
	if len(rootPaths) == 0 {
		// No configured root can index anything: an empty snapshot is the
		// honest result, matching FindCandidates' empty-root behavior.
		return &outputIndexSnapshot{}, nil
	}
	rows, err = s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT candidate_id, root, path, size, modtime, file_identity, payload FROM output_index WHERE root IN (%s) ORDER BY path`, placeholders(len(rootPaths))),
		toArgs(rootPaths)...,
	)
	if err != nil {
		return nil, fmt.Errorf("query output index: %w", err)
	}
	defer rows.Close()
	snapshot := &outputIndexSnapshot{}
	// Identity evidence lost on an unreadable payload must not silently
	// leave the root's coverage complete (D29): the row stays available for
	// path matching, but the root is carried into the batch coverage result
	// as incomplete so the review cannot bypass it or authorize separate-copy
	// retirement on that coverage — the same downgrade FindCandidates applies
	// when a payload cannot be read.
	unreadable := make(map[string]bool)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var row outputIndexRow
		if err := rows.Scan(&row.ID, &row.Root, &row.Path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload); err != nil {
			return nil, fmt.Errorf("read output index row: %w", err)
		}
		entry := outputIndexSnapshotRow{row: row}
		var metadata audio.SourceMetadata
		if json.Unmarshal([]byte(row.Payload), &metadata) == nil {
			entry.metadata = compactOutputMetadata(&metadata)
		} else if !unreadable[row.Root] {
			unreadable[row.Root] = true
			snapshot.unreadableRoots = append(snapshot.unreadableRoots, row.Root)
		}
		entry.candidate = outputCandidateFromRow(row, entry.metadata)
		snapshot.rows = append(snapshot.rows, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate output index rows: %w", err)
	}
	return snapshot, nil
}

// outputRootForPath returns the longest configured output root containing
// path, or "" when no root covers it. It pins lifecycle candidates to one
// root so a renamed path component cannot redirect a backup, restore, or
// retire outside the authorized tree (C23).
func (s *OutputIndexService) outputRootForPath(path string) string {
	roots, err := s.configuredRoots()
	if err != nil {
		return ""
	}
	canonical := resolveOutputPath(filepath.Clean(path))
	root := ""
	for _, candidate := range roots {
		if candidate.Error != "" {
			continue
		}
		if outputPathContains(candidate.Path, canonical) && len(candidate.Path) > len(root) {
			root = candidate.Path
		}
	}
	return root
}

// matchCandidates applies one book's query to the batch snapshot, returning
// the same candidate set FindCandidates would produce for that query. The
// destination comparison paths and the normalized identity values are
// resolved once per call, not per row (C12).
func (s *OutputIndexService) matchCandidates(snapshot *outputIndexSnapshot, query OutputIndexQuery) OutputCandidateResults {
	result := OutputCandidateResults{Candidates: []OutputCandidate{}}
	if snapshot == nil {
		return result
	}
	comparable := comparableDestinationPaths(query.DestinationPath)
	normalized := normalizeQueryIdentityValues(query)
	for _, entry := range snapshot.rows {
		candidate := entry.candidate
		evidence := outputCandidateEvidenceWith(query, candidate, entry.metadata, comparable, normalized)
		if len(evidence) == 0 {
			continue
		}
		candidate.Evidence = evidence
		result.Candidates = append(result.Candidates, candidate)
	}
	sort.Slice(result.Candidates, func(i, j int) bool {
		return result.Candidates[i].Path < result.Candidates[j].Path
	})
	return result
}

// ensureDestinationCandidate point-indexes an existing planned destination
// that appeared after the last tree scan. A direct collision must not be
// invisible just because the read-only scan is stale or incomplete.
//
// The result is either a candidate (an in-root regular occupant) or a
// classified refusal the caller can turn into a review instead of an error:
// errUnreplaceableDestination (symlink/non-regular occupant, C24) or
// errDestinationOutsideRoots (no configured root covers it, C14). A stale
// index row at a path that is now absent is dropped so FindCandidates never
// offers the dead row as an exact collision (C18).
func (s *OutputIndexService) ensureDestinationCandidate(ctx context.Context, destination string) (*OutputCandidate, error) {
	info, err := os.Lstat(destination)
	if errors.Is(err, fs.ErrNotExist) {
		s.invalidateStaleDestinationRows(destination)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect planned destination: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s", errUnreplaceableDestination, destination)
	}
	resolved, err := filepath.EvalSymlinks(destination)
	if err != nil {
		return nil, fmt.Errorf("resolve planned destination: %w", err)
	}
	path := canonicalRoot(resolved)
	roots, err := s.configuredRoots()
	if err != nil {
		return nil, err
	}
	root := ""
	for _, candidate := range roots {
		if candidate.Error == "" && outputPathContains(candidate.Path, path) && len(candidate.Path) > len(root) {
			root = candidate.Path
		}
	}
	if root == "" {
		return nil, fmt.Errorf("%w: %s", errDestinationOutsideRoots, destination)
	}

	s.mediaActionGate.Lock()
	defer s.mediaActionGate.Unlock()
	currentPath, err := filepath.EvalSymlinks(destination)
	if err != nil || canonicalRoot(currentPath) != path {
		return nil, errors.New("planned destination changed while being checked")
	}
	currentInfo, err := os.Lstat(path)
	if err != nil || currentInfo.Mode()&os.ModeSymlink != 0 || !currentInfo.Mode().IsRegular() || !os.SameFile(info, currentInfo) {
		return nil, errors.New("planned destination changed while being checked")
	}
	var row outputIndexRow
	err = s.db.QueryRowContext(ctx,
		`SELECT candidate_id, root, path, size, modtime, file_identity, payload FROM output_index WHERE root = ? AND path = ?`, root, path,
	).Scan(&row.ID, &row.Root, &row.Path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload)
	if err == nil {
		var metadata audio.SourceMetadata
		if json.Unmarshal([]byte(row.Payload), &metadata) != nil {
			return nil, errors.New("indexed destination metadata is unreadable")
		}
		// Reuse an existing row ONLY when its identity matches the live
		// stat (D27): a stored row for a file that changed since the last
		// scan is stale, so it is re-probed and refreshed below instead of
		// being returned as the current occupant.
		if sameOutputIdentity(row.Identity, outputFileIdentity(path, currentInfo)) {
			view := outputCandidateFromRow(row, compactOutputMetadata(&metadata))
			return &view, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read indexed destination: %w", err)
	}

	identity, metadata, probeErr := s.probeOutputFile(ctx, root, path, currentInfo)
	if identity.ModTime == "" {
		identity = outputFileIdentity(path, currentInfo)
	}
	if metadata == nil {
		detail := "metadata extraction was unavailable"
		if probeErr != nil {
			detail = probeErr.Error()
		}
		metadata = audio.DegradedSourceMetadata(detail)
	}
	latest, statErr := os.Lstat(path)
	if statErr != nil || !latest.Mode().IsRegular() || !os.SameFile(currentInfo, latest) || !sameOutputIdentity(identity, outputFileIdentity(path, latest)) {
		return nil, errors.New("planned destination changed while being probed")
	}
	id, err := newOutputCandidateID()
	if err != nil {
		return nil, fmt.Errorf("create destination candidate identity: %w", err)
	}
	payload, err := json.Marshal(compactOutputMetadata(metadata))
	if err != nil {
		return nil, fmt.Errorf("encode destination metadata: %w", err)
	}
	row = outputIndexRow{ID: id, Root: root, Path: path, Identity: identity, Payload: string(payload)}
	if err := s.writeOutputFiles(ctx, []outputIndexWrite{{
		ID: id, Root: root, Path: path, Identity: identity, Payload: string(payload),
	}}); err != nil {
		return nil, fmt.Errorf("index planned destination: %w", err)
	}
	detail := "A destination was added after the last full output scan."
	if probeErr != nil || !metadata.Complete() {
		detail = appendOutputDetail(detail, "Its media metadata is incomplete.")
	}
	if err := s.markRootIncomplete(root, detail); err != nil {
		return nil, fmt.Errorf("invalidate output coverage: %w", err)
	}
	view := outputCandidateFromRow(row, compactOutputMetadata(metadata))
	return &view, nil
}

// invalidateStaleDestinationRows drops index rows whose paths no longer
// exist, so a live absence result never leaves a stale row that a later
// candidate query would offer as an exact collision (C18).
func (s *OutputIndexService) invalidateStaleDestinationRows(destination string) {
	destination = canonicalRoot(resolveOutputPath(filepath.Clean(destination)))
	if _, err := s.db.Exec(`DELETE FROM output_index WHERE path = ?`, destination); err != nil {
		log.Printf("output index: invalidate stale destination row %s: %v", destination, err)
	}
}

// statRefusedDestination inspects a planned destination that
// ensureDestinationCandidate refused (a symlink or non-regular occupant, or
// one no configured root covers). It returns the occupant's stat identity and
// whether a configured root covers it, so the review can represent the
// refused occupant as an exact collision candidate instead of hiding it (N05).
// The second result reports whether the path sits under a configured output
// root; a false result means the occupant is outside every root (C14).
func (s *OutputIndexService) statRefusedDestination(destination string) (OutputFileIdentity, bool, error) {
	info, err := os.Lstat(destination)
	if err != nil {
		return OutputFileIdentity{}, false, err
	}
	identity := outputFileIdentity(destination, info)
	roots, rootErr := s.configuredRoots()
	if rootErr != nil {
		return identity, false, rootErr
	}
	resolved, resolveErr := filepath.EvalSymlinks(destination)
	if resolveErr != nil {
		resolved = destination
	}
	path := canonicalRoot(resolved)
	for _, root := range roots {
		if root.Error == "" && outputPathContains(root.Path, path) {
			return identity, true, nil
		}
	}
	return identity, false, nil
}

// RevalidateCandidate reopens and reprobes the indexed file before Queue uses
// its evidence. It rejects path/stat/identity or metadata changes instead of
// trusting the persisted candidate row.
func (s *OutputIndexService) RevalidateCandidate(ctx context.Context, candidateID string) (OutputCandidate, error) {
	var row outputIndexRow
	err := s.db.QueryRowContext(ctx,
		`SELECT candidate_id, root, path, size, modtime, file_identity, payload FROM output_index WHERE candidate_id = ?`,
		candidateID,
	).Scan(&row.ID, &row.Root, &row.Path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return OutputCandidate{}, ErrOutputCandidateNotFound
		}
		return OutputCandidate{}, fmt.Errorf("load output candidate: %w", err)
	}
	if !s.Enabled() {
		return OutputCandidate{}, fmt.Errorf("%w: output indexing is disabled", ErrOutputCandidateChanged)
	}
	roots, err := s.configuredRoots()
	if err != nil {
		return OutputCandidate{}, fmt.Errorf("%w: resolve current output roots: %v", ErrOutputCandidateChanged, err)
	}
	rootActive := false
	for _, root := range roots {
		if root.Path == row.Root && root.Error == "" {
			rootActive = true
			break
		}
	}
	if !rootActive {
		return OutputCandidate{}, fmt.Errorf("%w: indexed root is no longer configured", ErrOutputCandidateChanged)
	}
	var stored audio.SourceMetadata
	if err := json.Unmarshal([]byte(row.Payload), &stored); err != nil {
		return OutputCandidate{}, fmt.Errorf("%w: indexed metadata is unreadable", ErrOutputCandidateChanged)
	}
	identity, current, err := s.probeOutputFile(ctx, row.Root, row.Path, nil)
	if err != nil && !stored.Complete() {
		// Degraded-metadata fallback: the unrestricted Lstat below must
		// never bypass root containment (C05). A parent symlink that
		// redirects the path outside the root must be refused like any
		// other openInsideRoot failure; only a successful root-anchored
		// open+stat may serve the degraded snapshot.
		info, statErr := s.statInsideRoot(row.Root, row.Path)
		if statErr != nil || !info.Mode().IsRegular() {
			return OutputCandidate{}, fmt.Errorf("%w: re-read candidate: %v", ErrOutputCandidateChanged, err)
		}
		identity = outputFileIdentity(row.Path, info)
		current = compactOutputMetadata(&stored)
	} else if err != nil {
		return OutputCandidate{}, fmt.Errorf("%w: re-read candidate: %v", ErrOutputCandidateChanged, err)
	}
	current = compactOutputMetadata(current)
	if !sameOutputIdentity(row.Identity, identity) {
		return OutputCandidate{}, ErrOutputCandidateChanged
	}
	if current == nil || !outputMetadataEqual(stored, *current) {
		return OutputCandidate{}, ErrOutputCandidateChanged
	}
	row.Identity = identity
	return outputCandidateFromRow(row, current), nil
}

// RefreshCandidate replaces a stale index snapshot with a newly probed
// identity and an opaque candidate ID. It is used only to prepare a fresh
// operator review after revalidation detects that a displayed candidate
// changed; it never modifies media. A vanished path is removed from the
// index, and any successful refresh invalidates root-wide completeness
// because a point update cannot prove that the rest of the tree is unchanged.
func (s *OutputIndexService) RefreshCandidate(ctx context.Context, candidateID string) error {
	s.mediaActionGate.Lock()
	defer s.mediaActionGate.Unlock()
	var row outputIndexRow
	err := s.db.QueryRowContext(ctx,
		`SELECT candidate_id, root, path, size, modtime, file_identity, payload FROM output_index WHERE candidate_id = ?`,
		candidateID,
	).Scan(&row.ID, &row.Root, &row.Path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOutputCandidateNotFound
		}
		return fmt.Errorf("load output candidate: %w", err)
	}
	if !s.Enabled() {
		return fmt.Errorf("%w: output indexing is disabled", ErrOutputCandidateChanged)
	}
	roots, err := s.configuredRoots()
	if err != nil {
		return fmt.Errorf("%w: resolve current output roots: %v", ErrOutputCandidateChanged, err)
	}
	active := false
	for _, root := range roots {
		if root.Path == row.Root && root.Error == "" {
			active = true
			break
		}
	}
	if !active {
		if err := s.dropCandidate(ctx, candidateID, row.Root, "A candidate root changed during review; a full scan is required."); err != nil {
			return err
		}
		return ErrOutputCandidateNotFound
	}
	info, err := os.Lstat(row.Path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		if err := s.dropCandidate(ctx, candidateID, row.Root, "A candidate changed during review; a full scan is required."); err != nil {
			return err
		}
		return ErrOutputCandidateNotFound
	}
	if err != nil {
		if dropErr := s.dropCandidate(ctx, candidateID, row.Root, "A candidate could not be revalidated; a full scan is required."); dropErr != nil {
			return dropErr
		}
		return ErrOutputCandidateNotFound
	}
	identity, metadata, probeErr := s.probeOutputFile(ctx, row.Root, row.Path, info)
	if identity.ModTime == "" {
		identity = outputFileIdentity(row.Path, info)
	}
	if probeErr != nil || metadata == nil || !metadata.Complete() {
		if metadata == nil {
			message := "metadata extraction is incomplete"
			if probeErr != nil {
				message = probeErr.Error()
			}
			metadata = audio.DegradedSourceMetadata(message)
		}
		if err := s.markRootIncomplete(row.Root, "A candidate changed during review; a full scan is required."); err != nil {
			return fmt.Errorf("mark output coverage incomplete: %w", err)
		}
	}
	encoded, err := json.Marshal(compactOutputMetadata(metadata))
	if err != nil {
		return fmt.Errorf("encode refreshed output metadata: %w", err)
	}
	newID, err := newOutputCandidateID()
	if err != nil {
		return fmt.Errorf("create refreshed candidate identity: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE output_index SET candidate_id = ?, size = ?, modtime = ?, file_identity = ?, payload = ?, indexed_at = datetime('now') WHERE candidate_id = ? AND root = ? AND path = ? AND size = ? AND modtime = ? AND file_identity = ?`,
		newID, identity.Size, identity.ModTime, identity.FileID, string(encoded),
		row.ID, row.Root, row.Path, row.Identity.Size, row.Identity.ModTime, row.Identity.FileID,
	)
	if err != nil {
		return fmt.Errorf("update output candidate: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrOutputCandidateChanged
	}
	if err := s.markRootIncomplete(row.Root, "A candidate changed during review; a full scan is required."); err != nil {
		return fmt.Errorf("mark output coverage incomplete: %w", err)
	}
	return nil
}

func (s *OutputIndexService) dropCandidate(ctx context.Context, candidateID, root, detail string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM output_index WHERE candidate_id = ?`, candidateID); err != nil {
		return fmt.Errorf("remove stale output candidate: %w", err)
	}
	return s.markRootIncomplete(root, detail)
}

func (s *OutputIndexService) markRootIncomplete(root, detail string) error {
	state, found, err := s.readRootState(root)
	if err != nil || !found {
		return err
	}
	return s.writeRootState(root, state.Generation, "incomplete", -1, "", detail)
}

// GetOutputIndexStatus handles GET /api/output-index.
func (h *Handler) GetOutputIndexStatus(w http.ResponseWriter, r *http.Request) {
	if h.svc.OutputIndexSvc == nil {
		writeJSON(w, http.StatusOK, OutputIndexStatus{Enabled: false, Status: "disabled", Roots: []OutputIndexRootStatus{}})
		return
	}
	writeJSON(w, http.StatusOK, h.svc.OutputIndexSvc.Status())
}

// RefreshOutputIndex handles POST /api/output-index/refresh.
func (h *Handler) RefreshOutputIndex(w http.ResponseWriter, r *http.Request) {
	if h.svc.OutputIndexSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "output index is unavailable")
		return
	}
	if !h.svc.OutputIndexSvc.Enabled() {
		writeError(w, http.StatusBadRequest, "output indexing is disabled")
		return
	}
	writeJSON(w, http.StatusAccepted, h.svc.OutputIndexSvc.RequestScan())
}

type outputIndexRow struct {
	ID       string
	Root     string
	Path     string
	Identity OutputFileIdentity
	Payload  string
}

func (s *OutputIndexService) configuredRoots() ([]outputRoot, error) {
	cfg := s.cfg.Config()
	rawRoots := make([]string, 0, 4)
	if strings.TrimSpace(cfg.Directories.OutputDir) != "" {
		rawRoots = append(rawRoots, cfg.Directories.OutputDir)
	}
	rows, err := s.db.Query(`SELECT output_dir FROM output_profiles ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read output profile roots: %w", err)
	}
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read output profile root: %w", err)
		}
		if strings.TrimSpace(dir) != "" {
			rawRoots = append(rawRoots, dir)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate output profile roots: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close output profile roots: %w", err)
	}

	roots := make([]outputRoot, 0, len(rawRoots))
	for _, raw := range rawRoots {
		if strings.TrimSpace(raw) == "" {
			roots = append(roots, outputRoot{Error: "global output directory is not configured"})
			continue
		}
		lexical := canonicalRoot(raw)
		resolved, err := filepath.EvalSymlinks(lexical)
		if err != nil {
			roots = append(roots, outputRoot{Path: lexical, Error: fmt.Sprintf("resolve output root: %v", err)})
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			roots = append(roots, outputRoot{Path: filepath.Clean(resolved), Error: fmt.Sprintf("open output root: %v", err)})
			continue
		}
		if !info.IsDir() {
			roots = append(roots, outputRoot{Path: filepath.Clean(resolved), Error: "output root is not a directory"})
			continue
		}
		roots = append(roots, outputRoot{Path: filepath.Clean(resolved)})
	}
	return deduplicateOutputRoots(roots), nil
}

func deduplicateOutputRoots(roots []outputRoot) []outputRoot {
	sort.Slice(roots, func(i, j int) bool {
		if len(roots[i].Path) != len(roots[j].Path) {
			return len(roots[i].Path) < len(roots[j].Path)
		}
		return roots[i].Path < roots[j].Path
	})
	out := make([]outputRoot, 0, len(roots))
	for _, candidate := range roots {
		duplicate := false
		for _, parent := range out {
			if candidate.Path == parent.Path {
				duplicate = true
				break
			}
			if candidate.Error == "" && parent.Error == "" && outputPathContains(parent.Path, candidate.Path) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			out = append(out, candidate)
		}
	}
	return out
}

func outputPathContains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func outputRootSetKey(roots []outputRoot) string {
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root.Path+"\x00"+root.Error)
	}
	sort.Strings(paths)
	return strings.Join(paths, "\x01")
}

func (s *OutputIndexService) readRootState(root string) (outputIndexStateRow, bool, error) {
	var row outputIndexStateRow
	err := s.db.QueryRow(`SELECT root, entries, last_run_at, status, detail, generation FROM output_index_state WHERE root = ?`, root).
		Scan(&row.Root, &row.Entries, &row.LastRunAt, &row.Status, &row.Detail, &row.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return outputIndexStateRow{}, false, nil
	}
	if err != nil {
		return outputIndexStateRow{}, false, err
	}
	return row, true, nil
}

// entries < 0 preserves the current entry count and run time when a scan
// transitions from queued to running. The generation predicate prevents an
// older in-flight scan from overwriting a newer queued refresh.
func (s *OutputIndexService) writeRootState(root string, generation int64, status string, entries int, lastRunAt, detail string) error {
	detail = outputIndexLimitText(detail, 2048)
	if entries < 0 {
		old, found, err := s.readRootState(root)
		if err != nil {
			return err
		}
		if found {
			entries = old.Entries
			lastRunAt = old.LastRunAt
		} else {
			entries = 0
		}
	}
	_, err := s.db.Exec(`
		INSERT INTO output_index_state(root, entries, last_run_at, status, detail, generation)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(root) DO UPDATE SET
			entries = excluded.entries,
			last_run_at = excluded.last_run_at,
			status = excluded.status,
			detail = excluded.detail,
			generation = excluded.generation
		WHERE excluded.generation >= output_index_state.generation
	`, root, entries, lastRunAt, status, detail, generation)
	return err
}

func (s *OutputIndexService) failPendingOutputRoots(detail string) {
	rows, err := s.db.Query(`SELECT root, generation FROM output_index_state WHERE status IN ('queued', 'running')`)
	if err != nil {
		log.Printf("output index: read pending roots: %v", err)
		return
	}
	type pendingRoot struct {
		root       string
		generation int64
	}
	var pending []pendingRoot
	for rows.Next() {
		var item pendingRoot
		if err := rows.Scan(&item.root, &item.generation); err != nil {
			rows.Close()
			log.Printf("output index: read pending root: %v", err)
			return
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Printf("output index: iterate pending roots: %v", err)
		return
	}
	if err := rows.Close(); err != nil {
		log.Printf("output index: close pending roots: %v", err)
		return
	}
	for _, item := range pending {
		if err := s.writeRootState(item.root, item.generation, "failed", -1, time.Now().UTC().Format(time.RFC3339Nano), detail); err != nil {
			log.Printf("output index: mark interrupted root %s: %v", item.root, err)
		}
	}
}

func (s *OutputIndexService) scanRoot(ctx context.Context, root outputRoot, generation int64) {
	// The gate acquisition itself observes the scan context (C32): when
	// SIGTERM lands while the root waits behind an encode that holds the
	// gate, a bare blocking Lock() would hang the scan worker until the
	// encode finishes, so shutdown would wait on the gate. A cancellable
	// acquisition stops the wait; a cancelled root is left untouched for
	// the next pass instead of recording a failed state.
	release, ok := s.acquireMediaActionGate()
	if !ok {
		return
	}
	defer release()
	if root.Error != "" {
		_ = s.writeRootState(root.Path, generation, "failed", -1, time.Now().UTC().Format(time.RFC3339Nano), root.Error)
		return
	}
	if err := ctx.Err(); err != nil {
		_ = s.writeRootState(root.Path, generation, "failed", -1, time.Now().UTC().Format(time.RFC3339Nano), "scan interrupted")
		return
	}
	scanCtx, cancel := context.WithTimeout(ctx, outputIndexScanBudget)
	defer cancel()
	files, completeWalk, walkDetail, fatalErr := walkOutputRoot(scanCtx, root.Path)
	if fatalErr != nil {
		_ = s.writeRootState(root.Path, generation, "failed", -1, time.Now().UTC().Format(time.RFC3339Nano), "open output root: "+fatalErr.Error())
		return
	}
	stored, err := s.loadStoredOutputFiles(scanCtx, root.Path)
	if err != nil {
		_ = s.writeRootState(root.Path, generation, "failed", -1, time.Now().UTC().Format(time.RFC3339Nano), "read indexed files: "+err.Error())
		return
	}
	// Probes are persisted in bounded batches as extraction runs (C28): a
	// deadline expiry cancels the scan context, and a single end-of-pass
	// write would lose every probe the pass already paid for. Committed
	// batches survive the cancelled pass and the next pass reuses them.
	writes := make([]outputIndexWrite, 0, outputIndexWriteBatch)
	persistErr := error(nil)
	flushWrites := func() {
		if len(writes) == 0 {
			return
		}
		if err := s.writeOutputFiles(context.WithoutCancel(scanCtx), writes); err != nil {
			persistErr = err
			return
		}
		writes = writes[:0]
	}
	probeFailures := 0
	for _, file := range files {
		if scanCtx.Err() != nil {
			completeWalk = false
			walkDetail = appendOutputDetail(walkDetail, "scan time budget or shutdown interrupted extraction")
			break
		}
		old, exists := stored[file.Path]
		payload := ""
		candidateID := ""
		if exists && sameOutputIdentity(old.Identity, file.Identity) && storedOutputMetadataComplete(old.Payload) {
			payload = old.Payload
			candidateID = old.ID
		} else {
			actualIdentity, metadata, probeErr := s.probeOutputFile(scanCtx, root.Path, file.Path, file.Info)
			if actualIdentity.ModTime != "" {
				file.Identity = actualIdentity
			}
			if probeErr != nil {
				probeFailures++
				metadata = audio.DegradedSourceMetadata(probeErr.Error())
			}
			metadata = compactOutputMetadata(metadata)
			encoded, marshalErr := json.Marshal(metadata)
			if marshalErr != nil {
				probeFailures++
				encoded, _ = json.Marshal(compactOutputMetadata(audio.DegradedSourceMetadata("metadata encoding failed")))
			}
			payload = string(encoded)
			if exists && sameOutputIdentity(old.Identity, file.Identity) {
				candidateID = old.ID
			}
		}
		if candidateID == "" {
			candidateID, err = newOutputCandidateID()
			if err != nil {
				probeFailures++
				walkDetail = appendOutputDetail(walkDetail, "could not create opaque candidate identity")
				continue
			}
		}
		writes = append(writes, outputIndexWrite{ID: candidateID, Root: root.Path, Path: file.Path, Identity: file.Identity, Payload: payload})
		if len(writes) >= outputIndexWriteBatch {
			flushWrites()
			if persistErr != nil {
				break
			}
		}
	}
	flushWrites()
	if persistErr != nil {
		_ = s.writeRootState(root.Path, generation, "failed", len(files), time.Now().UTC().Format(time.RFC3339Nano), "persist indexed files: "+persistErr.Error())
		return
	}
	// A pass that did not finish keeps coverage incomplete and skips
	// pruning: the committed batches prove the walked files, not that the
	// rest of the tree is unchanged (C28).
	if completeWalk && scanCtx.Err() == nil {
		if err := s.pruneOutputFiles(scanCtx, root.Path, files); err != nil {
			_ = s.writeRootState(root.Path, generation, "failed", len(files), time.Now().UTC().Format(time.RFC3339Nano), "prune vanished paths: "+err.Error())
			return
		}
	} else {
		completeWalk = false
	}
	status, detail := "complete", ""
	if !completeWalk || probeFailures > 0 {
		status = "incomplete"
		detail = walkDetail
		if probeFailures > 0 {
			detail = appendOutputDetail(detail, fmt.Sprintf("%d media file probes were incomplete", probeFailures))
		}
	}
	if scanCtx.Err() != nil {
		status = "failed"
		detail = appendOutputDetail(detail, "scan interrupted")
	}
	if err := s.writeRootState(root.Path, generation, status, len(files), time.Now().UTC().Format(time.RFC3339Nano), detail); err != nil {
		log.Printf("output index: finish root %s: %v", root.Path, err)
	}
}

func (s *OutputIndexService) loadStoredOutputFiles(ctx context.Context, root string) (map[string]storedOutputFile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT candidate_id, path, size, modtime, file_identity, payload FROM output_index WHERE root = ?`, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := make(map[string]storedOutputFile)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var row storedOutputFile
		var path string
		if err := rows.Scan(&row.ID, &path, &row.Identity.Size, &row.Identity.ModTime, &row.Identity.FileID, &row.Payload); err != nil {
			return nil, err
		}
		stored[path] = row
	}
	return stored, rows.Err()
}

func (s *OutputIndexService) writeOutputFiles(ctx context.Context, writes []outputIndexWrite) error {
	for start := 0; start < len(writes); start += outputIndexWriteBatch {
		end := min(start+outputIndexWriteBatch, len(writes))
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, row := range writes[start:end] {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO output_index(candidate_id, root, path, size, modtime, file_identity, payload, indexed_at, seen_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))
				ON CONFLICT(root, path) DO UPDATE SET
					candidate_id = excluded.candidate_id,
					size = excluded.size,
					modtime = excluded.modtime,
					file_identity = excluded.file_identity,
					payload = excluded.payload,
					indexed_at = CASE WHEN output_index.candidate_id = excluded.candidate_id AND output_index.size = excluded.size AND output_index.modtime = excluded.modtime AND output_index.file_identity = excluded.file_identity THEN output_index.indexed_at ELSE datetime('now') END,
					seen_at = datetime('now')
			`, row.ID, row.Root, row.Path, row.Identity.Size, row.Identity.ModTime, row.Identity.FileID, row.Payload); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *OutputIndexService) pruneOutputFiles(ctx context.Context, root string, files []outputIndexFile) error {
	walked := make(map[string]struct{}, len(files))
	for _, file := range files {
		walked[file.Path] = struct{}{}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM output_index WHERE root = ?`, root)
	if err != nil {
		return err
	}
	var vanished []string
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return err
		}
		var path string
		if err := rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		if _, ok := walked[path]; !ok {
			vanished = append(vanished, path)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for start := 0; start < len(vanished); start += outputIndexWriteBatch {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+outputIndexWriteBatch, len(vanished))
		batch := vanished[start:end]
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM output_index WHERE root = ? AND path IN (%s)`, placeholders(len(batch))), append([]any{root}, toArgs(batch)...)...); err != nil {
			return err
		}
	}
	return nil
}

// statInsideRoot stats path through a root-anchored open so the stat verdict
// binds to the file the open verified inside root (C05). A containment,
// path, or identity failure from the anchored open is an error, never a
// degraded-metadata signal.
func (s *OutputIndexService) statInsideRoot(root, path string) (fs.FileInfo, error) {
	file, err := openInsideRoot(path, root, false)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return info, nil
}

func (s *OutputIndexService) probeOutputFile(ctx context.Context, root, path string, expected fs.FileInfo) (OutputFileIdentity, *audio.SourceMetadata, error) {
	if s.ffprobe == "" {
		return OutputFileIdentity{}, nil, errors.New("ffprobe is unavailable")
	}
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return OutputFileIdentity{}, nil, err
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 || !linkInfo.Mode().IsRegular() {
		return OutputFileIdentity{}, nil, errors.New("media path is no longer a regular non-symlink file")
	}
	file, err := openInsideRoot(path, root, false)
	if err != nil {
		return OutputFileIdentity{}, nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return OutputFileIdentity{}, nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(linkInfo, openedInfo) || (expected != nil && !os.SameFile(expected, openedInfo)) {
		return OutputFileIdentity{}, nil, errors.New("media path changed while opening")
	}
	identity := outputFileIdentity(path, openedInfo)
	probePath, ok := proberPath(file, path, false)
	if !ok {
		return identity, nil, errors.New("could not bind media probe to the opened file")
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	metadata, err := audio.ExtractSourceMetadata(probeCtx, s.ffprobe, path, probePath, "file", nil, file)
	if err != nil {
		return identity, nil, err
	}
	afterInfo, err := file.Stat()
	if err != nil {
		return identity, nil, err
	}
	afterIdentity := outputFileIdentity(path, afterInfo)
	if !sameOutputIdentity(identity, afterIdentity) {
		return afterIdentity, metadata, errors.New("media file changed while it was being probed")
	}
	if metadata == nil || !metadata.Complete() {
		return identity, metadata, errors.New("audio metadata extraction was incomplete")
	}
	return identity, metadata, nil
}

func walkOutputRoot(ctx context.Context, root string) ([]outputIndexFile, bool, string, error) {
	files := make([]outputIndexFile, 0)
	complete := true
	detail := ""
	capped := false
	visitedEntries := 0
	rootDir, err := openIndexDir(root)
	if err != nil {
		return nil, false, "", err
	}
	defer rootDir.Close()
	var walk func(*os.File, string, int) error
	walk = func(dir *os.File, path string, depth int) error {
		for {
			if ctx.Err() != nil {
				complete = false
				detail = appendOutputDetail(detail, "scan interrupted")
				return nil
			}
			entries, readErr := dir.ReadDir(outputIndexReadChunk)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				visitedEntries++
				if visitedEntries > outputIndexMaxEntries {
					complete = false
					capped = true
					detail = appendOutputDetail(detail, fmt.Sprintf("entry cap %d reached", outputIndexMaxEntries))
					return nil
				}
				info, err := entry.Info()
				if err != nil {
					complete = false
					detail = appendOutputDetail(detail, fmt.Sprintf("stat %s: %v", filepath.Join(path, entry.Name()), err))
					continue
				}
				if info.Mode()&os.ModeSymlink != 0 {
					complete = false
					if !strings.Contains(detail, "symlinks are not indexed") {
						detail = appendOutputDetail(detail, "symlinks are not indexed")
					}
					continue
				}
				fullPath := filepath.Join(path, entry.Name())
				if info.IsDir() {
					if depth+1 > outputIndexMaxDepth {
						complete = false
						detail = appendOutputDetail(detail, fmt.Sprintf("directory depth cap %d exceeded", outputIndexMaxDepth))
						continue
					}
					child, err := openIndexChildDir(dir, entry.Name(), root)
					if err != nil {
						complete = false
						detail = appendOutputDetail(detail, fmt.Sprintf("open directory %s: %v", fullPath, err))
						continue
					}
					err = walk(child, fullPath, depth+1)
					_ = child.Close()
					if err != nil {
						complete = false
						detail = appendOutputDetail(detail, fmt.Sprintf("walk directory %s: %v", fullPath, err))
					}
					if capped || ctx.Err() != nil {
						return nil
					}
					continue
				}
				if !info.Mode().IsRegular() || !audio.IsAudioFile(entry.Name()) {
					continue
				}
				if len(files) >= outputIndexMaxEntries {
					complete = false
					capped = true
					detail = appendOutputDetail(detail, fmt.Sprintf("audio file cap %d reached", outputIndexMaxEntries))
					return nil
				}
				files = append(files, outputIndexFile{Path: fullPath, Info: info, Identity: outputFileIdentity(fullPath, info)})
			}
			if readErr == nil {
				continue
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			complete = false
			detail = appendOutputDetail(detail, fmt.Sprintf("read directory %s: %v", path, readErr))
			return nil
		}
	}
	if err := walk(rootDir, root, 0); err != nil {
		complete = false
		detail = appendOutputDetail(detail, err.Error())
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, complete, detail, nil
}

// outputFileIdentity captures the stat identity of one media entry. The
// native FileID is read through the platform's handle-based identity
// function (audio.FileIdentityFor) and rendered with audio.NativeFileIDKey,
// NOT through the basic stat: on Windows os.FileInfo.Sys() yields
// Win32FileAttributeData, which carries no FileIndexHigh/FileIndexLow, so a
// stat-derived FileID would be EMPTY there and sameOutputIdentity would
// treat two different regular files with the same size and mtime as
// identical — including for retirement and rollback, which could then move
// an unreviewed file into recovery and eventually remove it (F-09). The
// handle-based identity is stable for the life of a file and unique per
// volume, so a same-path replacement (a new inode/FILE_ID) fails the
// identity check on every platform. The review capture
// (api.captureSourceIdentities) and the worker's point-of-opening check
// (verifyInputIdentities) render the SAME key, so the identities stay
// comparable across the whole lifecycle. path names the file fi describes:
// the Windows identity is read through a handle the path must be opened, so
// an empty path would fail every lookup and leave the FileID empty there.
// ok is false when the platform does not expose the identity: the identity
// then keeps an empty FileID, which compares equal only to another empty
// identity (fail-closed).
func outputFileIdentity(path string, info os.FileInfo) OutputFileIdentity {
	return OutputFileIdentity{
		Size:    info.Size(),
		ModTime: info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		FileID:  outputNativeFileID(path, info),
	}
}

// outputNativeFileID renders the platform's native file identity for the
// file path describes, bound to the no-follow stat fi. Windows FileIdentityFor
// reads the 128-bit FILE_ID plus volume serial through a handle opened on
// path (the basic stat carries no file-index fields); Unix reads the
// (inode, device) pair. The key form matches audio.NativeFileIDKey so the
// output-index identity, the review capture, and the worker's point-of-
// opening check all compare the SAME native representation on every
// platform. An unavailable identity yields "".
func outputNativeFileID(path string, fi os.FileInfo) string {
	if fi == nil {
		return ""
	}
	native, ok := audio.FileIdentityFor(path, fi)
	if !ok {
		return ""
	}
	return audio.NativeFileIDKey(native)
}

func sameOutputIdentity(a, b OutputFileIdentity) bool {
	return a.Size == b.Size && a.ModTime == b.ModTime && sameFileID(a.FileID, b.FileID)
}

// sameFileID compares two native file-ID keys, recognizing the legacy
// Windows format "file-index:<hi>:<lo>" (without volume serial) as
// equivalent to the current format "volume:<serial>:file-index:<hi>:<lo>".
// The F-43 fix added the volume serial to the key so a same-FILE_ID on
// another volume is correctly rejected; but identities persisted BEFORE
// that fix carry the old format, and restart recovery (which reads
// persisted candidate identities from the database) must still match them
// against the current stat-derived identity. Without this, the format
// change alone treats every legacy recovery copy as changed and strands
// prior audiobooks instead of restoring them (R-01).
//
// The comparison extracts the FILE_ID portion from both sides: if the
// new format carries a volume serial, it is checked for equality too;
// if the old format has no serial, the FILE_ID portion alone is compared
// (the volume is unknown and cannot be verified — the recovery path is
// best-effort anyway). Unix keys ("dev:<dev>:ino:<ino>") are compared
// verbatim.
func sameFileID(a, b string) bool {
	if a == b {
		return true
	}
	// Both sides carry a volume serial: compare the FULL keys verbatim, so a
	// same-FILE_ID on another volume (different serial) is correctly
	// rejected. The volume-stripping fallback below exists ONLY for a legacy
	// record that lacks the serial, not for two current records that
	// explicitly disagree (finding #2).
	aVol, bVol := extractVolumeSerial(a), extractVolumeSerial(b)
	if aVol != "" && bVol != "" {
		return false
	}
	// Try to normalize: extract the file-index portion from both.
	aIdx, aOk := extractFileIndex(a)
	bIdx, bOk := extractFileIndex(b)
	if aOk && bOk {
		return aIdx == bIdx
	}
	return false
}

// extractVolumeSerial returns the volume serial portion of a current-format
// native file-ID key ("volume:<serial>:file-index:<hi>:<lo>"), or "" when
// the key carries no volume serial (a legacy "file-index:<hi>:<lo>" key or
// any other form). A non-empty result means the key is in the current
// format and its volume serial is explicit.
func extractVolumeSerial(key string) string {
	if !strings.HasPrefix(key, "volume:") {
		return ""
	}
	parts := strings.SplitN(key, ":", 3)
	if len(parts) == 3 {
		return parts[1]
	}
	return ""
}

// extractFileIndex extracts the file-index portion of a native file-ID key,
// stripping any "volume:<serial>:" prefix. Returns the FILE_ID portion and
// whether the key was in a recognized file-index format (new or legacy).
func extractFileIndex(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	// New format: "volume:<serial>:file-index:<hi>:<lo>"
	if strings.HasPrefix(key, "volume:") {
		parts := strings.SplitN(key, ":", 3)
		if len(parts) == 3 && parts[1] != "" {
			// parts[2] should be "file-index:<hi>:<lo>"
			return parts[2], true
		}
		return "", false
	}
	// Legacy format: "file-index:<hi>:<lo>"
	if strings.HasPrefix(key, "file-index:") {
		return key, true
	}
	// Unix format or unknown: not a file-index key
	return "", false
}

func newOutputCandidateID() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func compactOutputMetadata(metadata *audio.SourceMetadata) *audio.SourceMetadata {
	if metadata == nil {
		return nil
	}
	compact := *metadata
	compact.RawTags = compactOutputRawTags(metadata.RawTags)
	compact.Files = append([]audio.SourceFile(nil), metadata.Files...)
	compact.Fields = make(map[string]audio.SourceField, len(metadata.Fields))
	for i := range compact.Files {
		compact.Files[i].File = outputIndexLimitText(compact.Files[i].File, 2048)
		compact.Files[i].Error = outputIndexLimitText(compact.Files[i].Error, 512)
	}
	for key, field := range metadata.Fields {
		if len(field.Values) > 20 {
			field.Values = field.Values[:20]
			field.Truncated = true
		}
		field.Values = append([]string{}, field.Values...)
		for i := range field.Values {
			if len(field.Values[i]) > 2048 {
				field.Values[i] = outputIndexLimitText(field.Values[i], 2048)
				field.Truncated = true
			}
		}
		field.Error = outputIndexLimitText(field.Error, 512)
		compact.Fields[key] = field
	}
	return &compact
}

func storedOutputMetadataComplete(payload string) bool {
	var metadata audio.SourceMetadata
	return json.Unmarshal([]byte(payload), &metadata) == nil && metadata.Schema == audio.SourceMetadataSchema && metadata.Complete()
}

func outputCandidateFromRow(row outputIndexRow, metadata *audio.SourceMetadata) OutputCandidate {
	candidate := OutputCandidate{
		ID: row.ID, Path: row.Path, Root: row.Root, Identity: row.Identity,
		Metadata: metadata, Size: row.Identity.Size, Evidence: []OutputCandidateEvidence{},
	}
	if metadata != nil && len(metadata.Files) > 0 && metadata.Files[0].Error == "" {
		file := metadata.Files[0]
		candidate.Codec = file.Codec
		candidate.AudioBitrateBPS = file.AudioBitrateBPS
		if file.DurationSeconds > 0 {
			duration := file.DurationSeconds
			candidate.DurationSeconds = &duration
		}
	}
	return candidate
}

// normalizedQueryIdentity holds the query values resolved once per batch so
// the per-row evidence loop only normalizes candidate values (C12).
type normalizedQueryIdentity struct {
	identities []struct {
		kind  string
		field string
		value string
	}
	titles    []string
	authors   []string
	narrators []string
}

func normalizeQueryIdentityValues(query OutputIndexQuery) normalizedQueryIdentity {
	normalized := normalizedQueryIdentity{}
	for _, pair := range []struct {
		kind  string
		field string
		query []string
	}{
		{"asin", audio.FieldASIN, query.ASINs},
		{"audiobookdb_book_id", audio.FieldAudiobookdbBookID, query.AudiobookDBBookIDs},
		{"audiobookdb_release_id", audio.FieldAudiobookdbReleaseID, query.AudiobookDBReleaseIDs},
	} {
		for _, want := range pair.query {
			want = normalizeIdentity(want)
			if want == "" {
				continue
			}
			normalized.identities = append(normalized.identities, struct {
				kind  string
				field string
				value string
			}{pair.kind, pair.field, want})
		}
	}
	normalized.titles = append([]string(nil), query.Titles...)
	normalized.authors = append([]string(nil), query.Authors...)
	normalized.narrators = append([]string(nil), query.Narrators...)
	return normalized
}

func outputCandidateEvidence(query OutputIndexQuery, candidate OutputCandidate, metadata *audio.SourceMetadata) []OutputCandidateEvidence {
	return outputCandidateEvidenceWith(query, candidate, metadata, comparableDestinationPaths(query.DestinationPath), normalizeQueryIdentityValues(query))
}

func outputCandidateEvidenceWith(query OutputIndexQuery, candidate OutputCandidate, metadata *audio.SourceMetadata, comparable []string, normalized normalizedQueryIdentity) []OutputCandidateEvidence {
	evidence := make([]OutputCandidateEvidence, 0, 5)
	add := func(kind, value, detail string) {
		for _, old := range evidence {
			if old.Type == kind && old.Value == value {
				return
			}
		}
		evidence = append(evidence, OutputCandidateEvidence{Type: kind, Value: value, Detail: detail})
	}
	for _, path := range comparable {
		if path == candidate.Path {
			add("destination_path", candidate.Path, "The indexed file is at the exact planned destination.")
			break
		}
	}
	if metadata == nil || !metadata.Complete() {
		return evidence
	}
	for _, pair := range normalized.identities {
		for _, got := range completeFieldValues(metadata, pair.field) {
			if normalizeIdentity(got) == pair.value {
				add(pair.kind, got, "Exact metadata identity match.")
			}
		}
	}
	candidateTitles := completeFieldValues(metadata, audio.FieldTitle)
	candidateAuthors := completeFieldValues(metadata, audio.FieldAuthor)
	candidateNarrators := completeFieldValues(metadata, audio.FieldNarrator)
	for _, title := range normalized.titles {
		for _, existingTitle := range candidateTitles {
			if !similarOutputTitle(title, existingTitle) {
				continue
			}
			creditMatched := false
			for _, author := range normalized.authors {
				for _, existingAuthor := range candidateAuthors {
					if normalizeDisplay(author) != "" && normalizeDisplay(author) == normalizeDisplay(existingAuthor) {
						add("title_author_suggestion", existingTitle+" — "+existingAuthor, "Title and author are similar; review the edition manually.")
						creditMatched = true
					}
				}
			}
			for _, narrator := range normalized.narrators {
				for _, existingNarrator := range candidateNarrators {
					if normalizeDisplay(narrator) != "" && normalizeDisplay(narrator) == normalizeDisplay(existingNarrator) {
						add("title_narrator_suggestion", existingTitle+" — "+existingNarrator, "Title and narrator are similar; review the edition manually.")
						creditMatched = true
					}
				}
			}
			if !creditMatched {
				add("title_suggestion", existingTitle, "Title is similar; review the edition manually.")
			}
		}
	}
	return evidence
}

func completeFieldValues(metadata *audio.SourceMetadata, key string) []string {
	field, ok := metadata.Fields[key]
	if !ok || field.Status != audio.StatusPresent || field.Truncated {
		return nil
	}
	return field.Values
}

func comparableDestinationPaths(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	canonical := canonicalRoot(path)
	paths := []string{canonical}
	resolved := resolveOutputPath(canonical)
	if resolved != canonical {
		paths = append(paths, resolved)
	}
	return paths
}

func resolveOutputPath(path string) string {
	path = canonicalRoot(path)
	if path == "" {
		return ""
	}
	var missing []string
	cursor := path
	for {
		if resolved, err := filepath.EvalSymlinks(cursor); err == nil {
			return filepath.Clean(filepath.Join(append([]string{resolved}, missing...)...))
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return path
		}
		missing = append([]string{filepath.Base(cursor)}, missing...)
		cursor = parent
	}
}

func outputDestinationCovered(path string, roots []OutputIndexRootStatus) bool {
	resolved := resolveOutputPath(path)
	if resolved == "" {
		return false
	}
	dir := filepath.Dir(resolved)
	for _, root := range roots {
		if root.Root != "" && outputPathContains(root.Root, dir) {
			return true
		}
	}
	return false
}

func normalizeIdentity(value string) string { return strings.ToUpper(strings.TrimSpace(value)) }

func normalizeDisplay(value string) string {
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func similarOutputTitle(a, b string) bool {
	aTokens := strings.Fields(normalizeDisplay(a))
	bTokens := strings.Fields(normalizeDisplay(b))
	if len(aTokens) == 0 || len(bTokens) == 0 {
		return false
	}
	if strings.Join(aTokens, " ") == strings.Join(bTokens, " ") {
		return true
	}
	if len(aTokens) < 2 || len(bTokens) < 2 {
		return false
	}
	containsAll := func(short, long []string) bool {
		set := make(map[string]struct{}, len(long))
		for _, token := range long {
			set[token] = struct{}{}
		}
		for _, token := range short {
			if _, ok := set[token]; !ok {
				return false
			}
		}
		return true
	}
	return containsAll(aTokens, bTokens) || containsAll(bTokens, aTokens)
}

func markOutputCoverageIncomplete(status *OutputIndexStatus, root, detail string) {
	for i := range status.Roots {
		if status.Roots[i].Root == root && (status.Roots[i].Status == "complete" || status.Roots[i].Status == "stale") {
			status.Roots[i].Status = "incomplete"
			status.Roots[i].Detail = detail
		}
	}
}

func summarizeOutputRootStatuses(roots []OutputIndexRootStatus) string {
	if len(roots) == 0 {
		return "incomplete"
	}
	allComplete := true
	for _, root := range roots {
		switch root.Status {
		case "failed":
			return "failed"
		case "running", "queued":
			allComplete = false
		default:
			if root.Status != "complete" {
				allComplete = false
			}
		}
	}
	if allComplete {
		return "complete"
	}
	for _, root := range roots {
		if root.Status == "running" {
			return "running"
		}
	}
	for _, root := range roots {
		if root.Status == "queued" {
			return "queued"
		}
	}
	for _, root := range roots {
		if root.Status == "incomplete" {
			return "incomplete"
		}
	}
	for _, root := range roots {
		if root.Status == "stale" {
			return "stale"
		}
	}
	return "incomplete"
}

func appendOutputDetail(detail, extra string) string {
	if extra == "" {
		return outputIndexLimitText(detail, 2048)
	}
	if detail == "" {
		return outputIndexLimitText(extra, 2048)
	}
	return outputIndexLimitText(detail+"; "+extra, 2048)
}

func outputIndexLimitText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	if limit <= 3 {
		return value[:limit]
	}
	return value[:limit-3] + "..."
}

func outputIndexStateIsStale(lastRunAt string, now time.Time) bool {
	last, err := time.Parse(time.RFC3339Nano, lastRunAt)
	if err != nil {
		return true
	}
	return now.Sub(last) > outputIndexFreshFor
}

// outputMetadataEqual compares two indexed metadata snapshots. Raw tags are
// reduced to the stamped keys the review displays: a stamp-only change must
// fail revalidation so the refreshed review shows the new stamp instead of
// the old indexed one (C26). Other tag content stays out of the comparison
// because the index only retains the stamped keys anyway.
func outputMetadataEqual(a, b audio.SourceMetadata) bool {
	left, right := a, b
	left.RawTags = compactOutputRawTags(a.RawTags)
	right.RawTags = compactOutputRawTags(b.RawTags)
	left.Files = append([]audio.SourceFile(nil), a.Files...)
	right.Files = append([]audio.SourceFile(nil), b.Files...)
	for i := range left.Files {
		if i >= len(right.Files) {
			break
		}
		if left.Files[i].SizeBytes == 0 {
			right.Files[i].SizeBytes = 0
		}
		if left.Files[i].Codec == "" {
			right.Files[i].Codec = ""
		}
		if left.Files[i].AudioBitrateBPS == 0 {
			right.Files[i].AudioBitrateBPS = 0
		}
	}
	return reflect.DeepEqual(left, right)
}

// outputStampTagKeys are the raw-tag keys compactOutputMetadata retains:
// the processing/caller stamps the review evidence reads.
var outputStampTagKeys = []string{
	"----:org.m4b-merge:m4b_merge_processor", "----:org.m4b-merge:m4b_merge_audio_action",
	"----:com.bragibooks:bragibooks_caller", "----:org.bragibooks:bragibooks_processor",
	"----:org.bragibooks:bragibooks_audio_action",
	"m4b_merge_processor", "m4b_merge_audio_action",
	"bragibooks_caller", "bragibooks_processor", "bragibooks_audio_action",
}

func compactOutputRawTags(tags []audio.SourceFileTags) []audio.SourceFileTags {
	compact := make([]audio.SourceFileTags, 0, len(tags))
	for _, file := range tags {
		stamped := make(map[string]string)
		for _, key := range outputStampTagKeys {
			if value, ok := file.Tags[key]; ok {
				stamped[key] = outputIndexLimitText(value, 4096)
			}
		}
		if len(stamped) > 0 {
			compact = append(compact, audio.SourceFileTags{File: outputIndexLimitText(file.File, 2048), Tags: stamped})
		}
	}
	return compact
}
