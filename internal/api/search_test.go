package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audiobookdb"
)

func asinHandlerRequest(t *testing.T, asin string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/search/by-asin/"+asin, nil)
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = []string{"asin"}
	ctx.URLParams.Values = []string{asin}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
}

func TestGetBookByASINHandler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/audiobooks/external/audible/B00B5HZGUG":
			fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
		case "/audiobooks/external/audible/NOPE000000":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"status":"404","title":"Not Found","detail":"not found"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	t.Run("found", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinHandlerRequest(t, "B00B5HZGUG"))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200: %s", w.Code, w.Body)
		}
		var book map[string]any
		json.Unmarshal(w.Body.Bytes(), &book)
		if book["id"] != "WQQDcMBQ3qUT" {
			t.Errorf("book id = %v", book["id"])
		}
	})

	t.Run("not found", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinHandlerRequest(t, "NOPE000000"))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d; want 404: %s", w.Code, w.Body)
		}
	})
}

// TestGetBookByASINHandlerRejectsInvalidASIN pins the URL-injection guard:
// chi decodes %2F and ? in path parameters, so without validation a
// structurally-altering value would change the upstream request that
// carries the API key. The handler must answer 400 without reaching
// upstream.
func TestGetBookByASINHandlerRejectsInvalidASIN(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	for _, asin := range []string{
		"b00b5hzgug",     // lowercase
		"B00B5HZGU",      // 9 chars
		"B00B5HZGUGG",    // 11 chars
		"B00B5HZG%2FG",   // decoded slash
		"B00B5HZGUG?x=1", // decoded query char
	} {
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, asinHandlerRequest(t, asin))
		if w.Code != http.StatusBadRequest {
			t.Errorf("asin %q: status = %d; want 400: %s", asin, w.Code, w.Body)
		}
	}
	if hits != 0 {
		t.Errorf("upstream hits = %d; want 0 (validation must happen before the request)", hits)
	}
}

