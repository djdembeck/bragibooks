package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

// Bounds of the input-directory index scan. Depth and entry caps guard a
// hostile or accidental tree; hitting either truncates the walk (and the
// scan reports it) instead of running unbounded. The depth cap also stops
// descending into over-depth directories (filepath.SkipDir), so their
// contents are never visited.
const (
	indexMaxDepth   = 30
	indexMaxEntries = 20000
	// indexWriteBatch bounds every bulk write: a 20 000-row single
	// transaction would pin the SQLite writer past the 5 s busy timeout
	// while concurrent Settings/intake writes wait.
	indexWriteBatch = 500
	// indexScanBudget bounds the per-scan wall time spent in ffprobe
	// extraction; paths not extracted before the budget is used are
	// stored degraded and re-attempted on the next refresh.
	indexScanBudget = 30 * time.Minute
)

// IndexState describes the last completed (or in-flight) index scan.
type IndexState struct {
	Root       string `json:"root"`
	Entries    int    `json:"entries"`
	LastRunAt  string `json:"last_run_at"` // "" if never
	Status     string `json:"status"`      // "never"|"queued"|"running"|"done"|"truncated"|"interrupted"|"error"
	Detail     string `json:"detail"`
	Generation int64  `json:"generation"` // incremented per accepted scan; poll until terminal for this generation
	// Transient in-memory progress for a running scan. NOT persisted: progress
	// only means something while this process's scan is in flight, and a
	// restart interrupts the scan, so a freshly-seeded zero is honest.
	// Total = paths needing (re-)extraction this scan; Extracted = how many
	// of those are done; Added = how many of those paths have no stored row
	// from a prior scan (genuinely new — a no-op refresh reads 0, which is
	// what keeps the progress banner quiet). Added 0 until the fast walk
	// classifies; both read 0 when idle.
	Extracted int `json:"extracted,omitempty"`
	Total     int `json:"total,omitempty"`
	Added     int `json:"added,omitempty"`
}

// IndexStatus is the wire shape of GET /api/index.
type IndexStatus struct {
	Enabled bool       `json:"enabled"`
	State   IndexState `json:"state"`
}

// IndexEvidence is the per-path projection served by
// GET /api/directories?...&index=1. It is derived on read from the stored
// audio.SourceMetadata; it is NOT what is persisted (the stored blob is the
// full snapshot, so intake can reuse it and a future predicted-match block
// has a home in the same contract).
type IndexEvidence struct {
	ASIN   *models.SourceASIN   `json:"asin,omitempty"`   // deriveSourceASIN(snap); nil ONLY for a nil/undecodable snapshot
	Title  string               `json:"title,omitempty"`  // deriveTitle(path)
	Format *models.SourceFormat `json:"format,omitempty"` // narrow read-only codec projection
}

// IndexService is a single-goroutine, mutex-serialized scanner of the
// input directory. It maintains the source_index table (one row per path,
// pre-extracted audio.SourceMetadata payload) and the index_state row.
// Pending refresh requests coalesce into one scan via the cap-1 req
// channel; the generation counter lets a caller poll for ITS scan's
// terminal state without misreading a prior scan's.
type IndexService struct {
	db      *sql.DB
	cfg     *config.ConfigManager
	ffprobe string
	mu      sync.Mutex
	req     chan struct{} // cap 1: coalesce pending refresh requests
	// nextGen is the generation the worker must run on its next req
	// receive. It decouples "the generation a scan publishes" from
	// last.Generation, which a mid-scan root change may have already
	// bumped for the queued rescan — the running scan must still
	// terminate under ITS OWN generation.
	nextGen    int64
	activeRoot string        // root the accepted (active or queued) scan will target
	done       chan struct{} // closed when Run returns; Wait() blocks on it
	last       IndexState    // in-memory mirror of index_state for fast reads
	// Roots the in-flight scan's destructive batches may have left
	// partially written — or whose walk was incomplete (truncated): the
	// current root, plus the OLD root on a root-switch (deletePrefix
	// empties the old root's rows while last.Root is still the old one).
	// The listing guard serves the filesystem for ANY of them; only a
	// clean "done" terminal on a root releases just that root (a
	// truncated terminal keeps the mark: the index cannot prove a
	// complete listing for a directory the walk did not finish).
	writeFailedRoots []string
	// durableWriteFailedRoots is the subset of writeFailedRoots that a
	// PERSISTED guard write actually covers: the in-memory mark alone is
	// not durable (a crash before the guard write would lose it), so the
	// arm's write-skip decision must key on this set, not on
	// writeFailedRoots. Seeded from the persisted column at boot, and
	// grown by every successful guard persist.
	durableWriteFailedRoots []string

	// OnScanCommitted is an optional callback fired after a scan commits
	// new/changed rows (upsertAll succeeded). It is the index-commit trigger
	// for the ASIN region normalization service: a committed ASIN must be
	// picked up even when the snapshot-publication path did not run (source
	// indexing on, intake off). Set by main after both services are
	// constructed. Non-blocking: the callback must not block the scan.
	OnScanCommitted func()
}

// NewIndexService builds the service and seeds the in-memory state mirror
// from the persisted index_state row (a crashed prior run leaves its last
// terminal — or "running"/"queued" — state there; a new boot supersedes it
// on the next scan, and a terminal mirror is what Status() reports).
func NewIndexService(db *sql.DB, cfg *config.ConfigManager, ffprobe string) *IndexService {
	s := &IndexService{
		db:      db,
		cfg:     cfg,
		ffprobe: ffprobe,
		req:     make(chan struct{}, 1),
		done:    make(chan struct{}),
		last:    IndexState{Status: "never"},
	}
	if err := s.loadState(); err != nil {
		log.Printf("index: load state: %v", err)
	}
	return s
}

// Enabled reports the live opt-in flag (same value GET /api/settings
// reports; no separate DB read).
func (s *IndexService) Enabled() bool {
	return s.cfg.Config().Directories.IndexingEnabled
}

// CurrentRoot is the canonical (symlink-resolved) form of the configured
// input dir — the same form scan() stores as IndexState.Root. "" when the
// configured dir is missing/invalid. Readers that compare stored-root vs
// configured-root MUST use this, not canonicalRoot of the raw setting.
func (s *IndexService) CurrentRoot() string {
	return s.resolveScanRoot()
}

// RequestScan enqueues a scan (coalesced with any queued one) and returns
// the status to poll. The returned State.Generation is stable for the
// accepted scan: callers that coalesce into the same scan (a repeated
// refresh, or a refresh landing while a rescan is already queued) see the
// same generation, so all can poll to its terminal state. A root change
// mid-scan queues exactly one rescan generation; repeated requests in that
// window coalesce into it instead of bumping the generation out from
// under its first caller.
func (s *IndexService) RequestScan() IndexStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Resolved form: the coalescing comparison below must match the root
	// the scan worker actually targets (resolveScanRoot), so a symlink
	// retarget queues a rescan instead of coalescing into the stale root.
	root := resolvedRoot(s.cfg.Config().Directories.InputDir)
	switch {
	case s.last.Status != "running" && s.last.Status != "queued":
		// Idle: accept a fresh scan.
		s.last.Generation++
		s.nextGen = s.last.Generation
		s.last.Status = "queued"
		s.activeRoot = root
		s.persistLocked()
		s.sendLocked()
	case s.last.Status == "queued":
		// A rescan (or first scan) is already queued: coalesce into that
		// stable generation — never increment while a caller polls for it.
	case s.activeRoot == root:
		// Running on the same root: coalesce into the in-flight scan.
	default:
		// Running on a different root: the input root changed mid-scan.
		// Queue ONE rescan for the new root; nextGen stays stable under
		// repeated requests (the "queued" case above), so the rescan's
		// generation cannot move under its first caller. The in-flight
		// scan keeps its own generation via its captured nextGen.
		s.last.Generation++
		s.nextGen = s.last.Generation
		s.last.Status = "queued"
		s.activeRoot = root
		s.persistLocked()
		s.sendLocked()
	}
	return s.statusLocked()
}

// sendLocked does the non-blocking cap-1 enqueue.
func (s *IndexService) sendLocked() {
	select {
	case s.req <- struct{}{}:
	default:
	}
}

// writeFailedRootAdd marks root as partially written (idempotent). Must
// NOT hold s.mu.
func (s *IndexService) writeFailedRootAdd(root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.writeFailedRoots {
		if r == root {
			return
		}
	}
	s.writeFailedRoots = append(s.writeFailedRoots, root)
}

// writeFailedRootClear releases the partial-write mark for root (a clean
// terminal on it). Must NOT hold s.mu.
func (s *IndexService) writeFailedRootClear(root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.writeFailedRoots[:0]
	for _, r := range s.writeFailedRoots {
		if r != root {
			out = append(out, r)
		}
	}
	s.writeFailedRoots = out
}

// writeFailedRootContains reports whether root's table state is marked
// partially written: the indexed-listing guard serves the filesystem for
// it until a clean scan completes on it.
func (s *IndexService) writeFailedRootContains(root string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.writeFailedRoots {
		if r == root {
			return true
		}
	}
	return false
}

// Status returns the in-memory mirror, authoritative while the process is
// up.
func (s *IndexService) Status() IndexStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *IndexService) statusLocked() IndexStatus {
	return IndexStatus{Enabled: s.Enabled(), State: s.last}
}

