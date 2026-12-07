package api

import (
	"context"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
)

// ── coverDerivativeURL ───────────────────────────────────────────────────

// TestCoverDerivativeURL pins the derivative suffix swap: a bare base key
// or an already-sized derivative gets the requested size appended; the
// original/empty size returns the key unchanged; a foreign absolute URL
// passes through untouched.
func TestCoverDerivativeURL(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const key = "https://audiobookdb.org/abcdef0123456789"
	cases := []struct {
		name, baseKey, size, want string
	}{
		{"bare key to detail", key, audio.CoverResolutionDetail, key + "/detail.jpg"},
		{"bare key to small", key, audio.CoverResolutionSmall, key + "/small.jpg"},
		{"original returns key", key, audio.CoverResolutionOriginal, key},
		{"empty size returns key", key, "", key},
		{"existing derivative swapped", key + "/medium.jpg", audio.CoverResolutionLarge, key + "/large.jpg"},
		{"webp derivative swapped", key + "/small.webp", audio.CoverResolutionMedium, key + "/medium.jpg"},
		// A derivative URL with a query string: the suffix swap applies to
		// the PATH only, so the query is preserved and the result is NOT the
		// corrupted .../medium.jpg?rev=2/detail.jpg (finding: the rewrite
		// applied the suffix regex to the raw URL, the $ anchor missed the
		// query, and the server received the Medium path with a changed
		// query value).
		{"query string preserved", key + "/medium.jpg?rev=2", audio.CoverResolutionLarge, key + "/large.jpg?rev=2"},
		// A relative catalog key with a query string: the eligibility check
		// must read the PATH, not the whole string. The suffix regex is
		// end-anchored, so a whole-string match fails on .../medium.jpg?rev=2
		// and the key would pass through unchanged (the configured size never
		// applied). The path-only classification fixes this.
		{"relative key with query swapped", "/abcdef0123456789/medium.jpg?rev=2", audio.CoverResolutionLarge, "/abcdef0123456789/large.jpg?rev=2"},
		{"relative bare key with query", "/abcdef0123456789?rev=2", audio.CoverResolutionDetail, "/abcdef0123456789/detail.jpg?rev=2"},
		{"foreign url passthrough", "https://other.example/cover.png", audio.CoverResolutionLarge, "https://other.example/cover.png"},
		{"local asset passthrough", "/covers/abc.jpg", audio.CoverResolutionSmall, "/covers/abc.jpg"},
		{"empty key", "", audio.CoverResolutionDetail, ""},
		// Case-insensitive patterns (the frontend's ADB_COVER_RE flag): a
		// mixed-case derivative suffix is reduced to its base key, a mixed-case
		// hex base key is still derivative-ready, and a mixed-case FOREIGN URL
		// still passes through untouched (the origin gate is case-insensitive
		// too).
		{"mixed-case derivative swapped", key + "/MEDIUM.JPG", audio.CoverResolutionLarge, key + "/large.jpg"},
		{"mixed-case webp derivative swapped", key + "/Small.WebP", audio.CoverResolutionMedium, key + "/medium.jpg"},
		{"mixed-case relative hex key to detail", "/ABCDEF0123456789", audio.CoverResolutionDetail, "/ABCDEF0123456789/detail.jpg"},
		{"mixed-case relative hex key to small", "/0123456789ABCDEF", audio.CoverResolutionSmall, "/0123456789ABCDEF/small.jpg"},
		{"mixed-case foreign passthrough", "https://Other.Example/Cover.PNG", audio.CoverResolutionLarge, "https://Other.Example/Cover.PNG"},
		{"mixed-case foreign derivative passthrough", "https://Other.Example/KEY/small.webp", audio.CoverResolutionLarge, "https://Other.Example/KEY/small.webp"},
		// The trusted host alone is not a catalog key: a direct image on the
		// catalog's own host is not derivative-ready, and rewriting it would
		// produce .../cover.png/detail.jpg and lose usable artwork.
		{"trusted host direct image passthrough", "https://audiobookdb.org/art/cover.png", audio.CoverResolutionLarge, "https://audiobookdb.org/art/cover.png"},
		{"trusted host direct webp passthrough", "https://audiobookdb.org/art/cover.webp", audio.CoverResolutionDetail, "https://audiobookdb.org/art/cover.webp"},
		{"apex host is trusted", "https://audiobookdb.org/abcdef0123456789", audio.CoverResolutionSmall, "https://audiobookdb.org/abcdef0123456789/small.jpg"},
		{"lookalike host passthrough", "https://audiobookdb.org.evil.example/abcdef01234567890/medium.jpg", audio.CoverResolutionLarge, "https://audiobookdb.org.evil.example/abcdef01234567890/medium.jpg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coverDerivativeURL(tc.baseKey, tc.size, baseURL); got != tc.want {
				t.Errorf("coverDerivativeURL(%q, %q, %q) = %q; want %q", tc.baseKey, tc.size, baseURL, got, tc.want)
			}
		})
	}
}

