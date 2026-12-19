package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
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
// - Canonical key: the selected catalog client's KeyIdentity prefix + path +
//   normalized response-affecting query parameters, so unused params cannot
//   fragment the cache and entries never match across source changes.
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
	mu            sync.RWMutex
	entries       map[string]catalogCacheEntry
	retainedBytes int
	// revision fences in-flight misses after a refresh or invalidation. It is
	// process-wide rather than per-key, so refresh state has constant memory;
	// an unrelated in-flight miss may lose a cache fill, never a response.
	revision uint64
}

// catalogCacheTTL bounds an entry's lifetime. Expired entries are removed on
// lookup or insert; no background goroutine is needed.
const (
	catalogCacheTTL        = 24 * time.Hour
	catalogCacheMaxEntries = 512
	catalogCacheMaxBytes   = 32 << 20
)

// canonicalCatalogKey builds a key from the parameters that affect each
// supported catalog response. `refresh` is an execution hint, not a response
// input; unrelated query parameters are ignored. identity binds the key to
// the exact catalog client selected for this request.
func canonicalCatalogKey(identity string, u *url.URL) string {
	values := u.Query()
	q := url.Values{}
	switch {
	case u.Path == "/api/search":
		types := values.Get("types")
		if types == "" {
			types = "books"
		}
		parts := strings.Split(types, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		parts = uniqueSortedStrings(parts)
		q.Set("query", values.Get("query"))
		q.Set("types", strings.Join(parts, ","))
		q.Set("skip", normalizedSearchSkip(values.Get("skip")))
		q.Set("take", normalizedSearchTake(values.Get("take")))
	case strings.HasPrefix(u.Path, "/api/search/books/"):
		include := values.Get("include")
		if include == "" {
			include = "external,genres,people,releases,series,tags,images"
		}
		q.Set("include", include)
	case strings.HasPrefix(u.Path, "/api/search/releases/"):
		include := values.Get("include")
		if include == "" {
			include = "book,chapterDetail,external,images,language,people,publishers"
		}
		q.Set("include", include)
	case strings.HasPrefix(u.Path, "/api/search/by-asin/"):
		// The ASIN is part of the path; no query parameter changes its result.
	case strings.HasPrefix(u.Path, "/api/books/") && strings.HasSuffix(u.Path, "/match-evidence"):
		q.Set("book_id", strings.TrimSpace(values.Get("book_id")))
		if releaseID := strings.TrimSpace(values.Get("release_id")); releaseID != "" {
			q.Set("release_id", releaseID)
		}
	default:
		for key, vs := range values {
			if key != "refresh" {
				q[key] = vs
			}
		}
	}
	return identity + " " + u.Path + "?" + q.Encode()
}

func normalizedSearchSkip(value string) string {
	skip := normalizedSearchInt(value, 0)
	if skip < 0 {
		return "0"
	}
	return strconv.Itoa(skip)
}

func normalizedSearchTake(value string) string {
	take := normalizedSearchInt(value, 20)
	if take <= 0 || take > 500 {
		return "500"
	}
	return strconv.Itoa(take)
}

func normalizedSearchInt(value string, defaultValue int) int {
	if value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func uniqueSortedStrings(values []string) []string {
	sort.Strings(values)
	unique := values[:0]
	for _, value := range values {
		if len(unique) == 0 || unique[len(unique)-1] != value {
			unique = append(unique, value)
		}
	}
	return unique
}

// lookup returns the cached body for key, or false when absent/expired.
// Refresh requests never call lookup; they always re-fetch.
func (c *catalogCache) lookup(key string) ([]byte, string, bool) {
	body, contentType, ok, _ := c.lookupAtRevision(key)
	return body, contentType, ok
}

// lookupAtRevision checks the cache and captures a matching revision
// consistently. Hits use a shared lock; misses recheck under an exclusive
// lock so refresh or clear cannot land between the final miss and its ticket.
func (c *catalogCache) lookupAtRevision(key string) ([]byte, string, bool, uint64) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	if ok && time.Since(entry.storedAt) < catalogCacheTTL {
		revision := c.revision
		c.mu.RUnlock()
		return entry.body, entry.contentType, true, revision
	}
	c.mu.RUnlock()

	// Misses and expired entries need the write lock so revision capture is
	// atomic with any refresh or invalidation that races the lookup.
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok = c.entries[key]
	if ok && time.Since(entry.storedAt) >= catalogCacheTTL {
		c.deleteLocked(key)
		ok = false
	}
	if !ok {
		return nil, "", false, c.revision
	}
	return entry.body, entry.contentType, true, c.revision
}

// generation returns the current cache revision. A request captures it before
// fetching so a refresh or invalidation can fence its late store.
func (c *catalogCache) generation() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.revision
}