// Run is the worker loop: one bounded scan per accepted request. Started
// as `go indexSvc.Run(ctx)` from main with the signal-derived ctx; a ctx
// cancel stops the in-flight scan (recorded "interrupted") and returns. On
// that shutdown path, a rescan token that is still queued (a newer accepted
// generation whose scan never started) is also marked interrupted, so every
// accepted generation reaches a terminal before exit.
func (s *IndexService) Run(ctx context.Context) {
	defer close(s.done)
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			gen := s.last.Generation
			// A queued rescan token (a mid-scan root change bumped a newer
			// accepted generation) dies here too. The running scan's
			// terminal may have already regressed the mirror to its OWN
			// generation, leaving the rescan's generation terminal-less —
			// so interrupt the HIGHEST accepted generation, whichever
			// generation the mirror currently sits on. Non-blocking drain:
			// the usual shutdown has no token queued, and this must not
			// block the worker (let alone hold the mutex while waiting).
			select {
			case <-s.req:
				if s.nextGen > gen {
					gen = s.nextGen
				}
			default:
			}
			s.mu.Unlock()
			s.markInterrupted(gen)
			return
		case <-s.req:
			s.scan(ctx)
		}
	}
}

// Wait blocks until the worker loop has returned; main calls it after
// srv.Shutdown and before the DB close so the close never lands under a
// live index writer.
func (s *IndexService) Wait() {
	<-s.done
}

// markInterrupted records the terminal state for an accepted generation
// (running or queued) that ended by shutdown (or cancellation mid-walk)
// instead of by scan outcome. A queued-but-unconsumed request dying on
// ctx.Done() and a scan cancelled mid-walk both end here, so no generation
// is left without a terminal.
//
// It also advances a mirror that sits on an OLDER generation's terminal:
// the running scan's done/truncated terminal can regress the mirror to
// its own generation while a newer rescan generation is still queued, and
// the shutdown path interrupts the rescan's generation. A terminal is
// superseded by a later generation's terminal the same way a rescan
// supersedes a scan (the old poller already sees the later terminal), so
// overwriting it keeps every accepted generation terminal without
// touching an equal-or-newer published terminal.
func (s *IndexService) markInterrupted(gen int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.Status == "running" || s.last.Status == "queued" || s.last.Generation < gen {
		s.last.Generation = gen
		s.last.Status = "interrupted"
		s.last.Detail = "shutdown"
		s.last.Extracted = 0
		s.last.Total = 0
		s.last.Added = 0
		s.activeRoot = ""
		s.persistLocked()
	}
}

// indexRow is one walked path plus its change-detection signals.
type indexRow struct {
	Path    string
	Name    string
	Type    string
	Size    int64
	ModTime string
	Payload string // set by extract; empty for unchanged rows (keep stored)
}

// scan performs one full-or-incremental walk of the input root and
// upserts/prunes the index. All status transitions are persisted. Each
// accepted generation paired with a req-channel token runs exactly one
// such scan: RequestScan sets nextGen and sends a token together, and
// coalesced requests set neither, so this scan captures ITS OWN
// generation at start and publishes its terminal under it — even if a
// mid-scan root change has already bumped last.Generation for the queued
// rescan.
func (s *IndexService) scan(ctx context.Context) {
	s.mu.Lock()
	// Capture the generation this token accepted. nextGen is the accepted
	// scan's; a queued rescan (last.Generation > nextGen) runs on its own
	// token after this one.
	gen := s.nextGen
	// Publish "running" at the captured generation WITHOUT touching
	// root/entries: a failed scan must not publish its attempted root as
	// authoritative (the listing guard would then serve stale/empty rows
	// for it). Only a terminal done/truncated scan publishes the root.
	// Progress counters restart: each scan reports its own extraction.
	s.last.Generation = gen
	s.last.Status = "running"
	s.last.Detail = ""
	s.last.Extracted = 0
	s.last.Total = 0
	// Resolve the scan root ONCE, inside this same lock, and use that
	// single value for both the coalescing decision (activeRoot) and the
	// walk: a symlink retarget between two separate resolutions would let
	// the scan advertise one root while walking another, and a refresh for
	// the advertised root would coalesce into a scan that never visits it.
	// (Resolving under the lock is safe: resolveScanRoot reads the config,
	// not any state this lock guards for writers.)
	root := s.resolveScanRoot()
	// Re-establish the accepted root for the coalescing branch: the PRIOR
	// scan's setTerminal cleared activeRoot (its worker was done), and a
	// root change that queued THIS rescan then found an empty activeRoot —
	// a same-root refresh landing while the rescan runs would miss the
	// "running on the same root" coalesce and queue a full extra
	// generation. Setting it here, under the same lock as the running
	// status, closes that gap for the whole walk. It stores the RESOLVED
	// form (the root the scan worker targets), matching RequestScan's
	// resolvedRoot comparison: a symlinked dir compares by its resolved
	// target, so a retarget during the walk queues a rescan.
	if root != "" {
		s.activeRoot = root
	}
	s.persistLocked()
	s.mu.Unlock()

	if root == "" {
		s.mu.Lock()
		missing := s.last.Root
		s.mu.Unlock()
		s.setTerminal(gen, "error", "input directory not found", 0, missing, false)
		return
	}

	rows, truncated, ioFailed, detail, cancelled := s.walk(ctx, root)
	if cancelled {
		s.markInterrupted(gen)
		return
	}

	walked := make(map[string]bool, len(rows))
	for _, r := range rows {
		walked[r.Path] = true
	}

	// Classify walked rows: unchanged (size+modtime match AND stored
	// snapshot complete) vs needs-extraction (new, changed, or
	// stored-incomplete — degraded rows re-attempt on every refresh).
	// Added counts the extract set's genuinely new paths (no stored row
	// before this walk), so a refresh that finds nothing new reads 0.
	// A query failure here means the stored table is unreadable: the
	// table is left exactly as-is (no re-extraction, no pruning) and the
	// scan goes terminal — re-probing the whole tree would overwrite
	// complete rows with degraded metadata on budget exhaustion.
	unchanged, extract, added, cerr := s.classify(rows, root)
	if cerr != nil {
		s.setTerminal(gen, "error", fmt.Sprintf("classify: %v", cerr), 0, s.last.Root, false)
		return
	}

	// Extraction is the slow phase (one ffprobe per path, up to a 30-minute
	// budget); the walk that just finished is fast. Publish the totals so the
	// UI can show "X of N" once extraction starts, then tick Extracted as
	// paths complete. All are transient in-memory progress (see IndexState).
	s.mu.Lock()
	s.last.Total = len(extract)
	s.last.Added = added
	s.mu.Unlock()

	// Extract the changed/new/incomplete set, bounded by the scan budget.
	// ffprobe runs at most ONCE per audio file: a file that is a direct
	// child of a directory extracted in this pass is NOT probed on its own —
	// the folder pass already read its tags, so the file's snapshot is
	// derived from the parent's (audio.FileSnapshotFromFolder).
	//
	// Safe because classify marks a parent dirty when any child is
	// new/changed/vanished, so a file needing extraction always has its
	// parent extracted in the same pass; extract is in path order (a
	// directory sorts before its children), so the parent is processed
	// first. A file at the input root (no indexed parent row) or under an
	// incomplete parent (truncated pass) probes on its own.
	//
	// Non-audio files keep the pre-built complete (empty) snapshot classify
	// set — there is nothing for ffprobe to probe, and the empty complete
	// row is what makes them classify stable on every later refresh.
	//
	// classify's second pass appends child-dirtied directories to the END
	// of the extract set, after the child files that dirtied them, so the
	// set is NOT in path order as returned. The derive-once rule above
	// needs the path order (a directory before its children): without the
	// sort, an in-place-rewritten file probes standalone and its parent
	// dir probes again — two ffprobe passes for one file every
	// incremental refresh.
	sort.Slice(extract, func(i, j int) bool { return extract[i].Path < extract[j].Path })
	snapshotByParent := make(map[string]*audio.SourceMetadata, len(extract))
	budgetStart := time.Now()
	degraded := 0
	for i := range extract {
		if ctx.Err() != nil {
			// Cancellation mid-extraction: stop; the remaining paths stay
			// stored-incomplete and the next refresh retries them.
			s.markInterrupted(gen)
			return
		}
		if time.Since(budgetStart) > indexScanBudget {
			log.Printf("index: scan of %s finished, %d paths not extracted (budget)", root, len(extract)-i)
			break
		}
		r := &extract[i]
		switch {
		case r.Type == "file" && !audio.IsAudioFile(r.Name):
			// Keep the pre-set empty snapshot; never run ffprobe on it.
		case r.Type == "file":
			if parent, ok := snapshotByParent[filepath.Dir(r.Path)]; ok {
				derived := audio.FileSnapshotFromFolder(parent, r.Path)
				if !derived.Degraded {
					r.Payload = mustJSON(derived)
					break
				}
				// The parent folder's discovery includes only regular
				// files: an audio SYMLINK under the indexed dir is walked
				// as an audio file but has no entry in the folder
				// snapshot, so the derivation above degrades it. Probe
				// the link itself (ffprobe follows it) instead of
				// storing the degraded marker — without this the row
				// re-extracts and re-degrades on every refresh, and the
				// folder snapshot stays permanently incomplete for it.
				r.Payload = mustJSON(s.extractOne(ctx, *r))
			} else {
				r.Payload = mustJSON(s.extractOne(ctx, *r))
			}
		default:
			snap := s.extractOne(ctx, *r)
			r.Payload = mustJSON(snap)
			if snap.Complete() {
				snapshotByParent[r.Path] = snap
			}
		}
		s.mu.Lock()
		s.last.Extracted = i + 1
		s.mu.Unlock()
	}
	for i, r := range extract {
		if r.Payload == "" && (r.Type == "dir" || audio.IsAudioFile(r.Name)) {
			// Not extracted (budget exhausted): the degraded snapshot is
			// the honest representation of "extraction not run". Non-audio
			// files never probe, so an empty Payload on one is a
			// programming fault, not a budget outcome — never label it as
			// such (the row would degrade on every refresh).
			extract[i].Payload = mustJSON(audio.DegradedSourceMetadata("index scan budget exhausted; extraction not run"))
			degraded++
		}
	}

	// The partial-write guard is armed AFTER extraction (the slow phase
	// mutates no rows — arming earlier would serve the filesystem for
	// the whole walk and extraction on a same-root refresh) and
	// BEFORE the first destructive batch below: a crash (or process
	// kill) after an early batch must leave the guard set so a
	// restarted process serves the filesystem, not a table with
	// old-root rows deleted or new rows half-written. On a root switch
	// the guard covers BOTH roots — deletePrefix empties the old
	// root's rows while last.Root is still the old one, so a guard on
	// the new root alone would serve the depleted old root's rows if
	// the config pointed back before the rescan landed.
	oldRoot, changed := s.storeRoot()
	if changed {
		if !s.armWriteFailedRoots(gen, root, oldRoot) {
			return
		}
	} else {
		if !s.armWriteFailedRoots(gen, root) {
			return
		}
	}
	// Root change: clear old-root rows before treating everything as new.
	// Separator-aware prefix + bounded batches (one giant DELETE would pin
	// the writer past the busy timeout). A failure here is terminal —
	// the mixed old/new rows would be served as the index. Rows under the
	// NEW root survive: on a parent→child switch the child's existing
	// rows are the new root's unchanged rows, and deleting them here
	// would leave the overlap unserved (upsertAll only bumps seen_at for
	// unchanged rows; it cannot restore a deleted one).
	if changed && oldRoot != root {
		if err := s.deletePrefix(oldRoot, root); err != nil {
			s.setTerminal(gen, "error", fmt.Sprintf("clear old root %s: %v", oldRoot, err), 0, s.last.Root, false)
			return
		}
	}

	// Prune only a complete walk: an incomplete walked-set would delete
	// previously indexed paths beyond the cutoff. Failure is terminal:
	// vanished rows would be served as if still present.
	if !truncated {
		if err := s.pruneVanished(walked); err != nil {
			s.setTerminal(gen, "error", fmt.Sprintf("prune: %v", err), 0, s.last.Root, false)
			return
		}
	}

	// upsertAll commits in bounded batches, so a crash (or a process
	// kill) after an early batch leaves the table half-written, and the
	// persisted guard — not the in-memory one — is what makes a
	// restarted process keep serving the filesystem (not the
	// half-written table) until the next clean scan. Only a clean
	// "done" terminal on a root releases just that root (below, in
	// setTerminal); a truncated (incomplete walk) or error terminal
	// keeps the mark.
	if err := s.upsertAll(append(unchanged, extract...)); err != nil {
		s.setTerminal(gen, "error", fmt.Sprintf("persist index: %v", err), 0, s.last.Root, false)
		return
	}

	// Index-commit trigger: a scan that committed new/changed rows may have
	// introduced a source ASIN the normalization service has not seen. Fire
	// the callback (non-blocking) so the ASIN region service picks it up.
	if s.OnScanCommitted != nil && len(extract) > 0 {
		s.OnScanCommitted()
	}

	status := "done"
	if truncated {
		status = "truncated"
	}
	if degraded > 0 {
		detail = appendDetail(detail, fmt.Sprintf("%d paths not extracted (budget)", degraded))
	}
	s.setTerminal(gen, status, detail, len(rows), root, ioFailed)
}