// ── resolveSelectedImage ─────────────────────────────────────────────────

// TestResolveSelectedImagePersistedWins pins the persisted-URL contract:
// when the persisted cover_image_url matches a catalog image, THAT image
// is resolved (release artwork wins over book artwork). When it matches
// nothing, nil is returned so the caller fetches the persisted URL itself
// (a direct or foreign URL passes through) — never a different catalog
// image, which would capture a cover the operator did not select.
func TestResolveSelectedImagePersistedWins(t *testing.T) {
	const base = "https://audiobookdb.org"
	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: base + "/book-key", Width: 1000, Height: 1000},
		},
	}
	release := &audiobookdb.Release{
		ID: "5",
		Images: []audiobookdb.Image{
			{ID: "r1", URL: base + "/release-key", Width: 800, Height: 800},
		},
	}

	// Persisted URL matches the release image → the release image wins.
	img := resolveSelectedImage(book, release, base+"/release-key/medium.jpg")
	if img == nil || img.ID != "r1" {
		t.Fatalf("persisted release match: got %+v; want the release image", img)
	}

	// Persisted URL matches the book image → the book image is used.
	img = resolveSelectedImage(book, release, base+"/book-key")
	if img == nil || img.ID != "b1" {
		t.Fatalf("persisted book match: got %+v; want the book image", img)
	}

	// Persisted URL matches NOTHING → nil (the caller fetches the
	// persisted URL itself), NOT a fallback to another catalog image.
	img = resolveSelectedImage(book, release, "https://foreign.example/sel.jpg")
	if img != nil {
		t.Fatalf("persisted no-match: got %+v; want nil so the persisted URL passes through", img)
	}
}

// TestResolveSelectedImageNoPersisted pins the fallback order when there is
// no persisted URL: the release's images win over the book's, and the
// largest image at most 1200px wide is preferred.
func TestResolveSelectedImageNoPersisted(t *testing.T) {
	book := &audiobookdb.Book{
		Images: []audiobookdb.Image{
			{ID: "b1", URL: "https://cdn.example/book-key", Width: 1000, Height: 1000},
		},
	}
	release := &audiobookdb.Release{
		Images: []audiobookdb.Image{
			{ID: "r1", URL: "https://cdn.example/release-key", Width: 500, Height: 500},
		},
	}
	if img := resolveSelectedImage(book, release, ""); img == nil || img.ID != "r1" {
		t.Fatalf("no persisted: got %+v; want the release image (release wins over book)", img)
	}

	// No release images: the book image is used.
	img := resolveSelectedImage(book, nil, "")
	if img == nil || img.ID != "b1" {
		t.Fatalf("no release: got %+v; want the book image", img)
	}

	// Largest-at-most-1200 preference: a 1500px image loses to a 1000px one.
	release2 := &audiobookdb.Release{
		Images: []audiobookdb.Image{
			{ID: "huge", URL: "https://cdn.example/huge", Width: 1500, Height: 1500},
			{ID: "mid", URL: "https://cdn.example/mid", Width: 1000, Height: 1000},
		},
	}
	if img := resolveSelectedImage(nil, release2, ""); img == nil || img.ID != "mid" {
		t.Fatalf("size preference: got %+v; want the 1000px image over the 1500px one", img)
	}
}

// ── storeCoverForBookResolved ────────────────────────────────────────────

