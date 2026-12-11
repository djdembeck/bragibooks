package api

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
)

// Services holds all dependencies needed by API handlers.
type Services struct {
	DB            *sql.DB
	Config        *config.ConfigManager
	Processor     *audio.Processor
	AudiobookDB   *atomic.Value
	ProcessingSvc *ProcessingService

	// settingsMu serializes every full settings-row read-modify-write
	// (the form save and the external-API enable/disable/regenerate
	// flows): both persist the whole row, and without this lock a
	// concurrent pair can interleave snapshot-read and row-write so a
	// later save clobbers what the earlier one persisted (e.g. a form
	// save landing after an enable clears the freshly stored key digest).
	settingsMu sync.Mutex

	// intakeMu serializes the CreateBooks find-and-insert per source
	// path: the lookup and the INSERT are separate statements, so two
	// overlapping POST /api/books requests for the same path can both
	// miss the lookup before either inserts, and the queue would hold a
	// duplicate row for one file.
	intakeMu sync.Mutex

	// indexOverride replaces the per-request path index snapshot with a
	// test-supplied one (nil in production): the F3 scenario needs an
	// index loaded BEFORE a row is deleted, so the entry's lookup sees
	// the vanished row. Only the test sets it.
	indexOverride *srcPathIndex

	// IntakePersistHook is a test hook called inside the intake critical
	// section after each book is inserted — it widens the window between
	// the lookup and the insert so an unsynchronized overlapping pair
	// becomes deterministic. The hook goroutines finish (intakeHooks.Wait)
	// BEFORE the lock releases and the slow source probes run, so the
	// critical section's end is observable. Production wiring leaves it nil.
	IntakePersistHook func()

	// IntakePersistDelay is a test hook run INSIDE the hook's goroutine,
	// before the hook: the blocking wait in a hook then holds the intake
	// critical section open until the hook is released. Production wiring
	// leaves it nil.
	IntakePersistDelay func()

	// IntakeLookupPause is a test hook run INSIDE the intake critical
	// section when a batch entry's lookup misses, BEFORE its insert: a
	// blocking hook then holds the critical section open across the
	// lookup→insert window, so a competing request's find-and-insert can
	// be observed against the window (the R2 race shape). Production
	// wiring leaves it nil.
	IntakeLookupPause func()

	// CoverStarted (test-only, production nil) fires at the TOP of
	// attachSourceCover, before the cover extraction: a blocking hook
	// pins the cover pass, so a rewrite landing while it is held is
	// observed against the publish guard (finding R5). Production wiring
	// leaves it nil.
	CoverStarted func(bookID int64)

	// SurvivorRewriteHook is a test hook run in lookupSurvivingBook BEFORE
	// the cursor opens: a test rewrites the candidate row's src_path there,
	// simulating the WAL commit that lands between the cursor's selection
	// and the revalidation (finding R11 — the fallback must compare the
	// same row version it returns). Production wiring leaves it nil.
	SurvivorRewriteHook func(canonicalSrc string)

	// ProbeStarted (test-only, production nil) fires when a source probe
	// begins, BEFORE its extraction work: the F14 scenario blocks the
	// first request inside the probe, so the test can assert an unrelated
	// import completes while the probe is held. Production wiring leaves
	// it nil.
	ProbeStarted func(bookID int64)

	// ProbeHold (test-only, production nil) blocks INSIDE the probe right
	// after ProbeStarted, until the channel it returns is closed: the
	// first request's probe is pinned mid-flight so a second request can
	// be observed against it. Production wiring leaves it nil.
	ProbeHold func(bookID int64) <-chan struct{}

	// intakeHooks tracks the hook goroutines the critical section opened,
	// so the request waits for them before releasing the lock (and before
	// asserting).
	intakeHooks sync.WaitGroup

	// probeMu guards the probe coordination below.
	probeMu sync.Mutex
	// probeWaiters is the per-book in-flight probe registry. A re-add
	// that reuses a book whose source pass is still running waits on the
	// registry's channel OUTSIDE the intake lock, so the 201 does not
	// return before the book's source metadata (ASIN, authors) is
	// readable — Match reads it once. The value is the registration's own
	// channel plus a generation token: registerProbeWaiter captures the
	// current generation and installs a fresh channel, closing the entry
	// it replaces so any request that captured the old channel wakes
	// instead of blocking on an unreachable channel (finding RG-01); the
	// older probe's own completion closes its OWN channel (the waiters
	// that captured it wake) and removes the map entry only while the
	// entry still belongs to it (finding F-13).
	probeWaiters map[int64]probeWaiterEntry

	// probeRan records which book ids have a probe that COMPLETED for their
	// CURRENT registration (finding #6). The CreateBooks response boundary
	// consults it WITHOUT clearing it: a returned book whose row is absent
	// is an explicit error ONLY when its probe never ran or never completed
	// (the save path failed before running it, or the probe is still
	// running); a probe that completed and produced no row for a legitimate
	// reason (src_path moved, insert failed) keeps the 201. NOT a failure
	// bit: it is never consumed or cleared by a waiter, so no
	// double-consumption, missed-check, or clear-race exists, and a fresh
	// registration clears it. Guarded by probeMu.
	probeRan map[int64]bool

	// probeSem bounds concurrent source probes service-wide: the probes
	// run outside the intake lock, so without the shared channel every
	// concurrent import with distinct paths could start an ffmpeg/ffprobe
	// subprocess. Created on first acquisition so a test-built Services
	// (no NewHandler) still gets the bound.
	probeSem chan struct{}
	// probeWaiterGen is the probe-waiter registration counter: every
	// registerProbeWaiter captures the next value as its entry's
	// generation, so waitProbeDone can verify the map entry still belongs
	// to the registering probe before closing its channel (finding F-13);
	// the generation also keeps a replaced entry from being closed twice
	// — registerProbeWaiter closes the old channel under the lock, and
	// the older probe's waitProbeDone finds a generation mismatch and
	// leaves the new entry alone (finding RG-01).
	probeWaiterGen uint64

	// SettingsPersistDelay is a test hook called, under the settings
	// lock, inside the pre-commit window of the settings persistence
	// flows — between the flow's boundaries, either just before the
	// snapshot read (the external-API state flows: the write must be
	// built from the state as it exists at commit time) or after the
	// snapshot read (the form save). Production wiring leaves it nil;
	// tests use it to widen the window so an unsynchronized
	// interleaving becomes deterministic.
	SettingsPersistDelay func()

	// CoversDir is the on-disk directory for cover art extracted from
	// source media. Empty disables extraction; the UI keeps its placeholder.
	CoversDir string

	// pendingCovers tracks override cover assets ("ovr-<bookID>-*.jpg") that
	// an upload has written but that the SAVED override row does not reference
	// yet: the editor uploads first and persists the filename in a later
	// draft save. Prune sweeps keep non-expired entries so a save or reset
	// arriving between the upload and the draft save cannot delete the asset
	// the draft points at (the job would then degrade to no cover). Entries
	// expire after pendingCoverTTL. Guarded by pendingCoversMu.
	pendingCoversMu sync.Mutex
	pendingCovers   map[string]time.Time
	// FFmpeg is the ffmpeg binary used to read embedded art. Empty disables
	// extraction (ffmpeg is not installed).
	FFmpeg string

	// FFprobe is the ffprobe binary used to read embedded tags and durations.
	// Empty disables source metadata extraction (ffprobe is not installed).
	FFprobe string

	// OutputIndexSvc is the opt-in read-only finished-media index used to
	// find likely existing outputs for Queue review.
	OutputIndexSvc *OutputIndexService
	// IndexSvc is the opt-in input-directory index (pre-extracted source
	// evidence served by the Import page). Always wired; its Enabled() gate
	// reads the live config flag, so a disabled deployment never touches it.
	IndexSvc *IndexService
}

