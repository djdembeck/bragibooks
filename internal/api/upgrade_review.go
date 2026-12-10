package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bragibooks/bragibooks/internal/audio"
)

const upgradeReviewTTL = 15 * time.Minute

type UpgradeDecision struct {
	BookID             int64    `json:"book_id"`
	Queue              *bool    `json:"queue"`
	KeepBoth           bool     `json:"keep_both"`
	KeepBothName       *string  `json:"keep_both_name,omitempty"`
	KeepBothDirectory  *string  `json:"keep_both_directory,omitempty"`
	ReplaceCandidateID string   `json:"replace_candidate_id,omitempty"`
	RetireCandidateIDs []string `json:"retire_candidate_ids,omitempty"`
}

type UpgradeReview struct {
	Token            string                `json:"token"`
	Coverage         UpgradeReviewCoverage `json:"coverage"`
	QueueableBookIDs []int64               `json:"queueable_book_ids"`
	Books            []UpgradeReviewBook   `json:"books"`
}

type UpgradeReviewCoverage struct {
	Complete bool   `json:"complete"`
	State    string `json:"state"`
	Message  string `json:"message,omitempty"`
}

type UpgradeReviewBook struct {
	BookID                  int64                    `json:"book_id"`
	Title                   string                   `json:"title"`
	Source                  UpgradeReviewSource      `json:"source"`
	DestinationPath         string                   `json:"destination_path"`
	KeepBothDestinationPath string                   `json:"keep_both_destination_path,omitempty"`
	Candidates              []UpgradeReviewCandidate `json:"candidates"`
}

type UpgradeReviewCandidate struct {
	ID               string   `json:"id"`
	Path             string   `json:"path"`
	Evidence         []string `json:"evidence"`
	ExactDestination bool     `json:"exact_destination"`
	// Replaceable reports whether this exact-destination candidate may be
	// selected for replacement (D25/D34). A refused-occupant candidate (a
	// symlink, non-regular file, or an occupant outside every root) is an
	// exact collision the operator must resolve, but the review cannot
	// replace it: the confirmation loop skips revalidation for derived
	// candidates and the job would fail at RevalidateCandidate. The modal
	// hides Replace for ineligible occupants.
	Replaceable        bool                `json:"replaceable"`
	ProcessingEvidence *processingEvidence `json:"processing_evidence,omitempty"`
	Title              string              `json:"title,omitempty"`
	Authors            []string            `json:"authors,omitempty"`
	Narrators          []string            `json:"narrators,omitempty"`
	Codec              string              `json:"codec,omitempty"`
	AudioBitrateBPS    int64               `json:"audio_bitrate_bps,omitempty"`
	DurationSeconds    *float64            `json:"duration_seconds,omitempty"`
	SizeBytes          int64               `json:"size_bytes"`
	QualityPartial     bool                `json:"quality_partial"`
}

type processingEvidence struct {
	BragiBooks  bool   `json:"bragibooks,omitempty"`
	AudioAction string `json:"audio_action,omitempty"`
}

type UpgradeReviewSource struct {
	ProcessingEvidence *processingEvidence `json:"processing_evidence,omitempty"`
	Title              string              `json:"title,omitempty"`
	Authors            []string            `json:"authors,omitempty"`
	Narrators          []string            `json:"narrators,omitempty"`
	Codec              string              `json:"codec,omitempty"`
	AudioBitrateBPS    int64               `json:"audio_bitrate_bps,omitempty"`
	DurationSeconds    *float64            `json:"duration_seconds,omitempty"`
	SizeBytes          *int64              `json:"size_bytes,omitempty"`
	QualityPartial     bool                `json:"quality_partial"`
}

type candidateIdentity struct {
	ID           string                    `json:"id"`
	Path         string                    `json:"path"`
	Root         string                    `json:"root"`
	Identity     OutputFileIdentity        `json:"identity"`
	Exact        bool                      `json:"exact_destination,omitempty"`
	Evidence     []OutputCandidateEvidence `json:"evidence,omitempty"`
	RecoveryPath string                    `json:"recovery_path,omitempty"`
	// OutputRoot is the configured output root the lifecycle operation is
	// authorized against. It pins the candidate and its recovery path to
	// one root so a renamed path component cannot redirect a backup,
	// restore, or retire outside the authorized tree (C23).
	OutputRoot string `json:"output_root,omitempty"`
}

type upgradeJobAction struct {
	DestinationPath    string              `json:"destination_path"`
	OutputRootOverride string              `json:"output_root_override,omitempty"`
	PathFormatOverride string              `json:"path_format_override,omitempty"`
	BatchInputs        []string            `json:"batch_inputs,omitempty"`
	OutputRecoveryPath string              `json:"output_recovery_path,omitempty"`
	Replace            *candidateIdentity  `json:"replace,omitempty"`
	Retire             []candidateIdentity `json:"retire,omitempty"`
	// PublishedOutput is the durable publication evidence for this job's
	// output: the path the engine published at, recorded after publication
	// so a later recovery pass can identify the destination occupant as
	// this job's output instead of leaving it unverified (C03, C31).
	PublishedOutput string `json:"published_output,omitempty"`
	// PublishedIdentity is the stat identity of the published file, recorded
	// alongside PublishedOutput. A restart recovery only relocates a
	// destination occupant when the occupant's identity matches this binding,
	// so a later occupant the job did not publish is left in place (N06).
	PublishedIdentity *OutputFileIdentity `json:"published_identity,omitempty"`
	// SourceIdentities is the stat identity of each reviewed source file,
	// captured at review preparation and verified at confirmation. The worker
	// re-verifies it against the current source files before the engine runs,
	// so a source file replaced at the same path after review is refused
	// before it is processed (finding 9).
	SourceIdentities []OutputFileIdentity `json:"source_identities,omitempty"`
}

type upgradeRequestBinding struct {
	BookIDs         []int64  `json:"book_ids"`
	SrcDirs         []string `json:"src_dirs"`
	OutputProfileID *int64   `json:"output_profile_id"`
	// Reprocess marks a confirmation for POST /process/reprocess. That
	// request has one book and no src_dirs, so the destination overrides are
	// part of the identity a confirmation must repeat.
	Reprocess  bool   `json:"reprocess,omitempty"`
	OutputDir  string `json:"output_dir,omitempty"`
	PathFormat string `json:"path_format,omitempty"`
}

type upgradeReviewBookState struct {
	BookID         int64
	Destination    string
	KeepBothPath   string
	KeepBothFormat string
	Coverage       UpgradeReviewCoverage
	Candidates     map[string]candidateIdentity
}

type upgradeReviewState struct {
	Request      upgradeRequestBinding
	Reprocess    *upgradeReprocessState
	RunOpts      queueDestination
	Items        []queueBatchItem
	Destinations map[int64]string
	Findings     map[int64]*upgradeReviewBookState
	ReviewBooks  map[int64]*upgradeReviewBookState
	// SourceIdentities binds each book's reviewed source files to the stat
	// identity captured at review preparation. The path-only input check
	// cannot see a source file replaced at the SAME path, so the
	// confirmation re-stats the current inputs and compares against these
	// identities; a mismatch requires a new review instead of queueing
	// inputs the operator never reviewed.
	SourceIdentities map[int64][]OutputFileIdentity
	ExpiresAt        time.Time
	busy             bool
}

// upgradeReprocessState freezes the recorded run a reprocess review was built
// from. Confirmation re-resolves these paths instead of trusting the request
// body, so a review can never be replayed against different inputs.
type upgradeReprocessState struct {
	BookID       int64    `json:"book_id"`
	SrcPaths     []string `json:"src_paths"`
	CompletedDir string   `json:"completed_dir,omitempty"`
}

// upgradeReviewScope is the request identity and optional reprocess context
// carried into every preparation of a review, including refreshes.
type upgradeReviewScope struct {
	Binding   upgradeRequestBinding
	Reprocess *upgradeReprocessState
}

func requestBinding(req StartProcessingRequest) upgradeRequestBinding {
	binding := upgradeRequestBinding{
		BookIDs: append([]int64(nil), req.BookIDs...),
		SrcDirs: append([]string(nil), req.SrcDirs...),
	}
	if req.OutputProfileID != nil {
		binding.OutputProfileID = new(*req.OutputProfileID)
	}
	return binding
}

func sameRequestBinding(a, b upgradeRequestBinding) bool {
	if len(a.BookIDs) != len(b.BookIDs) || len(a.SrcDirs) != len(b.SrcDirs) {
		return false
	}
	for i := range a.BookIDs {
		if a.BookIDs[i] != b.BookIDs[i] {
			return false
		}
	}
	for i := range a.SrcDirs {
		if a.SrcDirs[i] != b.SrcDirs[i] {
			return false
		}
	}
	if a.OutputProfileID == nil || b.OutputProfileID == nil {
		if a.OutputProfileID != nil || b.OutputProfileID != nil {
			return false
		}
	} else if *a.OutputProfileID != *b.OutputProfileID {
		return false
	}
	return a.Reprocess == b.Reprocess && a.OutputDir == b.OutputDir && a.PathFormat == b.PathFormat
}

// upgradeReviewMaxSessions bounds the retained review sessions so a long
// uptime cannot accumulate unbounded per-session snapshots (C21). Expired
// sessions are swept on every access; when the cap is still reached after
// the sweep, the oldest non-busy session is evicted to make room.
const upgradeReviewMaxSessions = 64

// errUpgradeReviewFull reports that every retained review session is busy
// (D13): no slot is available, so the caller must return a retryable response
// instead of inserting an over-cap session. The refresh path rotates the
// existing session's token under the same lock and does not need a new slot.
var errUpgradeReviewFull = errors.New("upgrade review sessions are all busy; retry shortly")

// storeUpgradeReview stores a review session and returns its token. When the
// cap is reached after the expired sweep and every remaining session is busy,
// it returns errUpgradeReviewFull WITHOUT inserting a 65th session (D13):
// the caller maps that to a retryable status. The refresh path uses
// rotateUpgradeReviewToken, which swaps the token under the same lock.
func (h *Handler) storeUpgradeReview(state *upgradeReviewState) (string, error) {
	token := uuid.NewString()
	state.ExpiresAt = time.Now().Add(upgradeReviewTTL)
	h.upgradeReviewsMu.Lock()
	if h.upgradeReviews == nil {
		h.upgradeReviews = make(map[string]*upgradeReviewState)
	}
	now := time.Now()
	for oldToken, old := range h.upgradeReviews {
		if now.After(old.ExpiresAt) && !old.busy {
			delete(h.upgradeReviews, oldToken)
		}
	}
	if len(h.upgradeReviews) >= upgradeReviewMaxSessions {
		var oldestToken string
		var oldestExpires time.Time
		for oldToken, old := range h.upgradeReviews {
			if old.busy {
				continue
			}
			if oldestToken == "" || old.ExpiresAt.Before(oldestExpires) {
				oldestToken, oldestExpires = oldToken, old.ExpiresAt
			}
		}
		if oldestToken == "" {
			h.upgradeReviewsMu.Unlock()
			return "", errUpgradeReviewFull
		}
		delete(h.upgradeReviews, oldestToken)
	}
	h.upgradeReviews[token] = state
	h.upgradeReviewsMu.Unlock()
	return token, nil
}

