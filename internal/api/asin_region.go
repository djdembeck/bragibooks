package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

// asinRegionMaxCooldown caps the registry-controlled Retry-After honored on a
// 429. One adversarial (or buggy) registry must not park the worker for an
// unbounded stretch: a Retry-After above this bound is clamped to it.
const asinRegionMaxCooldown = 10 * time.Minute

// AsinRegionState describes the last (or in-flight) normalization scan.
type AsinRegionState struct {
	Status            string `json:"status"` // "never"|"queued"|"running"|"done"|"interrupted"|"error"
	Detail            string `json:"detail"`
	Generation        int64  `json:"generation"`
	Total             int    `json:"total"`
	Normalized        int    `json:"normalized"`
	Failed            int    `json:"failed"`
	OutstandingFailed int    `json:"outstanding_failed"`
	LastRunAt         string `json:"last_run_at"`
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
	db  *sql.DB
	cfg *config.ConfigManager

	// requestClient is the registry client every probe/search uses. It is
	// built from the live config per scan; tests replace it with a
	// short-timeout client to exercise the timeout path in milliseconds.
	// Nil means "build from the live config" (production).
	requestClient *audnexus.Client

	mu   sync.Mutex
	req  chan struct{} // cap 1: signal the worker
	done chan struct{} // closed when Run returns; Wait() blocks on it

	queued     bool
	running    bool
	generation int64
	nextGen    int64
	revalidate bool // the pending/active generation must re-probe settled rows

	// runningRegistryURL is the exact registry snapshot used by the active
	// generation. A save that changes away from it must queue a forced pass
	// even when the final URL matches an older applied marker.
	runningRegistryURL string

	// appliedRegistryURL is the exact configured registry URL whose complete
	// revalidation most recently succeeded. It is loaded from and committed to
	// asin_region_state so restart recovery can detect pending work.
	appliedRegistryURL string

	last AsinRegionState // in-memory mirror of asin_region_state
}

// NewAsinRegionService builds the service and seeds the in-memory mirror
// from the persisted asin_region_state row. A persisted queued/running state
// is converted to interrupted ("previous run ended abruptly") in the SAME
// constructor write, so a restart never coalesces into a dead generation.
func NewAsinRegionService(db *sql.DB, cfg *config.ConfigManager) *AsinRegionService {
	s := &AsinRegionService{
		db:   db,
		cfg:  cfg,
		req:  make(chan struct{}, 1),
		done: make(chan struct{}),
		last: AsinRegionState{Status: "never"},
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
	var appliedRegistryURL string
	err := s.db.QueryRow(`
		SELECT status, detail, generation, total, normalized, failed, last_run_at,
		       COALESCE(applied_registry_url, '')
		FROM asin_region_state WHERE id = 1
	`).Scan(&st.Status, &st.Detail, &gen, &st.Total, &st.Normalized, &st.Failed, &st.LastRunAt, &appliedRegistryURL)
	if errors.Is(err, sql.ErrNoRows) {
		// No persisted state: keep the constructor's seeded "never" status.
		// Falling through with the zero-value scan target would clobber it
		// with an empty Status (GET /api/asin-region must stay within
		// never/queued/running/done/interrupted/error).
		return
	}
	if err != nil {
		log.Printf("asin-region: load state: %v", err)
		return
	}
	st.Generation = gen
	s.appliedRegistryURL = appliedRegistryURL
	// Resume the generation counter from the persisted state so a restart
	// does not reset generations to 1: a Match-page poller still watching a
	// higher prior generation would otherwise ignore the new status and stay
	// stuck on the old scan state.
	s.generation = gen
	s.nextGen = gen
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
		return s.statusSnapshot()
	}
	s.queueScan(false)
	return s.statusSnapshot()
}

// RequestRevalidate enqueues a forced-revalidation scan: it re-probes even
// settled rows against the current registry. Used by a manual refresh and a
// registry change.
func (s *AsinRegionService) RequestRevalidate() AsinRegionStatus {
	if !s.Enabled() {
		return s.statusSnapshot()
	}
	s.queueScan(true)
	return s.statusSnapshot()
}

