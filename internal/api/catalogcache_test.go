package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
)

// asinPathRequest builds a GET /api/search/by-asin/{asin} request with the
// chi route context the handler reads (optionally carrying a query string).
func asinPathRequest(t *testing.T, asin string, query string) *http.Request {
	t.Helper()
	target := "/api/search/by-asin/" + asin
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest("GET", target, nil)
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = []string{"asin"}
	ctx.URLParams.Values = []string{asin}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
}

type catalogTestResponse struct {
	status int
	body   string
}

func closeCatalogTestGate(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func waitCatalogTestSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitCatalogTestWorker(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Errorf("timed out waiting for %s worker to finish", label)
	}
}

// TestCanonicalCatalogKeyUsesResponseParameters pins endpoint-specific keying.
func TestCanonicalCatalogKeyUsesResponseParameters(t *testing.T) {
	key := func(target string) string {
		t.Helper()
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		return canonicalCatalogKey("client", u)
	}

	cases := []struct {
		name, first, second string
	}{
		{
			name:   "search ignores unused params and normalizes effective defaults",
			first:  "/api/search?query=story&types=books%2C%20releases&skip=bad&unused=x",
			second: "/api/search?query=story&types=books%2Creleases&skip=0&take=20&refresh=1",
		},
		{
			name:   "search canonicalizes types as a trimmed set",
			first:  "/api/search?query=story&types=books%2C%20releases%2Cbooks&skip=0&take=20",
			second: "/api/search?query=story&types=releases%2Cbooks",
		},
		{
			name:   "search clamps negative skip and nonpositive take",
			first:  "/api/search?query=story&types=books&skip=-3&take=0",
			second: "/api/search?query=story&types=books&skip=0&take=500",
		},
		{
			name:   "search clamps take above upstream cap",
			first:  "/api/search?query=story&take=501",
			second: "/api/search?query=story&take=500",
		},
		{
			name:   "search invalid take uses handler default",
			first:  "/api/search?query=story&take=bad",
			second: "/api/search?query=story&take=20",
		},
		{
			name:   "book details ignore unused params and normalize default include",
			first:  "/api/search/books/book-a?unused=x",
			second: "/api/search/books/book-a?include=external%2Cgenres%2Cpeople%2Creleases%2Cseries%2Ctags%2Cimages",
		},
		{
			name:   "release details ignore unused params and normalize default include",
			first:  "/api/search/releases/release-a?unused=x",
			second: "/api/search/releases/release-a?include=book%2CchapterDetail%2Cexternal%2Cimages%2Clanguage%2Cpeople%2Cpublishers",
		},
		{
			name:   "ASIN lookup ignores query params",
			first:  "/api/search/by-asin/B00B5HZGUG?unused=x&refresh=1",
			second: "/api/search/by-asin/B00B5HZGUG",
		},
		{
			name:   "evidence key keeps only trimmed selection",
			first:  "/api/books/1/match-evidence?book_id=%20book-a%20&release_id=%20rel-a%20&unused=x",
			second: "/api/books/1/match-evidence?book_id=book-a&release_id=rel-a&refresh=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if first, second := key(tc.first), key(tc.second); first != second {
				t.Errorf("equivalent request keys differ:\n first: %s\nsecond: %s", first, second)
			}
		})
	}

	for _, tc := range []struct {
		name, first, second string
	}{
		{
			name:   "explicit whitespace type remains distinct from default books",
			first:  "/api/search?query=story&types=%20",
			second: "/api/search?query=story",
		},
		{
			name:   "comma-only type set remains distinct from default books",
			first:  "/api/search?query=story&types=,,",
			second: "/api/search?query=story&types=books",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if first, second := key(tc.first), key(tc.second); first == second {
				t.Errorf("different request keys collide: %s", first)
			}
		})
	}
}