// resolveScanRoot returns the canonical directory to scan, or "" when the
// configured input dir is missing/invalid. "" configured is an error, not
// the process cwd. A symlinked root is resolved so WalkDir (which never
// follows a symlinked root) sees the real directory: the resolved path is
// stored, so canonicalRoot-comparing readers must compare the same form.
func (s *IndexService) resolveScanRoot() string {
	p := strings.TrimSpace(s.cfg.Config().Directories.InputDir)
	if p == "" {
		return ""
	}
	root := canonicalRoot(p)
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		log.Printf("index: stat %s: %v", root, err)
		return ""
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		if err != nil {
			log.Printf("index: stat %s: %v", resolved, err)
		}
		return ""
	}
	return resolved
}

// appendDetail joins a non-empty extra message onto a detail string so a
// truncated walk and a budget-exhausted extraction both stay visible.
func appendDetail(detail, extra string) string {
	if detail == "" {
		return extra
	}
	return detail + "; " + extra
}

// setTerminal records and persists a terminal state for the given
// generation. A scan passes the generation it captured at start: if a
// mid-scan root change already bumped last.Generation for the queued
// rescan, this publish (temporarily) regresses the mirror to the scan's
// own generation so its pollers reach a terminal; the rescan's own token
// then advances the mirror to the new root's terminal. It clears
// activeRoot: the worker is no longer mid-walk, so a later RequestScan
// must not treat a stale root as "scan in flight on a different root"
// and bump the generation out from under a coalesced caller.
func (s *IndexService) setTerminal(gen int64, status, detail string, entries int, root string, ioFailed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last.Generation = gen
	s.last.Status = status
	s.last.Detail = detail
	s.last.Entries = entries
	s.last.Root = root
	s.last.LastRunAt = time.Now().UTC().Format(time.RFC3339)
	// The scan is over: transient progress reads 0 again, so a poller that
	// lingers past the terminal never shows a stale "X of N".
	s.last.Extracted = 0
	s.last.Total = 0
	s.last.Added = 0
	s.activeRoot = ""
	// Only a CLEAN COMPLETE terminal proves its table is fully written:
	// release the partial-write mark for THIS root only (a truncated or
	// error terminal must NOT clear it — the table is incomplete for
	// listings, which is the state the guard exists to keep out; a mark
	// on an unrelated root stays). The clear runs in place: this holds
	// s.mu, and the persistLocked below writes the released mark.
	//
	// "truncated" is NOT clean for the guard's purpose, cap-only or not:
	// the walk did not index every directory under the root, and a
	// directory the walk never reached reads as an AUTHORITATIVE empty
	// listing from the index (stale rows from an older scan can survive
	// as well, since scan skips pruneVanished when truncated). Keeping
	// the mark makes the listings fall back to the filesystem for every
	// incomplete listing — the cost is filesystem mode for a root whose
	// scan structurally ends truncated (a directory past the entry cap
	// can never reach "done"), in exchange for never serving a
	// half-walked tree as complete. A later clean "done" terminal on
	// the root (a smaller tree, a raised cap, a cleared directory) is
	// the recovery path: it releases the mark. An I/O-failed
	// truncation (a directory open/read error converted to truncated)
	// is incomplete in the same way — the guard stays until a later
	// scan finishes clean.
	if status == "done" && !ioFailed {
		out := s.writeFailedRoots[:0]
		for _, r := range s.writeFailedRoots {
			if r != root {
				out = append(out, r)
			}
		}
		s.writeFailedRoots = out
	}
	s.persistLocked()
}

// indexChildrenRows returns the source_index rows whose path is a DIRECT
// child of stored, SERIALIZED with the published-root validation AND the
// partial-write guard: all three (stored == last.Root, the guard scan, and
// the query) run under one s.mu hold. The published-root check must be in
// this critical section, not a separate Status() snapshot before it: a
// root switch that finishes between the check and the query would prune
// the old root's rows and let the query read the old prefix as a valid
// empty listing. The old shape also checked the guard under the mutex,
// released it, and only then queried the table — so a scanner that
// persisted the guard and committed a 500-row write batch in that window
// made the listing serve a partially updated table as a complete indexed
// response instead of falling back to the filesystem. Holding the mutex
// across the query closes that window: a listing either sees a stale
// root or the guard (and falls back) or runs its query in a gap the
// scanner cannot have used to mark-and-write. The query selects direct
// children only (an immediate-child prefix that excludes a second
// separator), so the mutex is not held while buffering every descendant
// the caller would discard. ok is false when the root is stale or guarded
// (the caller falls back to the filesystem).
func (s *IndexService) indexChildrenRows(stored, root string) (rows []indexChildRow, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The published-root check compares the PUBLISHED root (root), not the
	// queried directory (stored): the caller already proved stored is root
	// or a child of it, and stored only equals last.Root when listing the
	// root itself — comparing against stored would reject every child
	// listing as "stale" and fall back to the filesystem.
	if s.last.Root != root {
		return nil, false, nil
	}
	for _, r := range s.writeFailedRoots {
		if r == root {
			return nil, false, nil
		}
	}
	// Direct children only: the child prefix plus a trailing "%" that
	// cannot cross a separator (a stored path is dir + sep + name, and a
	// descendant carries a second separator in that tail).
	prefix := likeEscape(indexChildPrefix(stored))
	q := fmt.Sprintf(`SELECT path, name, type, size, modtime, payload FROM source_index WHERE path LIKE ? ESCAPE '\' AND path NOT LIKE ? ESCAPE '\'`)
	dbRows, err := s.db.Query(q, prefix+"%", prefix+"%"+likeEscape(string(os.PathSeparator))+"%")
	if err != nil {
		return nil, false, err
	}
	defer dbRows.Close()
	for dbRows.Next() {
		var (
			path, name, typ, payload string
			size                     int64
			modtime                  string
		)
		if err := dbRows.Scan(&path, &name, &typ, &size, &modtime, &payload); err != nil {
			return nil, false, err
		}
		rows = append(rows, indexChildRow{path: path, name: name, typ: typ, size: size, modtime: modtime, payload: payload})
	}
	return rows, true, dbRows.Err()
}

// indexChildRow is one source_index row as read by indexChildrenRows.
type indexChildRow struct {
	path    string
	name    string
	typ     string
	size    int64
	modtime string
	payload string
}