// rotateUpgradeReviewToken atomically replaces an existing session's token
// with a NEW one and stores the fresh state under it. The old token is
// deleted in the same critical section, so a stale retry carrying the old
// token can never queue the refreshed (changed) inputs: only the client that
// receives the new token can confirm. Deleting the old token frees its slot,
// so the insert never exceeds the session cap.
func (h *Handler) rotateUpgradeReviewToken(oldToken string, state *upgradeReviewState) (string, bool) {
	h.upgradeReviewsMu.Lock()
	defer h.upgradeReviewsMu.Unlock()
	if h.upgradeReviews == nil {
		return "", false
	}
	if _, exists := h.upgradeReviews[oldToken]; !exists {
		return "", false
	}
	delete(h.upgradeReviews, oldToken)
	token := uuid.NewString()
	h.upgradeReviews[token] = state
	return token, true
}

func queueableBookIDs(items []queueBatchItem) []int64 {
	ids := make([]int64, 0, len(items))
	seen := make(map[int64]struct{}, len(items))
	for _, item := range items {
		if _, ok := seen[item.BookID]; ok {
			continue
		}
		seen[item.BookID] = struct{}{}
		ids = append(ids, item.BookID)
	}
	return ids
}

func (h *Handler) prepareUpgradeReview(ctx context.Context, scope upgradeReviewScope, runOpts queueDestination, queueQue audio.QueueSnapshot, items []queueBatchItem, forceReview map[int64]bool) (*upgradeReviewState, *UpgradeReview, error) {
	index := h.svc.OutputIndexSvc
	if index == nil || !index.Enabled() {
		return nil, nil, nil
	}
	h.svc.ProcessingSvc.setOutputIndexService(index)
	state := &upgradeReviewState{
		Request:          scope.Binding,
		Reprocess:        scope.Reprocess,
		RunOpts:          runOpts,
		Items:            make([]queueBatchItem, 0, len(items)),
		Destinations:     make(map[int64]string, len(items)),
		Findings:         make(map[int64]*upgradeReviewBookState, len(items)),
		ReviewBooks:      make(map[int64]*upgradeReviewBookState),
		SourceIdentities: make(map[int64][]OutputFileIdentity, len(items)),
	}
	forced := forceReview
	if forced == nil {
		forced = map[int64]bool{}
	}
	responseBooks := make(map[int64]UpgradeReviewBook)
	coverageParts := make([]UpgradeReviewCoverage, 0, len(items))
	batchInputs := allUpgradeInputPaths(items)
	planned := make([]struct {
		bookID int64
		path   string
	}, 0, len(items))
	// One index snapshot for the whole batch: the rows are loaded and
	// decoded once, and every book matches its query against the same
	// snapshot instead of re-querying the index per book (C12). The coverage
	// status is captured alongside the rows (D14): a scan committing a
	// matching copy between the two reads would leave a complete status over
	// a snapshot missing that copy, so the coverage is re-read after the
	// load and downgraded when the generation changed during it — the same
	// downgrade FindCandidates applies when coverage changed during its
	// read.
	// The coverage status is read BEFORE the rows (C1): a scan committing
	// during the load can let both status reads agree on a new complete
	// status while the snapshot still misses the copies that scan indexed,
	// so the status is read again AFTER the load and downgraded when the
	// generation changed during it — the same bracket-and-downgrade
	// FindCandidates applies when coverage changed during its read.
	snapshotStatus := index.Status()
	snapshot, snapErr := index.loadIndexSnapshot(ctx)
	if snapErr != nil {
		return nil, nil, fmt.Errorf("load output index snapshot: %w", snapErr)
	}
	// A scan committing between the pre-read status and this post-read would
	// leave a complete status over a snapshot missing that copy (C1): the
	// status is re-read and downgraded when the generation changed during
	// the load, the same downgrade FindCandidates applies when coverage
	// changed during its read.
	if latest := index.Status(); latest.Generation != snapshotStatus.Generation || latest.Status != snapshotStatus.Status {
		if latest.Status == "complete" {
			for i := range latest.Roots {
				latest.Roots[i].Status = "incomplete"
				latest.Roots[i].Detail = "Output coverage changed during the candidate lookup. Retry the query."
			}
		}
		snapshotStatus = latest
	}
	// An unreadable payload drops identity evidence for its root (D29): the
	// row stays available for path matching, but the root's coverage is
	// carried as incomplete so the batch cannot bypass review or authorize
	// separate-copy retirement on it.
	for _, root := range snapshot.unreadableRoots {
		markOutputCoverageIncomplete(&snapshotStatus, root, "An indexed metadata snapshot could not be read.")
	}
	if len(snapshot.unreadableRoots) > 0 {
		snapshotStatus.Status = summarizeOutputRootStatuses(snapshotStatus.Roots)
	}
	for itemIndex, originalItem := range items {
		item := originalItem
		itemOpts := runOpts
		if item.ArchivedInputs != nil {
			itemOpts.ArchivedInputs = item.ArchivedInputs
		}
		snap, args, _, err := h.svc.ProcessingSvc.buildQueueArgs(item.BookID, item.SrcPaths, itemOpts, queueQue)
		if err != nil {
			return nil, nil, err
		}
		item.ExpectedArgs = args
		if item.BookID <= 0 || snap == nil {
			state.Items = append(state.Items, item)
			continue
		}
		preview, err := h.previewForUpgrade(ctx, snap.Snapshot.toSupplied(), args.OutputScheme)
		if err != nil {
			return nil, nil, fmt.Errorf("preview book %d: %w", item.BookID, err)
		}
		if preview.Engine != args.Snapshot.Engine {
			return nil, nil, fmt.Errorf("preview book %d used an engine identity different from its queued snapshot", item.BookID)
		}
		if preview.RelativePath == "" || filepath.IsAbs(preview.RelativePath) {
			return nil, nil, fmt.Errorf("preview book %d returned an invalid output path", item.BookID)
		}
		destination, err := filepath.Abs(filepath.Join(args.OutputDir, filepath.FromSlash(preview.RelativePath)))
		if err != nil {
			return nil, nil, fmt.Errorf("resolve preview path for book %d: %w", item.BookID, err)
		}
		destination = filepath.Clean(destination)
		for _, prior := range planned {
			if sameUpgradePath(destination, prior.path) {
				return nil, nil, fmt.Errorf("%w: books %d and %d resolve to %s", errUpgradeDestinationCollision, prior.bookID, item.BookID, destination)
			}
		}
		planned = append(planned, struct {
			bookID int64
			path   string
		}{item.BookID, destination})
		state.Destinations[item.BookID] = destination

		// Capture the reviewed source files' stat identity NOW, while the
		// source is still the one the operator is about to review. The
		// path-only input check (sameUpgradeInputPaths) compares path
		// strings, so a source file replaced at the SAME path after review
		// would pass it while the refreshed comparison still reads the saved
		// source metadata. Recording the identity lets the confirmation
		// re-stat the current inputs and require a new review on mismatch.
		//
		// A track that disappears or cannot be stat'ed makes the binding
		// unavailable, and the review is NOT issued for that book: the
		// confirmation's sameSourceIdentities skips a missing map entry, so a
		// review without a binding would carry nothing for the worker to
		// verify (finding 4849278880). Refusing the review until the inputs
		// can be bound keeps every queued action identity-bound.
		identities, ok := captureSourceIdentities(item.SrcPaths)
		if !ok {
			return nil, nil, fmt.Errorf("book %d source files cannot be bound to a review; start a new review when the inputs are readable", item.BookID)
		}
		state.SourceIdentities[item.BookID] = identities

		metadata := snap.Snapshot.toSupplied()
		query := OutputIndexQuery{
			DestinationPath: destination,
			Titles:          []string{snap.Snapshot.Title}, Authors: append([]string(nil), snap.Snapshot.Authors...),
			Narrators: append([]string(nil), snap.Snapshot.Narrators...),
		}
		if metadata.ASIN != nil {
			query.ASINs = []string{*metadata.ASIN}
		}
		if metadata.BookID != nil {
			query.AudiobookDBBookIDs = []string{*metadata.BookID}
		}
		if metadata.ReleaseID != nil {
			query.AudiobookDBReleaseIDs = []string{*metadata.ReleaseID}
		}
		sourceMetadata, _ := loadSourceMetadataSnapshot(h.svc.DB, item.BookID)
		appendCompleteSourceQueryValues(&query, sourceMetadata)
		found := index.matchCandidates(snapshot, query)
		// The per-run destination may sit outside the configured roots
		// (an explicit reprocess output_dir override, a profile root that
		// is not indexed). That is a direct collision the operator must
		// resolve, not a request error: it makes this book's library
		// coverage incomplete and disables separate-copy retirement for
		// it, while keep-both and skip stay reachable (C14).
		coverage := upgradeCoverage(snapshotStatus)
		if !outputDestinationCovered(destination, snapshotStatus.Roots) {
			coverage.Complete = false
			coverage.State = "incomplete"
			coverage.Message = appendOutputDetail(coverage.Message, "The planned destination is outside the indexed output roots.")
		}
		coverageParts = append(coverageParts, coverage)
		bookState := &upgradeReviewBookState{
			BookID: item.BookID, Destination: destination, Coverage: coverage,
			Candidates: make(map[string]candidateIdentity, len(found.Candidates)),
		}
		// A destination occupant must never hide behind a stale or
		// incomplete scan: point-index it so the review sees the real file
		// (C18). A symlink or non-regular occupant is refused for
		// replacement (C24), and an out-of-root destination is a direct
		// collision (C14); neither error aborts the review, so the
		// operator can choose another filename, keep both, or skip.
		occupant, occupantErr := index.ensureDestinationCandidate(ctx, destination)
		if occupantErr != nil {
			coverage.Complete = false
			coverage.State = "incomplete"
			coverage.Message = appendOutputDetail(coverage.Message, occupantErr.Error())
		}
		// The live destination result is authoritative (D27, D35): drop the
		// batch snapshot's exact matches for this destination before the
		// live verdict is applied, so a stale row (a directory that replaced
		// an indexed audiobook, or a changed file) can never be presented
		// as the current occupant. Candidates at other paths stay. The
		// dropped matches' evidence is carried onto the live occupant so the
		// review still reports why the destination matched the query.
		// The dropped matches' evidence is carried onto the live occupant
		// ONLY when the snapshot row's identity matches the live occupant's
		// (C3): a file replaced before the review shows only its own probe
		// evidence, never the old file's match evidence.
		var occupantEvidence []OutputCandidateEvidence
		var occupantEvidenceIdentity OutputFileIdentity
		occupantEvidenceBound := false
		filtered := found.Candidates[:0]
		for _, existing := range found.Candidates {
			if sameUpgradePath(existing.Path, destination) {
				if !occupantEvidenceBound {
					occupantEvidence = append(occupantEvidence, existing.Evidence...)
					occupantEvidenceIdentity = existing.Identity
					occupantEvidenceBound = true
				}
				continue
			}
			filtered = append(filtered, existing)
		}
		found.Candidates = filtered
		if occupant != nil {
			// Point-indexing a destination invalidates root coverage; the
			// pre-point-index snapshot status would report the stale
			// complete state, so re-read after the point index. The live
			// exact occupant must NEVER erase the snapshot's incomplete
			// verdict (C2): the live re-read only refreshes the coverage
			// when the snapshot was already complete, so a snapshot computed
			// over unreadable rows stays incomplete and cannot authorize
			// separate-copy retirement off the live match.
			liveCoverage := upgradeCoverage(index.Status())
			if coverage.Complete {
				coverage = liveCoverage
			}
			if !outputDestinationCovered(destination, snapshotStatus.Roots) {
				coverage.Complete = false
				coverage.State = "incomplete"
				coverage.Message = appendOutputDetail(coverage.Message, "The planned destination is outside the indexed output roots.")
			}
			if occupantErr != nil {
				coverage.Complete = false
				coverage.State = "incomplete"
				coverage.Message = appendOutputDetail(coverage.Message, occupantErr.Error())
			}
			live := *occupant
			if len(occupantEvidence) > 0 && sameOutputIdentity(occupantEvidenceIdentity, occupant.Identity) {
				live.Evidence = mergeOutputEvidence(occupantEvidence, occupant.Evidence)
			}
			found.Candidates = append(found.Candidates, live)
		}
		// Store the FINAL per-book coverage whether or not the lookup
		// returned a candidate (D15): a destination-inspection failure with
		// no candidate must not leave the earlier complete entry in
		// coverageParts while the per-book coverage is incomplete — the
		// modal would then enable retirement off batch coverage while the
		// API rejects it per book.
		coverageParts[len(coverageParts)-1] = coverage
		bookState.Coverage = coverage
		// A refused occupant (symlink, non-regular, or outside every root)
		// is still a direct collision the operator must resolve: represent
		// it as an exact collision candidate so Keep both and Skip are
		// offered and the default action is safe, instead of leaving the
		// review with no exact candidate and a doomed "Process new file"
		// default (N05).
		if occupantErr != nil && occupant == nil {
			if identity, inRoot, statErr := index.statRefusedDestination(destination); statErr == nil {
				refused := OutputCandidate{
					ID:       refusedOccupantCandidateID(destination),
					Path:     destination,
					Identity: identity,
					Size:     identity.Size,
					Evidence: []OutputCandidateEvidence{{
						Type: "destination_path", Value: destination,
						Detail: "The planned destination is occupied by a file this review cannot replace.",
					}},
				}
				if inRoot {
					refused.Root = index.outputRootForPath(destination)
				}
				found.Candidates = append(found.Candidates, refused)
			}
		}
		reviewCandidates := make([]UpgradeReviewCandidate, 0, len(found.Candidates))
		for _, candidate := range found.Candidates {
			exact := hasOutputEvidence(candidate.Evidence, "destination_path")
			if !exact {
				exact = sameUpgradePath(candidate.Path, destination)
			}
			identity := candidateIdentity{
				ID: candidate.ID, Path: candidate.Path, Root: candidate.Root,
				Identity: candidate.Identity, Exact: exact,
				Evidence:   append([]OutputCandidateEvidence(nil), candidate.Evidence...),
				OutputRoot: index.outputRootForPath(candidate.Path),
			}
			bookState.Candidates[candidate.ID] = identity
			reviewCandidates = append(reviewCandidates, upgradeCandidateView(candidate, exact))
		}
		state.Findings[item.BookID] = bookState
		item.Upgrade = &upgradeJobAction{DestinationPath: destination, BatchInputs: append([]string(nil), batchInputs...)}
		items[itemIndex] = item
		state.Items = append(state.Items, item)
		if len(found.Candidates) == 0 && coverage.Complete && !forced[item.BookID] {
			continue
		}
		state.ReviewBooks[item.BookID] = bookState
		responseBooks[item.BookID] = UpgradeReviewBook{
			BookID: item.BookID, Title: snap.Snapshot.Title,
			Source:          h.upgradeSourceDetails(item.BookID, metadata),
			DestinationPath: destination, Candidates: reviewCandidates,
		}
	}
	for _, item := range state.Items {
		bookID := item.BookID
		bookState := state.ReviewBooks[bookID]
		if bookState == nil {
			continue
		}
		hasExact := false
		for _, candidate := range bookState.Candidates {
			hasExact = hasExact || candidate.Exact
		}
		if !hasExact || item.ExpectedArgs == nil || item.ExpectedArgs.Snapshot == nil {
			continue
		}
		taken := make(map[string]bool, len(state.Destinations)+len(batchInputs)+len(state.ReviewBooks))
		for _, path := range state.Destinations {
			taken[upgradePathKey(path)] = true
		}
		for _, path := range batchInputs {
			taken[upgradePathKey(path)] = true
		}
		for _, otherItem := range state.Items {
			if other := state.ReviewBooks[otherItem.BookID]; other != nil && other.KeepBothPath != "" {
				taken[upgradePathKey(other.KeepBothPath)] = true
			}
		}
		path, format := h.findKeepBothDestination(ctx, item.ExpectedArgs.Snapshot.Snapshot.toSupplied(), item.ExpectedArgs.OutputScheme, bookState.Destination, item.ExpectedArgs.OutputDir, taken, item.ExpectedArgs.Snapshot.Engine)
		bookState.KeepBothPath, bookState.KeepBothFormat = path, format
		book := responseBooks[bookID]
		book.KeepBothDestinationPath = path
		responseBooks[bookID] = book
	}
	if len(state.ReviewBooks) == 0 {
		return state, nil, nil
	}
	books := make([]UpgradeReviewBook, 0, len(state.ReviewBooks))
	for _, item := range state.Items {
		if book, ok := responseBooks[item.BookID]; ok {
			books = append(books, book)
		}
	}
	return state, &UpgradeReview{
		Coverage: combineUpgradeCoverage(coverageParts), QueueableBookIDs: queueableBookIDs(state.Items), Books: books,
	}, nil
}

