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
func (s *OutputIndexService) RequestScan() OutputIndexStatus {
	if !s.Enabled() {
		return s.Status()
	}
	roots, err := s.configuredRoots()
	if err != nil {
		return OutputIndexStatus{Enabled: true, Status: "failed", Detail: err.Error(), Roots: []OutputIndexRootStatus{}}
	}
	s.mediaActionGate.Lock()
	s.queueScanLocked(roots)
	s.mediaActionGate.Unlock()
	return s.Status()
}

// requestScanWhileMediaActionHeld publishes queued coverage before the
// caller releases mediaActionGate, closing the gap between publishing media
// and invalidating the scan that described the prior output tree.
func (s *OutputIndexService) requestScanWhileMediaActionHeld() {
	if !s.Enabled() {
		return
	}
	roots, err := s.configuredRoots()
	if err != nil {
		// Keep complete-coverage actions fail-closed even if root resolution
		// fails during the handoff; the worker can retry resolution and record
		// a failed scan instead of allowing the previous generation again.
		s.queueScanLocked(nil)
		log.Printf("output index: queue scan after media action: %v", err)
		return
	}
	s.queueScanLocked(roots)
}

// queueScanLocked is called while mediaActionGate is held. It marks the
// in-memory scan pending before releasing s.mu, so complete-coverage actions
// also refuse if persisting a queued root state fails.
func (s *OutputIndexService) queueScanLocked(roots []outputRoot) {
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

func (s *OutputIndexService) BeginMediaAction() func() {
	s.mediaActionGate.Lock()
	return s.mediaActionGate.Unlock
}

// BeginCompleteMediaAction holds the output tree's coverage generation stable
// for one destructive media operation. A queued refresh takes the exclusive
// side before publishing queued coverage, so no retirement can start while a
// scan is already pending or begin midway through the operation.
func (s *OutputIndexService) BeginCompleteMediaAction() (func(), OutputIndexStatus, bool) {
	s.mediaActionGate.Lock()
	s.mu.Lock()
	pending := s.queued || s.running
	s.mu.Unlock()
	status := s.Status()
	if pending && status.Status == "complete" {
		s.mu.Lock()
		running := s.running
		s.mu.Unlock()
		if running {
			status.Status = "running"
		} else {
			status.Status = "queued"
		}
		status.Detail = "An output scan is pending."
	}
	if pending || status.Status != "complete" {
		s.mediaActionGate.Unlock()
		return nil, status, false
	}
	return s.mediaActionGate.Unlock, status, true
}

// Run is the single scanner worker. Its context cancels directory walking
// and bounded ffprobe subprocesses; Wait joins the worker before DB shutdown.
func (s *OutputIndexService) Run(ctx context.Context) {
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
			roots, err := s.configuredRoots()
			s.mu.Lock()
			s.queued = false
			s.running = true
			rootSet := outputRootSetKey(roots)
			s.activeRootSet = rootSet
			generation := s.generation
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
		evidence := outputCandidateEvidence(query, candidate, metadataPtr)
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

// ensureDestinationCandidate point-indexes an existing planned destination
// that appeared after the last tree scan. A direct collision must not be
// invisible just because the read-only scan is stale or incomplete.
func (s *OutputIndexService) ensureDestinationCandidate(ctx context.Context, destination string) (*OutputCandidate, error) {
	info, err := os.Lstat(destination)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect planned destination: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("planned destination %q exists but is not a regular media file", destination)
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
		return nil, fmt.Errorf("planned destination %q is outside configured output roots", destination)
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
		view := outputCandidateFromRow(row, compactOutputMetadata(&metadata))
		return &view, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read indexed destination: %w", err)
	}

	identity, metadata, probeErr := s.probeOutputFile(ctx, root, path, currentInfo)
	if identity.ModTime == "" {
		identity = outputFileIdentity(currentInfo)
	}
	if metadata == nil {
		detail := "metadata extraction was unavailable"
		if probeErr != nil {
			detail = probeErr.Error()
		}
		metadata = audio.DegradedSourceMetadata(detail)
	}
	latest, statErr := os.Lstat(path)
	if statErr != nil || !latest.Mode().IsRegular() || !os.SameFile(currentInfo, latest) || !sameOutputIdentity(identity, outputFileIdentity(latest)) {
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
		info, statErr := os.Lstat(row.Path)
		if statErr != nil || !info.Mode().IsRegular() {
			return OutputCandidate{}, fmt.Errorf("%w: re-read candidate: %v", ErrOutputCandidateChanged, err)
		}
		identity = outputFileIdentity(info)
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
		identity = outputFileIdentity(info)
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
	s.mediaActionGate.Lock()
	defer s.mediaActionGate.Unlock()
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
	writes := make([]outputIndexWrite, 0, len(files))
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
	}
	if err := s.writeOutputFiles(scanCtx, writes); err != nil {
		_ = s.writeRootState(root.Path, generation, "failed", len(files), time.Now().UTC().Format(time.RFC3339Nano), "persist indexed files: "+err.Error())
		return
	}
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
	identity := outputFileIdentity(openedInfo)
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
	afterIdentity := outputFileIdentity(afterInfo)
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
				files = append(files, outputIndexFile{Path: fullPath, Info: info, Identity: outputFileIdentity(info)})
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

func outputFileIdentity(info os.FileInfo) OutputFileIdentity {
	return OutputFileIdentity{
		Size:    info.Size(),
		ModTime: info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		FileID:  outputFileID(info.Sys()),
	}
}

func outputFileID(sys any) string {
	v := reflect.ValueOf(sys)
	if !v.IsValid() {
		return ""
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	read := func(name string) (string, bool) {
		field := v.FieldByName(name)
		if !field.IsValid() || !field.CanInterface() {
			return "", false
		}
		return fmt.Sprint(field.Interface()), true
	}
	if dev, okDev := read("Dev"); okDev {
		if ino, okIno := read("Ino"); okIno {
			return "dev:" + dev + ":ino:" + ino
		}
	}
	if high, okHigh := read("FileIndexHigh"); okHigh {
		if low, okLow := read("FileIndexLow"); okLow {
			return "file-index:" + high + ":" + low
		}
	}
	if ino, ok := read("Inode"); ok {
		return "inode:" + ino
	}
	return ""
}

func sameOutputIdentity(a, b OutputFileIdentity) bool {
	return a.Size == b.Size && a.ModTime == b.ModTime && a.FileID == b.FileID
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
	compact.RawTags = make([]audio.SourceFileTags, 0, len(metadata.RawTags))
	for _, file := range metadata.RawTags {
		tags := make(map[string]string)
		for _, key := range []string{"----:org.m4b-merge:m4b_merge_processor", "----:org.m4b-merge:m4b_merge_audio_action", "----:com.bragibooks:bragibooks_caller", "----:org.bragibooks:bragibooks_processor", "----:org.bragibooks:bragibooks_audio_action", "m4b_merge_processor", "m4b_merge_audio_action", "bragibooks_caller", "bragibooks_processor", "bragibooks_audio_action"} {
			if value, ok := file.Tags[key]; ok {
				tags[key] = outputIndexLimitText(value, 4096)
			}
		}
		if len(tags) > 0 {
			compact.RawTags = append(compact.RawTags, audio.SourceFileTags{File: outputIndexLimitText(file.File, 2048), Tags: tags})
		}
	}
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

func outputCandidateEvidence(query OutputIndexQuery, candidate OutputCandidate, metadata *audio.SourceMetadata) []OutputCandidateEvidence {
	evidence := make([]OutputCandidateEvidence, 0, 5)
	add := func(kind, value, detail string) {
		for _, old := range evidence {
			if old.Type == kind && old.Value == value {
				return
			}
		}
		evidence = append(evidence, OutputCandidateEvidence{Type: kind, Value: value, Detail: detail})
	}
	for _, path := range comparableDestinationPaths(query.DestinationPath) {
		if path == candidate.Path {
			add("destination_path", candidate.Path, "The indexed file is at the exact planned destination.")
			break
		}
	}
	if metadata == nil || !metadata.Complete() {
		return evidence
	}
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
			for _, got := range completeFieldValues(metadata, pair.field) {
				if normalizeIdentity(got) == want {
					add(pair.kind, got, "Exact metadata identity match.")
				}
			}
		}
	}
	candidateTitles := completeFieldValues(metadata, audio.FieldTitle)
	candidateAuthors := completeFieldValues(metadata, audio.FieldAuthor)
	candidateNarrators := completeFieldValues(metadata, audio.FieldNarrator)
	for _, title := range query.Titles {
		for _, existingTitle := range candidateTitles {
			if !similarOutputTitle(title, existingTitle) {
				continue
			}
			creditMatched := false
			for _, author := range query.Authors {
				for _, existingAuthor := range candidateAuthors {
					if normalizeDisplay(author) != "" && normalizeDisplay(author) == normalizeDisplay(existingAuthor) {
						add("title_author_suggestion", existingTitle+" — "+existingAuthor, "Title and author are similar; review the edition manually.")
						creditMatched = true
					}
				}
			}
			for _, narrator := range query.Narrators {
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

func outputMetadataEqual(a, b audio.SourceMetadata) bool {
	left, right := a, b
	left.RawTags = []audio.SourceFileTags{}
	right.RawTags = []audio.SourceFileTags{}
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