// publishRefresh atomically advances the revision and publishes the refreshed
// result. Ordinary misses captured before or during the refresh cannot store
// after this operation and overwrite its response.
func (c *catalogCache) publishRefresh(key string, body []byte, contentType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision++
	c.storeLocked(key, body, contentType)
}

// store records a response under key unconditionally. It is used for cache
// setup and does not change the in-flight request revision.
func (c *catalogCache) store(key string, body []byte, contentType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(key, body, contentType)
}

// storeIfFresh records body only when no refresh or invalidation has occurred
// since the caller captured gen.
func (c *catalogCache) storeIfFresh(key string, body []byte, contentType string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revision != gen {
		return
	}
	c.storeLocked(key, body, contentType)
}

func (c *catalogCache) storeLocked(key string, body []byte, contentType string) {
	if c.entries == nil {
		c.entries = make(map[string]catalogCacheEntry)
	}
	now := time.Now()
	for k, entry := range c.entries {
		if now.Sub(entry.storedAt) >= catalogCacheTTL {
			c.deleteLocked(k)
		}
	}

	// Replacing an oversized refresh must also remove an older cached value;
	// otherwise future non-refresh calls could keep serving stale data.
	entryBytes := len(key) + cap(body) + len(contentType)
	c.deleteLocked(key)
	if entryBytes > catalogCacheMaxBytes {
		return
	}

	for len(c.entries) >= catalogCacheMaxEntries || c.retainedBytes+entryBytes > catalogCacheMaxBytes {
		oldestKey := ""
		var oldest time.Time
		for k, entry := range c.entries {
			if oldestKey == "" || entry.storedAt.Before(oldest) {
				oldestKey, oldest = k, entry.storedAt
			}
		}
		if oldestKey == "" {
			break
		}
		c.deleteLocked(oldestKey)
	}

	c.entries[key] = catalogCacheEntry{body: body, contentType: contentType, storedAt: now}
	c.retainedBytes += entryBytes
}

func (c *catalogCache) deleteLocked(key string) {
	if entry, ok := c.entries[key]; ok {
		c.retainedBytes -= len(key) + cap(entry.body) + len(entry.contentType)
		delete(c.entries, key)
	}
}

// clear drops every entry (catalog-source change) and fences all in-flight
// stores, including requests that captured an otherwise identical key.
func (c *catalogCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]catalogCacheEntry{}
	c.retainedBytes = 0
	c.revision++
}

// clearEvidenceForBook drops every entry whose key's path is
// /api/books/{bookID}/match-evidence. A source-snapshot write or a book
// delete also advances the revision so an older in-flight report cannot
// repopulate the cleared cache entry.
func (c *catalogCache) clearEvidenceForBook(bookID int64) {
	prefix := "/api/books/" + strconv.FormatInt(bookID, 10) + "/match-evidence"
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		space := strings.IndexByte(key, ' ')
		if space < 0 {
			continue
		}
		path := key[space+1:]
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		if path == prefix {
			c.deleteLocked(key)
		}
	}
	c.revision++
}

// writeJSONCached marshals v once and writes the exact same body it stores.
// The store argument gates degraded evidence reports; refresh publication is
// atomic with its revision bump so an ordinary miss cannot store over it.
func writeJSONCached(w http.ResponseWriter, status int, v any, cache *catalogCache, key string, store bool, refresh bool, gen uint64) {
	body, err := json.Marshal(v)
	if err != nil {
		writeJSON(w, status, v)
		return
	}
	if status == http.StatusOK && store && cache != nil {
		if refresh {
			cache.publishRefresh(key, body, "application/json")
		} else {
			cache.storeIfFresh(key, body, "application/json", gen)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