func (h *Handler) previewForUpgrade(ctx context.Context, metadata audio.SuppliedMetadata, pathFormat string) (*audio.JobPreviewResponse, error) {
	slots := h.previewSemaphore()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return nil, errors.New("too many concurrent engine previews; retry shortly")
	}
	previewCtx, cancel := context.WithTimeout(ctx, enginePreviewDeadline)
	defer cancel()
	return h.svc.ProcessingSvc.proc.Preview(previewCtx, metadata, pathFormat)
}

func validateKeepBothName(raw string) error {
	name := keepBothStem(raw)
	if name == "" || name == "." || name == ".." || filepath.IsAbs(name) {
		return errors.New("enter a single filename")
	}
	if strings.ContainsAny(name, `/\\{}<>:"|?*`) {
		return errors.New("use a filename without path separators, braces, or prohibited characters")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("use a filename without control characters")
		}
	}
	return nil
}

func keepBothStem(raw string) string {
	name := strings.TrimSpace(raw)
	if strings.HasSuffix(strings.ToLower(name), ".m4b") {
		return strings.TrimSpace(name[:len(name)-4])
	}
	return name
}

type namedUpgradeOutput struct{ path, format string }

func (h *Handler) previewNamedKeepBoth(ctx context.Context, args *jobArgs, destination, rawName, selectedDirectory string) (namedUpgradeOutput, error) {
	stem := keepBothStem(rawName)
	file := stem + ".m4b"
	if err := audio.ValidateRelativeOutputOverride(file); err != nil {
		return namedUpgradeOutput{}, fmt.Errorf("choose a different output name: %w", err)
	}
	if selectedDirectory != "" {
		metadata := args.Snapshot.Snapshot.toSupplied()
		preview, err := h.previewForUpgrade(ctx, metadata, file)
		if err != nil {
			return namedUpgradeOutput{}, fmt.Errorf("preview custom output name: %w", err)
		}
		if preview.Engine != args.Snapshot.Engine {
			return namedUpgradeOutput{}, errors.New("the output engine changed; start processing again")
		}
		rel := filepath.Clean(filepath.FromSlash(preview.RelativePath))
		if rel != file || filepath.IsAbs(preview.RelativePath) {
			return namedUpgradeOutput{}, errors.New("the output engine cannot use that filename directly in the selected folder; choose another name")
		}
		if err := audio.ValidateRelativeOutputOverride(rel); err != nil {
			return namedUpgradeOutput{}, fmt.Errorf("choose a different output name: %w", err)
		}
		return namedUpgradeOutput{path: filepath.Join(selectedDirectory, rel), format: file}, nil
	}
	plannedRel, err := filepath.Rel(args.OutputDir, destination)
	if err != nil || plannedRel == ".." || strings.HasPrefix(plannedRel, ".."+string(filepath.Separator)) {
		return namedUpgradeOutput{}, errors.New("the reviewed folder is no longer available; start processing again")
	}
	want := filepath.Join(filepath.Dir(plannedRel), file)
	metadata := args.Snapshot.Snapshot.toSupplied()
	format := strings.TrimRight(audio.NormalizeEnginePathFormat(strings.TrimSpace(args.OutputScheme)), "/")
	for {
		var prefix string
		if last := strings.LastIndexByte(format, '/'); last >= 0 {
			prefix = format[:last+1]
		}
		candidateFormat := prefix + file
		if err := audio.ValidateRelativeOutputOverride(candidateFormat); err != nil {
			return namedUpgradeOutput{}, fmt.Errorf("choose a different output name: %w", err)
		}
		preview, err := h.previewForUpgrade(ctx, metadata, candidateFormat)
		if err != nil {
			return namedUpgradeOutput{}, fmt.Errorf("preview custom output name: %w", err)
		}
		if preview.Engine != args.Snapshot.Engine {
			return namedUpgradeOutput{}, errors.New("the output engine changed; start processing again")
		}
		if filepath.FromSlash(preview.RelativePath) == want {
			return namedUpgradeOutput{path: filepath.Join(args.OutputDir, want), format: candidateFormat}, nil
		}
		if prefix == "" || filepath.Base(filepath.FromSlash(preview.RelativePath)) != file {
			return namedUpgradeOutput{}, errors.New("the output engine cannot use that filename in the reviewed folder; choose another name")
		}
		// Empty trailing token segments can disappear in the normal preview,
		// making an earlier segment the filename. Try that segment next.
		format = strings.TrimRight(prefix, "/")
	}
}

