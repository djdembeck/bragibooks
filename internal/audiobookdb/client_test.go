package audiobookdb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestValidateTargetPolicy covers the trusted-origin policy (finding: SSRF
// defense-in-depth): only the production host (https) is accepted; other
// origins, internal hosts, and non-HTTP schemes are refused; the dev switch
// opens localhost/127.
func TestValidateTargetPolicy(t *testing.T) {
	cases := []struct {
		url  string
		ok   bool
		env  string
		name string
	}{
		{name: "prod host exact", url: "https://audiobookdb.org/api", ok: true},
		{name: "subdomain", url: "https://api.audiobookdb.org/api", ok: true},
		{name: "prod host rejects http scheme", url: "http://audiobookdb.org/api", ok: false},
		{name: "lookalike subdomain of another zone", url: "https://audiobookdb.org.evil.example/api", ok: false},
		{name: "lookalike host prefix", url: "https://audiobookdb.org.attacker.example/api", ok: false},
		{name: "internal private host", url: "https://10.0.0.5/", ok: false},
		{name: "169.254 metadata", url: "http://169.254.169.254/", ok: false},
		{name: "localhost without dev", url: "http://localhost:8100/api", ok: false},
		{name: "localhost with dev=1", url: "http://localhost:8100/api", ok: true, env: "1"},
		{name: "localhost with dev=true", url: "http://localhost:8100/api", ok: true, env: "true"},
		{name: "127 with dev=yes", url: "http://127.0.0.1:8100/api", ok: true, env: "yes"},
		{name: "127.0.0.1 with dev=1", url: "http://127.0.0.1:8100/api", ok: true, env: "1"},
		{name: "v6 loopback literal with dev", url: "http://[::1]:8100/api", ok: true, env: "1"},
		// A name merely starting with 127. is NOT a loopback literal
		// (finding: 127-prefix) and must be refused in dev.
		{name: "127. lookalike domain with dev", url: "http://127.attacker.example:8100/api", ok: false, env: "1"},
		{name: "localhost with dev=0", url: "http://localhost:8100/api", ok: false, env: "0"},
		{name: "relative URL refused", url: "/api/search", ok: false},
		{name: "empty refused", url: "", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", tc.env)
			c := NewClient("", tc.url)
			err := c.validateTarget(tc.url)
			if (err == nil) != tc.ok {
				t.Errorf("validateTarget(%q) error = %v, want ok=%v", tc.url, err, tc.ok)
			}
			if !tc.ok && c.baseURL != "" {
				t.Errorf("untrusted base URL %q not blanked by NewClient", tc.url)
			}
		})
	}
}

// TestDoRefusesUntrustedTarget builds a client against a trusted origin and
// then attempts a request whose URL points at an untrusted host: the client
// must refuse with the trusted-origin error and never touch the network.
func TestDoRefusesUntrustedTarget(t *testing.T) {
	c := NewClient("k", "https://audiobookdb.org/api")
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9/api/search", nil)
	err := c.do(req.Context(), req, nil)
	if err == nil {
		t.Fatal("request to untrusted target must be refused")
	}
	if !strings.Contains(err.Error(), "untrusted") {
		t.Errorf("error should mention untrusted target, got: %v", err)
	}
}

// TestCheckRedirectRefusesUntrustedHop covers the SSRF redirect vector
// end-to-end: NewClient installs a CheckRedirect closure that refuses hops
// to non-trusted origins, so the http.Client will not follow a 302 to an
// exfiltration sink.
func TestCheckRedirectRefusesUntrustedHop(t *testing.T) {
	c := NewClient("", "https://audiobookdb.org/api")
	check := c.http.CheckRedirect
	if check == nil {
		t.Fatal("CheckRedirect not installed on the client")
	}
	bad, _ := http.NewRequest(http.MethodGet, "https://some-internal.corp/leak", nil)
	if err := check(bad, nil); err == nil {
		t.Fatal("redirect to non-trusted origin must be refused")
	}
	good, _ := http.NewRequest(http.MethodGet, "https://cdn.audiobookdb.org/assets", nil)
	if err := check(good, nil); err != nil {
		t.Errorf("redirect to audiobookdb subdomain must be allowed, got %v", err)
	}
}