// TestStoreCoverForBookResolvedDegrades pins the oversized/failed-original
// contract: when the original fetch fails, the capture degrades to the
// detail derivative so a book never goes coverless. The fixture carries a
// trusted catalog base URL and a RECOGNIZED bare hex base key (a
// derivative-ready catalog key under adbBaseKey — a non-hex key would not
// be recognized and the detail fetch would never be attempted), so the
// source-selection path is exercised: the trusted original IS attempted,
// and after its failure the detail derivative is attempted (the log's
// degrade marker must not stand in for the fetch evidence).
func TestStoreCoverForBookResolvedDegrades(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: baseURL + "/abcdef0123456789", Width: 1000, Height: 1000, SourceURL: "https://cdn.audiobookdb.org/original.jpg"},
		},
	}

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, book, nil, "")
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — the stubbed dial refuses every fetch", file, ok)
	}
	// The trusted original was attempted first, then the detail derivative:
	// the degradation is evidenced by BOTH fetches, not only the log line.
	if !rec.saw("cdn.audiobookdb.org") {
		t.Errorf("the trusted original was never attempted; resolved: %v", rec.list())
	}
	if !rec.saw("audiobookdb.org") {
		t.Errorf("the detail derivative was never attempted; resolved: %v", rec.list())
	}
	if len(rec.list()) != 2 || rec.list()[0] != "cdn.audiobookdb.org" {
		t.Errorf("fetch attempts = %v; want the original first, then the detail derivative", rec.list())
	}
	// The requested paths pin WHICH URL each fetch received: the original
	// first, then the Detail derivative of the base key (the bare key is
	// never fetched — it returns 404 under the Image contract).
	paths := rec.pathList()
	want := []string{"https://cdn.audiobookdb.org/original.jpg", baseURL + "/abcdef0123456789/detail.jpg"}
	if !slices.Equal(paths, want) {
		t.Errorf("requested paths = %v; want %v", paths, want)
	}
}

// errRefused is a fixed dial error for the degrade test.
var errRefused = errors.New("connection refused")

// ── NormalizeCoverResolution ─────────────────────────────────────────────

// TestNormalizeCoverResolution pins the vocabulary: empty maps to the
// documented default ("original"), each accepted value round-trips, and an
// unknown value is refused with a message naming the vocabulary.
func TestNormalizeCoverResolution(t *testing.T) {
	for _, v := range []string{"", "original", "detail", "large", "medium", "small", "  detail  "} {
		got, err := audio.NormalizeCoverResolution(v)
		if err != nil {
			t.Errorf("NormalizeCoverResolution(%q): unexpected error %v", v, err)
		}
		want := v
		if v == "" {
			want = audio.CoverResolutionOriginal
		}
		if v == "  detail  " {
			want = "detail"
		}
		if got != want {
			t.Errorf("NormalizeCoverResolution(%q) = %q; want %q", v, got, want)
		}
	}
	if _, err := audio.NormalizeCoverResolution("huge"); err == nil {
		t.Error("NormalizeCoverResolution(\"huge\"): want an error; got nil")
	} else if !strings.Contains(err.Error(), "original/detail/large/medium/small") {
		t.Errorf("error does not name the vocabulary: %v", err)
	}
}

// ── coverTrustedOrigin ───────────────────────────────────────────────────

// TestCoverTrustedOrigin pins the trusted-origin gate for the automatic
// original-cover fetch: a sourceUrl on the catalog's own host or a subdomain
// is trusted, an arbitrary host is not, and an empty base URL trusts
// nothing. A catalog record whose sourceUrl points at an unrelated host must
// not make the server contact that host during a normal Match save. The gate
// accepts the HOST SET the base-URL validator accepts (the apex and its
// subdomains) regardless of the configured endpoint, so an apex cover URL
// stays trusted under the api.audiobookdb.org/api base (finding: the apex
// derivative swap failed under that endpoint).
func TestCoverTrustedOrigin(t *testing.T) {
	const base = "https://audiobookdb.org"
	const apiBase = "https://api.audiobookdb.org/api"
	cases := []struct {
		name, raw, baseURL string
		want               bool
	}{
		{"same host trusted", "https://audiobookdb.org/original.jpg", base, true},
		{"subdomain trusted", "https://cdn.audiobookdb.org/original.jpg", base, true},
		{"arbitrary host refused", "https://evil.example/original.jpg", base, false},
		{"suffix trick refused", "https://audiobookdb.org.evil.example/x.jpg", base, false},
		{"scheme mismatch refused", "http://audiobookdb.org/original.jpg", base, false},
		{"empty base trusts nothing", "https://audiobookdb.org/original.jpg", "", false},
		{"relative refused", "/original.jpg", base, false},
		{"case-insensitive host", "https://CDN.AudiobookDB.ORG/original.jpg", base, true},
		// The apex cover URL is trusted under the api endpoint too: the
		// base-URL validator accepts audiobookdb.org and its subdomains,
		// and the cover gate must accept the same host set.
		{"apex trusted under api base", "https://audiobookdb.org/original.jpg", apiBase, true},
		{"api subdomain trusted under api base", "https://api.audiobookdb.org/original.jpg", apiBase, true},
		{"lookalike refused under api base", "https://audiobookdb.org.evil.example/x.jpg", apiBase, false},
		{"scheme refused under api base", "http://audiobookdb.org/original.jpg", apiBase, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coverTrustedOrigin(tc.raw, tc.baseURL); got != tc.want {
				t.Errorf("coverTrustedOrigin(%q, %q) = %v; want %v", tc.raw, tc.baseURL, got, tc.want)
			}
		})
	}
}