// Handler wraps services and registers routes.
type Handler struct {
	svc *Services
	// upgradeReviews contains short-lived, single-confirmation Queue review
	// sessions. The token binds the operator's response to the validated
	// sources, destination profile, and candidate identities.
	upgradeReviewsMu sync.Mutex
	upgradeReviews   map[string]*upgradeReviewState
	// previewSlotsMu supports handlers built directly in tests as well as
	// NewHandler without racing lazy initialization of the preview cap.
	previewSlotsMu sync.Mutex
	// previewSlots bounds concurrent engine PREVIEW subprocesses.
	// endpoint is outside the processing worker limit, and each request can
	// launch an engine process immediately: without a cap a caller with API
	// access (including the LAN path) can exhaust process/memory resources
	// with concurrent previews, especially while the engine is slow or stuck.
	previewSlots chan struct{}

	// keyIdentityMu guards keyIdentitySeen: the last key-identity signal
	// this handler reported on GET /api/settings, so a repeated read of an
	// unchanged client does not re-fire the cross-tab status-change signal.
	keyIdentityMu   sync.Mutex
	keyIdentitySeen string
}

func (h *Handler) previewSemaphore() chan struct{} {
	h.previewSlotsMu.Lock()
	defer h.previewSlotsMu.Unlock()
	if h.previewSlots == nil {
		h.previewSlots = make(chan struct{}, enginePreviewConcurrency)
	}
	return h.previewSlots
}

// enginePreviewConcurrency bounds the in-flight engine preview subprocesses.
const enginePreviewConcurrency = 4

