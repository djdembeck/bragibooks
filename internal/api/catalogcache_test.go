package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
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

// TestCatalogCacheLateOrdinaryStoreCannotOverwriteRefresh pins the
// late-store fence: an ordinary request that misses the cache and fetches
// OLD upstream data, while a concurrent refresh=1 request fetches FRESH
// data and stores it, must NOT overwrite the refreshed entry when the
// ordinary request finishes last. The ordinary request captured the key's
// generation before it fetched; the refresh bumps it, so the ordinary
// store is refused and the fresh body survives for the rest of the TTL.
// Sequential refreshes still replace the entry (each bump moves the
// generation forward).
func TestCatalogCacheLateOrdinaryStoreCannotOverwriteRefresh(t *testing.T) {
	// Two stub bodies: the ordinary request fetches "OLD", the refresh
	// fetches "FRESH". The handler gates each request so the ordering is
	// deterministic: ordinary starts, refresh starts, refresh finishes,
	// ordinary finishes LAST.
	oldBody := `{"id":"OLD123456","title":"Old"}`
	freshBody := `{"id":"FRESH123","title":"Fresh"}`
	var ordinaryStarted, refreshStarted, releaseOrdinary, releaseRefresh = make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mode int32 // 0 = serve old, 1 = serve fresh
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&mode) == 0 {
			// The ordinary request's fetch: signal start, then hold until
			// released so it finishes AFTER the refresh.
			close(ordinaryStarted)
			<-releaseOrdinary
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, oldBody)
			return
		}
		// The refresh request's fetch: signal start, then hold until
		// released so it finishes BEFORE the ordinary request.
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

	ordinaryDone := make(chan int, 1)
	refreshDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", ""))
		ordinaryDone <- w.Code
	}()
	<-ordinaryStarted
	go func() {
		atomic.StoreInt32(&mode, 1)
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinPathRequest(t, "B00B5HZGUG", "refresh=1"))
		refreshDone <- w.Code
	}()
	<-refreshStarted
	// The refresh finishes first and stores the fresh body.
	close(releaseRefresh)
	if code := <-refreshDone; code != http.StatusOK {
		t.Fatalf("refresh status = %d; want 200", code)
	}
	// The ordinary request finishes LAST with the stale body.
	close(releaseOrdinary)
	if code := <-ordinaryDone; code != http.StatusOK {
		t.Fatalf("ordinary status = %d; want 200", code)
	}

	// A third ordinary call must serve the FRESH body: the ordinary
	// request's stale store was refused by the generation fence.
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