// RequestScanForCurrentRegistry enqueues an automatic scan when the current
// registry has already been fully applied, or a forced revalidation when the
// durable applied registry differs. Startup and settings-enable use this so a
// disabled URL change survives process restart.
func (s *AsinRegionService) RequestScanForCurrentRegistry() AsinRegionStatus {
	if !s.Enabled() {
		return s.statusSnapshot()
	}
	registryURL := s.cfg.Config().RegionNormalization.AudnexusBaseURL
	s.mu.Lock()
	revalidate := registryURL != s.appliedRegistryURL || (s.running && registryURL != s.runningRegistryURL)
	s.mu.Unlock()
	if revalidate {
		return s.RequestRevalidate()
	}
	return s.RequestScan()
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

// statusSnapshot returns the in-memory scan state without querying the
// database. Enqueue-only callers use it so producer completion does not wait
// on the optional outstanding-failure count.
func (s *AsinRegionService) statusSnapshot() AsinRegionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return AsinRegionStatus{Enabled: s.Enabled(), State: s.last}
}

// Status returns the in-memory mirror plus the live count of durable failed
// outcomes, so a later automatic pass that reports no new failures cannot
// hide earlier failures that still need a manual revalidation.
func (s *AsinRegionService) Status() AsinRegionStatus {
	st := s.statusSnapshot()
	var outstanding int
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM asin_region WHERE outcome = 'failed'`).Scan(&outstanding); err != nil {
		log.Printf("asin-region: count failed outcomes: %v", err)
	} else {
		st.State.OutstandingFailed = outstanding
	}
	return st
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
			s.runningRegistryURL = ""
			s.markInterruptedLocked("shutdown")
			s.mu.Unlock()
			return
		case <-s.req:
			s.mu.Lock()
			s.queued = false
			gen := s.nextGen
			revalidate := s.revalidate
			s.revalidate = false
			registryURL := s.cfg.Config().RegionNormalization.AudnexusBaseURL
			s.running = true
			s.runningRegistryURL = registryURL
			s.last.Generation = gen
			s.last.Status = "running"
			s.last.Detail = ""
			s.last.Total = 0
			s.last.Normalized = 0
			s.last.Failed = 0
			s.persistLocked()
			s.mu.Unlock()

			s.scan(ctx, gen, revalidate, registryURL)

			s.mu.Lock()
			s.running = false
			s.runningRegistryURL = ""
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
	s.setTerminalWithRegistry(gen, status, detail, total, normalized, failed, nil)
}

// setTerminalWithRegistry atomically records a successful full pass and the
// exact registry snapshot it used. If the write fails, the previous durable
// identity remains, so startup or the next enable retries revalidation.
func (s *AsinRegionService) setTerminalWithRegistry(gen int64, status, detail string, total, normalized, failed int, registryURL *string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.Generation > gen {
		// A queued follow-up owns the visible scan state, but this successful
		// pass still changed the mappings and its registry identity must be
		// durable before the follow-up starts.
		if registryURL != nil {
			s.persistTerminalWithRegistryLocked(*registryURL)
		}
		return
	}
	s.last.Generation = gen
	s.last.Status = status
	s.last.Detail = detail
	s.last.Total = total
	s.last.Normalized = normalized
	s.last.Failed = failed
	s.last.LastRunAt = time.Now().UTC().Format(time.RFC3339)
	if registryURL == nil {
		s.persistLocked()
		return
	}
	s.persistTerminalWithRegistryLocked(*registryURL)
}

// persistTerminalWithRegistryLocked commits the successful terminal state and
// applied registry identity together. Must hold s.mu.
func (s *AsinRegionService) persistTerminalWithRegistryLocked(registryURL string) {
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("asin-region: begin applied-registry commit: %v", err)
		return
	}
	_, err = tx.Exec(`
		INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at, applied_registry_url)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			detail = excluded.detail,
			generation = excluded.generation,
			total = excluded.total,
			normalized = excluded.normalized,
			failed = excluded.failed,
			last_run_at = COALESCE(NULLIF(excluded.last_run_at, ''), asin_region_state.last_run_at),
			applied_registry_url = excluded.applied_registry_url`,
		s.last.Status, s.last.Detail, s.last.Generation, s.last.Total, s.last.Normalized, s.last.Failed, s.last.LastRunAt, registryURL)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("asin-region: persist applied registry: %v", err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("asin-region: commit applied registry: %v", err)
		return
	}
	s.appliedRegistryURL = registryURL
}

// persistLocked writes the mirror to asin_region_state. Must hold s.mu.
func (s *AsinRegionService) persistLocked() {
	_, err := s.db.Exec(`
		INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at, applied_registry_url)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			detail = excluded.detail,
			generation = excluded.generation,
			total = excluded.total,
			normalized = excluded.normalized,
			failed = excluded.failed,
			last_run_at = COALESCE(NULLIF(excluded.last_run_at, ''), asin_region_state.last_run_at)`,
		s.last.Status, s.last.Detail, s.last.Generation, s.last.Total, s.last.Normalized, s.last.Failed, s.last.LastRunAt, s.appliedRegistryURL)
	if err != nil {
		log.Printf("asin-region: persist state: %v", err)
	}
}

// collectASINs reads every distinct ASIN from source_index and
// book_source_metadata payloads. It decodes each payload as
// audio.SourceMetadata, runs deriveSourceASIN, and collects ASINs with
// status present (single value). Ambiguous/missing/unknown carry no ASIN
// and are skipped. A failed table query or a failed row iteration is a real
// error (propagated): the caller must NOT publish a "done" terminal for a
// pass that never saw the library.
func (s *AsinRegionService) collectASINs(ctx context.Context) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	add := func(asin string) {
		if asin != "" && !seen[asin] {
			seen[asin] = true
			out = append(out, asin)
		}
	}

	// source_index payloads.
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM source_index`)
	if err != nil {
		return nil, fmt.Errorf("read source_index: %w", err)
	}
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read source_index rows: %w", err)
	}
	rows.Close()

	// book_source_metadata payloads.
	rows, err = s.db.QueryContext(ctx, `SELECT payload FROM book_source_metadata`)
	if err != nil {
		return nil, fmt.Errorf("read book_source_metadata: %w", err)
	}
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read book_source_metadata rows: %w", err)
	}
	rows.Close()

	return out, nil
}