// TestGetBookByASINHandlerMapsUpstream5xxTo502 pins the upstream-failure
// mapping: every non-404 client error (500, 503, …) must surface as a 502
// Bad Gateway. A 404 would be read by the UI as "not in catalog" and would
// silently fall back to title search on a transient upstream outage.
func TestGetBookByASINHandlerMapsUpstream5xxTo502(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/audiobooks/external/audible/FAIL500000":
			w.WriteHeader(http.StatusInternalServerError)
		case "/audiobooks/external/audible/FAIL503000":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		fmt.Fprint(w, `{"errors":[{"detail":"upstream failure"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	for _, asin := range []string{"FAIL500000", "FAIL503000"} {
		t.Run(asin, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.GetBookByASIN(w, asinHandlerRequest(t, asin))
			if w.Code != http.StatusBadGateway {
				t.Fatalf("upstream %s: status = %d; want 502 (and not 404): %s", asin, w.Code, w.Body)
			}
		})
	}
}

// TestGetBookByASINHandlerRequiresASIN pins the empty-parameter branch: an
// empty route parameter answers 400 before any upstream request is made.
func TestGetBookByASINHandlerRequiresASIN(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	w := httptest.NewRecorder()
	h.GetBookByASIN(w, asinHandlerRequest(t, ""))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400: %s", w.Code, w.Body)
	}
	var errResp map[string]string
	json.Unmarshal(w.Body.Bytes(), &errResp)
	if errResp["error"] != "asin parameter is required" {
		t.Errorf("error = %q; want %q", errResp["error"], "asin parameter is required")
	}
	if hits != 0 {
		t.Errorf("upstream hits = %d; want 0 (empty param must be rejected before the request)", hits)
	}
}

// searchHandlerRequest builds a GET /api/search request with the given
// query string.
func searchHandlerRequest(t *testing.T, rawQuery string) *http.Request {
	t.Helper()
	return httptest.NewRequest("GET", "/api/search?"+rawQuery, nil)
}

// TestSearchAudiobookdbMapsUpstream429 pins the rate-limit mapping: an
// upstream 429 must surface as a Bragi 429 (not a 502) and forward the
// upstream Retry-After header, so the match page's lookup queue can
// honor the hint.
func TestSearchAudiobookdbMapsUpstream429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"errors":[{"detail":"rate limit reached"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	w := httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian"))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d; want 429: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q; want %q", got, "30")
	}
	var errResp map[string]string
	json.Unmarshal(w.Body.Bytes(), &errResp)
	if !strings.Contains(errResp["error"], "rate limit reached") {
		t.Errorf("error = %q; want it to carry the upstream detail", errResp["error"])
	}
}

// rateLimitedRequest builds a GET request for the by-id/by-asin handlers,
// which read their parameter through chi's route context.
func rateLimitedHandlerRequest(t *testing.T, key, value string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/search/x", nil)
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = []string{key}
	ctx.URLParams.Values = []string{value}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
}

// TestBookLookupHandlersForwardUpstream429 pins the rate-limit mapping on
// the ASIN, book, and release lookups: an upstream 429 must surface as a
// Bragi 429 (not a 502) carrying the upstream Retry-After hint, so a
// rate-limited row pauses admission and retries automatically — the same
// contract SearchAudiobookdb already honors.
func TestBookLookupHandlersForwardUpstream429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"errors":[{"detail":"rate limit reached"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	t.Run("by ASIN", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.GetBookByASIN(w, rateLimitedHandlerRequest(t, "asin", "B00B5HZGUG"))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d; want 429: %s", w.Code, w.Body)
		}
		if got := w.Header().Get("Retry-After"); got != "17" {
			t.Errorf("Retry-After = %q; want %q", got, "17")
		}
	})

	t.Run("book", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.GetBookFromDB(w, rateLimitedHandlerRequest(t, "id", "WQQDcMBQ3qUT"))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d; want 429: %s", w.Code, w.Body)
		}
		if got := w.Header().Get("Retry-After"); got != "17" {
			t.Errorf("Retry-After = %q; want %q", got, "17")
		}
	})

	t.Run("release", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.GetReleaseFromDB(w, rateLimitedHandlerRequest(t, "id", "rQz1"))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d; want 429: %s", w.Code, w.Body)
		}
		if got := w.Header().Get("Retry-After"); got != "17" {
			t.Errorf("Retry-After = %q; want %q", got, "17")
		}
	})
}

// TestSearchAudiobookdbKeeps502ForOtherErrors pins the unchanged failure
// behavior: a non-429 upstream error still answers 502 with no
// Retry-After header.
func TestSearchAudiobookdbKeeps502ForOtherErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"errors":[{"detail":"upstream failure"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	w := httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d; want 502: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q; want empty (no hint on a 502)", got)
	}
}

// TestSearchAudiobookdbAuthorDiscoveryPinsUpstreamContract sends the typed
// author-discovery request through the real HTTP handler and verifies the
// exact POST payload, including the books-only restriction and legacy
// author-assisted fallback after a typed 500.
func TestSearchAudiobookdbAuthorDiscoveryPinsUpstreamContract(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/search" {
			t.Errorf("upstream request = %s %s; want POST /search", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		if body["q"] == "The Martian" && body["type"] == "books" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":[{"detail":"typed search unavailable"}]}`)
			return
		}
		fmt.Fprint(w, `[{"id":"book-1","collection":"books","title":"The Martian"}]`)
	}))
	t.Cleanup(srv.Close)

	h := newTestHandler(t)
	av := &syncValue{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	w := httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books&take=10&author=Andy+Weir"))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200: %s", w.Code, w.Body)
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream requests = %d; want typed request plus legacy retry", len(bodies))
	}
	if bodies[0]["q"] != "The Martian" || bodies[0]["type"] != "books" {
		t.Errorf("typed q/type = %v/%v; want The Martian/books", bodies[0]["q"], bodies[0]["type"])
	}
	filters, ok := bodies[0]["filters"].(map[string]any)
	if !ok || filters["person"] != "Andy Weir" || filters["role"] != "Author" {
		t.Errorf("typed filters = %#v; want person Andy Weir and role Author", bodies[0]["filters"])
	}
	if len(bodies[1]) != 1 || bodies[1]["q"] != "The Martian Andy Weir" {
		t.Errorf("legacy body = %#v; want only q=The Martian Andy Weir", bodies[1])
	}

	w = httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books,releases&take=10&author=Andy+Weir"))
	if w.Code != http.StatusOK {
		t.Fatalf("mixed-type status = %d; want 200: %s", w.Code, w.Body)
	}
	if len(bodies) != 3 || len(bodies[2]) != 1 || bodies[2]["q"] != "The Martian" {
		t.Errorf("mixed-type request = %#v; want ordinary q-only request", bodies)
	}

	w = httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=Inferno&author=+Max+Hastings+"))
	if w.Code != http.StatusOK || len(bodies) != 4 {
		t.Fatalf("filtered search: status=%d, upstream requests=%d; want 200 and no retry", w.Code, len(bodies))
	}
	var result audiobookdb.SearchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Results) != 1 || result.Results[0].ID != "book-1" {
		t.Fatalf("filtered response = %s; want the upstream book, decode error: %v", w.Body, err)
	}
	if filters, ok := bodies[3]["filters"].(map[string]any); !ok || filters["person"] != "Max Hastings" {
		t.Errorf("upstream filters = %#v; want the author without surrounding spaces", bodies[3]["filters"])
	}

	w = httptest.NewRecorder()
	h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&author=+%09+"))
	if w.Code != http.StatusOK || len(bodies) != 5 || len(bodies[4]) != 1 || bodies[4]["q"] != "The Martian" {
		t.Errorf("blank author: status=%d, requests=%#v; want 200 and one ordinary q-only request", w.Code, bodies[4:])
	}
}