func TestCatalogCacheBoundsAndInvalidationFences(t *testing.T) {
	cache := &catalogCache{}
	for i := 0; i <= catalogCacheMaxEntries; i++ {
		cache.store(fmt.Sprintf("entry-%d", i), []byte("body"), "application/json")
	}
	if got := len(cache.entries); got > catalogCacheMaxEntries {
		t.Fatalf("entry count = %d; want at most %d", got, catalogCacheMaxEntries)
	}
	if cache.retainedBytes > catalogCacheMaxBytes {
		t.Fatalf("retained bytes = %d; want at most %d", cache.retainedBytes, catalogCacheMaxBytes)
	}

	byteBound := &catalogCache{}
	byteBound.store("first", make([]byte, catalogCacheMaxBytes/2), "application/json")
	byteBound.store("second", make([]byte, catalogCacheMaxBytes/2), "application/json")
	if len(byteBound.entries) != 1 || byteBound.retainedBytes > catalogCacheMaxBytes {
		t.Fatalf("byte-bound cache retained %d entries and %d bytes", len(byteBound.entries), byteBound.retainedBytes)
	}

	oversized := &catalogCache{}
	oversized.store("large", []byte("old response"), "application/json")
	oldRevision := oversized.generation()
	oversized.publishRefresh("large", make([]byte, catalogCacheMaxBytes), "application/json")
	if _, _, ok := oversized.lookup("large"); ok {
		t.Fatal("oversized refresh left the stale cached response in place")
	}
	oversized.storeIfFresh("large", []byte("late stale response"), "application/json", oldRevision)
	if _, _, ok := oversized.lookup("large"); ok {
		t.Fatal("stale in-flight store repopulated an oversized refresh key")
	}
	if oversized.retainedBytes > catalogCacheMaxBytes {
		t.Fatalf("oversized refresh retained %d bytes", oversized.retainedBytes)
	}

	cleared := &catalogCache{}
	cleared.store("same-key", []byte("old"), "application/json")
	oldRevision = cleared.generation()
	cleared.clear()
	cleared.storeIfFresh("same-key", []byte("late"), "application/json", oldRevision)
	if _, _, ok := cleared.lookup("same-key"); ok {
		t.Fatal("cache clear did not fence an in-flight store")
	}

	evidence := &catalogCache{}
	evidenceKey := "client /api/books/7/match-evidence?book_id=book-a"
	evidence.store(evidenceKey, []byte("old report"), "application/json")
	oldRevision = evidence.generation()
	evidence.clearEvidenceForBook(7)
	evidence.storeIfFresh(evidenceKey, []byte("late report"), "application/json", oldRevision)
	if _, _, ok := evidence.lookup(evidenceKey); ok {
		t.Fatal("evidence invalidation did not fence an in-flight report")
	}
}

func TestCatalogRefreshRequiresCSRFUnlessBearerAuthenticated(t *testing.T) {
	serve := func(state config.AdminAuthState, auth, cookie, header string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/search?query=story&refresh=1", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: cookie})
		}
		if header != "" {
			req.Header.Set(csrfHeaderName, header)
		}
		w := httptest.NewRecorder()
		RequireAdminWithState(func() config.AdminAuthState { return state })(okHandler()).ServeHTTP(w, req)
		return w
	}

	if got := serve(config.AdminAuthState{}, "", "", ""); got.Code != http.StatusForbidden {
		t.Fatalf("keyless refresh without CSRF = %d; want 403", got.Code)
	}
	normal := httptest.NewRequest(http.MethodGet, "/api/search?query=story", nil)
	normal.RemoteAddr = "127.0.0.1:1234"
	normalResponse := httptest.NewRecorder()
	RequireAdminWithState(func() config.AdminAuthState { return config.AdminAuthState{} })(okHandler()).ServeHTTP(normalResponse, normal)
	if normalResponse.Code != http.StatusOK {
		t.Fatalf("keyless safe GET without CSRF = %d; want 200", normalResponse.Code)
	}
	bearerState := config.AdminAuthState{Enabled: true, KeyDigest: keyDigestOf("secret")}
	if got := serve(bearerState, "Bearer secret", "", ""); got.Code != http.StatusOK {
		t.Fatalf("Bearer refresh without CSRF = %d; want 200", got.Code)
	}
}