// ── storeCoverForBookResolved: original without sourceUrl ────────────────

// TestStoreCoverForBookResolvedOriginalNoSourceURL pins the Image contract
// path: a record with NO sourceUrl (or an untrusted one) must NOT fetch the
// bare base key (which returns 404). It degrades directly to the detail
// derivative so a book never embeds a 404 or goes coverless. The fixture
// carries a trusted catalog base URL and a RECOGNIZED bare hex base key (a
// derivative-ready catalog key under adbBaseKey — a non-hex key would not
// be recognized and the detail fetch would never be attempted), so the
// source-selection path (not the empty-base-URL passthrough) is what the
// assertions exercise: the only fetch attempted is the detail derivative.
func TestStoreCoverForBookResolvedOriginalNoSourceURL(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: baseURL + "/abcdef0123456789", Width: 1000, Height: 1000},
		},
	}

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, book, nil, "")
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — the stubbed dial refuses every fetch", file, ok)
	}
	// The bare base key must NOT have been fetched (it returns 404); the
	// detail derivative is the only fetch attempted, at its full URL.
	paths := rec.pathList()
	if !slices.Equal(paths, []string{baseURL + "/abcdef0123456789/detail.jpg"}) {
		t.Errorf("requested paths = %v; want exactly the Detail derivative of the base key (no bare key, no original)", paths)
	}
	if len(rec.list()) != 1 {
		t.Errorf("fetch attempts = %v; want exactly the detail derivative (no base key, no original)", rec.list())
	}
}

// ── capture-path fixtures ────────────────────────────────────────────────

// newCoverCatalogHandler builds a Handler whose catalog client carries the
// base URL the cover fetch compares a cover URL against, and whose processor
// serves the given cover resolution. The base URL must pass
// audiobookdb.TrustedBaseURL at construction (a non-conforming URL is
// blanked), so the fixtures use a real audiobookdb.org origin — the
// production shape — rather than an arbitrary fixture host.
func newCoverCatalogHandler(t *testing.T, baseURL, resolution string) *Handler {
	t.Helper()
	h := newTestHandler(t)
	h.svc.CoversDir = t.TempDir()
	h.svc.Processor = audio.NewProcessor("m4b-merge", h.svc.CoversDir, "", 1, "{author}/{title}", "info", "")
	h.svc.Processor.ApplyCoverResolution(resolution)
	av := new(atomic.Value)
	av.Store(audiobookdb.NewClient("k", baseURL))
	h.svc.AudiobookDB = av
	return h
}

// coverFetchRecorder records every cover fetch a capture attempted: the host
// the fetch asked DNS for AND the full URL it requested. The fetch's URL path
// is redacted from the log by design (see
// TestCoverFetchErrorRedactsPathQueryAndCredentials), so the requested URL is
// the observable that pins WHICH destination a cover path chose — a
// host-only assertion cannot distinguish /small.jpg from the persisted
// /medium.jpg, and a regression passing the persisted URL instead of the
// swapped one would pass host-only checks (finding: the backfill assertions
// did not establish which URL the capture received).
type coverFetchRecorder struct {
	mu    sync.Mutex
	hosts []string
	paths []string
}

func (r *coverFetchRecorder) add(host string) {
	r.mu.Lock()
	r.hosts = append(r.hosts, host)
	r.mu.Unlock()
}

// addPath records the full URL a fetch requested, in request order.
func (r *coverFetchRecorder) addPath(u string) {
	r.mu.Lock()
	r.paths = append(r.paths, u)
	r.mu.Unlock()
}

func (r *coverFetchRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.hosts)
}

func (r *coverFetchRecorder) pathList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.paths)
}

func (r *coverFetchRecorder) saw(host string) bool {
	return slices.Contains(r.list(), host)
}

// stubCoverFetch pins the cover-fetch seams and records what each fetch
// asked DNS for (the host and the full requested URL, in request order):
// the catalog's own origin resolves to a public address, every other host
// fails to resolve, and the pinned dial always refuses. No test depends on
// a live address answering, and an untrusted host can never be reached.
func stubCoverFetch(t *testing.T) *coverFetchRecorder {
	t.Helper()
	rec := &coverFetchRecorder{}
	oldLookup := lookupCoverHost
	lookupCoverHost = func(_ context.Context, host string) ([]string, error) {
		rec.add(host)
		// Exact hosts only: a prefix match would also answer for a
		// suffix-trick host such as audiobookdb.org.evil.example.
		switch host {
		case "audiobookdb.org", "cdn.audiobookdb.org", "cdn.example":
			return []string{"93.184.216.34"}, nil
		}
		return nil, net.UnknownNetworkError("no address for " + host)
	}
	t.Cleanup(func() { lookupCoverHost = oldLookup })
	oldDial := coverDialContext
	coverDialContext = func(_ context.Context, _ string, _ string) (net.Conn, error) {
		return nil, errRefused
	}
	t.Cleanup(func() { coverDialContext = oldDial })
	oldRecord := recordCoverHopForTest
	recordCoverHopForTest = func(u *url.URL) {
		rec.addPath(u.String())
	}
	t.Cleanup(func() { recordCoverHopForTest = oldRecord })
	return rec
}

