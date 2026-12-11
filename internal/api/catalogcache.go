package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Match page's lookup endpoints are per-request proxies to the
// AudiobookDB catalog: every navigation back to Match re-ran every lookup
// and re-spent the upstream free-tier quota. This is the server-side
// response cache that keeps a second browser, a reload, or a different
// device from re-hitting the upstream. It is process-scoped: it dies on
// server restart (a restart re-fetches, which is correct) and is shared
// across browsers/tabs/devices on the same server. The CLIENT-side session
// cache (web/src/lib/matchSessionCache.ts) still owns instant navigation
// and operator state; this cache is additive and cannot preserve unsaved
// client state.
//
// Design decisions (fixed):
// - Success-only: only http.StatusOK responses are stored. A 404 (ASIN not
//   in catalog) must stay a live lookup so a catalog that later adds the
//   record resolves on retry; a 429/5xx must not be sticky.
// - Evidence exception: GetMatchEvidence always answers 200 even when the
//   upstream failed, so its store is gated on matchCatalog.usable() — a
//   degraded report is never cached.
// - Canonical key: the catalog client's live KeyIdentity prefix + path +
//   sorted query with "refresh" removed, so the key is stable regardless of
//   param order and never matches across a catalog-source change.
// - Refresh bypass: a request carrying a refresh query param skips the
//   cache LOOKUP (it re-fetches upstream). On a successful 200 it then
//   STORES the fresh body under the canonical key, so the operator's forced
//   refresh updates the shared cache instead of leaving a stale entry for
//   other browsers/devices for the rest of the TTL.
// - No conditional headers: no Cache-Control/ETag/Last-Modified; the cache
//   is server-internal and the UI is the only consumer.

type catalogCacheEntry struct {
	body        []byte
	contentType string
	storedAt    time.Time
}

type catalogCache struct {
	mu      sync.RWMutex
	entries map[string]catalogCacheEntry
}

// catalogCacheTTL bounds an entry's lifetime. The bound is enforced on
// every insert (a simple linear sweep under the write lock is fine: the
// working set is a few hundred entries). No LRU, no background goroutine.
const catalogCacheTTL = 24 * time.Hour

// canonicalCatalogKey builds the cache key: the live KeyIdentity prefix +
// path + sorted query with "refresh" removed. identity is "" when no
// client is set. The identity prefix makes the cache correct across
// catalog-source changes (a new client produces a new identity, so old
// entries are never matched); the live read means the prefix always
// follows the current client.
func canonicalCatalogKey(identity string, u *url.URL) string {
	q := url.Values{}
	for k, vs := range u.Query() {
		if k == "refresh" {
			continue
		}
		q[k] = vs
	}
	return identity + " " + u.Path + "?" + q.Encode()
}

// lookup returns the cached body for key, or false when absent/expired.
// (Refresh requests never call lookup; they always re-fetch.)
func (c *catalogCache) lookup(key string) ([]byte, string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, "", false
	}
	if time.Since(entry.storedAt) >= catalogCacheTTL {
		return nil, "", false
	}
	return entry.body, entry.contentType, true
}

// store records a successful (200) response body under key. Every insert
// sweeps entries older than the TTL first (the bound is linear and cheap).
func (c *catalogCache) store(key string, body []byte, contentType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for k, entry := range c.entries {
		if now.Sub(entry.storedAt) >= catalogCacheTTL {
			delete(c.entries, k)
		}
	}
	c.entries[key] = catalogCacheEntry{body: body, contentType: contentType, storedAt: now}
}

// clear drops every entry (catalog-source change).
func (c *catalogCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]catalogCacheEntry{}
}

// clearEvidenceForBook drops every entry whose key's path is
// /api/books/{bookID}/match-evidence (path-anchored, not a substring
// match): a source-snapshot write or a book delete makes the evidence
// report stale, and the entry must not keep serving it.
func (c *catalogCache) clearEvidenceForBook(bookID int64) {
	prefix := "/api/books/" + strconv.FormatInt(bookID, 10) + "/match-evidence"
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		// The key is "<identity> <path>?<query>": the path is everything
		// between the first space and the first "?".
		rest := key[strings.IndexByte(key, ' ')+1:]
		path := rest
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		if path == prefix {
			delete(c.entries, key)
		}
	}
}

// writeJSONCached marshals v ONCE and writes it, storing the body under
// key only when the caller's success gate passes (status == 200 && store).
// The body is written exactly as marshaled — do NOT re-marshal after the
// write (the json.Encoder appends a trailing newline a second
// json.Marshal would not, so a re-marshal body would differ from the
// served bytes). On a marshal error it falls back to writeJSON and stores
// nothing. The store argument lets each caller apply its own gate: the
// search handlers pass true (a 200 from them is always a genuine success);
// GetMatchEvidence passes cat.usable() (a degraded 200 is never stored).
func writeJSONCached(w http.ResponseWriter, status int, v any, cache *catalogCache, key string, store bool) {
	body, err := json.Marshal(v)
	if err != nil {
		writeJSON(w, status, v)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	if status == http.StatusOK && store && cache != nil {
		cache.store(key, body, "application/json")
	}
}