// TestCatalogCacheHitAndRefresh pins the core server-cache contract: the
// upstream is hit ONCE for two identical requests (the second is served
// from the cache, with EQUAL DECODED bodies), a refresh request re-fetches
// upstream AND upserts the fresh body under the canonical key (a third
// non-refresh call returns the refreshed body).
func TestCatalogCacheHitAndRefresh(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	call := func(query string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", query))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200: %s", w.Code, w.Body)
		}
		var book map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &book); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return book
	}

	first := call("")
	second := call("")
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("upstream hits = %d after two identical calls; want 1 (the second is a cache hit)", hits)
	}
	if !jsonEqual(first, second) {
		t.Errorf("cached body differs from the first: first=%v second=%v", first, second)
	}

	// The refresh bypass re-fetches AND upserts the fresh body.
	upstreamBody := `{"id":"REFRESHED123","title":"The Martian (refreshed)"}`
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, upstreamBody)
	})
	refreshed := call("refresh=1")
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("upstream hits = %d after the refresh call; want 2 (the refresh bypass re-fetches)", hits)
	}
	if refreshed["id"] != "REFRESHED123" {
		t.Errorf("refresh body id = %v; want REFRESHED123", refreshed["id"])
	}
	// A third non-refresh call returns the refreshed body: the refresh
	// UPSERTED the canonical key instead of leaving a stale entry.
	third := call("")
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("upstream hits = %d after the third call; want 2 (the third is a cache hit on the upserted body)", hits)
	}
	if third["id"] != "REFRESHED123" {
		t.Errorf("third body id = %v; want REFRESHED123 (the refresh upserted the canonical key)", third["id"])
	}
}

// TestCatalogCacheNeverCachesFailures pins the success-only rule: a 429
// and a 404 are NOT sticky — a later 200 resolves.
func TestCatalogCacheNeverCachesFailures(t *testing.T) {
	var hits int32
	var mode int32 // 0 = 429, 1 = 404, 2 = 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		switch atomic.LoadInt32(&mode) {
		case 0:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"errors":[{"detail":"rate limited"}]}`)
		case 1:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"detail":"not found"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"LATER123456","title":"Resolved"}`)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	call := func() int {
		t.Helper()
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", ""))
		return w.Code
	}

	if code := call(); code != http.StatusTooManyRequests {
		t.Fatalf("first status = %d; want 429", code)
	}
	// The 429 must not be cached: the second call re-fetches.
	if code := call(); code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d; want 429 (the 429 was cached)", code)
	}
	if hits := atomic.LoadInt32(&hits); hits != 2 {
		t.Errorf("upstream hits = %d; want 2 (the 429 was cached)", hits)
	}
	atomic.StoreInt32(&mode, 1)
	if code := call(); code != http.StatusNotFound {
		t.Fatalf("404 status = %d; want 404", code)
	}
	// The 404 must not be cached: a later 200 resolves.
	atomic.StoreInt32(&mode, 2)
	if code := call(); code != http.StatusOK {
		t.Fatalf("post-404 status = %d; want 200 (the 404 was cached)", code)
	}
	if hits := atomic.LoadInt32(&hits); hits != 4 {
		t.Errorf("upstream hits = %d; want 4 (a cached failure would have skipped the re-fetch)", hits)
	}
}