// ── storeCoverForBookResolved: cover-only backfill ───────────────────────

// TestStoreCoverForBookResolvedBackfillsDerivative pins the cover-only
// backfill path: when NO catalog image resolves (the persisted cover_image_url
// is absent from both the book's and the release's images), the configured
// resolution is still applied to the persisted derivative key by swapping its
// suffix — so a backfill produces the chosen size instead of re-fetching the
// persisted Medium derivative unchanged.
func TestStoreCoverForBookResolvedBackfillsDerivative(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const persisted = baseURL + "/abcdef0123456789/medium.jpg"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionSmall)
	rec := stubCoverFetch(t)

	// Which URL the backfill fetches for that persisted derivative key: the
	// suffix swapped to the configured resolution, base key and origin kept.
	if got := coverDerivativeURL(persisted, audio.CoverResolutionSmall, baseURL); got != baseURL+"/abcdef0123456789/small.jpg" {
		t.Fatalf("backfill URL = %q; want the persisted key swapped to the small derivative", got)
	}

	snap := &BookSnapshot{BookID: 1}
	// No images on either record: resolveSelectedImage returns nil, the
	// backfill branch.
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, nil, nil, persisted)
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — the stubbed dial refuses every fetch", file, ok)
	}
	// The derivative swap APPLIED: the requested paths prove which URL the
	// capture received. The refusing fixture receives the Small derivative
	// first, then the persisted Medium URL as the fallback of last resort
	// (production retries the persisted URL when the Small derivative fails).
	paths := rec.pathList()
	want := []string{baseURL + "/abcdef0123456789/small.jpg", persisted}
	if !slices.Equal(paths, want) {
		t.Errorf("requested paths = %v; want %v (the Small derivative first, then the persisted Medium fallback)", paths, want)
	}
}

// TestStoreCoverForBookResolvedBackfillForeignURLRefused pins the sibling
// rule: a persisted URL that is NOT a derivative-ready catalog key (a foreign
// absolute URL) gets no suffix swap — the resolution applies to catalog keys
// only — and the automatic fetch then REFUSES the foreign URL (the catalog
// origin gate rejects a host that is not the catalog's own origin; the
// swap marker is logged). The server never contacts a foreign host during a
// normal Match save (finding: a foreign catalog image was fetched
// automatically under only the public-HTTPS policy).
func TestStoreCoverForBookResolvedBackfillForeignURLRefused(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const persisted = "https://other.example/cover.png"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionSmall)
	rec := stubCoverFetch(t)

	if got := coverDerivativeURL(persisted, audio.CoverResolutionSmall, baseURL); got != persisted {
		t.Fatalf("foreign URL = %q; want it unchanged (no derivative swap off the catalog origin)", got)
	}

	logBuf := &strings.Builder{}
	log.SetOutput(logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, nil, nil, persisted)
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — every fetch fails", file, ok)
	}
	if !strings.Contains(logBuf.String(), "applies to catalog keys only") {
		t.Errorf("a foreign persisted URL was swapped anyway; log: %s", logBuf.String())
	}
	// The foreign host must NOT have been resolved or dialed: the gate
	// refuses it before any network activity.
	if rec.saw("other.example") {
		t.Errorf("the foreign URL was resolved anyway: %v; the catalog gate must refuse it", rec.list())
	}
}

// ── resolveSelectedImage: differently sized catalog URLs ──────────────────