func upgradePathKey(path string) string {
	return resolveOutputPath(filepath.Clean(path))
}

// refusedOccupantCandidateID derives a stable, distinct candidate identity for
// a planned destination whose occupant ensureDestinationCandidate refused
// (symlink, non-regular, or outside every root). The id is derived from the
// destination path so a review and its confirmation reconcile to the same
// candidate without a database row (N05).
func refusedOccupantCandidateID(destination string) string {
	return "refused-occupant-" + upgradePathKey(destination)
}

// isRefusedOccupantCandidateID reports whether a candidate id is a derived
// refused-occupant candidate rather than an indexed row. Derived candidates
// have no database row and are re-derived from the live destination on every
// review preparation, so the confirmation reconcile loop must not revalidate
// them through the index (N05).
func isRefusedOccupantCandidateID(id string) bool {
	return strings.HasPrefix(id, "refused-occupant-")
}

func (h *Handler) findKeepBothDestination(ctx context.Context, metadata audio.SuppliedMetadata, scheme, destination, root string, taken map[string]bool, engine audio.EngineIdentity) (string, string) {
	originalRel, err := filepath.Rel(root, destination)
	if err != nil || originalRel == ".." || strings.HasPrefix(originalRel, ".."+string(filepath.Separator)) {
		return "", ""
	}
	originalParent := filepath.Dir(filepath.Clean(originalRel))
	baseFormat := audio.NormalizeEnginePathFormat(strings.TrimSpace(scheme))
	for attempt := range 100 {
		suffix := " (new)"
		if attempt > 0 {
			suffix = fmt.Sprintf(" (%d)", attempt+1)
		}
		format := baseFormat + suffix
		preview, previewErr := h.previewForUpgrade(ctx, metadata, format)
		if previewErr != nil || preview.Engine != engine || preview.RelativePath == "" || filepath.IsAbs(preview.RelativePath) {
			return "", ""
		}
		rel := filepath.Clean(filepath.FromSlash(preview.RelativePath))
		if filepath.Dir(rel) != originalParent || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", ""
		}
		path, absErr := filepath.Abs(filepath.Join(root, rel))
		if absErr != nil {
			return "", ""
		}
		path = filepath.Clean(path)
		resolvedRoot, rootErr := filepath.Abs(root)
		resolvedRel, relErr := filepath.Rel(resolvedRoot, path)
		if rootErr != nil || relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
			return "", ""
		}
		if taken[upgradePathKey(path)] {
			continue
		}
		if _, statErr := os.Lstat(path); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		return path, format
	}
	return "", ""
}

func upgradeCoverage(status OutputIndexStatus) UpgradeReviewCoverage {
	coverage := UpgradeReviewCoverage{Complete: status.Status == "complete", State: status.Status}
	if status.Detail != "" {
		coverage.Message = status.Detail
	}
	if coverage.Message == "" {
		var details []string
		for _, root := range status.Roots {
			if root.Status != "complete" && root.Detail != "" {
				details = append(details, root.Root+": "+root.Detail)
			}
		}
		coverage.Message = strings.Join(details, "; ")
	}
	return coverage
}

func combineUpgradeCoverage(parts []UpgradeReviewCoverage) UpgradeReviewCoverage {
	if len(parts) == 0 {
		return UpgradeReviewCoverage{Complete: false, State: "incomplete", Message: "No complete output scan is available."}
	}
	combined := UpgradeReviewCoverage{Complete: true, State: "complete"}
	priority := map[string]int{"complete": 0, "stale": 1, "incomplete": 2, "queued": 3, "running": 4, "failed": 5, "disabled": 6}
	messages := make([]string, 0)
	for _, part := range parts {
		if !part.Complete {
			combined.Complete = false
			if priority[part.State] > priority[combined.State] {
				combined.State = part.State
			}
		}
		if part.Message != "" && !slicesContains(messages, part.Message) {
			messages = append(messages, part.Message)
		}
	}
	combined.Message = strings.Join(messages, "; ")
	return combined
}

func appendCompleteSourceQueryValues(query *OutputIndexQuery, source *audio.SourceMetadata) {
	if source == nil || !sourceMetadataComplete(source) {
		return
	}
	appendField := func(target *[]string, key string) {
		for _, value := range completeFieldValues(source, key) {
			value = strings.TrimSpace(value)
			if value != "" && !slicesContains(*target, value) {
				*target = append(*target, value)
			}
		}
	}
	appendField(&query.ASINs, audio.FieldASIN)
	appendField(&query.AudiobookDBBookIDs, audio.FieldAudiobookdbBookID)
	appendField(&query.AudiobookDBReleaseIDs, audio.FieldAudiobookdbReleaseID)
	appendField(&query.Titles, audio.FieldTitle)
	appendField(&query.Authors, audio.FieldAuthor)
	appendField(&query.Narrators, audio.FieldNarrator)
}

// mergeOutputEvidence combines the batch snapshot's evidence for a
// destination with the live occupant's own evidence, deduplicating by
// (type, value). The live result is authoritative for identity and path;
// the snapshot evidence explains why the destination matched the query
// (D27/D35 carry-over).
func mergeOutputEvidence(snapshotEvidence, liveEvidence []OutputCandidateEvidence) []OutputCandidateEvidence {
	merged := make([]OutputCandidateEvidence, 0, len(snapshotEvidence)+len(liveEvidence))
	seen := make(map[[2]string]bool, len(snapshotEvidence)+len(liveEvidence))
	for _, item := range append(append([]OutputCandidateEvidence(nil), snapshotEvidence...), liveEvidence...) {
		key := [2]string{item.Type, item.Value}
		if seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, item)
	}
	return merged
}

func hasOutputEvidence(evidence []OutputCandidateEvidence, typ string) bool {
	for _, item := range evidence {
		if item.Type == typ {
			return true
		}
	}
	return false
}

func evidenceMessages(evidence []OutputCandidateEvidence) []string {
	messages := make([]string, 0, len(evidence))
	for _, item := range evidence {
		var message string
		switch item.Type {
		case "destination_path":
			message = "Exact planned destination"
		case "asin":
			message = "ASIN match: " + item.Value
		case "audiobookdb_book_id":
			message = "AudiobookDB book ID match: " + item.Value
		case "audiobookdb_release_id":
			message = "AudiobookDB release ID match: " + item.Value
		case "title_author_suggestion":
			message = "Title/author suggestion: " + item.Value
		case "title_narrator_suggestion":
			message = "Title/narrator suggestion: " + item.Value
		case "title_suggestion":
			message = "Title suggestion: " + item.Value
		default:
			message = item.Type + ": " + item.Value
		}
		if message != "" {
			messages = append(messages, message)
		}
	}
	return messages
}

func firstNonEmptyTag(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func upgradeProcessingEvidence(metadata *audio.SourceMetadata) *processingEvidence {
	if metadata == nil || metadata.SourceKind != "file" || metadata.FilesTotal != 1 || metadata.FilesProbed != 1 ||
		metadata.Truncated || metadata.Degraded || len(metadata.Files) != 1 || metadata.Files[0].Error != "" ||
		len(metadata.RawTags) != 1 || metadata.RawTags[0].File != metadata.Files[0].File {
		return nil
	}
	tags := metadata.RawTags[0].Tags
	if tags == nil {
		return nil
	}
	value := func(namespace, name string) string {
		return firstNonEmptyTag(strings.TrimSpace(tags["----:"+namespace+":"+name]), strings.TrimSpace(tags[name]))
	}
	action := func(raw string) string {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "stream_copy":
			return "stream_copy"
		case "transcode":
			return "transcode"
		default:
			return ""
		}
	}
	bragiProcessor := strings.EqualFold(value("com.bragibooks", "bragibooks_caller"), "BragiBooks")
	legacyProcessor := strings.EqualFold(value("org.bragibooks", "bragibooks_processor"), "BragiBooks")
	legacyAction := action(value("org.bragibooks", "bragibooks_audio_action"))
	// A valid engine stamp is authoritative for the audio operation, while
	// the caller's custom processor atom independently identifies BragiBooks.
	if strings.EqualFold(value("org.m4b-merge", "m4b_merge_processor"), "m4b-merge") {
		if a := action(value("org.m4b-merge", "m4b_merge_audio_action")); a != "" {
			return &processingEvidence{BragiBooks: bragiProcessor || (legacyProcessor && legacyAction != ""), AudioAction: a}
		}
	}
	if legacyProcessor && legacyAction != "" {
		return &processingEvidence{BragiBooks: true, AudioAction: legacyAction}
	}
	if bragiProcessor {
		return &processingEvidence{BragiBooks: true}
	}
	return nil
}