// TestCatalogCacheEvidenceDegradedNotStored pins the evidence gate: a
// degraded 200 (the upstream book fetch failed) is never cached, so a
// repeat call re-fetches; once the upstream succeeds, the report IS cached
// (a third call is a cache hit).
func TestCatalogCacheEvidenceDegradedNotStored(t *testing.T) {
	var hits int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":[{"detail":"upstream failure"}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"book-a","title":"The Book","releases":[{"id":"release-a"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("", srv.URL))
	h.svc.AudiobookDB = av
	if _, err := h.svc.DB.Exec("INSERT INTO books (id, title, status) VALUES (1, 'Book', 'pending')"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	call := func() int {
		t.Helper()
		req := newMatchEvidenceRequest(t, "1", "?book_id=book-a")
		w := httptest.NewRecorder()
		h.GetMatchEvidence(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 — body: %s", w.Code, w.Body.String())
		}
		return w.Code
	}

	// The upstream fails: the report is degraded (lookup_failed) but 200.
	fail.Store(true)
	call()
	if hits := atomic.LoadInt32(&hits); hits != 1 {
		t.Fatalf("upstream hits = %d; want 1", hits)
	}
	// A degraded report is never cached: the repeat call re-fetches.
	call()
	if hits := atomic.LoadInt32(&hits); hits != 2 {
		t.Errorf("upstream hits = %d; want 2 (the degraded report was cached)", hits)
	}
	// The upstream succeeds: the report is cached.
	fail.Store(false)
	call()
	if hits := atomic.LoadInt32(&hits); hits != 3 {
		t.Fatalf("upstream hits = %d; want 3 (the usable report was not cached)", hits)
	}
	call()
	if hits := atomic.LoadInt32(&hits); hits != 3 {
		t.Errorf("upstream hits = %d; want 3 (the third call should be a cache hit)", hits)
	}
}

// TestCatalogCacheEvidenceInvalidatedBySnapshot pins the snapshot-versioned
// evidence key: after the book's stored snapshot changes, the next evidence
// call re-fetches upstream (the old entry's key is no longer computed).
func TestCatalogCacheEvidenceInvalidatedBySnapshot(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"book-a","title":"The Book","releases":[{"id":"release-a"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("", srv.URL))
	h.svc.AudiobookDB = av
	seedBookWithASINMetadata(t, h, 1, "pending", "", completeSourceSnap(map[string]audio.SourceField{
		audio.FieldTitle: {Values: []string{"The Book"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
	}))

	call := func() {
		t.Helper()
		req := newMatchEvidenceRequest(t, "1", "?book_id=book-a")
		w := httptest.NewRecorder()
		h.GetMatchEvidence(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 — body: %s", w.Code, w.Body.String())
		}
	}

	call()
	call()
	if hits := atomic.LoadInt32(&hits); hits != 1 {
		t.Fatalf("upstream hits = %d after two calls; want 1 (the second is a cache hit)", hits)
	}
	// The snapshot changes: the evidence entry must not keep serving.
	if _, err := h.svc.DB.Exec(
		"UPDATE book_source_metadata SET payload = ? WHERE book_id = 1",
		`{"schema":1,"title":"Changed"}`,
	); err != nil {
		t.Fatalf("rewrite snapshot: %v", err)
	}
	call()
	if hits := atomic.LoadInt32(&hits); hits != 2 {
		t.Errorf("upstream hits = %d after the snapshot change; want 2 (the stale entry was served)", hits)
	}
}

// TestCatalogCacheSettingsClearsOnlyOnIdentityChange pins the Settings
// rule: a catalog-source change (a new base URL) clears the cache (the
// next call re-fetches); an unrelated save (num_cpus) with the key AND
// base URL identical keeps it (ShareStatusFrom preserves the identity).
//
// UpdateSettings rebuilds the catalog client from the LIVE config, so the
// test must align Config AND the live client on the same stub endpoint/key
// BEFORE warming: otherwise the rebuilt client points at the default
// (env-dependent) endpoint, ShareStatusFrom does NOT preserve the identity,
// the cache clears on every save, and a later call reaches an external
// endpoint. A SECOND stub endpoint proves the source-change clear without
// any external network.
func TestCatalogCacheSettingsClearsOnlyOnIdentityChange(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
	}))
	t.Cleanup(srv.Close)
	// The second stub endpoint for the source-change assertion: a different
	// base URL is a real catalog-source change, served locally. Its hit
	// counter proves the post-change call reached the NEW endpoint (the
	// cache was cleared), not the original stub.
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&otherHits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
	}))
	t.Cleanup(other.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	// The settings-flow harness: a real ConfigManager (UpdateSettings
	// reads the live config through it) with a throwaway save target.
	h := newSettingsTestService(t, newSettingsTestDB(t))
	// Align the LIVE config on the stub endpoint/key so the client UpdateSettings
	// rebuilds points back at the counting stub, not the default endpoint.
	live := h.svc.Config.Config()
	aligned := *live
	aligned.APIKey.BaseURL = srv.URL
	aligned.APIKey.APIKey = "k"
	h.svc.Config.Store(&aligned)
	// Point the client at the counting upstream so the cache keys and the
	// re-fetch target are the test's own server.
	h.svc.AudiobookDB.Store(audiobookdb.NewClient("k", srv.URL))

	call := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200: %s", w.Code, w.Body)
		}
	}
	putSettings := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.UpdateSettings(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("UpdateSettings status = %d; want 200: %s", w.Code, w.Body)
		}
	}

	// Warm the cache.
	call()
	call()
	if hits := atomic.LoadInt32(&hits); hits != 1 {
		t.Fatalf("upstream hits = %d after warm-up; want 1", hits)
	}

	// An unrelated save (num_cpus) keeps the cache: the rebuilt client's key
	// AND base URL are unchanged (the live config points at the stub), so
	// ShareStatusFrom preserves the identity and the cache survives.
	putSettings(`{"num_cpus":2}`)
	call()
	if hits := atomic.LoadInt32(&hits); hits != 1 {
		t.Errorf("upstream hits = %d after an unrelated save; want 1 (the cache was cleared)", hits)
	}

	// A real catalog-source change (a new base URL) clears it: the next call
	// re-fetches. The second stub proves the change locally — the post-change
	// call must reach the NEW endpoint (its hit counter rises), which only
	// happens when the cache was cleared and the client was rebuilt.
	putSettings(`{"audiobookdb_base_url":"` + other.URL + `"}`)
	call()
	if otherHits := atomic.LoadInt32(&otherHits); otherHits != 1 {
		t.Errorf("second-stub hits = %d after a base-URL change; want 1 (the cache was not cleared)", otherHits)
	}
}

