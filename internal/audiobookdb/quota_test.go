package audiobookdb

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// quotaServer serves the upstream with a switchable code and shared body.
// /auth/quota is the quota lookup; any other path (e.g. /search) answers
// the same body so a catalog seed request works. Every hit is counted so a
// keyless lookup can prove it never reached the network.
func quotaServer(t *testing.T, body *atomic.Value) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var code atomic.Int32
	code.Store(http.StatusOK)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-API-Key") != "secret-key" {
			t.Errorf("X-API-Key = %q, want the client's key", r.Header.Get("X-API-Key"))
		}
		if r.URL.Path == "/auth/quota" && !strings.Contains(r.Header.Get("User-Agent"), "Bragibooks") {
			t.Errorf("quota User-Agent = %q", r.Header.Get("User-Agent"))
		}
		w.WriteHeader(int(code.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(server.Close)
	return server, &code, &hits
}

func TestGetQuotaAvailable(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`)
	server, _, _ := quotaServer(t, &body)
	client := NewClient("secret-key", server.URL)

	q := client.GetQuota(context.Background())
	if q.State != QuotaAvailable || *q.Remaining != 9 || *q.Limit != 10 || q.ResetAt != "2026-12-03T00:00:00Z" {
		t.Fatalf("quota = %#v", q)
	}

	// Zero remaining is a real value, not a missing field.
	body.Store(`{"scope":"api_key","used":10,"limit":10,"remaining":0,"resetAt":"2026-12-03T00:00:00Z"}`)
	q = client.GetQuota(context.Background())
	if q.State != QuotaAvailable || q.Remaining == nil || *q.Remaining != 0 || *q.Limit != 10 {
		t.Fatalf("zero quota = %#v", q)
	}

	// An exact maxSafeJSInt budget passes through; one past it is capped,
	// consistently with the passive daily-budget reading.
	body.Store(`{"scope":"api_key","used":0,"limit":9007199254740991,"remaining":9007199254740991,"resetAt":"2026-12-03T00:00:00Z"}`)
	q = client.GetQuota(context.Background())
	if q.State != QuotaAvailable || *q.Limit != maxSafeJSInt || *q.Remaining != maxSafeJSInt {
		t.Fatalf("cap boundary quota = %#v", q)
	}
	body.Store(`{"scope":"api_key","used":0,"limit":9007199254740993,"remaining":9007199254740992,"resetAt":"2026-12-03T00:00:00Z"}`)
	q = client.GetQuota(context.Background())
	if q.State != QuotaAvailable || *q.Limit != maxSafeJSInt || *q.Remaining != maxSafeJSInt {
		t.Fatalf("cap quota = %#v", q)
	}
}

func TestGetQuotaKeepsQuotaWhenOptionalGrantsAreMalformed(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	server, _, _ := quotaServer(t, &body)
	client := NewClient("secret-key", server.URL)
	for _, grants := range []string{`null`, `"catalog:search"`, `["catalog:read",null]`, `["catalog:read","secret-key"]`} {
		body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z","grantedScopes":` + grants + `}`)
		if q := client.GetQuota(t.Context()); q.State != QuotaAvailable || q.GrantedScopes != nil {
			t.Errorf("quota with grants %s = %#v, want available with unknown grants", grants, q)
		}
	}
}

func TestGetQuotaLegacy404(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`not found`)
	server, code, _ := quotaServer(t, &body)
	code.Store(int32(http.StatusNotFound))
	client := NewClient("secret-key", server.URL)
	if q := client.GetQuota(context.Background()); q.State != QuotaUnsupported {
		t.Fatalf("404 quota = %#v, want unsupported", q)
	}
}

func TestGetQuotaNoKeyMakesNoRequest(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`{}`)
	server, _, hits := quotaServer(t, &body)
	client := NewClient("", server.URL)
	if q := client.GetQuota(context.Background()); q.State != QuotaNoKey || q.Remaining != nil || q.Limit != nil || q.ResetAt != "" {
		t.Fatalf("keyless quota = %#v, want no_key with no fields", q)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("keyless lookup made %d upstream request(s)", n)
	}
	var nilClient *Client
	if q := nilClient.GetQuota(context.Background()); q.State != QuotaNoKey {
		t.Fatalf("nil client quota = %#v, want no_key", q)
	}
}