// TestResolveSelectedImageMatchesDifferentlySizedDerivatives pins the
// normalized comparison: Match persists the derivative URL it rewrote the
// catalog image to (e.g. /medium.jpg), while the catalog record may carry the
// SAME image under a different derivative (e.g. /small.webp). Both sides are
// reduced to the content-addressed base key before comparing, so the image
// still resolves. Under the old exact/one-sided comparison it matched neither
// the persisted derivative nor its stripped key, and the persisted URL fell
// through to the caller as a direct fetch of a derivative the operator never
// selected at that size.
func TestResolveSelectedImageMatchesDifferentlySizedDerivatives(t *testing.T) {
	const base = "https://audiobookdb.org"
	cases := []struct {
		name      string
		persisted string
		imageURL  string
		where     string // "release" or "book"
		wantID    string
		wantNil   bool
	}{
		{
			name:      "persisted medium matches catalog small webp",
			persisted: base + "/release-key/medium.jpg",
			imageURL:  base + "/release-key/small.webp",
			where:     "release",
			wantID:    "cand",
		},
		{
			name:      "persisted small matches catalog detail",
			persisted: base + "/book-key/small.jpg",
			imageURL:  base + "/book-key/detail.webp",
			where:     "book",
			wantID:    "cand",
		},
		{
			name:      "persisted bare key matches catalog medium",
			persisted: base + "/release-key",
			imageURL:  base + "/release-key/medium.jpg",
			where:     "release",
			wantID:    "cand",
		},
		{
			name:      "a different image still does not match",
			persisted: base + "/release-key/medium.jpg",
			imageURL:  base + "/other-key/small.webp",
			where:     "release",
			wantNil:   true,
		},
		// A foreign direct URL is NOT a catalog key: two distinct direct
		// URLs on one foreign host (/art/small.webp, /art/medium.jpg) must
		// not conflate to one base key, so the persisted selection matches
		// only its exact URL.
		{
			name:      "foreign direct URL matches only exactly",
			persisted: "https://foreign.example/art/small.webp",
			imageURL:  "https://foreign.example/art/medium.jpg",
			where:     "release",
			wantNil:   true,
		},
		{
			name:      "foreign direct URL exact match still resolves",
			persisted: "https://foreign.example/art/small.webp",
			imageURL:  "https://foreign.example/art/small.webp",
			where:     "release",
			wantID:    "cand",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand := audiobookdb.Image{ID: "cand", URL: tc.imageURL, Width: 800, Height: 800}
			unrelated := audiobookdb.Image{ID: "other", URL: base + "/unrelated/medium.jpg", Width: 800, Height: 800}
			release := &audiobookdb.Release{}
			book := &audiobookdb.Book{}
			if tc.where == "release" {
				release.Images = []audiobookdb.Image{cand, unrelated}
			} else {
				book.Images = []audiobookdb.Image{cand, unrelated}
			}

			img := resolveSelectedImage(book, release, tc.persisted)
			if tc.wantNil {
				if img != nil {
					t.Fatalf("resolveSelectedImage = %+v; want nil — a different image must never stand in for the selection", img)
				}
				return
			}
			if img == nil || img.ID != tc.wantID {
				t.Fatalf("resolveSelectedImage = %+v; want the image with ID %q", img, tc.wantID)
			}
		})
	}
}

// ── storeCoverForBookResolved: untrusted sourceUrl ────────────────────────

// TestStoreCoverForBookResolvedSkipsUntrustedSourceURL pins the egress gate
// on the capture path: a catalog image whose sourceUrl points at an arbitrary
// host is NEVER fetched during a normal Match save (finding: egress-identity
// disclosure). The original fetch falls through to the detail derivative on
// the catalog's own origin instead, and the untrusted host is never resolved.
// The fixture carries a RECOGNIZED bare hex base key so the detail
// derivative is actually attempted (a non-hex key is not derivative-ready
// and the fall-through would never be exercised).
func TestStoreCoverForBookResolvedSkipsUntrustedSourceURL(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const untrusted = "https://evil.example/original.jpg"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: baseURL + "/abcdef0123456789", Width: 1000, Height: 1000, SourceURL: untrusted},
		},
	}

	logBuf := &strings.Builder{}
	log.SetOutput(logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, book, nil, "")
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — every fetch fails", file, ok)
	}
	if rec.saw("evil.example") {
		t.Errorf("the untrusted sourceUrl host was resolved: %v; the catalog's own origin must be the only egress", rec.list())
	}
	if !rec.saw("audiobookdb.org") {
		t.Errorf("the detail-derivative fallback never reached the catalog host; resolved: %v", rec.list())
	}
	if !strings.Contains(logBuf.String(), "degrading to the detail derivative") {
		t.Errorf("the untrusted original did not degrade to the detail derivative; log: %s", logBuf.String())
	}
}