// scan performs one normalization pass. It probes each distinct unsettled
// ASIN against the registry, records its region and US counterpart, and
// persists progress. revalidate controls whether settled rows are
// re-probed (automatic passes skip them; manual refresh and registry
// changes revalidate). registryURL is the exact identity captured when the
// worker accepted this generation.
func (s *AsinRegionService) scan(ctx context.Context, gen int64, revalidate bool, registryURL string) {
	client := s.requestClient
	if client == nil {
		client = audnexus.NewClient(registryURL)
	}

	asins, err := s.collectASINs(ctx)
	if err != nil {
		// A failed table query is not a clean pass: publish an "error"
		// terminal instead of "done" with zero failures despite never having
		// scanned the library.
		s.setTerminal(gen, "error", "collect ASINs: "+err.Error(), 0, 0, 0)
		return
	}

	// Determine which ASINs need probing.
	var pending []string
	for _, asin := range asins {
		if !asinRegionProbePattern.MatchString(asin) {
			continue // filter non-ASIN tokens
		}
		if !revalidate {
			// Automatic pass: skip rows with a durable outcome (normalized
			// or failed). Only unprocessed ASINs are probed; manual refresh
			// and registry changes retry failed rows via revalidation.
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

	// Shared pacing bucket: EVERY registry request (each region probe, the
	// US-counterpart search, and the release-evidence lookup) is paced, not
	// just one request per ASIN. A non-US ASIN issues several requests, so
	// pacing per ASIN would let a library of non-US ASINs exceed the
	// registry's ~300 req/min budget.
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

	normalized, failed, persistFailures := 0, 0, 0
	for _, asin := range pending {
		if ctx.Err() != nil {
			s.mu.Lock()
			s.markInterruptedLocked("shutdown")
			s.mu.Unlock()
			return
		}
		// Disabling mid-scan must stop the pass immediately: otherwise one
		// 429 or a stalled request keeps probing and writing while the
		// operator has turned the feature off.
		if !s.Enabled() {
			s.setTerminal(gen, "interrupted", "disabled", len(pending), normalized, failed)
			return
		}
		res := s.probeASIN(ctx, client, asin, pace)
		if ctx.Err() != nil {
			s.mu.Lock()
			s.markInterruptedLocked("shutdown")
			s.mu.Unlock()
			return
		}
		if res.normalized {
			normalized++
		} else {
			failed++
		}
		if !res.saved {
			persistFailures++
		}
		s.mu.Lock()
		s.last.Normalized = normalized
		s.last.Failed = failed
		s.persistLocked()
		s.mu.Unlock()
	}

	s.pruneStaleFailedOutcomes(ctx, asins)

	if revalidate && persistFailures == 0 {
		// A completed revalidation commits its registry identity even when
		// some ASINs failed, because those failed outcomes are durable. If a
		// per-ASIN outcome write failed, withhold the marker so a restart
		// revalidates the library instead of skipping an unsettled row.
		s.setTerminalWithRegistry(gen, "done", "", len(pending), normalized, failed, &registryURL)
		return
	}
	s.setTerminal(gen, "done", "", len(pending), normalized, failed)
}

// pruneStaleFailedOutcomes removes failed outcome rows whose ASIN is no longer
// present in the current library snapshot. Revalidation cannot reach those
// ASINs, so keeping them would tell the operator to retry work that cannot run.
func (s *AsinRegionService) pruneStaleFailedOutcomes(ctx context.Context, asins []string) {
	present := make(map[string]struct{}, len(asins))
	for _, asin := range asins {
		present[asin] = struct{}{}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT asin FROM asin_region WHERE outcome = 'failed'`)
	if err != nil {
		log.Printf("asin-region: list failed outcomes: %v", err)
		return
	}
	var stale []string
	for rows.Next() {
		var asin string
		if err := rows.Scan(&asin); err != nil {
			continue
		}
		if _, ok := present[asin]; !ok {
			stale = append(stale, asin)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Printf("asin-region: read failed outcomes: %v", err)
		return
	}
	rows.Close()
	for _, asin := range stale {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM asin_region WHERE asin = ? AND outcome = 'failed'`, asin); err != nil {
			log.Printf("asin-region: prune stale failed outcome %s: %v", asin, err)
		}
	}
}

// counterpartOutcome is the result of US-counterpart discovery. It is a
// tri-state so an inconclusive discovery (a Search failure or an empty Search
// result) is NOT persisted as a settled empty counterpart: the caller
// preserves any existing known-good us_asin and marks the ASIN failed.
type counterpartOutcome int

const (
	// counterpartFound means a single valid, unambiguous US counterpart with
	// release evidence was found; UsAsin names it.
	counterpartFound counterpartOutcome = iota
	// counterpartNone means a definitive "no counterpart": a non-empty
	// Search result that yielded no title-and-author match, or a unique
	// match whose release linkage could not be established. us_asin stays
	// empty.
	counterpartNone
	// counterpartFailed means incomplete evidence (a Search failure or an
	// empty Search result). The caller must NOT write us_asin='' and must
	// preserve any existing known-good us_asin.
	counterpartFailed
)

// counterpartResult carries the outcome and the discovered US ASIN.
type counterpartResult struct {
	outcome counterpartOutcome
	usAsin  string
}

// probeResult carries both the probe classification and whether its durable
// per-ASIN outcome was saved. A failed probe whose outcome write also fails
// must keep the registry marker unchanged so the row is retried on restart.
type probeResult struct {
	normalized bool
	saved      bool
}

// probeASIN probes one ASIN against the registry and stores the result.
// normalized is true when the ASIN settled; saved is true when its durable
// outcome was persisted. pace is called before EVERY registry request so the
// shared budget is honored per request, not per ASIN.
func (s *AsinRegionService) probeASIN(ctx context.Context, client *audnexus.Client, asin string, pace func()) probeResult {
	fail := func() probeResult {
		// A cancelled scan is an interruption, not a failed outcome: leave
		// the row unsettled so the next pass retries it.
		if ctx.Err() != nil {
			return probeResult{}
		}
		if err := s.markASINRegionFailed(ctx, asin); err != nil {
			log.Printf("asin-region: %v", err)
			return probeResult{}
		}
		return probeResult{saved: true}
	}

	// Probe regions in order. First 200 wins; record that region.
	var winningRegion string
	var winningBook *audnexus.Book

	for _, region := range audnexus.Regions {
		if ctx.Err() != nil {
			return probeResult{}
		}
		pace()
		book, err := s.getBookWithRetry(ctx, client, asin, region, pace)
		if err != nil {
			if errors.Is(err, audnexus.ErrRegionUnavailable) || errors.Is(err, audnexus.ErrProductDelisted) {
				// Definitive regional miss.
				continue
			}
			// Non-definitive failure (timeout/malformed/5xx/exhausted-429):
			// the ASIN is failed; do NOT write a negative result. A US probe
			// that fails does NOT settle the ASIN.
			return fail()
		}
		// Availability signal: require the response's region field to be
		// present and equal to the region probed.
		if book.Region == "" || book.Region != region {
			// Inconclusive: 200 with missing/mismatched region. Treat as
			// failed, preserve existing mapping.
			return fail()
		}
		winningRegion = region
		winningBook = book
		break
	}

	if winningRegion == "" {
		// Every region was a definitive miss (REGION_UNAVAILABLE /
		// PRODUCT_DELISTED): store region='', us_asin='' (resolves nowhere).
		if err := s.upsertASINRegion(ctx, asin, "", ""); err != nil {
			log.Printf("asin-region: %v", err)
			return probeResult{}
		}
		return probeResult{normalized: true, saved: true}
	}

	if winningRegion == "us" {
		if err := s.upsertASINRegion(ctx, asin, "us", ""); err != nil {
			log.Printf("asin-region: %v", err)
			return probeResult{}
		}
		return probeResult{normalized: true, saved: true}
	}

	// Non-US winning region: find the US counterpart. A failed (inconclusive)
	// discovery must NOT overwrite an existing known-good us_asin: preserve
	// the previous mapping and mark the ASIN failed for retry.
	res := s.findUSCounterpart(ctx, client, winningBook, pace)
	if res.outcome == counterpartFailed {
		return fail()
	}
	if err := s.upsertASINRegion(ctx, asin, winningRegion, res.usAsin); err != nil {
		log.Printf("asin-region: %v", err)
		return probeResult{}
	}
	return probeResult{normalized: true, saved: true}
}

// getBookWithRetry calls GetBook with up to asinRegionMaxRetries retries on
// a 429, honoring the registry's Retry-After when present. pace is called
// before each attempt.
func (s *AsinRegionService) getBookWithRetry(ctx context.Context, client *audnexus.Client, asin, region string, pace func()) (*audnexus.Book, error) {
	var lastErr error
	for attempt := 0; attempt <= asinRegionMaxRetries; attempt++ {
		pace()
		book, err := client.GetBook(ctx, asin, region)
		if err == nil {
			return book, nil
		}
		// Only 429 (rate limit) is retried; sentinel errors and other
		// errors are returned immediately.
		if rl, ok := err.(*audnexus.RateLimitError); ok {
			lastErr = err
			s.cooldown(ctx, rl.RetryAfter)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

// cooldown opens one shared cancelable cooldown window. When the registry
// supplied a Retry-After, it is honored — clamped to asinRegionMaxCooldown so
// one 429 cannot park the worker for weeks; otherwise the default cooldown
// applies.
func (s *AsinRegionService) cooldown(ctx context.Context, retryAfter time.Duration) {
	d := asinRegionCooldown
	if retryAfter > d {
		d = retryAfter
	}
	if d > asinRegionMaxCooldown {
		d = asinRegionMaxCooldown
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// findUSCounterpart searches the US region for the book's title+author and
// returns the counterpart outcome. A single valid, unambiguous counterpart
// WITH release evidence is counterpartFound; a definitive "no counterpart"
// is counterpartNone; a Search failure or empty Search result is
// counterpartFailed (incomplete evidence).
func (s *AsinRegionService) findUSCounterpart(ctx context.Context, client *audnexus.Client, book *audnexus.Book, pace func()) counterpartResult {
	title := book.Title
	author := ""
	if len(book.Authors) > 0 {
		author = book.Authors[0].Name
	}
	if title == "" {
		return counterpartResult{outcome: counterpartNone}
	}
	// A source with no author credit cannot be matched safely: a title-only
	// comparison would accept ANY US release of the same title (including a
	// different author's). Reject before searching.
	if normalizeASINText(author) == "" {
		return counterpartResult{outcome: counterpartNone}
	}

	pace()
	results, err := s.searchWithRetry(ctx, client, title, "us", pace)
	if err != nil {
		// A Search failure is failed (incomplete evidence): do NOT write
		// us_asin='' and do NOT overwrite an existing known-good us_asin.
		return counterpartResult{outcome: counterpartFailed}
	}
	// An empty Search result is treated as failed (incomplete evidence),
	// NOT as a definitive "no counterpart": a Search cannot distinguish a
	// definitive empty response from an empty array produced when every
	// result fails to parse.
	if len(results) == 0 {
		return counterpartResult{outcome: counterpartFailed}
	}

	// Match by exact normalized title AND author. The source author is
	// non-empty (checked above), and a candidate with an empty author credit
	// must NOT match: an empty-vs-empty comparison would store a title-only
	// mapping.
	normTitle := normalizeASINText(title)
	normAuthor := normalizeASINText(author)
	var matches []audnexus.SearchResult
	for _, r := range results {
		if normalizeASINText(r.Title) != normTitle {
			continue
		}
		rAuthor := ""
		if len(r.Authors) > 0 {
			rAuthor = r.Authors[0].Name
		}
		if normalizeASINText(rAuthor) == "" || normalizeASINText(rAuthor) != normAuthor {
			continue
		}
		matches = append(matches, r)
	}

	// Require a UNIQUE title-and-author match.
	if len(matches) != 1 {
		return counterpartResult{outcome: counterpartNone}
	}
	candidate := matches[0]
	if !audiobookdb.IsValidASIN(candidate.ASIN) {
		return counterpartResult{outcome: counterpartNone}
	}

	// Release evidence: the candidate's US-region book record must resolve in
	// the US region (its region field is present and equal to "us"). This is
	// the independent linkage that distinguishes the same release from a
	// different recording sharing the title and author.
	//
	// A definitive miss (REGION_UNAVAILABLE / PRODUCT_DELISTED) settles as
	// counterpartNone (store us_asin=''). A NON-definitive error (timeout,
	// 5xx, exhausted 429) is counterpartFailed: the caller must preserve any
	// existing known-good us_asin instead of overwriting it with ''.
	usBook, err := s.getBookWithRetry(ctx, client, candidate.ASIN, "us", pace)
	if err != nil {
		if errors.Is(err, audnexus.ErrRegionUnavailable) || errors.Is(err, audnexus.ErrProductDelisted) {
			return counterpartResult{outcome: counterpartNone}
		}
		return counterpartResult{outcome: counterpartFailed}
	}
	if usBook.Region != "us" {
		return counterpartResult{outcome: counterpartNone}
	}
	return counterpartResult{outcome: counterpartFound, usAsin: candidate.ASIN}
}

// searchWithRetry calls Search with retries on a 429, honoring Retry-After.
// pace is called before each attempt.
func (s *AsinRegionService) searchWithRetry(ctx context.Context, client *audnexus.Client, query, region string, pace func()) ([]audnexus.SearchResult, error) {
	var lastErr error
	for attempt := 0; attempt <= asinRegionMaxRetries; attempt++ {
		pace()
		results, err := client.Search(ctx, query, region)
		if err == nil {
			return results, nil
		}
		if rl, ok := err.(*audnexus.RateLimitError); ok {
			lastErr = err
			s.cooldown(ctx, rl.RetryAfter)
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

// upsertASINRegion stores one asin_region mapping with outcome normalized
// and returns the write error. A failed write must NOT count as a normalized
// ASIN: the caller reports the ASIN failed and leaves the row unsettled so a
// later automatic scan retries it.
func (s *AsinRegionService) upsertASINRegion(ctx context.Context, asin, region, usAsin string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO asin_region (asin, region, us_asin, normalized_at, outcome)
		VALUES (?, ?, ?, datetime('now'), 'normalized')
		ON CONFLICT(asin) DO UPDATE SET
			region = excluded.region,
			us_asin = excluded.us_asin,
			normalized_at = excluded.normalized_at,
			outcome = excluded.outcome`,
		asin, region, usAsin)
	if err != nil {
		return fmt.Errorf("upsert %s: %w", asin, err)
	}
	return nil
}

// markASINRegionFailed records a durable failed outcome for one ASIN. An
// existing mapping is preserved (only the outcome changes), so a known-good
// region/us_asin survives an inconclusive revalidation; a new row carries
// empty values so the ASIN is distinguishable from an unprocessed one and
// automatic scans skip it until a manual revalidation retries it. The scan
// context bounds the write so a cancellation cannot persist a failed outcome
// after the scan was interrupted.
func (s *AsinRegionService) markASINRegionFailed(ctx context.Context, asin string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO asin_region (asin, region, us_asin, normalized_at, outcome)
		VALUES (?, '', '', datetime('now'), 'failed')
		ON CONFLICT(asin) DO UPDATE SET outcome = 'failed'`,
		asin)
	if err != nil {
		return fmt.Errorf("mark %s failed: %w", asin, err)
	}
	return nil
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