// walk collects the index rows for the tree under root, applying the
// depth/entry caps and skipping dotfiles (matching readDirectory). It is a
// MANUAL bounded walk, not filepath.WalkDir: WalkDir reads and sorts an
// ENTIRE directory before invoking the callback, so the indexMaxEntries
// check inside the callback cannot bound the memory (or the sort) of a
// single very large directory — a 1M-entry directory would exhaust memory
// during the startup scan despite the 20,000-entry cap. Reading each
// directory in bounded chunks (indexReadDirChunk) caps the per-directory
// allocation, and the entry cap stops the walk once the table is full.
func (s *IndexService) walk(ctx context.Context, root string) (rows []indexRow, truncated bool, ioFailed bool, detail string, cancelled bool) {
	st := &walkState{
		ctx:       ctx,
		root:      root,
		rows:      &rows,
		truncated: &truncated,
		detail:    &detail,
		cancelled: &cancelled,
	}
	if err := st.readDir(root, 0); err != nil {
		truncated = true
		st.ioFailed = true
		detail = fmt.Sprintf("walk error: %v", err)
	}
	return rows, truncated, st.ioFailed, detail, cancelled
}

// indexReadDirChunk bounds how many entries a single directory read is
// allowed to materialize: the manual walk reads a directory in chunks of
// this size so a very large directory cannot exhaust memory in one ReadDir.
const indexReadDirChunk = 4096

// walkState carries the walk's running state through the manual recursion.
type walkState struct {
	ctx       context.Context
	root      string
	rows      *[]indexRow
	truncated *bool
	detail    *string
	cancelled *bool
	// capped is set by addRow once the entry cap is reached; readDir checks
	// it to stop iterating and recursing, so the walk does not traverse far
	// beyond the bound (marking truncation alone does not stop the descent).
	capped bool
	// ioFailed is set when the walk stopped (or lost a subtree) on a
	// directory open/read error: those truncations leave the table
	// INCOMPLETE in a way a cap does not — the walked set is not
	// authoritative, so the scan must keep the partial-write guard
	// (a cap-only truncation walked everything the cap allows and
	// releases it).
	ioFailed bool
}

// markTruncated records the first truncation reason.
func (st *walkState) markTruncated(reason string) {
	if !*st.truncated {
		*st.truncated = true
		*st.detail = reason
	}
}

// errWalkDepthBound signals from walkEntry that the depth cap was hit:
// every remaining entry in the current chunk (and in later chunks) would
// be over-depth and unindexable, so readDir stops draining the directory
// entirely — truncation is already recorded, and no further read can add
// a row. Not a real failure: the caller treats it as a clean stop.
var errWalkDepthBound = errors.New("depth cap reached")

// readDir walks the directory at dir (at the given depth below root),
// reading it in bounded chunks. f.ReadDir(n) reads AT MOST n entries and
// returns (the key difference from os.ReadDir, which materializes the
// WHOLE directory before returning), so a single very large directory
// allocates at most n entries per read; the loop below drains the
// directory chunk by chunk until io.EOF, so a directory with more than
// one chunk of entries is fully walked up to the global entry cap (a
// single-chunk read would drop every entry past the first
// indexReadDirChunk). The entry cap stops the whole walk once the table
// is full (addRow sets st.capped), and only that cap — plus a depth
// limit — is recorded as truncation, never a single chunk boundary. At
// the depth limit readDir stops after the first chunk: the entries past
// the boundary cannot be indexed (walkEntry records the truncation and
// returns walkDepthBound), so draining more chunks would only enumerate
// names no row can ever carry. Returns a read error (the caller marks it
// truncated).
func (st *walkState) readDir(dir string, depth int) error {
	if st.ctx.Err() != nil {
		*st.cancelled = true
		return nil
	}
	// Directory-only, no-follow, nonblocking open (openIndexDir): the
	// entry was observed as a directory a moment ago, and an unrestricted
	// os.Open would follow a directory symlink swapped in between (the
	// walk never follows directory symlinks) and block on a FIFO — a
	// blocking open is not interrupted by the walk's context cancel, so
	// it would stall the single scan worker and, with it, shutdown.
	f, err := openIndexDir(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return st.readDirWith(f, dir, depth)
}

// readDirChild descends into a child directory the walk just recorded: it
// is opened against the PARENT's already-open descriptor (openat, via
// openIndexChildDir) rather than re-opened by its full path. The entries
// were read from parent's own directory, so anchoring the descent to that
// descriptor keeps the walk inside the root even if an ancestor is
// replaced by a symlink between the entry read and this open — a full-path
// re-open would follow the swapped ancestor.
func (st *walkState) readDirChild(parent *os.File, dir string, depth int) error {
	if st.ctx.Err() != nil {
		*st.cancelled = true
		return nil
	}
	child, err := openIndexChildDir(parent, filepath.Base(dir), st.root)
	if err != nil {
		// A directory open/read error leaves the subtree UNINDEXED:
		// the walked set is incomplete, not merely capped (a depth-bound
		// return is a cap and keeps the guard released).
		if !errors.Is(err, errWalkDepthBound) {
			st.ioFailed = true
		}
		return err
	}
	defer child.Close()
	return st.readDirWith(child, dir, depth)
}

// readDirWith is the chunked drain of an ALREADY-OPEN directory (the
// parent-fd anchor readDirChild uses); readDir opens by path first and
// then drains through this.
func (st *walkState) readDirWith(f *os.File, dir string, depth int) error {
	for {
		entries, rerr := f.ReadDir(indexReadDirChunk)
		for _, d := range entries {
			if st.capped {
				// The entry cap was reached by an earlier row: stop
				// iterating AND recursing so the walk does not descend
				// into child directories long after the table is full.
				return nil
			}
			if st.ctx.Err() != nil {
				*st.cancelled = true
				return nil
			}
			if err := st.walkEntry(f, dir, depth, d); err != nil {
				if errors.Is(err, errWalkDepthBound) {
					// The depth cap was hit: every remaining entry
					// in this directory is over-depth and
					// unindexable. Stop draining — the truncation
					// is already recorded.
					return nil
				}
				return err
			}
		}
		if rerr == nil {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		return rerr
	}
}

// walkEntry handles one directory entry: the depth and dotfile skips, the
// directory descent, the file-symlink containment check, and the row
// append. Split from readDir so the chunk loop stays a plain drain. parent
// is the directory handle the entry was read from: a child directory is
// opened RELATIVE TO IT (openat against the parent fd), so an ancestor
// replaced by a symlink between the entry read and the open cannot
// redirect the descent outside the root. The return is nil for a plain
// skip, errWalkDepthBound when the depth cap was hit (the caller stops
// draining the directory), or an error.
func (st *walkState) walkEntry(parent *os.File, dir string, depth int, d fs.DirEntry) error {
	name := d.Name()
	// Depth is checked BEFORE the dotfile test, matching the original
	// WalkDir callback (depth → dotfile → entry-cap): an over-depth
	// entry is skipped (and recorded as truncation) before its name is
	// even looked at, so over-depth dotfiles count toward truncation.
	if depth+1 > indexMaxDepth {
		st.markTruncated(fmt.Sprintf("depth cap %d exceeded", indexMaxDepth))
		return errWalkDepthBound
	}
	if strings.HasPrefix(name, ".") {
		return nil
	}
	p := filepath.Join(dir, name)
	if d.IsDir() {
		// A real directory: record it, then descend. Directory
		// SYMLINKS are not followed (WalkDir parity): d.IsDir() is the
		// Lstat type, so a symlink to a directory is false here and is
		// handled as a file-symlink row below (or skipped if it escapes
		// the root).
		st.addRow(p, name, "dir", d)
		return st.readDirChild(parent, p, depth+1)
	}
	// A file-symlink named like audio is walked as a regular file and
	// its TARGET is probed (ffprobe follows the link) and extracted: a
	// link leaving the input root would probe, enumerate, and persist
	// metadata for a location the index does not cover. Skip it
	// (d.Type() is the LSTAT mode).
	if d.Type()&os.ModeSymlink != 0 {
		resolved, rerr := filepath.EvalSymlinks(p)
		if rerr != nil {
			return nil // dangling link: nothing to probe
		}
		if rel, rerr := filepath.Rel(st.root, resolved); rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil // link escapes the input root
		}
	}
	st.addRow(p, name, "file", d)
	return nil
}

// addRow appends an index row, enforcing the entry cap (a full table stops
// the walk by marking truncation; the caller's next iteration sees it).
func (st *walkState) addRow(p, name, typ string, d fs.DirEntry) {
	if len(*st.rows) >= indexMaxEntries {
		st.markTruncated(fmt.Sprintf("entry cap %d exceeded", indexMaxEntries))
		st.capped = true
		return
	}
	row := indexRow{Path: p, Name: name, Type: typ}
	var info fs.FileInfo
	if d.Type()&os.ModeSymlink != 0 {
		// A file-symlink row is PROBED and EXTRACTED from its TARGET
		// (ffprobe follows the link). Its change signals must therefore
		// be the TARGET's, not the link's own: d.Info() on a DirEntry is
		// an LSTAT (the link's own size is its target-path length, and its
		// mtime moves only when the link is recreated), so a target edit
		// that preserved the link's mtime — or a size-preserving rewrite —
		// would leave the stored (complete) snapshot classified as
		// unchanged on the next refresh, and the stale ASIN evidence would
		// be served. os.Stat follows the link, matching what extract sees.
		info, _ = os.Stat(p)
	} else if info, _ = d.Info(); info == nil {
		info = nil
	}
	if info != nil {
		row.Size = info.Size()
		// Nanosecond precision: a same-size rewrite within the same
		// second must still be detected as a change. A directory's
		// modtime moves on entry add/remove — the signal classify relies
		// on — so dir rows carry real signals, not zeros.
		row.ModTime = info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z")
	}
	*st.rows = append(*st.rows, row)
}

// storeRoot returns the persisted index root and whether it differs from
// an empty (never-scanned) root.
func (s *IndexService) storeRoot() (string, bool) {
	var root string
	var gen int64
	if err := s.db.QueryRow(`SELECT root, generation FROM index_state WHERE id = 1`).Scan(&root, &gen); err != nil {
		return "", false
	}
	return root, root != ""
}

// deletePrefix removes all index rows under oldRoot (separator-aware:
// "root" itself plus "root/..."), in bounded batches, EXCEPT rows under
// keepPrefix ("" keeps nothing): on a parent→child root switch the child
// root's existing rows are NOT old-root residue — they are the new root's
// unchanged rows, and deleting them would leave the scan serving a
// depleted index for the overlap (upsertAll only bumps seen_at for
// unchanged rows, so it cannot restore a deleted one). The exclusion is
// in the query itself, so a batch never reads as empty over keep rows
// and the bounded loop terminates on true exhaustion.
func (s *IndexService) deletePrefix(oldRoot, keepPrefix string) error {
	// The old-root predicate is PARENTHESIZED: SQL AND binds tighter than
	// OR, so an appended keep-exclusion without the grouping would
	// apply only to the LIKE arm, and the root row itself (path =
	// oldRoot) would still be deleted when it sits under keepPrefix —
	// leaving the child root without its root row on switch-back.
	query := `SELECT path FROM source_index WHERE (path = ? OR path LIKE ? ESCAPE '\')`
	args := []any{oldRoot, likeEscape(indexChildPrefix(oldRoot)) + "%"}
	// indexChildPrefix builds the single-separator child prefix
	// (oldRoot+sep for a non-root dir, oldRoot unchanged for a Windows
	// volume root like D:\): a hand-rolled oldRoot+sep would double the
	// separator on a volume root and LIKE would match no stored rows,
	// leaving old-root rows behind a root switch. The keep prefix is
	// built the same way.
	if keepPrefix != "" {
		query += ` AND NOT (path = ? OR path LIKE ? ESCAPE '\')`
		args = append(args, keepPrefix, likeEscape(indexChildPrefix(keepPrefix))+"%")
	}
	query += ` LIMIT ?`
	args = append(args, indexWriteBatch)
	for {
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return err
		}
		var paths []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return err
			}
			paths = append(paths, p)
		}
		rows.Close()
		if len(paths) == 0 {
			return nil
		}
		if _, err := s.db.Exec(fmt.Sprintf("DELETE FROM source_index WHERE path IN (%s)", placeholders(len(paths))), toArgs(paths)...); err != nil {
			return err
		}
		if len(paths) < indexWriteBatch {
			return nil
		}
	}
}