func upgradeCandidateView(candidate OutputCandidate, exact bool) UpgradeReviewCandidate {
	// Replaceability is represented separately from collision status
	// (D25/D34): an exact-destination candidate is replaceable only when it
	// is an indexed row the confirmation loop can revalidate. A derived
	// refused-occupant candidate has no database row, so it is never
	// replaceable.
	replaceable := exact && !isRefusedOccupantCandidateID(candidate.ID)
	view := UpgradeReviewCandidate{
		ID: candidate.ID, Path: candidate.Path, Evidence: evidenceMessages(candidate.Evidence),
		ExactDestination: exact, Replaceable: replaceable, Codec: candidate.Codec, AudioBitrateBPS: candidate.AudioBitrateBPS,
		DurationSeconds: candidate.DurationSeconds, SizeBytes: candidate.Size,
		ProcessingEvidence: upgradeProcessingEvidence(candidate.Metadata),
	}
	if candidate.Metadata == nil {
		view.QualityPartial = true
	} else {
		view.QualityPartial = !sourceMetadataComplete(candidate.Metadata)
		view.Title = strings.Join(completeFieldValues(candidate.Metadata, audio.FieldTitle), ", ")
		view.Authors = append([]string(nil), completeFieldValues(candidate.Metadata, audio.FieldAuthor)...)
		view.Narrators = append([]string(nil), completeFieldValues(candidate.Metadata, audio.FieldNarrator)...)
	}
	if candidate.Codec == "" || candidate.AudioBitrateBPS == 0 || candidate.DurationSeconds == nil {
		view.QualityPartial = true
	}
	return view
}

func (h *Handler) upgradeSourceDetails(bookID int64, fallback audio.SuppliedMetadata) UpgradeReviewSource {
	metadata, _ := loadSourceMetadataSnapshot(h.svc.DB, bookID)
	view := UpgradeReviewSource{QualityPartial: true}
	if metadata == nil {
		view.Title = fallback.Title
		view.Authors = append([]string(nil), fallback.Authors...)
		view.Narrators = append([]string(nil), fallback.Narrators...)
		return view
	}
	view.Title = strings.Join(completeFieldValues(metadata, audio.FieldTitle), ", ")
	view.Authors = append([]string(nil), completeFieldValues(metadata, audio.FieldAuthor)...)
	view.Narrators = append([]string(nil), completeFieldValues(metadata, audio.FieldNarrator)...)
	view.ProcessingEvidence = upgradeProcessingEvidence(metadata)
	view.QualityPartial = !sourceMetadataComplete(metadata)

	codecs := make([]string, 0, len(metadata.Files))
	seenCodecs := make(map[string]bool, len(metadata.Files))
	var (
		duration        float64
		size            int64
		knownSizes      int
		knownDurations  int
		weightedBitrate float64
		bitrateDuration float64
	)
	for _, file := range metadata.Files {
		if file.Error != "" {
			view.QualityPartial = true
			continue
		}
		if codec := strings.TrimSpace(file.Codec); codec != "" {
			if !seenCodecs[codec] {
				seenCodecs[codec] = true
				codecs = append(codecs, codec)
			}
		} else {
			view.QualityPartial = true
		}
		if file.SizeBytes > 0 {
			size += file.SizeBytes
			knownSizes++
		} else {
			view.QualityPartial = true
		}
		if file.DurationSeconds > 0 {
			duration += file.DurationSeconds
			knownDurations++
		} else {
			view.QualityPartial = true
		}
		if file.AudioBitrateBPS > 0 && file.DurationSeconds > 0 {
			weightedBitrate += float64(file.AudioBitrateBPS) * file.DurationSeconds
			bitrateDuration += file.DurationSeconds
		} else {
			view.QualityPartial = true
		}
	}
	if metadata.FilesTotal == 0 || metadata.FilesProbed < metadata.FilesTotal || metadata.FilesProbed != len(metadata.Files) {
		view.QualityPartial = true
	}
	if len(codecs) > 0 {
		view.Codec = strings.Join(codecs, ", ")
	}
	if bitrateDuration > 0 {
		view.AudioBitrateBPS = int64(weightedBitrate / bitrateDuration)
	}
	if knownDurations > 0 {
		if metadata.DurationSeconds > 0 {
			duration = metadata.DurationSeconds
		}
		view.DurationSeconds = &duration
	}
	if knownSizes > 0 {
		view.SizeBytes = &size
	}
	if knownSizes != len(metadata.Files) || knownDurations != len(metadata.Files) || bitrateDuration <= 0 || len(codecs) == 0 {
		view.QualityPartial = true
	}
	return view
}

// upgradeConfirmRequest is one confirmation against a stored review. A queue
// batch rebuilds its items from the original book_ids/src_dirs; a reprocess
// replays the recorded run frozen in the review state.
type upgradeConfirmRequest struct {
	Token     string
	Decisions []UpgradeDecision
	Binding   upgradeRequestBinding
	Items     func(state *upgradeReviewState) ([]queueBatchItem, int, string)
	BatchID   string
}

func (h *Handler) confirmProcessing(w http.ResponseWriter, r *http.Request, req StartProcessingRequest) {
	h.confirmUpgradeReview(w, r, upgradeConfirmRequest{
		Token:     req.UpgradeReviewToken,
		Decisions: req.UpgradeDecisions,
		Binding:   requestBinding(req),
		Items: func(state *upgradeReviewState) ([]queueBatchItem, int, string) {
			items, status, message := h.confirmQueueInputs(r, req, state)
			return items, status, message
		},
		BatchID: uuid.NewString(),
	})
}

// confirmQueueInputs resolves a confirmation's batch inputs with the SAME
// per-item policy the initial queue request applies (D16): each requested
// book's source is scanned for audio, and a book whose source stopped
// yielding audio (the run moved the files into the completed directory)
// resolves its verified archived inputs through queuedFallbackInputs,
// exactly as the queue pre-pass does. The result is the FULL batch — every
// requested book, archived inputs for the books whose source vanished, the
// current source scan for the others — so a confirmation never queues a
// partial batch under the original multi-book request (whole-batch rule):
// a book that resolves from neither its source nor a verified archive is a
// whole-batch failure, never a silent book drop.
func (h *Handler) confirmQueueInputs(r *http.Request, req StartProcessingRequest, state *upgradeReviewState) ([]queueBatchItem, int, string) {
	if len(req.BookIDs) == 0 {
		return nil, http.StatusBadRequest, "book_ids is required"
	}
	if len(req.SrcDirs) == 0 {
		return nil, http.StatusBadRequest, "src_dirs is required"
	}
	queueQue := h.svc.ProcessingSvc.proc.QueueSnapshot()
	items := make([]queueBatchItem, 0, len(req.BookIDs))
	seen := make(map[int64]bool, len(req.BookIDs))
	for i, bookID := range req.BookIDs {
		if bookID > 0 {
			if seen[bookID] {
				return nil, http.StatusBadRequest, fmt.Sprintf("book %d appears more than once in the batch", bookID)
			}
			seen[bookID] = true
		}
		srcDir := req.SrcDirs[i%len(req.SrcDirs)]
		inputPaths, readErr := sourceAudioPaths(srcDir)
		var archived *archivedInputs
		if len(inputPaths) == 0 && bookID > 0 && (readErr == nil || errors.Is(readErr, os.ErrNotExist)) {
			// The source stopped yielding audio (the run moved the files
			// into the completed directory): resolve the book's verified
			// archived inputs, exactly as the queue pre-pass does.
			if resolved, record, ok := h.queuedFallbackInputs(r.Context(), bookID, srcDir, queueQue.CompletedDir); ok {
				inputPaths = resolved
				archived = record
			}
		}
		if len(inputPaths) == 0 {
			if readErr != nil {
				return nil, http.StatusBadRequest, fmt.Sprintf("cannot read src_dir %s: %v", srcDir, readErr)
			}
			// A book that resolves from neither its source nor the archive
			// rejects the WHOLE batch: the queue page cleared the selection
			// as if the batch had been accepted when a silent drop queued
			// only the remaining books (D16).
			return nil, http.StatusBadRequest, fmt.Sprintf("no audio files found in %s: the directory contains no .mp3, .m4a, or .m4b files", srcDir)
		}
		if unsupported := firstUnsupportedMergePath(inputPaths); unsupported != "" {
			return nil, http.StatusBadRequest, fmt.Sprintf("unsupported input format %q: m4b-merge accepts .mp3, .m4a, .m4b only", unsupported)
		}
		items = append(items, queueBatchItem{BookID: bookID, SrcPaths: inputPaths, Source: srcDir, ArchivedInputs: archived})
	}
	return mergeArchivedReviewItems(req, items, state), 0, ""
}

func (h *Handler) confirmReprocess(w http.ResponseWriter, r *http.Request, req StartReprocessRequest) {
	h.confirmUpgradeReview(w, r, upgradeConfirmRequest{
		Token:     req.UpgradeReviewToken,
		Decisions: req.UpgradeDecisions,
		Binding:   reprocessBinding(req),
		Items:     reprocessUpgradeItems,
	})
}

func reprocessBinding(req StartReprocessRequest) upgradeRequestBinding {
	binding := upgradeRequestBinding{
		Reprocess:  true,
		BookIDs:    []int64{req.BookID},
		OutputDir:  strings.TrimSpace(req.OutputDir),
		PathFormat: strings.TrimSpace(req.PathFormat),
	}
	if req.OutputProfileID != nil {
		binding.OutputProfileID = new(*req.OutputProfileID)
	}
	return binding
}

// reprocessUpgradeItems rebuilds the single item of a reprocess confirmation
// from the review's frozen run, so the queued job is the reviewed one.
func reprocessUpgradeItems(state *upgradeReviewState) ([]queueBatchItem, int, string) {
	if state == nil || state.Reprocess == nil {
		return nil, http.StatusConflict, "review is not a reprocess review; start again"
	}
	reprocess := state.Reprocess
	resolved := make([]string, 0, len(reprocess.SrcPaths))
	var missing []string
	for _, path := range reprocess.SrcPaths {
		if !isLocatedInput(path) {
			missing = append(missing, filepath.Base(path))
			continue
		}
		resolved = append(resolved, path)
	}
	if len(missing) > 0 {
		return nil, http.StatusBadRequest, "Original input files not found: " + strings.Join(missing, ", ")
	}
	if len(resolved) == 0 {
		return nil, http.StatusBadRequest, "No original input files were recorded for this book — reprocess is not available."
	}
	if unsupported := firstUnsupportedMergePath(resolved); unsupported != "" {
		return nil, http.StatusBadRequest, fmt.Sprintf("unsupported input format %q: m4b-merge accepts .mp3, .m4a, .m4b only", unsupported)
	}
	return []queueBatchItem{{
		BookID:   reprocess.BookID,
		SrcPaths: resolved,
		Source:   reprocess.CompletedDir,
	}}, 0, ""
}

