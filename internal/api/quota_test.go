package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audiobookdb"
)

// newQuotaTestService wires a handler whose active AudiobookDB client talks
// to the given (trusted, dev-allowed) upstream.
func newQuotaTestService(t *testing.T, upstream string) *Handler {
	t.Helper()
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	h.svc.AudiobookDB.Store(audiobookdb.NewClient("active-test-key", upstream))
	return h
}

// quotaRoundTrip hits POST /api/settings/audiobookdb/quota and returns the
// recorder plus the decoded body.
func quotaRoundTrip(t *testing.T, h *Handler) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/settings/audiobookdb/quota", nil)
	rec := httptest.NewRecorder()
	h.GetAudiobookdbQuota(rec, req)
	out := map[string]any{}
	if data := rec.Body.String(); data != "" {
		if err := json.Unmarshal([]byte(data), &out); err != nil {
			t.Fatalf("decode quota response: %v (%s)", err, data)
		}
	}
	return rec, out
}

func TestQuotaRequiresCSRFOnLAN(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	h := newQuotaTestService(t, server.URL)
	router := chi.NewRouter()
	h.RegisterRoutes(router, RequireAdminWithState(h.svc.Config.AdminAuthState))
	for _, tc := range []struct {
		method, header string
		code           int
		hits           int32
	}{
		{http.MethodGet, "", http.StatusMethodNotAllowed, 0},
		{http.MethodPost, "", http.StatusForbidden, 0},
		{http.MethodPost, "mismatch", http.StatusForbidden, 0},
		{http.MethodPost, "token", http.StatusOK, 1},
	} {
		req := httptest.NewRequest(tc.method, "/api/settings/audiobookdb/quota", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "token"})
		req.Header.Set(csrfHeaderName, tc.header)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.code || hits.Load() != tc.hits {
			t.Fatalf("%s with token %q: HTTP %d, %d upstream calls; want %d, %d", tc.method, tc.header, rec.Code, hits.Load(), tc.code, tc.hits)
		}
	}
}

func TestQuotaAvailable(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/quota" {
			t.Errorf("upstream hit %q, want /auth/quota", r.URL.Path)
		}
		if got := r.Header.Get("X-API-Key"); got != "active-test-key" {
			t.Errorf("X-API-Key = %q", got)
		}
		_, _ = w.Write(([]byte)(body.Load().(string)))
	}))
	defer server.Close()
	h := newQuotaTestService(t, server.URL)

	rec, out := quotaRoundTrip(t, h)
	if rec.Code != http.StatusOK {
		t.Fatalf("quota status = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if out["state"] != "available" || out["remaining"] != float64(9) || out["limit"] != float64(10) || out["reset_at"] != "2026-12-03T00:00:00Z" {
		t.Fatalf("quota = %#v", out)
	}
	if _, present := out["granted_scopes"]; present {
		t.Fatalf("legacy quota invented a scope list: %#v", out)
	}

	// Zero remaining and grants are available on the same response.
	body.Store(`{"scope":"api_key","used":10,"limit":10,"remaining":0,"resetAt":"2026-12-03T00:00:00Z","grantedScopes":["catalog:read","catalog:search","shelves:write"]}`)
	_, out = quotaRoundTrip(t, h)
	if out["state"] != "available" || out["remaining"] != float64(0) || out["limit"] != float64(10) {
		t.Fatalf("zero quota = %#v", out)
	}
	if !jsonEqual(out["granted_scopes"], []string{"catalog:read", "catalog:search", "shelves:write"}) {
		t.Fatalf("quota omitted the active key's grants: %#v", out)
	}

	body.Store(`{"scope":"api_key","used":0,"limit":10,"remaining":10,"resetAt":"2026-12-03T00:00:00Z","grantedScopes":[]}`)
	_, out = quotaRoundTrip(t, h)
	if !jsonEqual(out["granted_scopes"], []string{}) {
		t.Fatalf("explicit empty grants = %#v, want []", out["granted_scopes"])
	}
}

func TestQuotaLegacy404(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()
	h := newQuotaTestService(t, server.URL)

	rec, out := quotaRoundTrip(t, h)
	if rec.Code != http.StatusOK || out["state"] != "unsupported" {
		t.Fatalf("404 quota = %d %#v, want 200 unsupported", rec.Code, out)
	}
}

func TestQuotaNoKeyNoNetwork(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()
	// Active client with NO key: the endpoint must answer no_key without
	// any upstream traffic.
	h := newQuotaTestService(t, server.URL)
	h.svc.AudiobookDB.Store(audiobookdb.NewClient("", server.URL))

	rec, out := quotaRoundTrip(t, h)
	if rec.Code != http.StatusOK || out["state"] != "no_key" {
		t.Fatalf("keyless quota = %d %#v, want 200 no_key", rec.Code, out)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("keyless quota made %d upstream request(s)", n)
	}
}

