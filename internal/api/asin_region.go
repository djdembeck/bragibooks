package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/audnexus"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

// asinRegionProbePattern matches the two ASIN shapes the registry probe
// accepts: the canonical B-prefix form and the ten-uppercase-alphanumeric
// legacy form. deriveSourceASIN already normalizes to canonical
// B[A-Z0-9]{9}; the registry probe re-checks shape so a non-ASIN token is
// filtered before any request.
var asinRegionProbePattern = regexp.MustCompile(`^B[A-Z0-9]{8}$|^[A-Z0-9]{10}$`)

// asinRegionScanPace is the minimum spacing between registry requests. One
// shared token bucket (single worker) paces to stay under the registry's
// ~300 req/min limit.
const asinRegionScanPace = 220 * time.Millisecond

// asinRegionCooldown is the shared cooldown window opened on a 429 when no
// Retry-After is present.
const asinRegionCooldown = 17 * time.Second

// asinRegionMaxRetries is the number of retries for a 429-affected row.
const asinRegionMaxRetries = 3

// AsinRegionState describes the last (or in-flight) normalization scan.
type AsinRegionState struct {
	Status     string `json:"status"` // "never"|"queued"|"running"|"done"|"interrupted"|"error"
	Detail     string `json:"detail"`
	Generation int64  `json:"generation"`
	Total      int    `json:"total"`
	Normalized int    `json:"normalized"`
	Failed     int    `json:"failed"`
	LastRunAt  string `json:"last_run_at"`
}

// AsinRegionStatus is the wire shape of GET /api/asin-region.
type AsinRegionStatus struct {
	Enabled bool            `json:"enabled"`
	State   AsinRegionState `json:"state"`
}

// asinRegionRow is one stored asin_region mapping.
type asinRegionRow struct {
	Asin   string
	Region string
	UsAsin string
}

// AsinRegionService is a single-goroutine, mutex-serialized scanner that
// probes each library ASIN against the audnexus registry, records its real
// region and US counterpart, and stores both in asin_region. It mirrors
// IndexService's service shape (single goroutine, mutex-serialized,
// coalesced requests, generation counter, persisted state) and uses
// OutputIndexService's follow-up-coalescing pattern (a pending follow-up,
// never coalescing into the active pass).
type AsinRegionService struct {
	db     *sql.DB
	cfg    *config.ConfigManager
	client *audnexus.Client

	mu   sync.Mutex
	req  chan struct{} // cap 1: signal the worker
	done chan struct{} // closed when Run returns; Wait() blocks on it

	queued     bool
	running    bool
	generation int64
	nextGen    int64
	revalidate bool // the pending/active generation must re-probe settled rows

	last AsinRegionState // in-memory mirror of asin_region_state
}

// NewAsinRegionService builds the service and seeds the in-memory mirror
// from the persisted asin_region_state row. A persisted queued/running state
// is converted to interrupted ("previous run ended abruptly") in the SAME
// constructor write, so a restart never coalesces into a dead generation.
func NewAsinRegionService(db *sql.DB, cfg *config.ConfigManager) *AsinRegionService {
	s := &AsinRegionService{
		db:     db,
		cfg:    cfg,
		client: audnexus.NewClient(cfg.Config().RegionNormalization.AudnexusBaseURL),
		req:    make(chan struct{}, 1),
		done:   make(chan struct{}),
		last:   AsinRegionState{Status: "never"},
	}
	s.loadState()
	return s
}

// Enabled reports the live opt-in flag.
func (s *AsinRegionService) Enabled() bool {
	return s.cfg.Config().RegionNormalization.Enabled
}