// TestStoreCoverForBookResolvedFetchesTrustedSourceURL is the positive
// control: the gate is the ORIGIN, not "never fetch a sourceUrl". A sourceUrl
// on the catalog's own origin or a subdomain IS fetched as the original, so
// the skip above cannot be explained by the original fetch being disabled
// outright.
func TestStoreCoverForBookResolvedFetchesTrustedSourceURL(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const trusted = "https://cdn.audiobookdb.org/original.jpg"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	book := &audiobookdb.Book{
		ID: "42",
		Images: []audiobookdb.Image{
			{ID: "b1", URL: baseURL + "/abcdef0123456789", Width: 1000, Height: 1000, SourceURL: trusted},
		},
	}

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, book, nil, "")
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — the stubbed dial refuses every fetch", file, ok)
	}
	if !rec.saw("cdn.audiobookdb.org") {
		t.Errorf("the trusted sourceUrl was not fetched; resolved: %v", rec.list())
	}
}

// ── coverTrustedOrigin: apex host under the api endpoint ─────────────────

// TestStoreCoverForBookResolvedApexDerivativeUnderAPI pins the host-set fix
// (finding: the cover gate rejected the apex host under the
// api.audiobookdb.org/api endpoint): the cover gate accepts the hosts the
// base-URL validator accepts — the apex and its subdomains — so an apex
// derivative swap applies under that base, while a lookalike host stays
// refused.
func TestStoreCoverForBookResolvedApexDerivativeUnderAPI(t *testing.T) {
	const baseURL = "https://api.audiobookdb.org/api"

	// The apex derivative swap applies under the api base.
	if got := coverDerivativeURL("https://audiobookdb.org/abcdef0123456789/medium.jpg", audio.CoverResolutionSmall, baseURL); got != "https://audiobookdb.org/abcdef0123456789/small.jpg" {
		t.Fatalf("apex derivative swap = %q; want the small derivative on the apex origin", got)
	}
	// The lookalike host stays refused: no swap, no trust.
	if got := coverDerivativeURL("https://audiobookdb.org.evil.example/abcdef0123456789/medium.jpg", audio.CoverResolutionSmall, baseURL); got != "https://audiobookdb.org.evil.example/abcdef0123456789/medium.jpg" {
		t.Fatalf("lookalike derivative swap = %q; want the URL unchanged (lookalike refused)", got)
	}
	if coverTrustedOrigin("https://audiobookdb.org.evil.example/x.jpg", baseURL) {
		t.Error("the lookalike host was trusted; want it refused")
	}
}

// ── assertCoverDestination: the gate runs before any network activity ────

// TestAssertCoverDestinationRefusesBeforeDNS pins the order: the automatic
// fetch's trust gate runs BEFORE the public-address/DNS validation, so an
// out-of-policy destination is refused with no lookup at all (finding: a
// redirect destination the policy already rejects still got a DNS lookup
// before the gate refused it). The gate needs only the hostname, not a
// resolved address. The public-address guard still runs for destinations the
// gate allows.
func TestAssertCoverDestinationRefusesBeforeDNS(t *testing.T) {
	oldLookup := lookupCoverHost
	var lookups []string
	lookupCoverHost = func(_ context.Context, host string) ([]string, error) {
		lookups = append(lookups, host)
		return []string{"93.184.216.34"}, nil
	}
	t.Cleanup(func() { lookupCoverHost = oldLookup })

	refused, err := url.Parse("https://evil.example/next.jpg")
	if err != nil {
		t.Fatal(err)
	}
	gate := func(*url.URL) error { return errors.New("not a catalog origin") }
	if _, err := assertCoverDestination(context.Background(), refused, gate); err == nil {
		t.Fatal("assertCoverDestination accepted an out-of-policy destination; want a refusal")
	}
	if len(lookups) != 0 {
		t.Errorf("DNS lookups ran before the gate refused: %v; the gate must refuse before any network activity", lookups)
	}

	// A destination the REAL catalog gate ALLOWS still goes through the
	// public-address guard: the guard is not skipped, only ordered after
	// the gate.
	h := newCoverCatalogHandler(t, "https://audiobookdb.org", audio.CoverResolutionOriginal)
	gate = h.catalogCoverTrustGate("https://cdn.audiobookdb.org/next.jpg")
	allowed, err := url.Parse("https://cdn.audiobookdb.org/next.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assertCoverDestination(context.Background(), allowed, gate); err != nil {
		t.Errorf("assertCoverDestination refused an allowed public destination: %v", err)
	}
	if !slices.Contains(lookups, "cdn.audiobookdb.org") {
		t.Errorf("the allowed destination was not DNS-validated: %v; the public-address guard must run", lookups)
	}
}

// ── catalogCoverTrustGate: the automatic-fetch trust policy ──────────────