func TestQuotaUpstreamStates(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	cases := []struct {
		name string
		code int
		body string
		want string
	}{
		{"401", http.StatusUnauthorized, `{"error":"unauthorized"}`, "rejected"},
		{"403", http.StatusForbidden, `{"error":"forbidden"}`, "rejected"},
		{"429", http.StatusTooManyRequests, `{"error":"too many"}`, "rate_limited"},
		{"503", http.StatusServiceUnavailable, `{"error":"down"}`, "unavailable"},
		{"502", http.StatusBadGateway, `{"error":"bad gateway"}`, "unavailable"},
		{"malformed 200", http.StatusOK, `{"scope":"session","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`, "unavailable"},
		{"malformed 200 not json", http.StatusOK, `oops`, "unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			h := newQuotaTestService(t, server.URL)
			rec, out := quotaRoundTrip(t, h)
			if rec.Code != http.StatusOK || out["state"] != tc.want {
				t.Fatalf("%s quota = %d %#v, want 200 %s", tc.name, rec.Code, out, tc.want)
			}
		})
	}
}

// TestQuotaServiceDown covers connectivity failure: one refused request, no
// other upstream request as a fallback, state unavailable.
func TestQuotaServiceDown(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	h := newQuotaTestService(t, "http://127.0.0.1:0")

	rec, out := quotaRoundTrip(t, h)
	if rec.Code != http.StatusOK || out["state"] != "unavailable" {
		t.Fatalf("down quota = %d %#v, want 200 unavailable", rec.Code, out)
	}
}

// TestQuotaDoesNotMutatePassiveStatus pins the endpoint contract: whatever
// the quota lookup returns, the passive catalog-request key status the
// settings page shows must be exactly what the catalog traffic established.
func TestQuotaDoesNotMutatePassiveStatus(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var code atomic.Int32
	code.Store(int32(http.StatusServiceUnavailable))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/quota" {
			w.WriteHeader(int(code.Load()))
			_, _ = w.Write([]byte(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`))
			return
		}
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	h := newQuotaTestService(t, server.URL)

	// Passive status from one real catalog failure (what the UI shows).
	if _, err := h.getAudiobookDB().Search(context.Background(), "x", nil, 0, 1); err == nil {
		t.Fatal("search should fail")
	}
	_, before := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	beforeStatus, _ := before["audiobookdb_api_key_status"].(map[string]any)

	// Quota lookup with a 404 (legacy) — the most tempting fallback case.
	code.Store(int32(http.StatusNotFound))
	if _, out := quotaRoundTrip(t, h); out["state"] != "unsupported" {
		t.Fatalf("quota = %#v, want unsupported", out)
	}
	// And one with a 401.
	code.Store(int32(http.StatusUnauthorized))
	if _, out := quotaRoundTrip(t, h); out["state"] != "rejected" {
		t.Fatalf("quota = %#v, want rejected", out)
	}

	_, after := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	afterStatus, _ := after["audiobookdb_api_key_status"].(map[string]any)
	if !jsonEqual(beforeStatus, afterStatus) {
		t.Fatalf("passive status changed across quota lookups: %#v -> %#v", beforeStatus, afterStatus)
	}
}

// TestQuotaMissingScopeShowsInPassiveStatus covers the named-key edge: a
// key without catalog grants gets a 403 api_key_scope_required on a catalog
// request; the passive status must say missing_scope (not rejected), and
// the quota lookup itself stays scope-free (available).
func TestQuotaMissingScopeShowsInPassiveStatus(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/quota" {
			_, _ = w.Write([]byte(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"status":"403","code":"api_key_scope_required","detail":"The API key is missing the required scope: books.read."}]}`))
	}))
	defer server.Close()
	h := newQuotaTestService(t, server.URL)

	// The catalog request fails with the scope code.
	if _, err := h.getAudiobookDB().Search(context.Background(), "x", nil, 0, 1); err == nil {
		t.Fatal("search should fail with 403")
	}
	_, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	status, _ := got["audiobookdb_api_key_status"].(map[string]any)
	if status == nil || status["outcome"] != "missing_scope" {
		t.Fatalf("passive status = %#v, want missing_scope", got["audiobookdb_api_key_status"])
	}
	// The raw body (detail text) must not leak into the status.
	leaked, _ := json.Marshal(status)
	if strings.Contains(string(leaked), "books.read") {
		t.Fatalf("passive status leaked the raw body: %#v", status)
	}
	// The quota lookup is scope-free: it still reads available.
	if _, out := quotaRoundTrip(t, h); out["state"] != "available" {
		t.Fatalf("quota = %#v, want available", out)
	}
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