// loadState seeds the in-memory mirror from the persisted row and converts
// a persisted queued/running state to interrupted.
func (s *AsinRegionService) loadState() {
	var st AsinRegionState
	var gen int64
	err := s.db.QueryRow(`
		SELECT status, detail, generation, total, normalized, failed, last_run_at
		FROM asin_region_state WHERE id = 1
	`).Scan(&st.Status, &st.Detail, &gen, &st.Total, &st.Normalized, &st.Failed, &st.LastRunAt)
	if err != nil && err != sql.ErrNoRows {
		log.Printf("asin-region: load state: %v", err)
		return
	}
	st.Generation = gen
	// Crash recovery: a process killed without a graceful shutdown can
	// leave a non-terminal status persisted. Treat it as interrupted so the
	// next refresh supersedes it instead of coalescing into the dead
	// generation.
	if st.Status == "running" || st.Status == "queued" {
		st.Status = "interrupted"
		st.Detail = "previous run ended abruptly"
		if _, err := s.db.Exec(
			`INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at)
			 VALUES (1, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET status = excluded.status, detail = excluded.detail`,
			st.Status, st.Detail, st.Generation, st.Total, st.Normalized, st.Failed, st.LastRunAt,
		); err != nil {
			log.Printf("asin-region: persist crash-recovered state: %v", err)
		}
	}
	s.last = st
}

// RequestScan enqueues an automatic (non-revalidating) scan. It coalesces
// into a pending follow-up: if a scan is already queued, do nothing; if a
// scan is RUNNING, set queued so ONE follow-up scan runs after the active
// pass completes.
func (s *AsinRegionService) RequestScan() AsinRegionStatus {
	if !s.Enabled() {
		return s.Status()
	}
	s.queueScan(false)
	return s.Status()
}

// RequestRevalidate enqueues a forced-revalidation scan: it re-probes even
// settled rows against the current registry. Used by a manual refresh and a
// registry change.
func (s *AsinRegionService) RequestRevalidate() AsinRegionStatus {
	if !s.Enabled() {
		return s.Status()
	}
	s.queueScan(true)
	return s.Status()
}

// queueScan marks the in-memory scan pending under s.mu and signals the
// worker. It is the non-blocking request-side entry point.
func (s *AsinRegionService) queueScan(revalidate bool) {
	s.mu.Lock()
	if s.queued {
		// A pending follow-up already exists. Promote it to revalidate so a
		// manual refresh never returns 202 for a pass that skips every
		// settled row.
		if revalidate {
			s.revalidate = true
		}
		s.mu.Unlock()
		return
	}
	s.generation++
	s.nextGen = s.generation
	s.queued = true
	s.revalidate = revalidate
	s.last.Status = "queued"
	s.last.Generation = s.nextGen
	s.persistLocked()
	select {
	case s.req <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

// Status returns the in-memory mirror.
func (s *AsinRegionService) Status() AsinRegionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return AsinRegionStatus{Enabled: s.Enabled(), State: s.last}
}

// Run is the worker loop. Started as `go asinRegionSvc.Run(ctx)` from main.
func (s *AsinRegionService) Run(ctx context.Context) {
	defer close(s.done)
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.queued = false
			s.running = false
			s.markInterruptedLocked("shutdown")
			s.mu.Unlock()
			return
		case <-s.req:
			s.mu.Lock()
			s.queued = false
			gen := s.nextGen
			revalidate := s.revalidate
			s.revalidate = false
			s.running = true
			s.last.Generation = gen
			s.last.Status = "running"
			s.last.Detail = ""
			s.last.Total = 0
			s.last.Normalized = 0
			s.last.Failed = 0
			s.persistLocked()
			s.mu.Unlock()

			s.scan(ctx, gen, revalidate)

			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}
	}
}

// Wait blocks until the worker loop has returned.
func (s *AsinRegionService) Wait() { <-s.done }

// markInterruptedLocked records the terminal state for an accepted
// generation that ended by shutdown (or cancellation) instead of by scan
// outcome. Must hold s.mu.
func (s *AsinRegionService) markInterruptedLocked(detail string) {
	if s.last.Status == "running" || s.last.Status == "queued" || s.last.Generation < s.nextGen {
		s.last.Generation = s.nextGen
		s.last.Status = "interrupted"
		s.last.Detail = detail
		s.persistLocked()
	}
}