// TestSearchAudiobookdbAuthorDiscoveryDoesNotRetryOtherFailures pins the
// retry boundary: auth, quota, and transport failures must not trigger the
// legacy request. A failed legacy request remains an error and retains its
// Retry-After hint through the handler.
func TestSearchAudiobookdbAuthorDiscoveryDoesNotRetryOtherFailures(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		body       string
	}{
		{name: "auth", status: http.StatusUnauthorized, body: `{"errors":[{"detail":"unauthorized"}]}`},
		{name: "quota", status: http.StatusTooManyRequests, retryAfter: "23", body: `{"errors":[{"detail":"quota reached"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			h := newTestHandler(t)
			av := &syncValue{}
			av.Store(audiobookdb.NewClient("k", srv.URL))
			h.svc.AudiobookDB = av

			w := httptest.NewRecorder()
			h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books&author=Andy+Weir"))
			if hits != 1 {
				t.Errorf("upstream hits = %d; want 1", hits)
			}
			if tc.status == http.StatusTooManyRequests {
				if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "23" {
					t.Errorf("response = %d Retry-After %q; want 429/23", w.Code, w.Header().Get("Retry-After"))
				}
			} else if w.Code != http.StatusBadGateway {
				t.Errorf("status = %d; want 502", w.Code)
			}
		})
	}

	t.Run("transport", func(t *testing.T) {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack connection: %v", err)
				return
			}
			_ = conn.Close()
		}))
		t.Cleanup(srv.Close)

		h := newTestHandler(t)
		av := &syncValue{}
		av.Store(audiobookdb.NewClient("k", srv.URL))
		h.svc.AudiobookDB = av

		w := httptest.NewRecorder()
		h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books&author=Andy+Weir"))
		if w.Code != http.StatusBadGateway {
			t.Errorf("status = %d; want 502", w.Code)
		}
		if hits != 1 {
			t.Errorf("upstream hits = %d; want 1 (no legacy retry)", hits)
		}
	})

	t.Run("decode", func(t *testing.T) {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `not-json`)
		}))
		t.Cleanup(srv.Close)

		h := newTestHandler(t)
		av := &syncValue{}
		av.Store(audiobookdb.NewClient("k", srv.URL))
		h.svc.AudiobookDB = av

		w := httptest.NewRecorder()
		h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books&author=Andy+Weir"))
		if w.Code != http.StatusBadGateway {
			t.Errorf("status = %d; want 502", w.Code)
		}
		if hits != 1 {
			t.Errorf("upstream hits = %d; want 1 (no legacy retry)", hits)
		}
	})

	t.Run("legacy retry failure", func(t *testing.T) {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Content-Type", "application/json")
			if hits == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"errors":[{"detail":"typed search unavailable"}]}`)
				return
			}
			w.Header().Set("Retry-After", "31")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"errors":[{"detail":"rate limit reached"}]}`)
		}))
		t.Cleanup(srv.Close)

		h := newTestHandler(t)
		av := &syncValue{}
		av.Store(audiobookdb.NewClient("k", srv.URL))
		h.svc.AudiobookDB = av

		w := httptest.NewRecorder()
		h.SearchAudiobookdb(w, searchHandlerRequest(t, "query=The+Martian&types=books&author=Andy+Weir"))
		if hits != 2 {
			t.Errorf("upstream hits = %d; want 2", hits)
		}
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "31" {
			t.Errorf("response = %d Retry-After %q; want 429/31", w.Code, w.Header().Get("Retry-After"))
		}
	})
}