func (h *Handler) confirmUpgradeReview(w http.ResponseWriter, r *http.Request, c upgradeConfirmRequest) {
	h.upgradeReviewsMu.Lock()
	state := h.upgradeReviews[c.Token]
	// Busy is checked BEFORE expiry (C4): a second confirmation with the
	// same token after expiry must not delete a session that is mid-flight.
	// An in-progress confirmation owns its slot; the expiry branch only
	// removes sessions that are not busy.
	if state != nil && state.busy {
		h.upgradeReviewsMu.Unlock()
		writeError(w, http.StatusConflict, "upgrade review confirmation is already in progress")
		return
	}
	if state == nil || time.Now().After(state.ExpiresAt) {
		delete(h.upgradeReviews, c.Token)
		h.upgradeReviewsMu.Unlock()
		writeError(w, http.StatusConflict, "upgrade review expired; start processing again")
		return
	}
	if !sameRequestBinding(state.Request, c.Binding) {
		h.upgradeReviewsMu.Unlock()
		writeError(w, http.StatusBadRequest, "confirmation must repeat the original request")
		return
	}
	if err := validateUpgradeDecisions(state, c.Decisions); err != nil {
		h.upgradeReviewsMu.Unlock()
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	state.busy = true
	h.upgradeReviewsMu.Unlock()
	completed := false
	defer func() {
		if completed {
			return
		}
		h.upgradeReviewsMu.Lock()
		if h.upgradeReviews[c.Token] == state {
			state.busy = false
		}
		h.upgradeReviewsMu.Unlock()
	}()

	index := h.svc.OutputIndexSvc
	if index == nil || !index.Enabled() {
		writeError(w, http.StatusConflict, "output indexing is no longer enabled; start processing again")
		return
	}
	h.svc.ProcessingSvc.setOutputIndexService(index)
	currentItems, status, message := c.Items(state)
	if status != 0 {
		writeError(w, status, message)
		return
	}
	force := reviewBookIDs(state)
	// C5: the confirmation is bound to the EXACT input list the operator
	// reviewed. A confirmation whose input list changed must not queue the
	// changed inputs under the old token — a retried or stale confirmation
	// would otherwise pass the binding checks and queue inputs the operator
	// never reviewed (Replace retires the existing exact file). Refuse with
	// a conflict requiring a new review, for both Keep and Replace
	// decisions. The refreshed review is NOT returned under the same token:
	// the client must start a new review for the changed inputs.
	if !sameUpgradeInputPaths(state.Items, currentItems) {
		writeError(w, http.StatusConflict, "review inputs changed; start a new review to confirm the updated files")
		return
	}
	// A source file replaced at the SAME path after review passes the
	// path-only check above (the path string is unchanged) while the
	// refreshed comparison still reads the saved source metadata. Verify the
	// captured source identity against the current inputs and require a new
	// review on mismatch.
	if !sameSourceIdentities(state, currentItems) {
		writeError(w, http.StatusConflict, "review inputs changed; start a new review to confirm the updated files")
		return
	}

	changed := false
	for _, book := range state.ReviewBooks {
		for _, old := range book.Candidates {
			// A derived refused-occupant candidate (N05) has no database row
			// and is re-derived from the live destination on every review
			// preparation, so there is no indexed row to revalidate here;
			// its freshness is verified by the fresh preparation below.
			if isRefusedOccupantCandidateID(old.ID) {
				continue
			}
			current, err := index.RevalidateCandidate(r.Context(), old.ID)
			if err == nil && current.ID == old.ID && current.Path == old.Path && current.Root == old.Root && sameOutputIdentity(current.Identity, old.Identity) {
				continue
			}
			changed = true
			refreshErr := index.RefreshCandidate(r.Context(), old.ID)
			if refreshErr != nil && !errors.Is(refreshErr, ErrOutputCandidateNotFound) && !errors.Is(refreshErr, ErrOutputCandidateChanged) {
				writeError(w, http.StatusInternalServerError, "refresh changed output candidate: "+refreshErr.Error())
				return
			}
		}
	}
	queueQue := h.svc.ProcessingSvc.proc.QueueSnapshot()
	freshState, freshReview, err := h.prepareUpgradeReview(r.Context(), upgradeReviewScope{Binding: c.Binding, Reprocess: state.Reprocess}, state.RunOpts, queueQue, currentItems, force)
	if err != nil {
		writeError(w, http.StatusBadGateway, "refresh existing-media review: "+err.Error())
		return
	}
	if freshState == nil {
		writeError(w, http.StatusConflict, "output review is no longer available; start processing again")
		return
	}
	namedKeepBoth := make(map[int64]bool, len(c.Decisions))
	for _, decision := range c.Decisions {
		if decision.KeepBothName != nil {
			namedKeepBoth[decision.BookID] = true
		}
	}
	for bookID, oldFinding := range state.Findings {
		freshFinding := freshState.Findings[bookID]
		if namedKeepBoth[bookID] && oldFinding != nil && freshFinding != nil {
			oldCopy, freshCopy := *oldFinding, *freshFinding
			oldCopy.KeepBothPath, freshCopy.KeepBothPath = "", ""
			oldCopy.KeepBothFormat, freshCopy.KeepBothFormat = "", ""
			oldFinding, freshFinding = &oldCopy, &freshCopy
		}
		if !sameUpgradeFinding(oldFinding, freshFinding) {
			changed = true
			force[bookID] = true
		}
	}
	for id, destination := range state.Destinations {
		if freshState.Destinations[id] != destination {
			changed = true
			force[id] = true
		}
	}
	for _, decision := range c.Decisions {
		if len(decision.RetireCandidateIDs) > 0 {
			if currentBook := freshState.ReviewBooks[decision.BookID]; currentBook == nil || !currentBook.Coverage.Complete {
				changed = true
			}
		}
	}
	if changed {
		if len(force) != len(state.ReviewBooks) {
			freshState, freshReview, err = h.prepareUpgradeReview(r.Context(), upgradeReviewScope{Binding: c.Binding, Reprocess: state.Reprocess}, state.RunOpts, queueQue, currentItems, force)
			if err != nil {
				writeError(w, http.StatusBadGateway, "refresh existing-media review: "+err.Error())
				return
			}
			// Indexing can be disabled between preparations: the refreshed
			// state is then nil and storeUpgradeReview would dereference
			// it (C06). Refuse with the same refresh path as the first
			// preparation instead.
			if freshState == nil || freshReview == nil {
				writeError(w, http.StatusConflict, "output review is no longer available; start processing again")
				return
			}
		}
		if !h.returnFreshUpgradeReview(w, c.Token, state, freshState, freshReview) {
			writeError(w, http.StatusConflict, "output review is no longer available; start processing again")
			return
		}
		completed = true
		return
	}

	batchInputs := allUpgradeInputPaths(currentItems)
	decisionByBook := make(map[int64]UpgradeDecision, len(c.Decisions))
	for _, decision := range c.Decisions {
		decisionByBook[decision.BookID] = decision
	}
	customOutputs, customErr := h.confirmNamedUpgradeOutputs(r.Context(), state, batchInputs, decisionByBook, len(namedKeepBoth))
	if customErr != nil {
		writeError(w, customErr.status, customErr.message)
		return
	}
	queued := make([]queueBatchItem, 0, len(currentItems))
	for itemIndex, item := range currentItems {
		decision, reviewed := decisionByBook[item.BookID]
		if reviewed && !*decision.Queue {
			continue
		}
		itemState, reviewed := state.ReviewBooks[item.BookID]
		action := &upgradeJobAction{
			DestinationPath: state.Destinations[item.BookID],
			BatchInputs:     append([]string(nil), batchInputs...),
		}
		if reviewed {
			action.DestinationPath = itemState.Destination
			if decision.KeepBoth {
				action.DestinationPath = itemState.KeepBothPath
				action.PathFormatOverride = itemState.KeepBothFormat
				if decision.KeepBothName != nil {
					output := customOutputs[decision.BookID]
					action.DestinationPath = output.path
					action.PathFormatOverride = output.format
					if decision.KeepBothDirectory != nil {
						action.OutputRootOverride = filepath.Dir(output.path)
					}
				}
			} else if decision.ReplaceCandidateID != "" {
				identity := itemState.Candidates[decision.ReplaceCandidateID]
				action.Replace = &identity
			}
			for _, id := range decision.RetireCandidateIDs {
				action.Retire = append(action.Retire, itemState.Candidates[id])
			}
		}
		if action.DestinationPath != "" {
			// Carry the reviewed source identity on the action so the worker
			// re-verifies it against the current source files before the
			// engine runs (finding 9). A source file replaced at the same
			// path after review is refused before it is processed.
			if identities, ok := state.SourceIdentities[item.BookID]; ok && len(identities) == len(item.SrcPaths) {
				action.SourceIdentities = append([]OutputFileIdentity(nil), identities...)
			}
			item.Upgrade = action
		}
		item.ExpectedArgs = state.Items[itemIndex].ExpectedArgs
		queued = append(queued, item)
	}
	batchID := c.BatchID
	ids, err := h.svc.ProcessingSvc.QueueBatch(r.Context(), batchID, state.RunOpts, queueQue, queued)
	if errors.Is(err, errUpgradeReviewStale) {
		freshState, freshReview, refreshErr := h.prepareUpgradeReview(r.Context(), upgradeReviewScope{Binding: c.Binding, Reprocess: state.Reprocess}, state.RunOpts, h.svc.ProcessingSvc.proc.QueueSnapshot(), currentItems, force)
		if refreshErr != nil {
			writeError(w, http.StatusBadGateway, "refresh existing-media review: "+refreshErr.Error())
			return
		}
		if freshReview == nil {
			writeError(w, http.StatusConflict, "review inputs changed; start processing again")
			return
		}
		if !h.returnFreshUpgradeReview(w, c.Token, state, freshState, freshReview) {
			writeError(w, http.StatusConflict, "output review is no longer available; start processing again")
			return
		}
		completed = true
		return
	}
	if errors.Is(err, errActiveJobForBook) {
		writeError(w, http.StatusConflict, "book already has an active processing job")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "queue job: "+err.Error())
		return
	}
	// A confirmed reprocess keeps the provenance the single-job path wrote:
	// the queue row says where the restored inputs came from.
	if state.Reprocess != nil && len(ids) > 0 {
		_, foundCompleted, _, _ := locateInputs(state.Reprocess.SrcPaths, state.Reprocess.CompletedDir)
		detail := "reprocess: inputs from original source paths"
		if foundCompleted > 0 {
			detail = fmt.Sprintf("reprocess: %d of %d inputs from completed directory", foundCompleted, len(state.Reprocess.SrcPaths))
		}
		if _, err := h.svc.DB.Exec("UPDATE processing_jobs SET detail = ? WHERE id = ?", detail, ids[0]); err != nil {
			log.Printf("record reprocess provenance for job %s: %v", ids[0], err)
		}
	}
	jobs := make([]ProcessingJobCreated, 0, len(queued))
	for i, item := range queued {
		job := ProcessingJobCreated{ID: ids[i], BookID: item.BookID}
		if action := item.Upgrade; action != nil && action.PathFormatOverride != "" {
			job.OutputDir = action.OutputRootOverride
			if job.OutputDir == "" {
				job.OutputDir = item.ExpectedArgs.OutputDir
			}
			job.OutputScheme = action.PathFormatOverride
		}
		jobs = append(jobs, job)
	}
	output := StartProcessingResponse{Jobs: jobs, BatchID: batchID, OutputDir: state.RunOpts.OutputDirOverride, OutputScheme: state.RunOpts.PathFormatOverride}
	h.upgradeReviewsMu.Lock()
	delete(h.upgradeReviews, c.Token)
	h.upgradeReviewsMu.Unlock()
	completed = true
	writeJSON(w, http.StatusOK, output)
}