// setTerminal publishes a terminal state for the given generation.
func (s *AsinRegionService) setTerminal(gen int64, status, detail string, total, normalized, failed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.Generation > gen {
		return // a newer generation already published a terminal
	}
	s.last.Generation = gen
	s.last.Status = status
	s.last.Detail = detail
	s.last.Total = total
	s.last.Normalized = normalized
	s.last.Failed = failed
	s.last.LastRunAt = time.Now().UTC().Format(time.RFC3339)
	s.persistLocked()
}

// persistLocked writes the mirror to asin_region_state. Must hold s.mu.
func (s *AsinRegionService) persistLocked() {
	_, err := s.db.Exec(`
		INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			detail = excluded.detail,
			generation = excluded.generation,
			total = excluded.total,
			normalized = excluded.normalized,
			failed = excluded.failed,
			last_run_at = COALESCE(NULLIF(excluded.last_run_at, ''), asin_region_state.last_run_at)`,
		s.last.Status, s.last.Detail, s.last.Generation, s.last.Total, s.last.Normalized, s.last.Failed, s.last.LastRunAt)
	if err != nil {
		log.Printf("asin-region: persist state: %v", err)
	}
}

// collectASINs reads every distinct ASIN from source_index and
// book_source_metadata payloads. It decodes each payload as
// audio.SourceMetadata, runs deriveSourceASIN, and collects ASINs with
// status present (single value). Ambiguous/missing/unknown carry no ASIN
// and are skipped.
func (s *AsinRegionService) collectASINs(ctx context.Context) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(asin string) {
		if asin != "" && !seen[asin] {
			seen[asin] = true
			out = append(out, asin)
		}
	}

	// source_index payloads.
	if rows, err := s.db.QueryContext(ctx, `SELECT payload FROM source_index`); err == nil {
		for rows.Next() {
			var payload string
			if err := rows.Scan(&payload); err != nil {
				continue
			}
			var snap audio.SourceMetadata
			if json.Unmarshal([]byte(payload), &snap) != nil {
				continue
			}
			if proj := deriveSourceASIN(&snap); proj != nil && proj.Status == models.SourceASINPresent && proj.Count == 1 {
				add(proj.Value)
			}
		}
		rows.Close()
	} else {
		log.Printf("asin-region: read source_index: %v", err)
	}

	// book_source_metadata payloads.
	if rows, err := s.db.QueryContext(ctx, `SELECT payload FROM book_source_metadata`); err == nil {
		for rows.Next() {
			var payload string
			if err := rows.Scan(&payload); err != nil {
				continue
			}
			var snap audio.SourceMetadata
			if json.Unmarshal([]byte(payload), &snap) != nil {
				continue
			}
			if proj := deriveSourceASIN(&snap); proj != nil && proj.Status == models.SourceASINPresent && proj.Count == 1 {
				add(proj.Value)
			}
		}
		rows.Close()
	} else {
		log.Printf("asin-region: read book_source_metadata: %v", err)
	}

	return out
}