// pruneVanished deletes rows for paths the complete walk did not see.
func (s *IndexService) pruneVanished(walked map[string]bool) error {
	var vanished []string
	rows, err := s.db.Query(`SELECT path FROM source_index`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		if !walked[p] {
			vanished = append(vanished, p)
		}
	}
	// A late read error (a scan that stopped partway through the table)
	// would read as "everything past here vanished": pruning on an
	// incomplete walked-comparison set deletes live rows. Propagate the
	// iterator error so the scan goes terminal instead of pruning blind.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for start := 0; start < len(vanished); start += indexWriteBatch {
		end := min(start+indexWriteBatch, len(vanished))
		batch := vanished[start:end]
		if _, err := s.db.Exec(fmt.Sprintf("DELETE FROM source_index WHERE path IN (%s)", placeholders(len(batch))), toArgs(batch)...); err != nil {
			return err
		}
	}
	return nil
}

// classify splits walked rows into unchanged (kept, seen_at bump only) and
// needs-extraction. A file row is unchanged iff size and modtime match AND
// its stored snapshot is complete; degraded/incomplete rows are
// re-extracted on every refresh (self-healing).
//
// Directory snapshots are a function of the files beneath them, so a dir
// row is re-extracted whenever any stored file under it changed, vanished,
// or is new — a dir's own mtime only moves on entry add/remove, never when
// a child file is rewritten in place. A non-degraded truncated dir is the
// exception to the completeness requirement: its first-N projection is
// stable for an unchanged subtree, so accepting it keeps oversized box
// sets in steady state instead of re-probing them every pass (see
// dirSnapshotStable).
//
// Non-audio files carry a pre-built complete (empty) snapshot: there is
// nothing for ffprobe to probe, and storing the empty complete snapshot is
// what makes the row classify stable on every later refresh.
//
// It streams source_index once in path (primary-key) order and merges it
// with the walked rows sorted the same way: one ordered index scan for the
// whole tree, never a per-batch IN-list lookup (which would scan the table
// per batch).
func (s *IndexService) classify(rows []indexRow, root string) (unchanged, extract []indexRow, added int, err error) {
	dbRows, err := s.db.Query(`SELECT path, size, modtime, payload, type FROM source_index ORDER BY path`)
	if err != nil {
		// The stored half of the merge is unreadable: treating every walked
		// path as "no stored row" would make the whole tree an extract
		// candidate, and budget exhaustion would then overwrite previously
		// COMPLETE rows with degraded metadata (re-probing every refresh
		// after that). Refuse to classify; the caller goes terminal and
		// leaves the table exactly as it was.
		log.Printf("index: classify query: %v", err)
		return nil, nil, 0, err
	}
	defer dbRows.Close()
	type stored struct {
		Size    int64
		ModTime string
		Payload string
		Type    string
	}
	var nextStored *stored
	var nextPath string
	// load advances the stored cursor; on exhaustion it CLEARS nextStored —
	// a stale cursor would pin the merge loop on a walked path that sorts
	// after the last stored row (vanished-row infinite loop). A Scan error
	// or a late iterator error at EOF (rows.Err) is recorded: continuing
	// would classify rows against an INCOMPLETE stored table and the
	// resulting upserts would overwrite complete rows — the caller returns
	// the error before anything is written.
	var iterErr error
	load := func() {
		if !dbRows.Next() {
			if iterErr == nil {
				iterErr = dbRows.Err()
			}
			nextStored = nil
			return
		}
		var st stored
		if err := dbRows.Scan(&nextPath, &st.Size, &st.ModTime, &st.Payload, &st.Type); err != nil {
			log.Printf("index: classify scan: %v", err)
			if iterErr == nil {
				iterErr = fmt.Errorf("classify: scan stored row: %w", err)
			}
			nextStored = nil
			return
		}
		nextStored = &st
	}
	walked := make([]indexRow, len(rows))
	copy(walked, rows)
	sort.Slice(walked, func(i, j int) bool { return walked[i].Path < walked[j].Path })

	isComplete := func(payload string) bool {
		var snap audio.SourceMetadata
		return json.Unmarshal([]byte(payload), &snap) == nil && sourceMetadataComplete(&snap)
	}
	// dirSnapshotStable reports whether a stored directory snapshot can be
	// trusted as-is for an unchanged subtree: complete (fully probed), or a
	// non-degraded truncated projection (the discovery/probe caps hit). A
	// truncated projection of the SAME first-N files is stable across
	// refreshes, so accepting it keeps box sets past maxProbedParts in
	// steady state — re-extracting them every pass would spend the scan
	// budget re-probing ~100 files per dir and the scan would never reach
	// a clean steady state. A degraded dir is the opposite: its surviving
	// values are not evidence, so it re-extracts to self-heal. Subtree
	// changes are covered separately: the child-dirty rule re-extracts any
	// unchanged dir whose children gained/lost/changed, truncated or not.
	dirSnapshotStable := func(payload string) bool {
		var snap audio.SourceMetadata
		if json.Unmarshal([]byte(payload), &snap) != nil {
			return false
		}
		if snap.Schema != audio.SourceMetadataSchema || snap.Degraded {
			return false
		}
		if snap.Complete() {
			return true
		}
		// A truncated projection is stable only when the truncation came
		// from a clean discovery/probe cap — every probed file recorded
		// without a per-file error. A truncation that also carries
		// per-file probe errors (a partial pass that broke down, not one
		// that simply ran out of budget) is not first-N evidence: its
		// surviving values are partial, so the dir re-extracts on the
		// next pass and self-heals, the same rule as a degraded dir.
		if !snap.Truncated {
			return false
		}
		for _, f := range snap.Files {
			if f.Error != "" {
				return false
			}
		}
		return true
	}
	// A non-audio file has nothing to probe: a complete (empty) snapshot
	// is the honest stored form and keeps the row stable on refresh.
	emptySnap := mustJSON(audio.SourceMetadata{Schema: audio.SourceMetadataSchema, SourceKind: "file"})
	// dirDirty marks every walked directory that contains (at any depth) a
	// new, changed, or vanished file — the only directories whose snapshot
	// this pass can no longer claim. The root has no indexed row, so it is
	// the walk's boundary.
	dirDirty := map[string]bool{}
	markDirty := func(path string) {
		prefix := indexChildPrefix(path)
		for d := filepath.Dir(prefix); d != prefix && d != root; d = filepath.Dir(d) {
			// Bound the walk to the scan root's branch: a stored path OUTSIDE
			// root (a row left behind by a root change) has no ancestor under
			// root, and walking further would reach "/" where
			// filepath.Dir("/") == "/" would spin forever with no context
			// check (scanner spin, shutdown blocked). Stop at the first
			// ancestor that is not under the root; it and everything above
			// are not this scan's directories.
			if !strings.HasPrefix(d, indexChildPrefix(root)) {
				break
			}
			dirDirty[d] = true
		}
	}
	// Type is part of the change signals: a directory replaced in place by
	// a file of the same size and mtime (or the reverse) matches the two
	// value signals, and the merge would then classify the stored row as
	// unchanged — the stored type (and its folder snapshot payload) would
	// stay authoritative for the new kind forever. A type change requires
	// an upsert, same as a size or mtime change.
	signalsMatch := func(r indexRow, st *stored) bool {
		return st.Size == r.Size && st.ModTime == r.ModTime && st.Type == r.Type
	}
	for i := 0; i < len(walked) || nextStored != nil; {
		switch {
		case i >= len(walked):
			nextStored = nil // remaining stored rows are not walked: ignore
		case nextStored == nil:
			load()
			if nextStored != nil {
				continue // more stored rows to merge
			}
			// New path, no stored row.
			r := walked[i]
			if r.Type == "file" && !audio.IsAudioFile(r.Name) {
				r.Payload = emptySnap
			}
			extract = append(extract, r)
			added++
			markDirty(r.Path)
			i++
		case walked[i].Path < nextPath:
			// New path below the next stored row: same as above.
			r := walked[i]
			if r.Type == "file" && !audio.IsAudioFile(r.Name) {
				r.Payload = emptySnap
			}
			extract = append(extract, r)
			added++
			markDirty(r.Path)
			i++
		case walked[i].Path > nextPath:
			// Stored row not walked this pass: vanished (prune removes it).
			markDirty(nextPath)
			load()
		default:
			st := nextStored
			r := walked[i]
			if r.Type == "dir" {
				// A dir's own mtime only moves on entry add/remove, not on
				// a child rewrite. Its signals+snapshot stability are
				// checked here; the child-change check needs the events of
				// paths BELOW it, which sort after it, so the second pass
				// below moves any dirty dir out of unchanged (truncated
				// dirs included — see dirSnapshotStable).
				if signalsMatch(r, st) && dirSnapshotStable(st.Payload) {
					unchanged = append(unchanged, r)
					i++
					load()
					continue
				}
				extract = append(extract, r)
			} else if signalsMatch(r, st) && isComplete(st.Payload) {
				unchanged = append(unchanged, r)
				i++
				load()
				continue
			} else {
				markDirty(r.Path) // changed file dirties its ancestor dirs
				// A non-audio file never extracts: a stored row that is
				// not a complete (empty) snapshot (legacy degraded rows, a
				// budget-broken pass) re-enters the extract set with the
				// empty snapshot — not with an empty Payload, which the
				// scan's post-loop would mislabel as a budget failure and
				// pin the row degraded on every refresh.
				if r.Type == "file" && !audio.IsAudioFile(r.Name) {
					r.Payload = emptySnap
				}
				extract = append(extract, r)
			}
			i++
			load()
		}
	}
	// Second pass: a directory sorts BEFORE its children, so while it was
	// merged, dirDirty did not yet carry the events of the paths below it.
	// Every unchanged dir that gained/lost/changed a child must be
	// re-extracted so its snapshot reflects the new subtree.
	if len(dirDirty) > 0 {
		kept := unchanged[:0]
		for _, r := range unchanged {
			if r.Type == "dir" && dirDirty[r.Path] {
				extract = append(extract, r)
				continue
			}
			kept = append(kept, r)
		}
		unchanged = kept
	}
	if iterErr != nil {
		log.Printf("index: classify stored-table read incomplete: %v", iterErr)
		return nil, nil, 0, iterErr
	}
	return unchanged, extract, added, nil
}