func TestGetQuotaCredentialAndControlCodes(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`{}`)
	server, code, _ := quotaServer(t, &body)
	client := NewClient("secret-key", server.URL)
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusUnauthorized, QuotaRejected},
		{http.StatusForbidden, QuotaRejected},
		{http.StatusTooManyRequests, QuotaRateLimited},
		{http.StatusBadGateway, QuotaUnavailable},
		{http.StatusServiceUnavailable, QuotaUnavailable},
		{http.StatusBadRequest, QuotaUnavailable},
	} {
		code.Store(int32(tc.code))
		if q := client.GetQuota(context.Background()); q.State != tc.want {
			t.Errorf("quota after %d = %#v, want %s", tc.code, q, tc.want)
		}
	}
}

func TestGetQuotaClassifiesErrorsWithUnreadableBodies(t *testing.T) {
	client := NewClient("secret-key", "")
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusNotFound, QuotaUnsupported},
		{http.StatusUnauthorized, QuotaRejected},
		{http.StatusForbidden, QuotaRejected},
		{http.StatusTooManyRequests, QuotaRateLimited},
		{http.StatusOK, QuotaUnavailable},
	} {
		client.http.Transport = responseTransport{&http.Response{StatusCode: tc.code, Body: failingBody{}}}
		if q := client.GetQuota(t.Context()); q.State != tc.want {
			t.Errorf("quota with unreadable HTTP %d body = %s, want %s", tc.code, q.State, tc.want)
		}
	}
}

func TestGetQuotaDoesNotFollowRedirects(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var redirectHits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(destination.Close)
	for _, target := range []string{"/search", destination.URL + "/search"} {
		var initialHits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/auth/quota" {
				redirectHits.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			initialHits.Add(1)
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(upstream.Close)
		if q := NewClient("secret-key", upstream.URL).GetQuota(t.Context()); q.State != QuotaUnavailable {
			t.Errorf("quota after redirect to %s = %s, want unavailable", target, q.State)
		}
		if got := initialHits.Load(); got != 1 {
			t.Errorf("quota endpoint received %d requests, want one", got)
		}
	}
	if got := redirectHits.Load(); got != 0 {
		t.Errorf("redirect destination received %d requests, want none", got)
	}
}

func TestGetQuotaServiceDown(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	client := NewClient("secret-key", "http://127.0.0.1:0")
	if q := client.GetQuota(context.Background()); q.State != QuotaUnavailable {
		t.Fatalf("down quota = %#v, want unavailable", q)
	}
}

func TestGetQuotaRejectsUnexpectedShapes(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	server, _, _ := quotaServer(t, &body)
	client := NewClient("secret-key", server.URL)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"session scope", `{"scope":"session","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z","grantedScopes":["catalog:read"]}`},
		{"missing scope", `{"used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`},
		{"missing remaining", `{"scope":"api_key","used":1,"limit":10,"resetAt":"2026-12-03T00:00:00Z"}`},
		{"missing resetAt", `{"scope":"api_key","used":1,"limit":10,"remaining":9}`},
		{"remaining null", `{"scope":"api_key","used":1,"limit":10,"remaining":null,"resetAt":"2026-12-03T00:00:00Z"}`},
		{"negative remaining", `{"scope":"api_key","used":1,"limit":10,"remaining":-2,"resetAt":"2026-12-03T00:00:00Z"}`},
		{"non-integer limit", `{"scope":"api_key","used":1,"limit":"10","remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`},
		{"bad resetAt", `{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"20261203"}`},
		{"not json", `not-json`},
		{"empty body", ``},
		{"array", `[1,2,3]`},
	} {
		body.Store(tc.body)
		if q := client.GetQuota(context.Background()); q.State != QuotaUnavailable {
			t.Errorf("%s: quota = %#v, want unavailable", tc.name, q)
		}
	}
}