// intakeProbeConcurrency bounds the concurrent source probes (cover +
// metadata subprocesses) across all intake requests: the probes run
// outside the service-wide intake lock, so without this shared channel
// concurrent imports with distinct paths could each start a subprocess.
const intakeProbeConcurrency = 4

// enginePreviewDeadline bounds a single preview's server-side execution
// independent of the client's connection: r.Context() only fires when the
// client gives up, so a client that keeps its connection open would pin a
// slow/stuck engine process for as long as it wished. A var (not a const)
// so a test can shorten it to exercise the deadline path in milliseconds
// (EnginePreview's WithTimeout takes the MINIMUM of this and the request
// context, so a request-side timeout would mask the server-side one).
var enginePreviewDeadline = 30 * time.Second

// probeWaiterEntry is one registered probe waiter: the channel the
// request waits on and the generation that registered it. The generation
// lets waitProbeDone verify the map entry still belongs to the
// registering probe before closing its channel — an overlapping
// re-register for the same book installs a NEW channel and bumps the
// counter AND closes the replaced entry (finding RG-01), so the older
// probe closes only its OWN captured channel and removes the entry only
// while the entry still carries its generation (finding F-13).
type probeWaiterEntry struct {
	gen uint64
	ch  chan struct{}
	// closed reports that ch has ALREADY been closed (finding #19): a
	// terminal registration closes its channel in failProbeWaiter, and a
	// completed registration closes it in waitProbeDone. A later
	// registerProbeWaiter for the same book must NOT close the channel
	// again (closing a closed channel panics), and tryRegisterProbeWaiter
	// must treat a closed entry as replaceable (a terminal registration is
	// removed from the registry, so a replacement probe must be able to
	// register). Plain bool: written only under probeMu.
	//
	// There is NO "failed" field here: the registry carries no failure
	// state at all. Whether a wake means "metadata ready" is decided at
	// the RESPONSE BOUNDARY — CreateBooks verifies each returned book's
	// book_source_metadata row before answering 201, and a book whose
	// probe never ran has no row and gets an explicit error instead.
	closed bool
}

// NewHandler creates a new Handler with the given services.
func NewHandler(svc *Services) *Handler {
	h := &Handler{
		svc:          svc,
		previewSlots: make(chan struct{}, enginePreviewConcurrency),
	}
	if svc != nil && svc.ProcessingSvc != nil && svc.OutputIndexSvc != nil {
		svc.ProcessingSvc.setOutputIndexService(svc.OutputIndexSvc)
	}
	return h
}

// getAudiobookDB returns the current audiobookdb.Client from the atomic value.
func (h *Handler) getAudiobookDB() *audiobookdb.Client {
	return h.svc.AudiobookDB.Load().(*audiobookdb.Client)
}

// getAudiobookDBNilSafe returns the current audiobookdb.Client, or nil when
// the atomic is unset or holds no client (the capture tests build a handler
// without one). The cover fetch reads the client only for its trusted base
// URL; a nil client yields an empty base URL, which trusts nothing.
func (h *Handler) getAudiobookDBNilSafe() *audiobookdb.Client {
	if h.svc.AudiobookDB == nil {
		return nil
	}
	v := h.svc.AudiobookDB.Load()
	if v == nil {
		return nil
	}
	if c, ok := v.(*audiobookdb.Client); ok {
		return c
	}
	return nil
}