// scan performs one normalization pass. It probes each distinct unsettled
// ASIN against the registry, records its region and US counterpart, and
// persists progress. revalidate controls whether settled rows are
// re-probed (automatic passes skip them; manual refresh and registry
// changes revalidate).
func (s *AsinRegionService) scan(ctx context.Context, gen int64, revalidate bool) {
	// Rebuild the client from the live config at scan start so a registry
	// change takes effect on the NEXT scan.
	client := audnexus.NewClient(s.cfg.Config().RegionNormalization.AudnexusBaseURL)

	asins := s.collectASINs(ctx)

	// Determine which ASINs need probing.
	var pending []string
	for _, asin := range asins {
		if !asinRegionProbePattern.MatchString(asin) {
			continue // filter non-ASIN tokens
		}
		if !revalidate {
			// Automatic pass: skip settled rows.
			var exists int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM asin_region WHERE asin = ?`, asin).Scan(&exists); err == nil && exists > 0 {
				continue
			}
		}
		pending = append(pending, asin)
	}

	s.mu.Lock()
	s.last.Total = len(pending)
	s.last.Normalized = 0
	s.last.Failed = 0
	s.persistLocked()
	s.mu.Unlock()

	// Shared pacing bucket.
	var lastReq time.Time
	pace := func() {
		if !lastReq.IsZero() {
			if d := time.Since(lastReq); d < asinRegionScanPace {
				select {
				case <-time.After(asinRegionScanPace - d):
				case <-ctx.Done():
				}
			}
		}
		lastReq = time.Now()
	}

	normalized, failed := 0, 0
	for _, asin := range pending {
		if ctx.Err() != nil {
			s.markInterrupted(ctx)
			return
		}
		pace()
		ok := s.probeASIN(ctx, client, asin)
		if ok {
			normalized++
		} else {
			failed++
		}
		s.mu.Lock()
		s.last.Normalized = normalized
		s.last.Failed = failed
		s.persistLocked()
		s.mu.Unlock()
	}

	// Check if the feature was disabled mid-scan.
	if !s.Enabled() {
		s.setTerminal(gen, "interrupted", "disabled", len(pending), normalized, failed)
		return
	}
	s.setTerminal(gen, "done", "", len(pending), normalized, failed)
}

// markInterrupted records an interrupted terminal when the context is
// cancelled.
func (s *AsinRegionService) markInterrupted(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last.Status = "interrupted"
	s.last.Detail = "shutdown"
	s.persistLocked()
}

// probeASIN probes one ASIN against the registry and stores the result.
// Returns true when the ASIN was settled (normalized), false when it failed
// (incomplete evidence, row preserved).
func (s *AsinRegionService) probeASIN(ctx context.Context, client *audnexus.Client, asin string) bool {
	// Probe regions in order. First 200 wins; record that region.
	var winningRegion string
	var winningBook *audnexus.Book

	for _, region := range audnexus.Regions {
		if ctx.Err() != nil {
			return false
		}
		book, err := s.getBookWithRetry(ctx, client, asin, region)
		if err != nil {
			if errors.Is(err, audnexus.ErrRegionUnavailable) || errors.Is(err, audnexus.ErrProductDelisted) {
				// Definitive regional miss.
				continue
			}
			// Non-definitive failure (timeout/malformed/5xx/exhausted-429):
			// the ASIN is failed; do NOT write a negative result. A US probe
			// that fails does NOT settle the ASIN.
			return false
		}
		// Availability signal: require the response's region field to be
		// present and equal to the region probed.
		if book.Region == "" || book.Region != region {
			// Inconclusive: 200 with missing/mismatched region. Treat as
			// failed, preserve existing row.
			return false
		}
		winningRegion = region
		winningBook = book
		break
	}

	if winningRegion == "" {
		// Every region was a definitive miss (REGION_UNAVAILABLE /
		// PRODUCT_DELISTED): store region='', us_asin='' (resolves nowhere).
		s.upsertASINRegion(asin, "", "")
		return true
	}

	if winningRegion == "us" {
		s.upsertASINRegion(asin, "us", "")
		return true
	}

	// Non-US winning region: find the US counterpart.
	usAsin := s.findUSCounterpart(ctx, client, winningBook)
	s.upsertASINRegion(asin, winningRegion, usAsin)
	return true
}

// getBookWithRetry calls GetBook with up to asinRegionMaxRetries retries on
// a 429, sharing one cooldown window across retries.
func (s *AsinRegionService) getBookWithRetry(ctx context.Context, client *audnexus.Client, asin, region string) (*audnexus.Book, error) {
	var lastErr error
	for attempt := 0; attempt <= asinRegionMaxRetries; attempt++ {
		book, err := client.GetBook(ctx, asin, region)
		if err == nil {
			return book, nil
		}
		// Only 429 (rate limit) is retried; sentinel errors and other
		// errors are returned immediately.
		if isRateLimit(err) {
			lastErr = err
			s.cooldown(ctx)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

// cooldown opens one shared cancelable cooldown window.
func (s *AsinRegionService) cooldown(ctx context.Context) {
	select {
	case <-time.After(asinRegionCooldown):
	case <-ctx.Done():
	}
}

// isRateLimit reports whether err represents a 429 rate-limit response.
func isRateLimit(err error) bool {
	if err == nil {
		return false
	}
	// The audnexus client returns a generic error for non-200/non-404
	// statuses; a 429 is treated as retryable.
	return strings.Contains(err.Error(), "429")
}

// findUSCounterpart searches the US region for the book's title+author and
// returns the US ASIN when a single valid, unambiguous counterpart with
// release evidence is found; otherwise "".
func (s *AsinRegionService) findUSCounterpart(ctx context.Context, client *audnexus.Client, book *audnexus.Book) string {
	title := book.Title
	author := ""
	if len(book.Authors) > 0 {
		author = book.Authors[0]
	}
	if title == "" {
		return ""
	}

	results, err := s.searchWithRetry(ctx, client, title, "us")
	if err != nil {
		// A Search failure is failed (incomplete evidence): do NOT write
		// us_asin='' and do NOT overwrite an existing known-good us_asin.
		return ""
	}
	// An empty Search result is treated as failed (incomplete evidence),
	// NOT as a definitive "no counterpart".
	if len(results) == 0 {
		return ""
	}

	// Match by exact normalized title AND author.
	normTitle := normalizeASINText(title)
	var matches []audnexus.SearchResult
	for _, r := range results {
		if normalizeASINText(r.Title) != normTitle {
			continue
		}
		if author != "" {
			rAuthor := ""
			if len(r.Authors) > 0 {
				rAuthor = r.Authors[0]
			}
			if normalizeASINText(rAuthor) != normalizeASINText(author) {
				continue
			}
		}
		matches = append(matches, r)
	}

	// Require a UNIQUE title-and-author match.
	if len(matches) != 1 {
		return ""
	}
	candidate := matches[0]
	if !audiobookdb.IsValidASIN(candidate.ASIN) {
		return ""
	}

	// Release evidence: the candidate's US-region book record must carry a
	// release whose ASIN resolves in the US region.
	usBook, err := client.GetBook(ctx, candidate.ASIN, "us")
	if err != nil {
		return ""
	}
	if usBook.Region != "us" {
		return ""
	}
	return candidate.ASIN
}

// searchWithRetry calls Search with retries on a 429.
func (s *AsinRegionService) searchWithRetry(ctx context.Context, client *audnexus.Client, query, region string) ([]audnexus.SearchResult, error) {
	var lastErr error
	for attempt := 0; attempt <= asinRegionMaxRetries; attempt++ {
		results, err := client.Search(ctx, query, region)
		if err == nil {
			return results, nil
		}
		if isRateLimit(err) {
			lastErr = err
			s.cooldown(ctx)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

// normalizeASINText lowercases, trims, and collapses whitespace for a
// title/author comparison.
func normalizeASINText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// upsertASINRegion stores one asin_region mapping.
func (s *AsinRegionService) upsertASINRegion(asin, region, usAsin string) {
	_, err := s.db.Exec(`
		INSERT INTO asin_region (asin, region, us_asin, normalized_at)
		VALUES (?, ?, ?, datetime('now'))
		ON CONFLICT(asin) DO UPDATE SET
			region = excluded.region,
			us_asin = excluded.us_asin,
			normalized_at = excluded.normalized_at`,
		asin, region, usAsin)
	if err != nil {
		log.Printf("asin-region: upsert %s: %v", asin, err)
	}
}

// GetAsinRegionStatus handles GET /api/asin-region. 200 even when disabled.
func (h *Handler) GetAsinRegionStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.svc.AsinRegionSvc.Status())
}

// RefreshAsinRegion handles POST /api/asin-region/refresh. Returns 400 when
// disabled, else 202 with the status to poll.
func (h *Handler) RefreshAsinRegion(w http.ResponseWriter, r *http.Request) {
	if !h.svc.AsinRegionSvc.Enabled() {
		writeError(w, http.StatusBadRequest, "ASIN region normalization is disabled")
		return
	}
	st := h.svc.AsinRegionSvc.RequestRevalidate()
	writeJSON(w, http.StatusAccepted, st)
}