type upgradeConfirmError struct {
	status  int
	message string
}

func (h *Handler) confirmNamedUpgradeOutputs(ctx context.Context, state *upgradeReviewState, batchInputs []string, decisions map[int64]UpgradeDecision, count int) (map[int64]namedUpgradeOutput, *upgradeConfirmError) {
	if count == 0 {
		return nil, nil
	}
	// A book accepting its own prefilled suggested keep-both name must not
	// conflict with the reservation that same suggestion created (C01):
	// collect the reserved paths per owner first, then exclude the naming
	// book's own prefilled keep-both path when checking its named decision.
	// Collisions with other books' paths, destinations, batch inputs, and
	// existing on-disk files still reject.
	reserved := make(map[string]bool, len(state.Destinations)+len(batchInputs)+count)
	ownerKeepBoth := make(map[string]int64, len(state.ReviewBooks))
	for _, path := range state.Destinations {
		reserved[upgradePathKey(path)] = true
	}
	for id, book := range state.ReviewBooks {
		if book.KeepBothPath != "" {
			key := upgradePathKey(book.KeepBothPath)
			reserved[key] = true
			ownerKeepBoth[key] = id
		}
	}
	for _, path := range batchInputs {
		reserved[upgradePathKey(path)] = true
	}
	for id, decision := range decisions {
		if decision.KeepBoth && decision.KeepBothName == nil {
			if book := state.ReviewBooks[id]; book != nil && book.KeepBothPath != "" {
				reserved[upgradePathKey(book.KeepBothPath)] = true
			}
		}
	}
	outputs := make(map[int64]namedUpgradeOutput, count)
	for _, item := range state.Items {
		decision := decisions[item.BookID]
		if decision.KeepBothName == nil {
			continue
		}
		selectedDirectory := ""
		if decision.KeepBothDirectory != nil {
			dir := *decision.KeepBothDirectory
			if !filepath.IsAbs(dir) {
				return nil, &upgradeConfirmError{http.StatusBadRequest, "Choose an absolute existing folder for the new output."}
			}
			resolved, err := filepath.EvalSymlinks(filepath.Clean(dir))
			if err != nil {
				return nil, &upgradeConfirmError{http.StatusBadRequest, fmt.Sprintf("The selected output folder is unavailable: %v", err)}
			}
			info, err := os.Stat(resolved)
			if err != nil || !info.IsDir() {
				return nil, &upgradeConfirmError{http.StatusBadRequest, "The selected output path must be an existing folder."}
			}
			selectedDirectory, err = filepath.Abs(resolved)
			if err != nil {
				return nil, &upgradeConfirmError{http.StatusBadRequest, "The selected output folder is unavailable."}
			}
			if err := audio.CheckDirWritable(selectedDirectory); err != nil {
				return nil, &upgradeConfirmError{http.StatusBadRequest, fmt.Sprintf("The selected output folder is not writable: %v", err)}
			}
		}
		output, err := h.previewNamedKeepBoth(ctx, item.ExpectedArgs, state.Destinations[item.BookID], *decision.KeepBothName, selectedDirectory)
		if err != nil {
			return nil, &upgradeConfirmError{http.StatusBadRequest, err.Error()}
		}
		key := upgradePathKey(output.path)
		// The book's own prefilled keep-both suggestion is not a conflict
		// for its own named decision (C01); another book's reservation,
		// destination, input, or an on-disk file still is.
		if reserved[key] && ownerKeepBoth[key] != item.BookID {
			return nil, &upgradeConfirmError{http.StatusConflict, fmt.Sprintf("The output name %q is already assigned. Choose another name.", filepath.Base(output.path))}
		}
		if _, err := os.Lstat(output.path); err == nil {
			return nil, &upgradeConfirmError{http.StatusConflict, fmt.Sprintf("The output name %q is already in use. Choose another name.", filepath.Base(output.path))}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, &upgradeConfirmError{http.StatusBadGateway, fmt.Sprintf("Could not check whether %q is available: %v", filepath.Base(output.path), err)}
		}
		reserved[key] = true
		outputs[item.BookID] = output
	}
	return outputs, nil
}

func validateUpgradeDecisions(state *upgradeReviewState, decisions []UpgradeDecision) error {
	if len(decisions) != len(state.ReviewBooks) {
		return fmt.Errorf("upgrade_decisions must contain exactly one decision for every reviewed book")
	}
	byBook := make(map[int64]UpgradeDecision, len(decisions))
	usedAcrossBooks := make(map[string]int64)
	// Protected destinations: a Skip decision keeps the book's exact-
	// destination candidate in place, so no other book may retire that
	// path (C07). Collected in a first pass so the check does not depend
	// on decision order. A Keep-both book replaces its exact candidate by
	// design and is not a protection; its KeepBothPath reservation is
	// checked separately. A Keep-both book's own KeepBothPath IS protected
	// (F-38): another book's retirement must not move an existing file onto
	// the keep-both destination. The keep-both destination is a fresh
	// non-existent path (findKeepBothDestination Lstat-checks it absent), so
	// this is a belt-and-braces guard against a conflicting decision moving
	// a file the keep-both book's own path names.
	protectedDestinations := make(map[string]int64, len(decisions))
	for _, decision := range decisions {
		book := state.ReviewBooks[decision.BookID]
		if book == nil || decision.Queue == nil || *decision.Queue {
			continue
		}
		for _, candidate := range book.Candidates {
			if candidate.Exact {
				protectedDestinations[upgradePathKey(candidate.Path)] = decision.BookID
			}
		}
	}
	for _, decision := range decisions {
		book := state.ReviewBooks[decision.BookID]
		if book == nil || decision.Queue == nil || !decision.KeepBoth {
			continue
		}
		if book.KeepBothPath != "" {
			protectedDestinations[upgradePathKey(book.KeepBothPath)] = decision.BookID
		}
	}
	for _, decision := range decisions {
		if _, exists := byBook[decision.BookID]; exists {
			return fmt.Errorf("duplicate upgrade decision for book %d", decision.BookID)
		}
		if _, exists := state.ReviewBooks[decision.BookID]; !exists {
			return fmt.Errorf("upgrade decision names unreviewed book %d", decision.BookID)
		}
		if decision.Queue == nil {
			return fmt.Errorf("upgrade decision for book %d must include queue", decision.BookID)
		}
		book := state.ReviewBooks[decision.BookID]
		if decision.KeepBothDirectory != nil && (!decision.KeepBoth || decision.KeepBothName == nil) {
			return fmt.Errorf("keep_both_directory for book %d requires a named keep-both decision", decision.BookID)
		}
		if decision.KeepBothDirectory != nil && (decision.ReplaceCandidateID != "" || len(decision.RetireCandidateIDs) != 0) {
			return fmt.Errorf("keep_both_directory for book %d cannot be combined with replacement or retirement", decision.BookID)
		}
		if decision.KeepBothName != nil && !decision.KeepBoth {
			return fmt.Errorf("keep_both_name for book %d requires keep_both", decision.BookID)
		}
		if decision.KeepBothName != nil {
			if err := validateKeepBothName(*decision.KeepBothName); err != nil {
				return fmt.Errorf("invalid keep-both name for book %d: %w", decision.BookID, err)
			}
		}
		if !*decision.Queue {
			if decision.KeepBoth || decision.KeepBothName != nil || decision.KeepBothDirectory != nil || decision.ReplaceCandidateID != "" || len(decision.RetireCandidateIDs) != 0 {
				return fmt.Errorf("skipped book %d cannot keep both, replace, or retire candidates", decision.BookID)
			}
			byBook[decision.BookID] = decision
			continue
		}
		if decision.KeepBoth {
			if decision.ReplaceCandidateID != "" || len(decision.RetireCandidateIDs) != 0 {
				return fmt.Errorf("keep both for book %d cannot be combined with replacement or retirement", decision.BookID)
			}
			hasExact := false
			for _, candidate := range book.Candidates {
				hasExact = hasExact || candidate.Exact
			}
			if !hasExact || (decision.KeepBothName == nil && (book.KeepBothPath == "" || book.KeepBothFormat == "")) {
				return fmt.Errorf("book %d has no reviewed keep-both destination", decision.BookID)
			}
		}
		used := make(map[string]bool, len(decision.RetireCandidateIDs)+1)
		if decision.ReplaceCandidateID != "" {
			candidate, ok := book.Candidates[decision.ReplaceCandidateID]
			if !ok || !candidate.Exact {
				return fmt.Errorf("replacement candidate %q is not an exact destination for book %d", decision.ReplaceCandidateID, decision.BookID)
			}
			// A refused-occupant candidate is an exact collision the review
			// cannot replace (D25/D34): it has no database row, so the
			// confirmation loop skips revalidation and the queued job would
			// fail at RevalidateCandidate. Reject the Replace decision here
			// — the enforced guard at confirmation — and let the operator
			// keep both or skip instead.
			if isRefusedOccupantCandidateID(candidate.ID) {
				return fmt.Errorf("cannot replace %q: the occupant there cannot be replaced by this review; keep both or skip it", candidate.Path)
			}
			if candidateIsInput(state, candidate.Path) {
				return fmt.Errorf("cannot replace input source %q for book %d", candidate.Path, decision.BookID)
			}
			if priorBook, exists := usedAcrossBooks[decision.ReplaceCandidateID]; exists {
				return fmt.Errorf("candidate %q was selected for books %d and %d", decision.ReplaceCandidateID, priorBook, decision.BookID)
			}
			used[decision.ReplaceCandidateID] = true
			usedAcrossBooks[decision.ReplaceCandidateID] = decision.BookID
		}
		for id, candidate := range book.Candidates {
			if candidate.Exact && decision.ReplaceCandidateID == "" && !decision.KeepBoth {
				return fmt.Errorf("book %d has an exact destination collision; choose replacement candidate %q, keep both, or skip it", decision.BookID, id)
			}
		}
		for _, id := range decision.RetireCandidateIDs {
			if used[id] {
				return fmt.Errorf("candidate %q was selected more than once for book %d", id, decision.BookID)
			}
			candidate, ok := book.Candidates[id]
			if !ok {
				return fmt.Errorf("retirement candidate %q does not belong to book %d", id, decision.BookID)
			}
			if candidate.Exact {
				return fmt.Errorf("exact destination candidate %q must be selected for replacement", id)
			}
			if candidateIsInput(state, candidate.Path) {
				return fmt.Errorf("cannot retire input source %q for book %d", candidate.Path, decision.BookID)
			}
			if !book.Coverage.Complete {
				return fmt.Errorf("cannot retire separate copies while output scan coverage is %s", book.Coverage.State)
			}
			if priorBook, exists := usedAcrossBooks[id]; exists {
				return fmt.Errorf("candidate %q was selected for books %d and %d", id, priorBook, decision.BookID)
			}
			// A retirement must not destroy a path another book's decision
			// protects: a Skip or Keep-both choice keeps its exact-
			// destination candidate in place, so retiring that same path
			// here would retire media the other book relies on (C07).
			if protectedBook, exists := protectedDestinations[upgradePathKey(candidate.Path)]; exists {
				return fmt.Errorf("cannot retire %q: book %d keeps it in place", candidate.Path, protectedBook)
			}
			used[id] = true
			usedAcrossBooks[id] = decision.BookID
		}
		byBook[decision.BookID] = decision
	}
	return nil
}