// TestGetQuotaLeavesPassiveStatusUntouched pins the invariant: the quota
// lookup is a control-plane read, so the passive key status must be exactly
// what it was before — success, 404, 401, 403, 429 and failures alike — and
// the quota call must not fall back to any other upstream request.
func TestGetQuotaLeavesPassiveStatusUntouched(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var body atomic.Value
	body.Store(`[]`)
	server, code, _ := quotaServer(t, &body)
	client := NewClient("secret-key", server.URL)

	// Seed an accepted observation via a catalog request, then run every
	// quota path and check the passive status never moved.
	code.Store(int32(http.StatusOK))
	body.Store(`[]`)
	client.Search(context.Background(), "seed", nil, 0, 1)
	before := client.APIKeyStatus()
	if before == nil || before.Outcome != acceptedOutcome {
		t.Fatalf("seed status = %#v, want accepted", before)
	}

	codes := []int{http.StatusOK, http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	for _, c := range codes {
		code.Store(int32(c))
		body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`)
		client.GetQuota(context.Background())
		after := client.APIKeyStatus()
		if !sameAPIKeyStatus(after, before) {
			t.Fatalf("passive status changed after quota %d: %#v -> %#v", c, before, after)
		}
	}
}

// TestClassifyOutcomeMissingScope pins the 403 api_key_scope_required edge:
// only that exact JSON:API code on a 403 yields missing_scope; every other
// 403 body (other codes, empty, malformed) stays rejected, and 401 is
// never missing_scope.
func TestClassifyOutcomeMissingScope(t *testing.T) {
	scopeBody := []byte(`{"errors":[{"status":"403","code":"api_key_scope_required","detail":"The API key is missing the required scope: books.read."}]}`)
	cases := []struct {
		name string
		code int
		body []byte
		want string
	}{
		{"scope code", http.StatusForbidden, scopeBody, missingScopeOutcome},
		{"scope code among others", http.StatusForbidden, []byte(`{"errors":[{"code":"api_key_scope_required"},{"code":"x"}]}`), missingScopeOutcome},
		{"other code", http.StatusForbidden, []byte(`{"errors":[{"code":"api_key_route_not_supported"}]}`), rejectedOutcome},
		{"empty errors", http.StatusForbidden, []byte(`{"errors":[]}`), rejectedOutcome},
		{"no errors key", http.StatusForbidden, []byte(`{"error":"forbidden"}`), rejectedOutcome},
		{"not json", http.StatusForbidden, []byte("forbidden"), rejectedOutcome},
		{"empty body", http.StatusForbidden, nil, rejectedOutcome},
		{"401 never scope", http.StatusUnauthorized, scopeBody, rejectedOutcome},
		{"oversized body", http.StatusForbidden, append(make([]byte, 64<<10), 'x'), rejectedOutcome},
	}
	for _, tc := range cases {
		if got := classifyOutcome(tc.code, tc.body); got != tc.want {
			t.Errorf("%s: classifyOutcome(%d) = %q, want %q", tc.name, tc.code, got, tc.want)
		}
	}
}

func TestGetBookMissingScopeRecorded(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"status":"403","code":"api_key_scope_required","detail":"The API key is missing the required scope: books.read."}]}`))
	}))
	defer server.Close()
	client := NewClient("secret-key", server.URL)
	if _, err := client.GetBook(context.Background(), "abc", ""); err == nil {
		t.Fatal("403 GetBook must return an error")
	}
	if status := client.APIKeyStatus(); status == nil || status.Outcome != missingScopeOutcome {
		t.Fatalf("status = %#v, want missing_scope", status)
	}
}

