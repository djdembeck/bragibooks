package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audiobookdb"
)

// writeUpstreamRateLimit forwards an upstream 429 (and its Retry-After
// hint) so the match page's lookup queue can honor the rate limit and
// retry the affected row; every other upstream failure keeps the 502
// mapping. It returns true when the 429 was written.
func writeUpstreamRateLimit(w http.ResponseWriter, context string, err error) bool {
	var se *audiobookdb.StatusError
	if !errors.As(err, &se) || se.Code != http.StatusTooManyRequests {
		return false
	}
	headers := map[string]string{}
	if se.RetryAfter != "" {
		headers["Retry-After"] = se.RetryAfter
	}
	writeErrorWithHeaders(w, http.StatusTooManyRequests, fmt.Sprintf("audiobookdb %s: %v", context, err), headers)
	return true
}

// SearchAudiobookdb handles GET /api/search.
// Proxies to audiobookdb POST /search with query parameters.
// Query params: ?query=...&types=books&skip=0&take=20
func (h *Handler) SearchAudiobookdb(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("query")
	if query == "" {
		writeError(w, http.StatusBadRequest, "query parameter is required")
		return
	}

	typesStr := r.URL.Query().Get("types")
	if typesStr == "" {
		typesStr = "books"
	}
	types := strings.Split(typesStr, ",")
	for i, t := range types {
		types[i] = strings.TrimSpace(t)
	}

	skip := parseIntQueryParam(r, "skip", 0)
	take := parseIntQueryParam(r, "take", 20)

	// The catalog response cache: a request carrying refresh skips the
	// cache lookup and re-fetches upstream; a successful 200 then upserts
	// the fresh body under the canonical key.
	cache := h.catalogCache()
	identity := h.getAudiobookDBNilSafe().KeyIdentity()
	key := canonicalCatalogKey(identity, r.URL)
	// The refresh flag decides the store path; an ordinary request
	// captures the key's generation so a concurrent refresh supersedes its late store.
	refresh := r.URL.Query().Has("refresh")
	gen := cache.generation(key)
	if !r.URL.Query().Has("refresh") {
		if body, contentType, ok := cache.lookup(key); ok {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}

	resp, err := h.getAudiobookDB().Search(r.Context(), query, types, skip, take)
	if err != nil {
		if writeUpstreamRateLimit(w, "audiobookdb search", err) {
			return
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("audiobookdb search: %v", err))
		return
	}

	writeJSONCached(w, http.StatusOK, resp, cache, key, true, refresh, gen)
}

// GetBookFromDB handles GET /api/search/books/:id.
// Fetches a book from audiobookdb with optional include parameter.
func (h *Handler) GetBookFromDB(w http.ResponseWriter, r *http.Request) {
	id := chiURLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "book ID is required")
		return
	}

	include := r.URL.Query().Get("include")
	if include == "" {
		include = "external,genres,people,releases,series,tags,images"
	}

	cache := h.catalogCache()
	identity := h.getAudiobookDBNilSafe().KeyIdentity()
	key := canonicalCatalogKey(identity, r.URL)
	// The refresh flag decides the store path; an ordinary request
	// captures the key's generation so a concurrent refresh supersedes its late store.
	refresh := r.URL.Query().Has("refresh")
	gen := cache.generation(key)
	if !r.URL.Query().Has("refresh") {
		if body, contentType, ok := cache.lookup(key); ok {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}

	book, err := h.getAudiobookDB().GetBook(r.Context(), id, include)
	if err != nil {
		if writeUpstreamRateLimit(w, "get book", err) {
			return
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("audiobookdb get book: %v", err))
		return
	}

	writeJSONCached(w, http.StatusOK, book, cache, key, true, refresh, gen)
}

// GetReleaseFromDB handles GET /api/search/releases/:id.
// Fetches a release from audiobookdb with optional include parameter.
func (h *Handler) GetReleaseFromDB(w http.ResponseWriter, r *http.Request) {
	id := chiURLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "release ID is required")
		return
	}

	include := r.URL.Query().Get("include")
	if include == "" {
		include = "book,chapterDetail,external,images,language,people,publishers"
	}

	cache := h.catalogCache()
	identity := h.getAudiobookDBNilSafe().KeyIdentity()
	key := canonicalCatalogKey(identity, r.URL)
	// The refresh flag decides the store path; an ordinary request
	// captures the key's generation so a concurrent refresh supersedes its late store.
	refresh := r.URL.Query().Has("refresh")
	gen := cache.generation(key)
	if !r.URL.Query().Has("refresh") {
		if body, contentType, ok := cache.lookup(key); ok {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}

	release, err := h.getAudiobookDB().GetRelease(r.Context(), id, include)
	if err != nil {
		if writeUpstreamRateLimit(w, "get release", err) {
			return
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("audiobookdb get release: %v", err))
		return
	}

	writeJSONCached(w, http.StatusOK, release, cache, key, true, refresh, gen)
}

// GetBookByASIN handles GET /api/search/by-asin/:asin.
// Resolves a book directly from its Audible ASIN via the upstream
// external/audible endpoint. Returns 400 when the ASIN does not have the
// Audible shape, 404 when the ASIN is not in the catalog, and 502 on
// other upstream failures.
func (h *Handler) GetBookByASIN(w http.ResponseWriter, r *http.Request) {
	asin := chiURLParam(r, "asin")
	if asin == "" {
		writeError(w, http.StatusBadRequest, "asin parameter is required")
		return
	}
	// Validate the Audible ASIN shape before it is interpolated into the
	// upstream URL: a decoded %2F or ? in the parameter would alter the
	// request structure on a key-carrying request.
	if !audiobookdb.IsValidASIN(asin) {
		writeError(w, http.StatusBadRequest, "asin must be 10 uppercase alphanumeric characters")
		return
	}
	cache := h.catalogCache()
	identity := h.getAudiobookDBNilSafe().KeyIdentity()
	key := canonicalCatalogKey(identity, r.URL)
	// The refresh flag decides the store path; an ordinary request
	// captures the key's generation so a concurrent refresh supersedes its late store.
	refresh := r.URL.Query().Has("refresh")
	gen := cache.generation(key)
	if !r.URL.Query().Has("refresh") {
		if body, contentType, ok := cache.lookup(key); ok {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}
	book, err := h.getAudiobookDB().GetBookByASIN(r.Context(), asin)
	if err != nil {
		switch {
		case errors.Is(err, audiobookdb.ErrInvalidASIN):
			writeError(w, http.StatusBadRequest, "asin must be 10 uppercase alphanumeric characters")
		case errors.Is(err, audiobookdb.ErrNotFound):
			writeError(w, http.StatusNotFound, "no catalog record for this ASIN")
		default:
			if writeUpstreamRateLimit(w, "ASIN lookup", err) {
				return
			}
			writeError(w, http.StatusBadGateway, fmt.Sprintf("audiobookdb ASIN lookup: %v", err))
		}
		return
	}
	writeJSONCached(w, http.StatusOK, book, cache, key, true, refresh, gen)
}