// TestCatalogCoverTrustGate pins the automatic-fetch trust policy: EVERY
// automatic URL carries the catalog-origin gate, regardless of its initial
// host — a foreign catalog-derived URL is refused too (finding: a foreign
// catalog image was fetched automatically under only the public-HTTPS
// policy, bypassing the catalog allowlist). Every hop, including a redirect
// destination, must stay on the catalog's own trusted origin. Only an empty
// URL carries no gate (there is nothing to fetch); an explicit operator
// fetch never calls this helper (it passes nil).
func TestCatalogCoverTrustGate(t *testing.T) {
	const baseURL = "https://api.audiobookdb.org/api"
	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)

	cases := []struct {
		name, coverURL string
		wantGate       bool
	}{
		{"trusted apex carries the gate", "https://audiobookdb.org/original.jpg", true},
		{"trusted subdomain carries the gate", "https://cdn.audiobookdb.org/original.jpg", true},
		{"foreign URL carries the gate", "https://other.example/cover.png", true},
		// A local asset carries the gate too (the helper gates every
		// non-empty URL regardless of the initial host), but its host has
		// no origin to check, so the gate refuses the hop.
		{"local asset carries no host to check", "/covers/abc.jpg", true},
		{"empty URL carries no gate", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := h.catalogCoverTrustGate(tc.coverURL)
			if tc.wantGate && gate == nil {
				t.Errorf("catalogCoverTrustGate(%q) = nil; want the catalog trust gate", tc.coverURL)
			}
			if !tc.wantGate && gate != nil {
				t.Errorf("catalogCoverTrustGate(%q) = non-nil; want no gate (nothing to fetch)", tc.coverURL)
			}
			if gate != nil {
				// The gate refuses a hop off the catalog origin — including
				// a foreign initial URL's own host.
				bad, err := url.Parse("https://evil.example/next.jpg")
				if err != nil {
					t.Fatal(err)
				}
				if err := gate(bad); err == nil {
					t.Errorf("the gate accepted an off-catalog hop %q; want a refusal", bad)
				}
				good, err := url.Parse("https://cdn.audiobookdb.org/next.jpg")
				if err != nil {
					t.Fatal(err)
				}
				if err := gate(good); err != nil {
					t.Errorf("the gate refused a same-catalog hop %q: %v", good, err)
				}
			}
		})
	}
}

// ── storeCoverForBookResolved: original backfill fallback ────────────────

// TestStoreCoverForBookResolvedOriginalBackfillDegrades pins the cover-only
// backfill at the "original" setting (finding: img nil + a persisted
// /medium.jpg + original skipped the conversion and stored the Medium cover
// unchanged): a recognized catalog selection resolves its Detail derivative
// instead of storing the persisted Medium derivative as the "original". A
// foreign URL keeps its passthrough.
func TestStoreCoverForBookResolvedOriginalBackfillDegrades(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const persisted = baseURL + "/abcdef0123456789/medium.jpg"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	snap := &BookSnapshot{BookID: 1}
	// No images on either record: the backfill branch.
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, nil, nil, persisted)
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — the stubbed dial refuses every fetch", file, ok)
	}
	// The Medium cover must NOT have been stored unchanged: the Detail
	// derivative is attempted first, then the persisted URL as the fallback
	// of last resort.
	paths := rec.pathList()
	want := []string{baseURL + "/abcdef0123456789/detail.jpg", persisted}
	if !slices.Equal(paths, want) {
		t.Errorf("requested paths = %v; want %v (the Detail derivative first, then the persisted Medium fallback)", paths, want)
	}
}

// TestStoreCoverForBookResolvedOriginalBackfillForeignRefused pins the
// sibling rule at "original": a foreign persisted URL has no Detail
// derivative, and the automatic fetch then REFUSES it (the catalog origin
// gate rejects a host that is not the catalog's own origin). The server
// never contacts a foreign host during a normal Match save.
func TestStoreCoverForBookResolvedOriginalBackfillForeignRefused(t *testing.T) {
	const baseURL = "https://audiobookdb.org"
	const persisted = "https://other.example/cover.png"

	h := newCoverCatalogHandler(t, baseURL, audio.CoverResolutionOriginal)
	rec := stubCoverFetch(t)

	snap := &BookSnapshot{BookID: 1}
	file, ok := h.storeCoverForBookResolved(context.Background(), 1, snap, nil, nil, persisted)
	if ok || file != "" {
		t.Fatalf("store = (%q, %v); want (\"\", false) — every fetch fails", file, ok)
	}
	// The foreign URL must NOT have been resolved or dialed: the gate
	// refuses it before any network activity.
	if rec.saw("other.example") {
		t.Errorf("the foreign URL was resolved anyway: %v; the catalog gate must refuse it", rec.list())
	}
}