// TestCatalogCacheClientSwapKeepsRequestIdentityBoundToItsClient pins one
// request's client snapshot: swapping the configured client while its upstream
// call is in flight cannot pair the first client's cache identity with the
// second client's response, and later requests use the second identity.
func TestCatalogCacheClientSwapKeepsRequestIdentityBoundToItsClient(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := closeCatalogTestGate(release)
	var firstHits, secondHits int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&firstHits, 1)
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"FIRST12345","title":"First"}`)
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&secondHits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"SECOND1234","title":"Second"}`)
	}))
	t.Cleanup(second.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	client := &syncValue{}
	client.Store(audiobookdb.NewClient("first-key", first.URL))
	h.svc.AudiobookDB = client
	finished := make(chan struct{})
	done := make(chan catalogTestResponse, 1)
	t.Cleanup(func() {
		unblock()
		waitCatalogTestWorker(t, finished, "client-swap")
	})
	request := asinPathRequest(t, "B00B5HZGUG", "")
	go func() {
		defer close(finished)
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, request)
		done <- catalogTestResponse{status: w.Code, body: w.Body.String()}
	}()
	waitCatalogTestSignal(t, started, "first client upstream request")
	client.Store(audiobookdb.NewClient("second-key", second.URL))
	unblock()
	firstResult := <-done
	if firstResult.status != http.StatusOK {
		t.Fatalf("first request status = %d; want 200: %s", firstResult.status, firstResult.body)
	}
	var firstBook map[string]any
	if err := json.Unmarshal([]byte(firstResult.body), &firstBook); err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if firstBook["id"] != "FIRST12345" {
		t.Fatalf("first request returned %v; want FIRST12345", firstBook["id"])
	}

	w := httptest.NewRecorder()
	h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("second request status = %d; want 200: %s", w.Code, w.Body)
	}
	var secondBook map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &secondBook); err != nil {
		t.Fatalf("decode second response: %v", err)
	}
	if secondBook["id"] != "SECOND1234" {
		t.Errorf("second request returned %v; want SECOND1234", secondBook["id"])
	}
	if got := atomic.LoadInt32(&firstHits); got != 1 {
		t.Errorf("first client hits = %d; want 1", got)
	}
	if got := atomic.LoadInt32(&secondHits); got != 1 {
		t.Errorf("second client hits = %d; want 1 (the first client's cache entry was reused)", got)
	}
}