// newSearchServer serves a fixed bare-array JSON search response.
func newSearchServer(t *testing.T, docs []map[string]any) *httptest.Server {
	t.Helper()
	body, _ := json.Marshal(docs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSearchHonorsSkipTake validates the client-side pagination applied
// after the type filter: skip drops the first N filtered hits and take
// caps the window.
func TestSearchHonorsSkipTake(t *testing.T) {
	// 6 docs, alternating A/B; the B-window is ids 1, 3, 5.
	docs := []map[string]any{
		{"collection": "A", "id": 0},
		{"collection": "B", "id": 1},
		{"collection": "A", "id": 2},
		{"collection": "B", "id": 3},
		{"collection": "A", "id": 4},
		{"collection": "B", "id": 5},
	}
	srv := newSearchServer(t, docs)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	c := NewClient("test-key", srv.URL)

	r, err := c.Search(context.Background(), "q", []string{"B"}, 0, 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(r.Results) != 3 {
		t.Fatalf("unfiltered-type results = %d, want 3", len(r.Results))
	}

	r, err = c.Search(context.Background(), "q", []string{"B"}, 1, 0)
	if err != nil {
		t.Fatalf("Search skip=1: %v", err)
	}
	if len(r.Results) != 2 {
		t.Errorf("skip=1 results = %d, want 2", len(r.Results))
	}

	r, err = c.Search(context.Background(), "q", []string{"B"}, 0, 1)
	if err != nil {
		t.Fatalf("Search take=1: %v", err)
	}
	if len(r.Results) != 1 {
		t.Errorf("take=1 results = %d, want 1", len(r.Results))
	}

	r, err = c.Search(context.Background(), "q", []string{"B"}, 5, 10)
	if err != nil {
		t.Fatalf("Search skip=5: %v", err)
	}
	if len(r.Results) != 0 {
		t.Errorf("skip=5 results = %d, want 0", len(r.Results))
	}
}

// TestSearchTakeCap clamps the upstream window: a take beyond the cap
// yields at most searchTakeCap results.
func TestSearchTakeCap(t *testing.T) {
	docs := make([]map[string]any, 0, searchTakeCap+1)
	for i := range searchTakeCap + 1 {
		docs = append(docs, map[string]any{"collection": "A", "id": i})
	}
	srv := newSearchServer(t, docs)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	c := NewClient("test-key", srv.URL)

	r, err := c.Search(context.Background(), "q", nil, 0, searchTakeCap+50)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(r.Results) != searchTakeCap {
		t.Errorf("capped results = %d, want %d", len(r.Results), searchTakeCap)
	}
}

func TestGetBookByASIN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/audiobooks/external/audible/B00B5HZGUG":
			fmt.Fprint(w, `{"id":"WQQDcMBQ3qUT","title":"The Martian"}`)
		case "/audiobooks/external/audible/NOPE000000":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"status":"404","title":"Not Found","detail":"audiobook with id audible/NOPE000000 not found"}]}`)
		case "/audiobooks/external/audible/BROKEN0000":
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"errors":[{"status":"502","title":"Bad Gateway","detail":"404 not in this body"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	c := NewClient("k", srv.URL)

	t.Run("found", func(t *testing.T) {
		book, err := c.GetBookByASIN(context.Background(), "B00B5HZGUG")
		if err != nil {
			t.Fatalf("GetBookByASIN: %v", err)
		}
		if book.ID != "WQQDcMBQ3qUT" || book.Title != "The Martian" {
			t.Errorf("book = %+v", book)
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, err := c.GetBookByASIN(context.Background(), "NOPE000000")
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v; want ErrNotFound", err)
		}
	})

	t.Run("other status is not ErrNotFound", func(t *testing.T) {
		// 502 body deliberately contains "404" text: only the status
		// code decides, never the body.
		_, err := c.GetBookByASIN(context.Background(), "BROKEN0000")
		if errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v; must not be ErrNotFound", err)
		}
		if err == nil {
			t.Error("502 must return an error")
		}
	})
}

func TestGetBookByASINRejectsInvalidASIN(t *testing.T) {
	// The client must refuse non-Audible-shaped ASINs before they are
	// interpolated into the upstream URL; no server is reached at all.
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	c := NewClient("k", "http://127.0.0.1:0")

	for _, asin := range []string{
		"",                 // empty
		"b00b5hzgug",       // lowercase
		"B00B5HZGU",        // 9 chars
		"B00B5HZGUGG",      // 11 chars
		"B00B5HZG%2FG",     // encoded slash
		"B00B5HZGUG?x=1",   // query char
		"B00B5HZGUG/extra", // path separator
		"B00B5HZGUG ",      // trailing space
		"B00B5HZGUG-",      // non-alphanumeric
	} {
		if _, err := c.GetBookByASIN(context.Background(), asin); !errors.Is(err, ErrInvalidASIN) {
			t.Errorf("GetBookByASIN(%q) err = %v; want ErrInvalidASIN", asin, err)
		}
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (failingBody) Close() error             { return nil }

type responseTransport struct{ response *http.Response }

func (t responseTransport) RoundTrip(*http.Request) (*http.Response, error) { return t.response, nil }

// failingTransport fails every request, so a transport error is asserted
// deterministically without a server.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial failed")
}

// contextTransport blocks on the request context, so a cancelled request
// fails the transport deterministically without a server.
type contextTransport struct{}

func (contextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestAPIKeyStatusOutcomesAndIgnoredResponses(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	// The response code is swapped per case through an atomic: the server's
	// connection goroutine reads the handler per request, so reassigning
	// server.Config.Handler after start would race with it under -race.
	var responseCode atomic.Int32
	responseCode.Store(http.StatusAccepted)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(responseCode.Load()))
	}))
	defer server.Close()
	client := NewClient("secret", server.URL)
	request := func(c *Client, target string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.do(req.Context(), req, nil)
	}
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusOK, "accepted"},
		{http.StatusAccepted, "accepted"},
		{http.StatusUnauthorized, "rejected"},
		{http.StatusForbidden, "rejected"},
		{http.StatusTooManyRequests, "rate_limited"},
		{http.StatusBadGateway, "rate_limited"}, // 5xx keeps the previous observation
		{http.StatusServiceUnavailable, "rate_limited"},
		{http.StatusNotFound, "accepted"}, // catalog miss keeps the previous observation
		{http.StatusBadRequest, "request_rejected"},
		{http.StatusConflict, "request_rejected"},
	} {
		// A 404 and a 5xx record nothing, so pin the observation each case
		// expects to survive: 404 keeps the last accepted response, a 5xx
		// keeps whatever the prior case recorded.
		if tc.code == http.StatusNotFound {
			responseCode.Store(int32(http.StatusOK))
			request(client, server.URL)
		} else if tc.code >= 500 {
			responseCode.Store(int32(http.StatusTooManyRequests))
			request(client, server.URL)
		}
		responseCode.Store(int32(tc.code))
		request(client, server.URL)
		status := client.APIKeyStatus()
		if status == nil || status.Outcome != tc.want || status.Timestamp.IsZero() {
			t.Fatalf("status after %d = %#v, want %q with timestamp", tc.code, status, tc.want)
		}
	}

	keyless := NewClient("", server.URL)
	request(keyless, server.URL)
	if got := keyless.APIKeyStatus(); got != nil {
		t.Errorf("keyless request recorded status %#v", got)
	}

	readFailure := NewClient("secret", server.URL)
	readFailure.http.Transport = responseTransport{response: &http.Response{
		StatusCode: http.StatusOK,
		Body:       failingBody{},
		Header:     make(http.Header),
		Request:    &http.Request{URL: mustURL(t, server.URL)},
	}}
	request(readFailure, server.URL)
	if got := readFailure.APIKeyStatus(); got == nil || got.Outcome != "unexpected_response" {
		t.Errorf("response-read error recorded status %#v, want unexpected_response", got)
	}

	// A transport failure records nothing: the previous observation stays
	// (issue #577: network errors do not change the status).
	responseCode.Store(http.StatusOK)
	networkFailure := NewClient("secret", server.URL)
	request(networkFailure, server.URL)
	if got := networkFailure.APIKeyStatus(); got == nil || got.Outcome != "accepted" {
		t.Fatalf("pre-network status = %#v, want accepted", got)
	}
	networkFailure.http.Transport = failingTransport{}
	request(networkFailure, "http://127.0.0.1:0")
	if got := networkFailure.APIKeyStatus(); got == nil || got.Outcome != "accepted" {
		t.Errorf("network error changed status to %#v, want accepted", got)
	}
}

func TestAPIKeyStatusDailyUnitsRemaining(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    *int64
	}{
		{
			name:    "daily budget",
			headers: map[string]string{"X-RateLimit-Period": "daily", "X-RateLimit-Budget": "42"},
			want:    new(int64(42)),
		},
		{
			name:    "period is case and space insensitive",
			headers: map[string]string{"X-RateLimit-Period": " Daily ", "X-RateLimit-Budget": "42"},
			want:    new(int64(42)),
		},
		{
			name:    "zero remaining is a value",
			headers: map[string]string{"X-RateLimit-Period": "daily", "X-RateLimit-Budget": "0"},
			want:    new(int64(0)),
		},
		{name: "missing headers"},
		{name: "short-term bucket only", headers: map[string]string{"RateLimit-Remaining": "3"}},
		{name: "budget without period", headers: map[string]string{"X-RateLimit-Budget": "42"}},
		{name: "period without budget", headers: map[string]string{"X-RateLimit-Period": "daily"}},
		{
			name:    "wrong period",
			headers: map[string]string{"X-RateLimit-Period": "hourly", "X-RateLimit-Budget": "42"},
		},
		{
			name:    "negative budget",
			headers: map[string]string{"X-RateLimit-Period": "daily", "X-RateLimit-Budget": "-1"},
		},
		{
			name:    "malformed budget",
			headers: map[string]string{"X-RateLimit-Period": "daily", "X-RateLimit-Budget": "12x"},
		},
		{
			name:    "cap to safe JS integer",
			headers: map[string]string{"X-RateLimit-Period": "daily", "X-RateLimit-Budget": "9007199254740993"},
			want:    new(int64(maxSafeJSInt)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range tc.headers {
					w.Header().Set(key, value)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()
			client := NewClient("secret", server.URL)
			request(t, client, server.URL)
			status := client.APIKeyStatus()
			if status == nil || status.Outcome != "accepted" || status.Timestamp.IsZero() {
				t.Fatalf("status = %#v, want accepted with timestamp", status)
			}
			if !sameDailyUnits(status.DailyUnitsRemaining, tc.want) {
				t.Fatalf("daily units = %v, want %v", status.DailyUnitsRemaining, tc.want)
			}
			encoded, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			if present := strings.Contains(string(encoded), `"daily_units_remaining"`); present != (tc.want != nil) {
				t.Fatalf("status JSON = %s, want daily_units_remaining present=%v", encoded, tc.want != nil)
			}
		})
	}
}

// TestAPIKeyStatusDailyUnitsTrackNewestResponse covers the balance living on
// the same newest-wins record as the outcome: a valid reading is cleared by a
// newer accepted response without the headers, and cannot leak into a newer
// rejected or rate-limited outcome.
func TestAPIKeyStatusDailyUnitsTrackNewestResponse(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var responseCode atomic.Int32
	responseCode.Store(http.StatusOK)
	var budget atomic.Value
	budget.Store("9")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if raw := budget.Load().(string); raw != "" {
			w.Header().Set("X-RateLimit-Period", "daily")
			w.Header().Set("X-RateLimit-Budget", raw)
		}
		w.WriteHeader(int(responseCode.Load()))
	}))
	defer server.Close()
	client := NewClient("secret", server.URL)

	request(t, client, server.URL)
	status := client.APIKeyStatus()
	if status == nil || status.DailyUnitsRemaining == nil || *status.DailyUnitsRemaining != 9 {
		t.Fatalf("initial daily units = %#v, want 9", status)
	}

	budget.Store("")
	request(t, client, server.URL)
	status = client.APIKeyStatus()
	if status == nil || status.Outcome != "accepted" || status.DailyUnitsRemaining != nil {
		t.Fatalf("accepted response without headers kept a stale balance: %#v", status)
	}

	// A 429's secondary daily balance is contextual to that request. It must
	// not replace the daily quota reading.
	budget.Store("9")
	responseCode.Store(http.StatusTooManyRequests)
	request(t, client, server.URL)
	status = client.APIKeyStatus()
	if status == nil || status.Outcome != "rate_limited" || status.DailyUnitsRemaining != nil {
		t.Fatalf("429 status = %#v, want rate_limited without a balance", status)
	}

	responseCode.Store(http.StatusUnauthorized)
	request(t, client, server.URL)
	status = client.APIKeyStatus()
	if status == nil || status.Outcome != "rejected" || status.DailyUnitsRemaining != nil {
		t.Fatalf("401 status = %#v, want rejected without a balance", status)
	}
}

// TestAPIKeyStatusDailyUnitsOnlyForKeyedRequests keeps anonymous requests out
// of the tracker even when the response carries a valid daily budget.
func TestAPIKeyStatusDailyUnitsOnlyForKeyedRequests(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "5")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	keyless := NewClient("", server.URL)
	request(t, keyless, server.URL)
	if got := keyless.APIKeyStatus(); got != nil {
		t.Fatalf("keyless request recorded status %#v", got)
	}
}

func sameDailyUnits(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameAPIKeyStatus compares snapshots by value: DailyUnitsRemaining is a
// pointer, so a struct comparison would compare addresses.
func sameAPIKeyStatus(a, b *APIKeyStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Outcome == b.Outcome && a.Timestamp.Equal(b.Timestamp) &&
		sameDailyUnits(a.DailyUnitsRemaining, b.DailyUnitsRemaining)
}

func request(t *testing.T, c *Client, target string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.do(req.Context(), req, nil)
}

func TestAPIKeyStatusKeepsNewestObservation(t *testing.T) {
	// A stale response (earlier observation) that is written after a newer
	// one must not overwrite it: the tracker keeps the newest observation.
	s := &keyStatusTracker{}
	newer := time.Now().UTC()
	older := newer.Add(-time.Second)
	units := int64(12)
	s.record(acceptedOutcome, newer, &units)    // accepted at `newer`
	s.record(rejectedOutcome, older, nil)       // stale 401 observed earlier
	s.record("", newer.Add(2*time.Second), nil) // no outcome: never records
	if got := s.snapshot(); got == nil || got.Outcome != "accepted" || !got.Timestamp.Equal(newer) ||
		got.DailyUnitsRemaining == nil || *got.DailyUnitsRemaining != units {
		t.Fatalf("stale observation overwrote newer status: %#v", got)
	}
	// A genuinely newer observation replaces the status, and an accepted
	// response without the daily headers clears the previous balance instead
	// of inheriting it.
	latest := newer.Add(time.Second)
	s.record(rejectedOutcome, latest, nil)
	if got := s.snapshot(); got == nil || got.Outcome != "rejected" || !got.Timestamp.Equal(latest) || got.DailyUnitsRemaining != nil {
		t.Fatalf("newer observation not applied: %#v", got)
	}
	s.record(acceptedOutcome, latest.Add(time.Second), nil)
	if got := s.snapshot(); got == nil || got.Outcome != "accepted" || got.DailyUnitsRemaining != nil {
		t.Fatalf("accepted response without headers inherited a balance: %#v", got)
	}
}

func TestAPIKeyStatusTracksLateSameKeyRequestOnly(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "11")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	old := NewClient("same-key", server.URL)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
		_ = old.do(req.Context(), req, nil)
	}()
	<-started
	sameKey := NewClient("same-key", server.URL)
	sameKey.ShareStatusFrom(old)
	changedKey := NewClient("new-key", server.URL)
	changedKey.ShareStatusFrom(old)
	changedURL := NewClient("same-key", server.URL+"/other")
	changedURL.ShareStatusFrom(old)
	close(release)
	<-done
	if got := sameKey.APIKeyStatus(); got == nil || got.Outcome != "accepted" ||
		got.DailyUnitsRemaining == nil || *got.DailyUnitsRemaining != 11 {
		t.Fatalf("same-key replacement missed late response: %#v", got)
	}
	if got := changedKey.APIKeyStatus(); got != nil {
		t.Fatalf("changed-key replacement inherited old status: %#v", got)
	}
	if got := changedURL.APIKeyStatus(); got != nil {
		t.Fatalf("base-URL-only change inherited old endpoint's status: %#v", got)
	}
}

// TestAPIKeyStatusIgnoredAndFailureOutcomes pins the edge cases: a 404
// catalog miss and a cancelled request must not erase a previous credential
// observation, a 401 with an unreadable body keeps the authoritative
// rejection, and the stored status never carries the key, the body, or the
// URL.
func TestAPIKeyStatusIgnoredAndFailureOutcomes(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	var responseCode atomic.Int32
	responseCode.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(responseCode.Load()))
		_, _ = w.Write([]byte("secret-body-marker"))
	}))
	client := NewClient("top-secret-key", server.URL)
	request(t, client, server.URL)
	if got := client.APIKeyStatus(); got == nil || got.Outcome != "accepted" {
		t.Fatalf("initial status = %#v, want accepted", got)
	}
	accepted := *client.APIKeyStatus()

	// A 404 is a catalog miss, not a statement about the credential.
	responseCode.Store(http.StatusNotFound)
	request(t, client, server.URL)
	if got := client.APIKeyStatus(); !sameAPIKeyStatus(got, &accepted) {
		t.Errorf("404 erased the accepted observation: got %#v, want %#v", got, accepted)
	}

	// A cancelled in-flight request must not erase the observation either.
	// The transport blocks on the request context, so cancellation is
	// deterministic: no server, no timing.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledClient := NewClient("top-secret-key", server.URL)
	canceledClient.ShareStatusFrom(client) // same tracker, so it erases `accepted`
	canceledClient.http.Transport = contextTransport{}
	req, _ := http.NewRequestWithContext(cancelCtx, http.MethodGet, server.URL, nil)
	_ = canceledClient.do(req.Context(), req, nil)
	if got := canceledClient.APIKeyStatus(); !sameAPIKeyStatus(got, &accepted) {
		t.Errorf("cancellation erased the accepted observation: got %#v, want %#v", got, accepted)
	}

	// A 401 whose body cannot be read is still an authoritative rejection:
	// the status line decides, not the body.
	readFailure := NewClient("top-secret-key", server.URL)
	readFailure.http.Transport = responseTransport{response: &http.Response{
		StatusCode: http.StatusUnauthorized,
		Body:       failingBody{},
		Header:     make(http.Header),
		Request:    &http.Request{URL: mustURL(t, server.URL)},
	}}
	request(t, readFailure, server.URL)
	if got := readFailure.APIKeyStatus(); got == nil || got.Outcome != "rejected" {
		t.Errorf("401 with unreadable body recorded status %#v, want rejected", got)
	}

	// A 2xx whose body is unreadable is an unexpected response, not an
	// acceptance: the credential could not be confirmed.
	decodeFailure := NewClient("top-secret-key", server.URL)
	decodeFailure.http.Transport = responseTransport{response: &http.Response{
		StatusCode: http.StatusOK,
		Body:       failingBody{},
		Header:     make(http.Header),
		Request:    &http.Request{URL: mustURL(t, server.URL)},
	}}
	request(t, decodeFailure, server.URL)
	if got := decodeFailure.APIKeyStatus(); got == nil || got.Outcome != "unexpected_response" {
		t.Errorf("2xx with unreadable body recorded status %#v, want unexpected_response", got)
	}

	// A 2xx body that is not the expected JSON is an unexpected response.
	decodeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not-json"))
	}))
	defer decodeServer.Close()
	decodeClient := NewClient("top-secret-key", decodeServer.URL)
	decodeReq, _ := http.NewRequest(http.MethodGet, decodeServer.URL, nil)
	var out int
	_ = decodeClient.do(decodeReq.Context(), decodeReq, &out)
	if got := decodeClient.APIKeyStatus(); got == nil || got.Outcome != "unexpected_response" {
		t.Errorf("non-JSON 2xx body recorded status %#v, want unexpected_response", got)
	}

	// The stored status must not leak the key, the body, or the URL.
	encoded, err := json.Marshal(client.APIKeyStatus())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"top-secret-key", "secret-body-marker", server.URL} {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("status JSON %s leaks %q", encoded, secret)
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type cancelOnRead struct{ cancel context.CancelFunc }

func (b cancelOnRead) Read([]byte) (int, error) {
	b.cancel()
	return 0, context.Canceled
}
func (cancelOnRead) Close() error { return nil }

func TestAPIKeyStatusCancelledReadPreservesPrevious(t *testing.T) {
	client := NewClient("test-key", "")
	const endpoint = "https://audiobookdb.org/search"
	client.http.Transport = responseTransport{&http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"X-Ratelimit-Period": {"daily"}, "X-Ratelimit-Budget": {"42"}},
		Body:       io.NopCloser(strings.NewReader("[]")),
	}}
	request(t, client, endpoint)
	before := client.APIKeyStatus()
	if before == nil || before.Outcome != acceptedOutcome || before.DailyUnitsRemaining == nil || *before.DailyUnitsRemaining != 42 {
		t.Fatalf("initial status = %#v, want accepted with a balance of 42", before)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.http.Transport = responseTransport{&http.Response{
		StatusCode: http.StatusOK,
		Body:       cancelOnRead{cancel},
	}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err := client.do(ctx, req, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("read error = %v, want context cancellation", err)
	}
	if got := client.APIKeyStatus(); !sameAPIKeyStatus(got, before) {
		t.Errorf("cancelled read changed the observation: got %#v, want %#v", got, before)
	}
}

type blockingUnmarshaler struct {
	started, release chan struct{}
	err              error
}

func (b *blockingUnmarshaler) UnmarshalJSON([]byte) error {
	close(b.started)
	<-b.release
	return b.err
}

func TestAPIKeyStatusInterleavingDecode(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "42")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(server.Close)
	client := NewClient("test-key", server.URL)
	decodeErr := errors.New("decode failed")
	slow := &blockingUnmarshaler{make(chan struct{}), make(chan struct{}), decodeErr}
	release := sync.OnceFunc(func() { close(slow.release) })
	defer release()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	done := make(chan error, 1)
	go func() { done <- client.do(req.Context(), req, slow) }()

	select {
	case <-slow.started:
	case err := <-done:
		t.Fatalf("lookup returned before decode: %v", err)
	}
	if got := client.APIKeyStatus(); got != nil {
		t.Errorf("incomplete decode published an observation: %#v", got)
	}
	request(t, client, server.URL)
	newer := client.APIKeyStatus()
	if newer == nil || newer.Outcome != acceptedOutcome || newer.DailyUnitsRemaining == nil || *newer.DailyUnitsRemaining != 42 {
		t.Fatalf("newer status = %#v, want accepted with a balance of 42", newer)
	}

	release()
	if err := <-done; !errors.Is(err, decodeErr) {
		t.Errorf("slow lookup error = %v, want %v", err, decodeErr)
	}
	if got := client.APIKeyStatus(); !sameAPIKeyStatus(got, newer) {
		t.Errorf("older decode changed the newest observation: got %#v, want %#v", got, newer)
	}
}

// TestStatusErrorCarriesRetryAfter pins the error contract the API layer
// reads: a 429 response must surface its status AND its Retry-After
// header, so the proxy can forward the retry hint to the client.
func TestStatusErrorCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"errors":[{"detail":"rate limit reached"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")

	c := NewClient("k", srv.URL)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/search", strings.NewReader(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	var out []map[string]json.RawMessage
	err = c.do(req.Context(), req, &out)
	if err == nil {
		t.Fatal("429 response must return an error")
	}
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error type = %T; want *StatusError", err)
	}
	if se.Code != http.StatusTooManyRequests {
		t.Errorf("Code = %d; want 429", se.Code)
	}
	if se.RetryAfter != "42" {
		t.Errorf("RetryAfter = %q; want %q", se.RetryAfter, "42")
	}
}

// TestKeyIdentityIsOpaqueAndChangesWithCredential pins the identity signal
// contract (finding: guess-verifiable key digest): the signal is an opaque
// random token, never derived from the key or the endpoint, so a leak of
// the signal cannot be checked against a guessed key or URL. Two clients
// with the same key and endpoint get different tokens; a different key or
// endpoint gets a different token.
func TestKeyIdentityIsOpaqueAndChangesWithCredential(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	const key = "secret-key-1"
	const base = "http://127.0.0.1:9/api"

	a := NewClient(key, base)
	b := NewClient(key, base)
	if a.KeyIdentity() == "" {
		t.Fatal("KeyIdentity is empty")
	}
	if a.KeyIdentity() == b.KeyIdentity() {
		t.Errorf("two clients with the same key and endpoint share an identity: %q", a.KeyIdentity())
	}
	if c := NewClient("secret-key-2", base); c.KeyIdentity() == a.KeyIdentity() {
		t.Errorf("identity did not change with the key: %q", c.KeyIdentity())
	}
	if c := NewClient(key, "http://127.0.0.1:10/api"); c.KeyIdentity() == a.KeyIdentity() {
		t.Errorf("identity did not change with the endpoint: %q", c.KeyIdentity())
	}

	// The token must not contain, or be a digest of, the key material:
	// an attacker who guesses the key cannot verify the identity signal.
	id := a.KeyIdentity()
	if strings.Contains(id, key) {
		t.Errorf("identity %q contains the key", id)
	}
	sum := sha256.Sum256([]byte(key))
	if strings.Contains(id, hex.EncodeToString(sum[:16])) {
		t.Errorf("identity %q is a digest of the key", id)
	}
	// A nil client has no identity.
	var nilClient *Client
	if nilClient.KeyIdentity() != "" {
		t.Errorf("nil client identity = %q, want empty", nilClient.KeyIdentity())
	}
}

// TestShareStatusFromKeepsIdentity pins the shared-observation contract:
// when a save reuses the previous client's tracker (same key and endpoint),
// the identity signal stays the previous client's, so the handler's change
// signal does not fire on a no-op save.
func TestShareStatusFromKeepsIdentity(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	const key = "secret-key-1"
	const base = "http://127.0.0.1:9/api"

	previous := NewClient(key, base)
	current := NewClient(key, base)
	current.ShareStatusFrom(previous)
	if current.KeyIdentity() != previous.KeyIdentity() {
		t.Errorf("shared-tracker identity changed: %q -> %q", previous.KeyIdentity(), current.KeyIdentity())
	}

	// A key or endpoint change must NOT reuse the identity: the new
	// client keeps its own token.
	changedKey := NewClient("other-key", base)
	changedKey.ShareStatusFrom(previous)
	if changedKey.KeyIdentity() == previous.KeyIdentity() {
		t.Errorf("key change reused the identity: %q", changedKey.KeyIdentity())
	}
	changedBase := NewClient(key, "http://127.0.0.1:10/api")
	changedBase.ShareStatusFrom(previous)
	if changedBase.KeyIdentity() == previous.KeyIdentity() {
		t.Errorf("endpoint change reused the identity: %q", changedBase.KeyIdentity())
	}
}