// extractOne runs the existing extractor (or the degraded cause-string
// form when ffprobe is unavailable). It never returns nil. r carries the
// walked row's KIND: a dir row opens with directories allowed (folder
// aggregation needs them) and pins each discovered audio part before it
// is probed; a file row opens the file only.
func (s *IndexService) extractOne(ctx context.Context, r indexRow) *audio.SourceMetadata {
	if s.ffprobe == "" {
		return audio.DegradedSourceMetadata("ffprobe binary unavailable; extraction not run")
	}
	root := s.resolveScanRoot()
	// The walk's symlink-confinement check is a WALK-TIME verdict: a
	// regular file replaced by an escaping symlink in between would
	// otherwise be re-followed by the probe. Open with the containment
	// check bound to the file at open time (unix: mode check, then
	// O_NOFOLLOW + resolved-target inside the input root; windows:
	// regular-file check + the handle's final name inside the root); a
	// file that escapes now degrades rather than probed-and-persisted.
	// The probe is then handed a path bound to the OPENED descriptor
	// (linux: /proc/self/fd/<n>, which resolves to the verified target;
	// darwin/bsd: the original pathname, once proberPath verifies at
	// probe time that it names the same filesystem object as the
	// descriptor and its type matches the row's kind (regular file for
	// a file row, directory for a folder row); windows: the NT device
	// path resolved from the handle), with the file kept open for the
	// probe's duration. On darwin/bsd bindProbe hands the verified
	// descriptor to the ffprobe child via cmd.ExtraFiles (fd 3), and
	// the child probes /dev/fd/3, the inherited descriptor, instead of
	// reopening the mutable name. The hand-off is unconditional and
	// fail-closed: if the child cannot resolve /dev/fd/3, ffprobe
	// fails and the row degrades, so a verified descriptor never falls
	// back to the pathname. On linux and windows the probe path
	// already names the descriptor, so the child probes it directly.
	allowDir := r.Type == "dir"
	probeFile, oerr := openInsideRoot(r.Path, root, allowDir)
	if oerr != nil {
		log.Printf("index: extract %s: %v", r.Path, oerr)
		return audio.DegradedSourceMetadata(fmt.Sprintf("extraction refused: %v", oerr))
	}
	defer probeFile.Close()
	// For a dir row the directory descriptor is pinned, but the parts
	// are discovered INSIDE the extractor and probed by name: a part
	// swapped to an escaping (or special) file between discovery and
	// probe would then be probed and persisted. Pin every part with the
	// same open-time containment rule before it reaches ffprobe; a part
	// that fails to pin (or whose descriptor cannot be named) degrades
	// as ONE errored file, not the whole folder.
	var pinPart func(part string) (string, *os.File, func(), bool)
	if allowDir {
		pinPart = func(part string) (string, *os.File, func(), bool) {
			f, err := openPartInDir(probeFile, filepath.Base(part), root)
			if err != nil {
				log.Printf("index: pin part %s: %v", part, err)
				return "", nil, nil, false
			}
			p, ok := proberPath(f, part, false)
			if !ok {
				_ = f.Close()
				log.Printf("index: pin part %s: %v", part, fmt.Errorf("refused to name the pinned descriptor for the probe"))
				return "", nil, nil, false
			}
			close := func() { _ = f.Close() }
			return p, f, close, true
		}
	}
	// r.Path is the source's IDENTITY (the ASIN filename fallback and
	// file naming run from its basename); the probe itself reads the
	// pinned descriptor's path, so a /proc/fd or device path never
	// leaks into the stored metadata.
	// r.Type is the row's KIND and the extractor's file/folder verdict:
	// the source must not be reclassified from its mutable name (a swap
	// to a directory after the walk would enter folder discovery with
	// unpinned child paths).
	srcKind := "file"
	if allowDir {
		srcKind = "folder"
	}
	probePath, ok := proberPath(probeFile, r.Path, allowDir)
	if !ok {
		// The probe's pathname is not bound to the opened descriptor
		// (windows: the handle's final path cannot be resolved;
		// darwin/bsd: the pathname no longer names the opened file, or
		// its type no longer matches the row's kind): the open-time
		// containment check proved the file is inside the root, but the
		// probe must not be handed an un-checked pathname — degrade the
		// row.
		log.Printf("index: extract %s: %v", r.Path, fmt.Errorf("name pinned descriptor for probe"))
		return audio.DegradedSourceMetadata("extraction refused: name pinned descriptor for probe")
	}
	snap, err := audio.ExtractSourceMetadata(ctx, s.ffprobe, r.Path, probePath, srcKind, pinPart, probeFile)
	if err != nil || snap == nil {
		log.Printf("index: extract %s: %v", r.Path, err)
		return audio.DegradedSourceMetadata(fmt.Sprintf("extraction failed: %v", err))
	}
	return snap
}