func TestGetQuotaTrimsTrailingSlashBaseURL(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var seenPath atomic.Value
	seenPath.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath.Store(r.URL.Path)
		_, _ = w.Write([]byte(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`))
	}))
	defer server.Close()

	client := NewClient("secret-key", server.URL+"/")
	if q := client.GetQuota(context.Background()); q.State != QuotaAvailable {
		t.Fatalf("quota = %#v, want available", q)
	}
	if got := seenPath.Load().(string); got != "/auth/quota" {
		t.Fatalf("quota request path = %q, want /auth/quota", got)
	}
}

// TestGetQuotaAppendsRouteToParsedPath pins the URL contract (finding:
// raw-string append): the route is appended to the parsed path, so a base
// URL carrying a query string, a fragment, or a trailing slash still
// produces a request whose path ends in /auth/quota and whose query
// survives intact. A fragment is never sent on the wire; the test pins
// that it is kept out of the path.
func TestGetQuotaAppendsRouteToParsedPath(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	for _, tc := range []struct {
		name      string
		base      string
		wantPath  string
		wantQuery string
	}{
		{"normal base", "http://127.0.0.1:1/api", "/api/auth/quota", ""},
		{"trailing slash", "http://127.0.0.1:1/api/", "/api/auth/quota", ""},
		{"query string", "http://127.0.0.1:1/api?x=1", "/api/auth/quota", "x=1"},
		{"fragment", "http://127.0.0.1:1/api#frag", "/api/auth/quota", ""},
		{"query and fragment", "http://127.0.0.1:1/api?x=1#frag", "/api/auth/quota", "x=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seenPath, seenQuery, seenFragment atomic.Value
			seenPath.Store("")
			seenQuery.Store("")
			seenFragment.Store("")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenPath.Store(r.URL.Path)
				seenQuery.Store(r.URL.RawQuery)
				seenFragment.Store(r.URL.Fragment)
				_, _ = w.Write([]byte(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`))
			}))
			defer server.Close()

			// The test server's address replaces the placeholder host so
			// the request reaches it while the base keeps the tested
			// path, query, and fragment shape.
			base := strings.Replace(tc.base, "http://127.0.0.1:1", server.URL, 1)
			client := NewClient("secret-key", base)
			if q := client.GetQuota(context.Background()); q.State != QuotaAvailable {
				t.Fatalf("quota = %#v, want available", q)
			}
			if got := seenPath.Load().(string); got != tc.wantPath {
				t.Errorf("quota request path = %q, want %q", got, tc.wantPath)
			}
			if got := seenQuery.Load().(string); got != tc.wantQuery {
				t.Errorf("quota request query = %q, want %q", got, tc.wantQuery)
			}
			// A fragment is never sent on the wire; it must not have been
			// absorbed into the path either.
			if tc.name == "fragment" || tc.name == "query and fragment" {
				if got := seenFragment.Load().(string); got != "" {
					t.Errorf("quota request fragment = %q, want empty", got)
				}
			}
		})
	}
}

// TestGetQuotaRejectsOversizedBody pins the size contract (finding:
// parsed-prefix acceptance): a body longer than the cap is rejected whole
// instead of having its truncated prefix parsed, while a complete body at
// the cap still parses.
func TestGetQuotaRejectsOversizedBody(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	client := NewClient("secret-key", "")

	// A complete document padded to exactly the cap parses; one byte past
	// the cap is rejected even though its prefix is a valid document.
	doc := `{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`
	exact := doc + strings.Repeat(" ", maxQuotaBody-len(doc))
	if len(exact) != maxQuotaBody {
		t.Fatalf("test padding miscomputed: %d bytes, want %d", len(exact), maxQuotaBody)
	}
	oversized := doc + strings.Repeat(" ", maxQuotaBody+1-len(doc))
	if len(oversized) != maxQuotaBody+1 {
		t.Fatalf("test padding miscomputed: %d bytes, want %d", len(oversized), maxQuotaBody+1)
	}

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"complete body at the cap", exact, QuotaAvailable},
		{"one byte past the cap", oversized, QuotaUnavailable},
	} {
		client.http.Transport = responseTransport{&http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(tc.body)),
		}}
		if q := client.GetQuota(t.Context()); q.State != tc.want {
			t.Errorf("%s: quota = %s, want %s", tc.name, q.State, tc.want)
		}
	}
}