// TestCatalogCacheLateOrdinaryStoreCannotOverwriteRefresh pins the
// late-store fence: an ordinary request that misses the cache and fetches
// OLD upstream data, while a concurrent refresh=1 request fetches FRESH
// data and stores it, must NOT overwrite the refreshed entry when the
// ordinary request finishes last. The ordinary request captured the cache
// revision before its upstream fetch, so publishing the refresh fences its
// late store and leaves the fresh body available for subsequent requests.
func TestCatalogCacheLateOrdinaryStoreCannotOverwriteRefresh(t *testing.T) {
	oldBody := `{"id":"OLD123456","title":"Old"}`
	freshBody := `{"id":"FRESH123","title":"Fresh"}`
	ordinaryStarted, refreshStarted := make(chan struct{}), make(chan struct{})
	releaseOrdinary, releaseRefresh := make(chan struct{}), make(chan struct{})
	unblockOrdinary := closeCatalogTestGate(releaseOrdinary)
	unblockRefresh := closeCatalogTestGate(releaseRefresh)
	var mode int32 // 0 = serve old, 1 = serve fresh
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&mode) == 0 {
			close(ordinaryStarted)
			<-releaseOrdinary
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, oldBody)
			return
		}
		close(refreshStarted)
		<-releaseRefresh
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, freshBody)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	ordinaryDone, refreshDone := make(chan catalogTestResponse, 1), make(chan catalogTestResponse, 1)
	ordinaryFinished, refreshFinished := make(chan struct{}), make(chan struct{})
	var refreshLaunched atomic.Bool
	t.Cleanup(func() {
		unblockOrdinary()
		unblockRefresh()
		waitCatalogTestWorker(t, ordinaryFinished, "ordinary")
		if refreshLaunched.Load() {
			waitCatalogTestWorker(t, refreshFinished, "refresh")
		}
	})
	ordinaryRequest := asinPathRequest(t, "B00B5HZGUG", "")
	refreshRequest := asinPathRequest(t, "B00B5HZGUG", "refresh=1")
	go func() {
		defer close(ordinaryFinished)
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, ordinaryRequest)
		ordinaryDone <- catalogTestResponse{status: w.Code, body: w.Body.String()}
	}()
	waitCatalogTestSignal(t, ordinaryStarted, "ordinary upstream request")
	refreshLaunched.Store(true)
	go func() {
		defer close(refreshFinished)
		atomic.StoreInt32(&mode, 1)
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, refreshRequest)
		refreshDone <- catalogTestResponse{status: w.Code, body: w.Body.String()}
	}()
	waitCatalogTestSignal(t, refreshStarted, "refresh upstream request")

	unblockRefresh()
	refresh := <-refreshDone
	if refresh.status != http.StatusOK {
		t.Fatalf("refresh status = %d; want 200: %s", refresh.status, refresh.body)
	}
	unblockOrdinary()
	ordinary := <-ordinaryDone
	if ordinary.status != http.StatusOK {
		t.Fatalf("ordinary status = %d; want 200: %s", ordinary.status, ordinary.body)
	}

	w := httptest.NewRecorder()
	h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("third status = %d; want 200: %s", w.Code, w.Body)
	}
	var book map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &book); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if book["id"] != "FRESH123" {
		t.Errorf("third body id = %v; want FRESH123 (the stale ordinary store overwrote the refresh)", book["id"])
	}
}