// upsertAll writes the rows in bounded transactions. Unchanged rows carry
// an empty Payload, meaning "keep the stored payload, bump seen_at".
func (s *IndexService) upsertAll(rows []indexRow) error {
	for start := 0; start < len(rows); start += indexWriteBatch {
		end := min(start+indexWriteBatch, len(rows))
		batch := rows[start:end]
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		for _, r := range batch {
			if r.Payload == "" {
				// Unchanged: keep payload, bump seen_at.
				if _, err := tx.Exec(
					`UPDATE source_index SET seen_at = datetime('now') WHERE path = ?`, r.Path); err != nil {
					tx.Rollback()
					return err
				}
			} else {
				if _, err := tx.Exec(`
					INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
					VALUES (?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))
					ON CONFLICT(path) DO UPDATE SET
						name = excluded.name,
						type = excluded.type,
						size = excluded.size,
						modtime = excluded.modtime,
						payload = excluded.payload,
						indexed_at = datetime('now'),
						seen_at = datetime('now')`,
					r.Path, r.Name, r.Type, r.Size, r.ModTime, r.Payload); err != nil {
					tx.Rollback()
					return err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// loadState seeds the in-memory mirror from the persisted row.
func (s *IndexService) loadState() error {
	var st IndexState
	var gen int64
	var lastRunAt sql.NullString
	var writeFailedRootCol string
	err := s.db.QueryRow(`SELECT root, entries, last_run_at, status, detail, generation, write_failed_root FROM index_state WHERE id = 1`).
		Scan(&st.Root, &st.Entries, &lastRunAt, &st.Status, &st.Detail, &gen, &writeFailedRootCol)
	if err == sql.ErrNoRows {
		s.persistLocked()
		return nil
	}
	if err != nil {
		return err
	}
	// The guard column is a JSON root list (persistLocked writes one).
	// A non-empty non-JSON value is a legacy single-root marker: honor
	// it as one root so a marker written by an older build is not
	// dropped at restart.
	if writeFailedRootCol != "" {
		var roots []string
		if jerr := json.Unmarshal([]byte(writeFailedRootCol), &roots); jerr != nil {
			roots = []string{writeFailedRootCol}
		}
		s.writeFailedRoots = roots
		// The persisted column IS the durable set at boot: every mark
		// in it survived a guard write, so a same-root arm on top of
		// it may skip the persist.
		s.durableWriteFailedRoots = append([]string(nil), roots...)
	}
	// Upgrade + crash-recovery seeding: builds before the truncated-guard
	// rule cleared the mark on a cap-only truncation, so a DB upgraded
	// from such a build persists a `truncated` terminal with an EMPTY
	// guard column for the same root — and the same empty-guard shape
	// survives a crash: a pre-fix build that queued a rescan after a
	// cap-truncated scan persisted `queued` (or `running`) before the
	// write phase armed the guard, and a crash before the worker got
	// there leaves the source index holding the incomplete EARLIER scan.
	// The crash-recovery flip below turns `queued`/`running` into
	// `interrupted`, which a `truncated`-only seed never matches, so the
	// seed covers every persisted non-clean shape for a root whose index
	// may be incomplete: a `truncated` terminal, or a `queued`/`running`
	// state this boot will record as `interrupted`. A persisted `done`,
	// `never`, `interrupted`, or `error` needs no seed: `done` is clean,
	// and a persisted `interrupted`/`error` either already carries its
	// guard (the write phase armed it durably) or never reached the write
	// phase (table intact). Without the seed the stale root would pass
	// indexChildrenRows's root+guard checks and serve incomplete rows as
	// authoritative until a scan reaches the write phase. The column is
	// the durable set at boot (as above); a mark seeded here is durable
	// only once the boot persist below writes it to write_failed_root —
	// the seed's UPDATE runs before any later scan, so a second boot
	// before a scan re-seeds from the persisted column. On a persist
	// failure the in-memory mark stays (listings fall back to the
	// filesystem) but the root is NOT claimed durable. A later clean
	// "done" on the root releases it (setTerminal's clear-on-done, which
	// runs before the terminal's persistLocked).
	seeded := false
	if (st.Status == "truncated" || st.Status == "queued" || st.Status == "running") && st.Root != "" {
		marked := false
		for _, r := range s.writeFailedRoots {
			if r == st.Root {
				marked = true
				break
			}
		}
		if !marked {
			s.writeFailedRoots = append(s.writeFailedRoots, st.Root)
			seeded = true
		}
	}
	st.LastRunAt = lastRunAt.String
	st.Generation = gen
	// Crash recovery: a process killed without a graceful shutdown can
	// leave a non-terminal status persisted (the mirror is written at
	// request time, before the scan's terminal write). Treat it as
	// interrupted so the next refresh supersedes it instead of a future
	// RequestScan coalescing into the dead generation and never running.
	// The UPDATE folds in write_failed_root too: a root seeded above
	// (queued/running with an EMPTY guard column) must be durable in the
	// SAME write — a second boot before any scan re-seeds from the
	// persisted column, and the seed only matches truncated/queued/
	// running, never the interrupted this write records. A seeded mark is
	// durable ONLY once this write lands; on failure the in-memory mark
	// stays (listings fall back to the filesystem) but is not claimed
	// durable.
	if st.Status == "running" || st.Status == "queued" {
		st.Status = "interrupted"
		st.Detail = "previous run ended abruptly"
		if _, err := s.db.Exec(
			`UPDATE index_state SET status = ?, detail = ?, write_failed_root = ? WHERE id = 1`,
			st.Status, st.Detail, mustJSON(s.writeFailedRoots),
		); err != nil {
			log.Printf("index: persist crash-recovered state: %v", err)
		} else if seeded {
			s.durableWriteFailedRoots = append(s.durableWriteFailedRoots, st.Root)
		}
	} else if seeded {
		// A persisted `truncated` has no crash-recovery UPDATE to fold
		// the guard into — the seeded mark is durable only once this
		// write lands (before any later scan, so a second boot before a
		// scan re-seeds from the persisted column).
		if _, err := s.db.Exec(
			`UPDATE index_state SET write_failed_root = ? WHERE id = 1`,
			mustJSON(s.writeFailedRoots),
		); err == nil {
			s.durableWriteFailedRoots = append(s.durableWriteFailedRoots, st.Root)
		} else {
			log.Printf("index: persist seeded guard: %v", err)
		}
	}
	s.last = st
	return nil
}

// persistLocked writes the mirror to index_state. Must hold s.mu. It
// returns the write error (logged here too): callers that depend on the
// persisted state (the partial-write guard) must check it; best-effort
// callers may ignore it.
func (s *IndexService) persistLocked() error {
	_, err := s.db.Exec(`
		INSERT INTO index_state (id, root, entries, last_run_at, status, detail, generation, write_failed_root)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			root = excluded.root,
			entries = excluded.entries,
			last_run_at = COALESCE(NULLIF(excluded.last_run_at, ''), index_state.last_run_at),
			status = excluded.status,
			detail = excluded.detail,
			generation = excluded.generation,
			write_failed_root = excluded.write_failed_root`,
		s.last.Root, s.last.Entries, nullableString(s.last.LastRunAt), s.last.Status, s.last.Detail, s.last.Generation, mustJSON(s.writeFailedRoots))
	if err != nil {
		log.Printf("index: persist state: %v", err)
	}
	return err
}

// armWriteFailedRoots persists the partial-write guard for EVERY root
// this scan's destructive batches (deletePrefix, pruneVanished, upsertAll)
// will touch BEFORE the first one commits: a crash (or process kill)
// after an early batch must leave the guard set so a restarted process
// serves the filesystem, not a table with old-root rows deleted or new
// rows half-written. On a root switch the affected set is the NEW root
// AND the old one (deletePrefix deletes the old root's rows while
// last.Root is still the old one, so a guard on the new root alone would
// serve the depleted old root's rows if the config pointed back). A
// clean done/truncated terminal on a root releases just that root
// (setTerminal); an error terminal keeps the mark. Returns false (and
// records the terminal) when the guard cannot be made durable.
func (s *IndexService) armWriteFailedRoots(gen int64, roots ...string) bool {
	s.mu.Lock()
	// Snapshot the TRUE pre-scan lists BEFORE any append: a failed
	// persist must restore what the guard held before this scan armed,
	// not a post-append list (restoring the append would leave the new
	// mark in memory as if durable, and the terminal's persistLocked
	// would then persist the false mark).
	prev := append([]string(nil), s.writeFailedRoots...)
	prevDurable := append([]string(nil), s.durableWriteFailedRoots...)
	changed := false
	for _, r := range roots {
		found := false
		for _, marked := range s.writeFailedRoots {
			if marked == r {
				found = true
				break
			}
		}
		if !found {
			s.writeFailedRoots = append(s.writeFailedRoots, r)
			changed = true
		}
	}
	// The write-skip decision keys on the DURABLE set, not the in-memory
	// marks: an in-memory-only mark (added by a prior arm whose persist
	// failed, or by loadState before its first write) is not durable —
	// skipping the persist for it would claim a guard a restart would
	// not see, and the half-written table would then be served.
	allDurable := true
	for _, r := range roots {
		inDurable := false
		for _, d := range s.durableWriteFailedRoots {
			if d == r {
				inDurable = true
				break
			}
		}
		if !inDurable {
			allDurable = false
			break
		}
	}
	if !changed && allDurable {
		s.mu.Unlock()
		return true
	}
	// Persist the guard BEFORE it is claimed durable: a failed write
	// means the guard is not durable, so the table state this scan is
	// about to mutate is exactly what a restart would serve — the
	// failure the guard exists to prevent. Abort (same terminal "error"
	// treatment as a failed upsert) instead of exposing it, restoring
	// the PRE-SCAN marks so a stale guard on an unrelated root is not
	// silently dropped.
	perr := s.persistLocked()
	if perr != nil {
		s.writeFailedRoots = prev
		s.durableWriteFailedRoots = prevDurable
		s.mu.Unlock()
		s.setTerminal(gen, "error", fmt.Sprintf("persist write-failed guard: %v", perr), 0, s.last.Root, false)
		return false
	}
	for _, r := range roots {
		inDurable := false
		for _, d := range s.durableWriteFailedRoots {
			if d == r {
				inDurable = true
				break
			}
		}
		if !inDurable {
			s.durableWriteFailedRoots = append(s.durableWriteFailedRoots, r)
		}
	}
	s.mu.Unlock()
	return true
}

// canonicalRoot is the one canonical form every index-mode path handling
// uses: absolute, cleaned, tilde-expanded. A relative root (".") and a
// trailing-separator root collapse to the same string the scan stored.
func canonicalRoot(p string) string {
	abs, err := filepath.Abs(filepath.Clean(expandTilde(p)))
	if err != nil {
		return p
	}
	return abs
}

// resolvedRoot is canonicalRoot with symlinks resolved — the SAME form the
// scan worker targets (resolveScanRoot EvalSymlinks the canonical root).
// RequestScan's coalescing comparison must use this form, not the lexical
// canonicalRoot: a symlink used as the InputDir that is retargeted while a
// scan is running keeps its lexical string unchanged, so a lexical
// comparison would take the "same root" coalescing branch and leave the
// new target unindexed until another refresh. Resolving makes the retarget
// change the compared value and queue a rescan. Falls back to the lexical
// form when the root cannot be resolved (the worker's resolveScanRoot would
// then find it missing and scan nothing, so the value is not load-bearing).
func resolvedRoot(p string) string {
	c := canonicalRoot(p)
	if r, err := filepath.EvalSymlinks(c); err == nil {
		return r
	}
	return c
}

// indexChildPrefix is the LIKE prefix for a directory's children:
// dir + separator, without doubling at the filesystem root ("//" never)
// or a Windows volume root ("D:////" never). A volume root canonicalizes
// with a trailing separator (D:\), so a naive dir+sep would build a
// prefix that matches no stored row (stored rows are D:\x, never D:\\x).
// Trailing separators are deduped on every platform, which makes the
// Unix root case (a cleaned root never carries one) a no-op.
func indexChildPrefix(dir string) string {
	sep := string(os.PathSeparator)
	if strings.HasSuffix(dir, sep) {
		return dir
	}
	return dir + sep
}

// indexedRootContains reports whether dir is the indexed root itself or a
// descendant of it — the containment form of the "same root" binding the
// ListDirectories fallback gate applies: the served read was the indexed
// tree itself or a subtree of it. The prefix is built through
// indexChildPrefix so the separator is never doubled and a SIBLING that
// merely shares the root's string prefix (root2 next to root) is NOT
// contained.
func indexedRootContains(root, dir string) bool {
	return dir == root || strings.HasPrefix(dir, indexChildPrefix(root))
}

// indexImmediateChild reports whether candidate sits directly under dir.
// dir may carry a trailing separator (a Windows volume root, D:\); the
// containment prefix is built through indexChildPrefix so the separator is
// never doubled.
func indexImmediateChild(dir, candidate string) bool {
	sep := string(os.PathSeparator)
	if dir == sep {
		return strings.HasPrefix(candidate, sep) && !strings.Contains(candidate[1:], sep)
	}
	prefix := indexChildPrefix(dir)
	return strings.HasPrefix(candidate, prefix) && !strings.Contains(candidate[len(prefix):], sep)
}

// rebaseUnder remaps p, a path known to sit strictly under from, onto to.
// Joining (not concatenating) so a from of the filesystem root — a
// symlink-configured InputDir whose target is "/" — yields "to/x", never
// "to//x".
func rebaseUnder(p, from, to string) string {
	return filepath.Join(to, strings.TrimPrefix(p, indexChildPrefix(from)))
}

// likeEscape escapes the LIKE wildcards in a literal prefix.
func likeEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func placeholders(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}

func toArgs(ss []string) []any {
	args := make([]any, len(ss))
	for i, s := range ss {
		args[i] = s
	}
	return args
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// deriveIndexEvidence builds the per-path read projection from a stored
// payload. A decode failure leaves the evidence nil (the caller logs).
func deriveIndexEvidence(payload, path string) *IndexEvidence {
	if payload == "" || payload == "{}" {
		return nil
	}
	var snap audio.SourceMetadata
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		return nil
	}
	return &IndexEvidence{
		ASIN:   deriveSourceASIN(&snap),
		Title:  deriveTitle(path),
		Format: deriveSourceFormat(&snap),
	}
}

// GetIndexStatus handles GET /api/index. 200 even when disabled.
func (h *Handler) GetIndexStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.svc.IndexSvc.Status())
}

// RefreshIndex handles POST /api/index/refresh. Returns 202 with the
// status to poll: State.Generation is the generation the caller polls for
// (a stale terminal state from a prior scan cannot be misread as this
// request's completion).
func (h *Handler) RefreshIndex(w http.ResponseWriter, r *http.Request) {
	if !h.svc.IndexSvc.Enabled() {
		writeError(w, http.StatusBadRequest, "indexing is disabled")
		return
	}
	st := h.svc.IndexSvc.RequestScan()
	writeJSON(w, http.StatusAccepted, st)
}

// listIndexedChildren serves one level of the input directory from the
// index table, returning entries with their pre-extracted evidence. It
// reports ok=false (filesystem fallback) when the stored rows belong to a
// different root than the current one — e.g. the input root was just
// re-pointed and the rescan has not landed — so a stale index never
// masquerades as an empty current directory.
func (h *Handler) listIndexedChildren(dir string) ([]IndexedDirectoryEntry, bool, error) {
	root := h.svc.IndexSvc.CurrentRoot()
	if root == "" {
		return nil, false, nil // root missing
	}
	// The caller canonicalizes the requested path lexically (canonicalRoot)
	// while the stored rows hang off the symlink-resolved root
	// (resolveScanRoot). For a symlink-configured InputDir the two forms
	// differ, so a lexical dir would fail containment and the listing would
	// silently fall back to the filesystem. Rebase a dir under the lexical
	// root onto the resolved root (the rows' prefix); when the root is not
	// a symlink the two forms are equal and the rebase is a no-op. The
	// entries are stored under the resolved root, but the client navigates
	// with the lexical form — so rebase each entry path BACK onto the
	// lexical root (displayRoot) on the way out; displayRoot stays "" when
	// no rebase was applied, keeping the non-symlink path a no-op.
	stored := dir
	displayRoot := ""
	if lexicalRoot := canonicalRoot(h.svc.Config.Config().Directories.InputDir); lexicalRoot != "" && lexicalRoot != root {
		switch {
		case dir == lexicalRoot:
			stored = root
			displayRoot = lexicalRoot
		case strings.HasPrefix(dir, indexChildPrefix(lexicalRoot)):
			stored = rebaseUnder(dir, lexicalRoot, root)
			displayRoot = lexicalRoot
		}
	}
	if stored != root && !strings.HasPrefix(stored, indexChildPrefix(root)) {
		return nil, false, nil // not under the root
	}
	// A scan that failed mid-write on this root (or a root switch that
	// depleted it) left the table partially written (bounded batches
	// commit independently): missing new paths and stale evidence for
	// the rest. Serve the filesystem until a clean scan completes on
	// every marked root. The published-root validation, the guard check,
	// AND the query run under one lock (indexChildrenRows), so a root
	// switch cannot prune the old rows between the check and the read,
	// and a scanner cannot mark-and-write in that window either.
	indexRows, ok, err := h.svc.IndexSvc.indexChildrenRows(stored, root)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil // stale root or partial table: fall back to the filesystem
	}
	var out []IndexedDirectoryEntry
	decodeFail := 0
	for _, row := range indexRows {
		var (
			path, name, typ, payload = row.path, row.name, row.typ, row.payload
			size                     = row.size
			modtime                  = row.modtime
		)
		if !indexImmediateChild(stored, path) {
			continue
		}
		// Rebase the stored (resolved-root) path back onto the lexical root
		// the client asked with: returning the resolved path would send the
		// next navigation outside index mode (ListDirectories gates index
		// mode on the LEXICAL configured root), and the fallback walk would
		// answer the same directory from the filesystem.
		if displayRoot != "" {
			path = rebaseUnder(path, root, displayRoot)
		}
		e := DirectoryEntry{Name: name, Type: typ, Path: path, Size: size, ModTime: modtime}
		ie := IndexedDirectoryEntry{DirectoryEntry: e}
		ev := deriveIndexEvidence(payload, path)
		if ev == nil && payload != "" && payload != "{}" {
			decodeFail++
		}
		ie.Evidence = ev
		out = append(out, ie)
	}
	// (A late read error is already propagated by indexChildrenRows, which
	// returns dbRows.Err(); a partial read must not be served as a
	// complete listing.)
	if decodeFail > 0 {
		log.Printf("index: %d entries with undecodable payloads in %s", decodeFail, dir)
	}
	// Enrich the derived source-ASIN projections with the stored US variant
	// (batch-loaded once; deriveIndexEvidence stays pure).
	asinSet := make(map[string]bool)
	for _, ie := range out {
		if ie.Evidence != nil && ie.Evidence.ASIN != nil && ie.Evidence.ASIN.Status == models.SourceASINPresent && ie.Evidence.ASIN.Value != "" {
			asinSet[ie.Evidence.ASIN.Value] = true
		}
	}
	// Gate on the live setting: after the operator disables region
	// normalization, the listing must serve source-ASIN behavior even when a
	// mapping is still stored (kept for a re-enable).
	if len(asinSet) > 0 && h.asinRegionEnabled() {
		asins := make([]string, 0, len(asinSet))
		for a := range asinSet {
			asins = append(asins, a)
		}
		regions := attachASINRegion(h.svc.DB, asins)
		for i := range out {
			if out[i].Evidence != nil {
				enrichSourceASINRegion(regions, out[i].Evidence.ASIN)
			}
		}
	}
	// Mark entries whose source path has a completed book; the paths are
	// already rebased onto the lexical display root the client sees.
	if done := h.doneSourcePaths(indexedPathsOf(out)); done != nil {
		for i := range out {
			out[i].Completed = done[canonicalRoot(out[i].Path)]
		}
	}
	// Mark entries whose source path is owned by a book already in the
	// pipeline (pending, matched, processing): same scoped lookup shape,
	// same rebased paths.
	if queue := h.queueSourcePaths(indexedPathsOf(out)); queue != nil {
		for i := range out {
			out[i].InQueue = queue[canonicalRoot(out[i].Path)]
		}
	}
	// Same rule as the page's filesystem listing: dirs first, name
	// ascending.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type == "dir"
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []IndexedDirectoryEntry{}
	}
	return out, true, nil
}

// indexedPathsOf extracts the entry paths for a scoped completion lookup.
func indexedPathsOf(entries []IndexedDirectoryEntry) []string {
	paths := make([]string, len(entries))
	for i := range entries {
		paths[i] = entries[i].Path
	}
	return paths
}

// IndexedDirectoryEntry extends DirectoryEntry with the per-path evidence
// projection served in index mode.
type IndexedDirectoryEntry struct {
	DirectoryEntry
	Evidence *IndexEvidence `json:"evidence,omitempty"`
}

// IndexedDirectoriesResponse is the JSON shape of
// GET /api/directories?...&index=1 in index mode.
type IndexedDirectoriesResponse struct {
	Path    string                  `json:"path"`
	Entries []IndexedDirectoryEntry `json:"entries"`
	Index   *IndexState             `json:"index,omitempty"` // last_run_at, entries, status
}