func candidateIsInput(state *upgradeReviewState, candidatePath string) bool {
	for _, item := range state.Items {
		for _, source := range item.SrcPaths {
			if abs, err := filepath.Abs(source); err == nil && sameUpgradePath(abs, candidatePath) {
				return true
			}
		}
	}
	return false
}

func sameUpgradeFinding(a, b *upgradeReviewBookState) bool {
	if a == nil || b == nil || a.Destination != b.Destination || a.KeepBothPath != b.KeepBothPath || a.KeepBothFormat != b.KeepBothFormat || a.Coverage != b.Coverage || len(a.Candidates) != len(b.Candidates) {
		return false
	}
	for id, left := range a.Candidates {
		right, ok := b.Candidates[id]
		if !ok || left.Path != right.Path || left.Root != right.Root || left.Exact != right.Exact || !sameOutputIdentity(left.Identity, right.Identity) || !sameCandidateEvidence(left.Evidence, right.Evidence) {
			return false
		}
	}
	return true
}

func sameCandidateEvidence(a, b []OutputCandidateEvidence) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func reviewBookIDs(state *upgradeReviewState) map[int64]bool {
	ids := make(map[int64]bool, len(state.ReviewBooks))
	for id := range state.ReviewBooks {
		ids[id] = true
	}
	return ids
}

// sourceFileIdentity builds the stat identity of one engine input, binding
// the native FileID through the platform's handle-based identity function
// (audio.FileIdentityFor) rather than the basic stat. On Windows the basic
// stat (Win32FileAttributeData) carries no FileIndexHigh/Low, so a stat-
// derived FileID would be empty while the worker's point-of-opening check
// reads a nonempty handle-derived key — an unchanged input would then fail
// the check (finding 4849598235). Reading the native ID through
// FileIdentityFor and rendering it with NativeFileIDKey makes the review's
// captured FileID the SAME string the worker compares against, on every
// platform. Size and ModTime still come from the no-follow stat (fi) so the
// identity stays bound to the regular file the caller validated. ok is false
// when the native identity is unavailable (the caller refuses the binding).
func sourceFileIdentity(path string, fi os.FileInfo) (OutputFileIdentity, bool) {
	native, ok := audio.FileIdentityFor(path, fi)
	if !ok {
		return OutputFileIdentity{}, false
	}
	return OutputFileIdentity{
		Size:    fi.Size(),
		ModTime: fi.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		FileID:  audio.NativeFileIDKey(native),
	}, true
}

// captureSourceIdentities records the stat identity of each source file at
// the paths the review is binding to. A same-path replacement after review
// changes the identity even when the path string is unchanged, so the
// confirmation can re-stat and detect it. The native FileID is read through
// the platform's handle-based identity (sourceFileIdentity) so the captured
// key matches the worker's point-of-opening check on every platform. ok is
// false when any path cannot be stat'd as a regular file or bound to a
// native identity (the review then carries no identity binding for that
// book, and the confirmation skips the check for it).
func captureSourceIdentities(paths []string) ([]OutputFileIdentity, bool) {
	if len(paths) == 0 {
		return nil, false
	}
	identities := make([]OutputFileIdentity, 0, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, false
		}
		identity, ok := sourceFileIdentity(path, info)
		if !ok {
			return nil, false
		}
		identities = append(identities, identity)
	}
	return identities, true
}

// sameSourceIdentities reports whether every current input still matches the
// identity captured at review preparation. A source file replaced at the
// same path after review fails this check even though the path string is
// unchanged, so the confirmation refuses to queue inputs the operator never
// reviewed. Order is significant, matching the captured order.
func sameSourceIdentities(state *upgradeReviewState, current []queueBatchItem) bool {
	if state == nil || len(state.SourceIdentities) == 0 {
		return true
	}
	for _, item := range current {
		captured, ok := state.SourceIdentities[item.BookID]
		if !ok || len(captured) == 0 || len(captured) != len(item.SrcPaths) {
			continue
		}
		for i, path := range item.SrcPaths {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return false
			}
			current, ok := sourceFileIdentity(path, info)
			if !ok || !sameOutputIdentity(current, captured[i]) {
				return false
			}
		}
	}
	return true
}

// verifySourceIdentitiesBeforeRun re-verifies the reviewed source identity
// against the current source files before the engine runs (finding 9). The
// identity is only checked when the action carries it and the counts match;
// a mismatch refuses the job so a source file replaced at the same path
// after review is never processed.
func verifySourceIdentitiesBeforeRun(action *upgradeJobAction, srcPaths []string) error {
	if action == nil || len(action.SourceIdentities) == 0 || len(action.SourceIdentities) != len(srcPaths) {
		return nil
	}
	for i, path := range srcPaths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("source file %q changed after review; start a new review to process the updated files", path)
		}
		current, ok := sourceFileIdentity(path, info)
		if !ok || !sameOutputIdentity(current, action.SourceIdentities[i]) {
			return fmt.Errorf("source file %q changed after review; start a new review to process the updated files", path)
		}
	}
	return nil
}

// sameUpgradeInputPaths compares the REVIEWED input list against the
// confirmation's resolved input list (C5). The confirmation is bound to the
// exact paths the operator reviewed: a book whose inputs changed (a new file
// appeared in the source, an archived input was replaced) fails this check,
// so a retried or stale confirmation can never queue inputs the operator
// never reviewed. Order is significant, matching the reviewed order.
func sameUpgradeInputPaths(a, b []queueBatchItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].BookID != b[i].BookID || len(a[i].SrcPaths) != len(b[i].SrcPaths) {
			return false
		}
		for j := range a[i].SrcPaths {
			if a[i].SrcPaths[j] != b[i].SrcPaths[j] {
				return false
			}
		}
	}
	return true
}

func allUpgradeInputPaths(items []queueBatchItem) []string {
	paths := make([]string, 0)
	seen := make(map[string]bool)
	for _, item := range items {
		for _, source := range item.SrcPaths {
			abs, err := filepath.Abs(source)
			if err != nil {
				abs = filepath.Clean(source)
			} else {
				abs = filepath.Clean(abs)
			}
			if !seen[abs] {
				seen[abs] = true
				paths = append(paths, abs)
			}
		}
	}
	return paths
}

// mergeArchivedReviewItems keeps a queue-fallback item whose source no longer
// yields audio in the confirmation set. The review verified its archived
// inputs and the worker re-verifies them; the request still names the same
// source path, so reusing the reviewed item is safer than a fresh basename
// lookup.
func mergeArchivedReviewItems(req StartProcessingRequest, scanned []queueBatchItem, state *upgradeReviewState) []queueBatchItem {
	if state == nil {
		return scanned
	}
	byBook := make(map[int64]queueBatchItem, len(scanned))
	for _, item := range scanned {
		byBook[item.BookID] = item
	}
	merged := make([]queueBatchItem, 0, len(req.BookIDs))
	for i, bookID := range req.BookIDs {
		if item, ok := byBook[bookID]; ok {
			merged = append(merged, item)
			continue
		}
		srcDir := req.SrcDirs[i%len(req.SrcDirs)]
		for _, item := range state.Items {
			if item.BookID == bookID && item.ArchivedInputs != nil && filepath.Clean(item.Source) == filepath.Clean(srcDir) {
				merged = append(merged, item)
				break
			}
		}
	}
	return merged
}

// returnFreshUpgradeReview replaces the confirmed session's state with the
// refreshed one under a NEW token: the old token is deleted atomically and
// the new one is returned to the client, so a stale retry carrying the old
// token can never queue the refreshed inputs. Deleting the old token frees
// its slot, so the replacement never exceeds the session cap.
func (h *Handler) returnFreshUpgradeReview(w http.ResponseWriter, oldToken string, oldState, nextState *upgradeReviewState, review *UpgradeReview) bool {
	nextState.ExpiresAt = time.Now().Add(upgradeReviewTTL)
	// The refresh stores the NEW arguments under the session. Reusing the old
	// token would let a stale retry (the operator changed the write selection
	// without changing the paths or candidates) queue the refreshed inputs
	// under the token it already holds, which QueueBatch then rejects as
	// stale. Rotate the token instead: the old token is deleted atomically
	// and the new one is returned to the client, so an unchanged review can
	// still queue on its first confirmation and a changed one can only queue
	// under the token the client just received.
	token, ok := h.rotateUpgradeReviewToken(oldToken, nextState)
	if !ok {
		// The session slot is gone (expired sweep or eviction): refuse the
		// refresh instead of inserting an unslot'd session (C4). The caller
		// reports the conflict.
		return false
	}
	review.Token = token
	writeJSON(w, http.StatusOK, StartProcessingResponse{Jobs: []ProcessingJobCreated{}, UpgradeReview: review})
	return true
}