// RegisterRoutes mounts all API routes on the given chi router behind the
// auth middleware (token or loopback-LAN, see auth.go). The /api/health
// route is intentionally NOT mounted here: the caller serves it at the
// router root, outside the gated subtree, so liveness probes stay
// unauthenticated.
func (h *Handler) RegisterRoutes(r chi.Router, auth func(http.Handler) http.Handler) {
	r.Route("/api", func(r chi.Router) {
		r.Use(auth)

		// Books CRUD
		r.Get("/books", h.ListBooks)
		r.Post("/books", h.CreateBooks)
		r.Get("/books/counts", h.GetBooksCounts)
		r.Get("/books/{id}", h.GetBook)
		r.Put("/books/{id}", h.UpdateBook)
		r.Delete("/books/{id}", h.DeleteBook)
		r.Get("/books/{id}/reprocess", h.GetBookReprocess)
		r.Get("/books/{id}/match-evidence", h.GetMatchEvidence)

		// Manual metadata editor (per-book override layer, B3): state,
		// save, reset-to-catalog, and the operator's own artwork upload.
		r.Get("/books/{id}/metadata", h.GetBookMetadata)
		r.Put("/books/{id}/metadata", h.UpdateBookMetadata)
		r.Post("/books/{id}/metadata/reset", h.ResetBookMetadata)
		r.Post("/books/{id}/metadata/cover", h.UploadBookMetadataCover)

		// Processing
		r.Post("/process", h.StartProcessing)
		r.Post("/process/reprocess", h.StartReprocess)
		r.Get("/jobs", h.ListJobs)
		r.Post("/jobs/{id}/cancel", h.CancelJob)
		r.Get("/jobs/{id}", h.GetJobStatus)
		r.Get("/jobs/{id}/stream", h.StreamJob)

		// audiobookdb search proxy
		r.Get("/search", h.SearchAudiobookdb)
		r.Get("/search/books/{id}", h.GetBookFromDB)
		r.Get("/search/releases/{id}", h.GetReleaseFromDB)
		r.Get("/search/by-asin/{asin}", h.GetBookByASIN)

		// Engine protocol: verified capabilities (Settings picker and path
		// examples) and the non-mutating job preview (Match preview).
		r.Get("/engine/capabilities", h.EngineCapabilities)
		r.Post("/engine/preview", h.EnginePreview)

		// Output profiles
		r.Get("/output-profiles", h.ListOutputProfiles)
		r.Post("/output-profiles", h.CreateOutputProfile)
		r.Put("/output-profiles/{id}", h.UpdateOutputProfile)
		r.Delete("/output-profiles/{id}", h.DeleteOutputProfile)

		// Settings
		r.Get("/settings", h.GetSettings)
		// On-demand quota check for the active AudiobookDB key.
		r.Post("/settings/audiobookdb/quota", h.GetAudiobookdbQuota)
		r.Put("/settings", h.UpdateSettings)
		r.Post("/settings/api-endpoint/enable", h.EnableAPIEndpoint)
		r.Post("/settings/api-endpoint/disable", h.DisableAPIEndpoint)
		r.Post("/settings/api-endpoint/regenerate", h.RegenerateAPIEndpoint)

		// Directory browsing
		r.Get("/directories", h.ListDirectories)
		r.Get("/directories/stream", h.StreamDirectories)
		r.Get("/directories/tree", h.GetDirectoryTree)

		// Output-media index for Queue's existing-output review.
		r.Get("/output-index", h.GetOutputIndexStatus)
		r.Post("/output-index/refresh", h.RefreshOutputIndex)

		// Input-directory index
		r.Get("/index", h.GetIndexStatus)
		r.Post("/index/refresh", h.RefreshIndex)

		// Migration
		r.Post("/migrate", h.MigrateLegacyDB)
		r.Post("/migrate/people", h.RecoverPeople)
	})

	// Extracted source covers are library content — the same art the book
	// endpoints return — so they sit behind the same gate rather than being
	// enumerable by book ID. They are mounted outside /api because the
	// `<img>` tags that render them cannot attach a bearer header, so they
	// are admitted via the same no-key loopback/LAN fallback the /api
	// routes use (GET is CSRF-exempt). Consequence: a remote API-key client
	// cannot fetch covers — `<img>` requests carry no Authorization header,
	// and the SPA does NOT mirror its token into a cookie (it only clears
	// a leftover `bragibooks_token`, see web/src/lib/api.ts); remote API-key
	// clients cannot load cover art via <img>: the book endpoints return only
	// a protected cover URL, and images cannot attach the Authorization
	// header.
	r.Group(func(r chi.Router) {
		r.Use(auth)
		// The preview endpoint is registered BEFORE the /covers/* wildcard:
		// a wildcard matches /covers/preview too, and chi routes the
		// specific pattern first only when it is declared first.
		r.Handle("/covers/preview", CoverPreviewHandler(h))
		r.Handle("/covers/*", CoverHandler(h.svc.CoversDir))
	})
}

// writeJSON encodes v as JSON and writes it to w with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON encode error: %v", err)
	}
}

// writeError writes a JSON error response with the given status and message.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeErrorWithHeaders writes a JSON error response and sets any extra
// response headers (for example Retry-After, forwarded from upstream)
// before writing the status.
func writeErrorWithHeaders(w http.ResponseWriter, status int, msg string, headers map[string]string) {
	for k, v := range headers {
		if v != "" {
			w.Header().Set(k, v)
		}
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

// chiURLParam extracts a URL parameter by key from the chi.Context.
func chiURLParam(r *http.Request, key string) string {
	return chi.URLParam(r, key)
}

// parseIntQueryParam reads an integer query parameter from the request.
// Returns defaultVal if the key is missing or the value cannot be parsed.
func parseIntQueryParam(r *http.Request, key string, defaultVal int) int {
	s := r.URL.Query().Get(key)
	if s == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return defaultVal
	}
	return n
}

// parseBoolQueryParam reads a boolean query parameter from the request.
// Accepts "true", "1", "yes" (case-insensitive) as true.
func parseBoolQueryParam(r *http.Request, key string) bool {
	s := strings.ToLower(r.URL.Query().Get(key))
	return s == "true" || s == "1" || s == "yes"
}
