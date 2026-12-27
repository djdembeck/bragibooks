package audiobookdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client wraps the audiobookdb.org REST API.
type Client struct {
	APIKey  string
	baseURL string
	http    *http.Client

	// keyID is the opaque per-client identity signal (see KeyIdentity).
	// Minted once at construction; never derived from the key or the
	// endpoint, so it exposes no guess-verifiable digest of either.
	keyID string

	csrfMu  sync.Mutex
	csrfTok string
	status  *keyStatusTracker
}

// APIKeyStatus reports the latest outcome for a request that sent a key.
// Outcome is one of accepted, rejected, rate_limited, request_rejected,
// or unexpected_response; the first three classify the credential, the rest
// describe how the request failed. A 404 catalog miss, any 5xx, and a
// transport failure record nothing, so the previous observation stays
// (issue #577: 5xx and network errors do not change the status).
// DailyUnitsRemaining is set only when an accepted response carried the daily
// rate-limit headers, so a rejected or unkeyed request cannot show a stale
// balance.
type APIKeyStatus struct {
	Outcome             string    `json:"outcome"`
	Timestamp           time.Time `json:"timestamp"`
	DailyUnitsRemaining *int64    `json:"daily_units_remaining,omitempty"`
}

type keyStatusTracker struct {
	mu     sync.RWMutex
	status *APIKeyStatus
}

// maxSafeJSInt caps daily_units_remaining so JSON decoders in the browser do
// not lose precision on a very large reported budget.
const maxSafeJSInt = 1<<53 - 1

// Outcome literals for APIKeyStatus.Outcome. accepted/rejected/rate_limited
// classify the credential; the rest describe how the request failed without
// making that call.
const (
	acceptedOutcome           = "accepted"
	rejectedOutcome           = "rejected"
	rateLimitedOutcome        = "rate_limited"
	requestRejectedOutcome    = "request_rejected"
	unexpectedResponseOutcome = "unexpected_response"
	missingScopeOutcome       = "missing_scope"
)

// apiKeyScopeRequiredCode is the JSON:API error code a named key without the
// required catalog grant gets on a 403 from a catalog route: the credential
// itself is valid, only its grant is. Quota lookups are scope-free, so such a
// key can pass /auth/quota and then hit this code on a data request — the
// passive status must say "needs a scope", not "invalid key".
const apiKeyScopeRequiredCode = "api_key_scope_required"

// classifyOutcome maps an HTTP response to a credential-check outcome.
// A 3xx cannot reach the client (redirects are followed) and a 404 is a
// catalog miss, not a statement about the credential, so both return nil and
// the tracker keeps the previous observation. A 403 whose body is a
// JSON:API document with errors[].code api_key_scope_required classifies as
// missing_scope: only that exact, safely parsed code changes the outcome;
// any other 403 body (including an unparseable one) stays rejected.
func classifyOutcome(code int, body []byte) string {
	switch {
	case code >= 200 && code < 300:
		return acceptedOutcome
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		if code == http.StatusForbidden && firstJSONAPIErrorCode(body) == apiKeyScopeRequiredCode {
			return missingScopeOutcome
		}
		return rejectedOutcome
	case code == http.StatusTooManyRequests:
		return rateLimitedOutcome
	case code >= 500:
		// A 5xx is the service's state, not a statement about the key:
		// the tracker keeps the previous observation (issue #577).
		return ""
	case code >= 400 && code != http.StatusNotFound:
		return requestRejectedOutcome
	default:
		return ""
	}
}

// firstJSONAPIErrorCode returns the code of the first errors[] entry of a
// JSON:API error document, or "" when the body is not one. Parsing is
// bounded (64 KiB) and only the code field is read: no raw body is kept.
func firstJSONAPIErrorCode(body []byte) string {
	if len(body) == 0 || len(body) > 64<<10 {
		return ""
	}
	var doc struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return ""
	}
	if len(doc.Errors) == 0 {
		return ""
	}
	return doc.Errors[0].Code
}

// dailyUnitsRemaining reads the remaining daily cost units from the response
// headers. Both headers must be present and describe the daily budget.
// RateLimit-* headers belong to the short-term bucket, which has no daily
// total. Zero is a real value. A malformed or negative budget yields nil.
func dailyUnitsRemaining(header http.Header) *int64 {
	if !strings.EqualFold(strings.TrimSpace(header.Get("X-RateLimit-Period")), "daily") {
		return nil
	}
	raw := strings.TrimSpace(header.Get("X-RateLimit-Budget"))
	if raw == "" {
		return nil
	}
	units, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || units < 0 {
		return nil
	}
	if units > maxSafeJSInt {
		units = maxSafeJSInt
	}
	return &units
}

// record stores a keyed request's outcome, keeping only the newest
// observation. observed is the response-completion time, captured by the
// caller with Go's monotonic clock reading intact, so the ordering below is
// immune to a host wall-clock rollback: a request that received its response
// first (e.g. a 401) cannot record an older outcome over a newer one (a 200)
// even if it pauses before the write and resumes later. The stored time keeps
// its monotonic reading for these comparisons; JSON serialization strips it
// for display.
func (s *keyStatusTracker) record(outcome string, observed time.Time, dailyUnits *int64) {
	if outcome == "" {
		return
	}
	s.mu.Lock()
	if s.status == nil || !s.status.Timestamp.After(observed) {
		// Only an accepted response reports the daily budget: the 429 secondary
		// balance is contextual to that request, so it is not a quota reading.
		next := &APIKeyStatus{Outcome: outcome, Timestamp: observed}
		if outcome == acceptedOutcome && dailyUnits != nil {
			units := *dailyUnits
			next.DailyUnitsRemaining = &units
		}
		s.status = next
	}
	s.mu.Unlock()
}

func (s *keyStatusTracker) snapshot() *APIKeyStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.status == nil {
		return nil
	}
	copy := *s.status
	if copy.DailyUnitsRemaining != nil {
		units := *copy.DailyUnitsRemaining
		copy.DailyUnitsRemaining = &units
	}
	return &copy
}

// APIKeySet reports whether this client sends an API key.
func (c *Client) APIKeySet() bool { return c != nil && c.APIKey != "" }

// KeyIdentity is the non-secret key-identity signal for the Settings UI: an
// opaque random token minted when the client is built (and when its saved
// status is reused by a later client). Every save builds a new client, so
// the token changes whenever the key or the target endpoint changes, and a
// save that reuses the previous client's tracker keeps the previous token.
// One qualification: a base URL that fails the trusted-origin policy is
// blanked, so two such untrusted targets share one identity.
// The token is never derived from the key or the endpoint, so it cannot be
// used to guess-verify either; only the handler's change-detection signal
// consumes it.
func (c *Client) KeyIdentity() string {
	if c == nil {
		return ""
	}
	return c.keyID
}

// APIKeyStatus returns a copy of the latest tracked keyed-request outcome.
func (c *Client) APIKeyStatus() *APIKeyStatus {
	if c == nil || c.status == nil {
		return nil
	}
	return c.status.snapshot()
}

// BaseURL returns the client's configured catalog base URL ("" when unset or
// the client is nil). The base URL passed the trusted-origin policy at
// construction, so a cover fetch that restricts itself to this origin stays
// within the catalog's own trusted boundary.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// ShareStatusFrom reuses previous's tracker when both clients use the same key
// against the same endpoint. In-flight requests on previous then update the
// status seen by this client. A base-URL-only change keeps the previous host's
// outcome from showing up next to a new, untested endpoint: the trackers are
// only shared when the endpoint matches too.
func (c *Client) ShareStatusFrom(previous *Client) {
	if c != nil && previous != nil && c.APIKey == previous.APIKey && c.baseURL == previous.baseURL {
		c.status = previous.status
		// The observation is shared, so the identity signal must stay
		// the previous client's too: a save that reuses the tracker is
		// the same credential, and the handler's change signal must not
		// fire on it.
		c.keyID = previous.keyID
	}
}

// StatusError carries an upstream HTTP status code and response body.
// do() returns one for every response with status >= 400. RetryAfter
// holds the upstream Retry-After header (seconds, as sent) so the API
// layer can forward the retry hint on a 429.
type StatusError struct {
	Code       int
	Body       string
	RetryAfter string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("audiobookdb %d: %s", e.Code, e.Body)
}

// ErrNotFound is returned by GetBookByASIN when the upstream catalog has
// no record for the given ASIN (HTTP 404).
var ErrNotFound = errors.New("audiobookdb: not found")

// ErrInvalidASIN is returned by GetBookByASIN when the ASIN does not have
// the Audible shape (10 uppercase alphanumeric characters) and so must not
// be interpolated into the upstream URL.
var ErrInvalidASIN = errors.New("audiobookdb: invalid ASIN")

// asinPattern matches an Audible ASIN: 10 uppercase alphanumeric
// characters (e.g. B00B5HZGUG).
var asinPattern = regexp.MustCompile(`^[0-9A-Z]{10}$`)

// IsValidASIN reports whether asin is a structurally valid Audible ASIN.
func IsValidASIN(asin string) bool { return asinPattern.MatchString(asin) }

// NewClient creates an audiobookdb client. An empty apiKey is valid for
// keyless/Guest requests; a non-empty one is sent as X-API-Key. If baseURL
// does not conform to the trusted-origin policy (https://audiobookdb.org or
// a subdomain; localhost dev targets only behind BRAGIBOOKS_ALLOW_LOCAL_ADB)
// the request and every subsequent request it built is treated as
// untrusted and fails client-side.
func NewClient(apiKey string, baseURL string) *Client {
	jar, _ := cookiejar.New(nil)
	// The identity token is opaque and random, not derived from the key or
	// the endpoint: a leak of the signal cannot be checked against a
	// guessed key or URL. crypto/rand.Read never returns an error and
	// crashes the program if the system source fails, so the fallback
	// branch below is unreachable; it only keeps the token non-empty in
	// case a future Go changes that contract.
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		token[0] = 1
	}
	c := &Client{
		APIKey:  apiKey,
		baseURL: baseURL,
		keyID:   hex.EncodeToString(token),
		status:  &keyStatusTracker{},
	}
	c.http = &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
		// Defense-in-depth (finding: SSRF): every redirect hop must stay
		// on a trusted origin, refusing a same-origin server that
		// redirects to an exfiltration sink.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if err := c.validateTarget(req.URL.String()); err != nil {
				return fmt.Errorf("refused audiobookdb redirect to untrusted target: %w", err)
			}
			return nil
		},
	}
	if err := c.validateTarget(baseURL); err != nil {
		// Blank the base URL so all requests fail with the same clear
		// trusted-origin error; never attempt the network.
		c.baseURL = ""
	}
	return c
}

// validateTarget enforces the trusted-origin policy for the target URL
// (finding: SSRF defense-in-depth). The settings endpoint validates the
// same thing at update time; this is the second line at request time, so a
// configured-out-of-band base URL (env/YAML) cannot become an exfiltration
// sink either. localhost dev targets are allowed only behind
// BRAGIBOOKS_ALLOW_LOCAL_ADB=1. The policy itself lives in TrustedBaseURL,
// shared with the settings validator.
func (c *Client) validateTarget(baseURL string) error {
	_, err := TrustedBaseURL(baseURL)
	return err
}

// do executes a request and decodes the JSON response into v. The request
// target is re-validated here (defense-in-depth against SSRF) so that even
// a request built against a non-conforming base URL (e.g. after a redirect
// to an attacker-controlled origin, or an out-of-band base URL) is refused.
func (c *Client) do(ctx context.Context, req *http.Request, v interface{}) error {
	// Defense-in-depth SSRF gate: refuse any request whose target does not
	// conform to the same trusted-origin policy the base URL was checked
	// against at construction. This also fails closed when a request
	// somehow carries an untrusted origin (e.g. a redirect target).
	if err := c.validateTarget(req.URL.String()); err != nil {
		return fmt.Errorf("refused audiobookdb request to untrusted target: %w", err)
	}
	if c.APIKey != "" {
		req.Header.Set("X-API-Key", c.APIKey)
	} else if !safeMethod(req.Method) {
		// Keyless POST/PUT/PATCH/DELETE: the double-submit CSRF token is
		// required (X-API-Key and Authorization callers bypass CSRF upstream).
		token, err := c.csrfToken(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("X-CSRF-Token", token)
	}
	trackStatus := c.status != nil && req.Header.Get("X-API-Key") != ""
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)")

	resp, err := c.http.Do(req)
	if err != nil {
		// Transport failure: no status line, so there is nothing to
		// classify the credential with. It records nothing either way —
		// a caller-cancellation is not a statement about the credential
		// (issue #577: network errors do not change the status).
		return fmt.Errorf("audiobookdb request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	var observed time.Time
	if trackStatus {
		// Capture response order before decoding, using the monotonic clock.
		observed = time.Now()
	}
	if err != nil {
		// A caller cancellation does not replace the last observation.
		if trackStatus && ctx.Err() == nil {
			outcome := unexpectedResponseOutcome
			if resp.StatusCode >= 400 {
				// Only the status code is reliable without a readable body.
				outcome = classifyOutcome(resp.StatusCode, nil)
			}
			c.status.record(outcome, observed, nil)
		}
		return fmt.Errorf("audiobookdb read response: %w", err)
	}

	if resp.StatusCode < 400 && v != nil {
		if err := json.Unmarshal(body, v); err != nil {
			if trackStatus {
				c.status.record(unexpectedResponseOutcome, observed, nil)
			}
			return fmt.Errorf("audiobookdb unmarshal %s: %w", resp.Request.URL.Path, err)
		}
	}
	if trackStatus {
		outcome := classifyOutcome(resp.StatusCode, body)
		var dailyUnits *int64
		if outcome == acceptedOutcome {
			dailyUnits = dailyUnitsRemaining(resp.Header)
		}
		c.status.record(outcome, observed, dailyUnits)
	}
	if resp.StatusCode >= 400 {
		return &StatusError{
			Code:       resp.StatusCode,
			Body:       string(body),
			RetryAfter: resp.Header.Get("Retry-After"),
		}
	}
	return nil
}

// safeMethod reports whether m is exempt from CSRF validation upstream
// (GET/HEAD/OPTIONS pass through and also prime the cookie).
func safeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// csrfToken returns the upstream CSRF token, reading it from the cookie jar
// (set by any prior safe request) or priming it with a GET to the base URL.
// The upstream CSRFEnsureCookie middleware sets csrf_token on every GET.
func (c *Client) csrfToken(ctx context.Context) (string, error) {
	c.csrfMu.Lock()
	defer c.csrfMu.Unlock()

	if c.csrfTok != "" {
		return c.csrfTok, nil
	}

	if tok := c.jarToken(); tok != "" {
		c.csrfTok = tok
		return tok, nil
	}

	prime, err := http.NewRequestWithContext(
		ctx, http.MethodGet, c.baseURL+"/search?q=", nil)
	if err != nil {
		return "", fmt.Errorf("build CSRF prime request: %w", err)
	}
	prime.Header.Set("Accept", "application/json")
	prime.Header.Set("User-Agent", "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)")
	resp, err := c.http.Do(prime)
	if err != nil {
		return "", fmt.Errorf("audiobookdb CSRF prime request failed: %w", err)
	}
	resp.Body.Close()

	tok := c.jarToken()
	if tok == "" {
		return "", fmt.Errorf("audiobookdb CSRF prime returned no csrf_token cookie")
	}
	c.csrfTok = tok
	return tok, nil
}

// jarToken reads the csrf_token cookie for the client's base URL from the
// shared cookie jar.
func (c *Client) jarToken() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	for _, cookie := range c.http.Jar.Cookies(u) {
		if cookie.Name == "csrf_token" {
			return cookie.Value
		}
	}
	return ""
}

// searchTakeCap bounds the number of documents fetched from upstream.
// The upstream API has no reliable paged-search contract; capping the take
// keeps a large UI request from pulling the full index.
const searchTakeCap = 500

// Search calls POST /search and returns matching results.
// The upstream API accepts {"q": "..."} and returns a bare array of
// search documents with a "collection" field indicating the entity type.
// The "type" parameter is optional and causes 500s on some deployments,
// so it is omitted and the results are filtered client-side instead.
// skip/take are honored client-side after the type filter: negative values
// are treated as zero and take is clamped to searchTakeCap.
func (c *Client) Search(ctx context.Context, query string, types []string, skip, take int) (*SearchResponse, error) {
	return c.search(ctx, types, skip, take, map[string]any{"q": query}, "")
}

// SearchBooksByAuthor calls POST /search with the typed book/author discovery
// payload. If the catalog rejects that payload with HTTP 500, it retries the
// legacy q-only shape with the title and author combined. Other failures are
// returned unchanged; in particular, a failed fallback is not converted to an
// empty result.
func (c *Client) SearchBooksByAuthor(ctx context.Context, query, author string, skip, take int) (*SearchResponse, error) {
	return c.search(ctx, []string{"books"}, skip, take, map[string]any{
		"q":    query,
		"type": "books",
		"filters": map[string]any{
			"person": author,
			"role":   "Author",
		},
	}, query+" "+author)
}

// search executes a search payload and applies the existing client-side type
// filter and skip/take window. legacyQuery is non-empty only for typed author
// discovery; it is the q-only fallback used after a typed HTTP 500.
func (c *Client) search(ctx context.Context, types []string, skip, take int, payload map[string]any, legacyQuery string) (*SearchResponse, error) {
	if skip < 0 {
		skip = 0
	}
	// take <= 0 means "no explicit cap" — bounded by searchTakeCap so an
	// unbounded request can never pull the full index.
	if take < 0 {
		take = 0
	}
	if take == 0 || take > searchTakeCap {
		take = searchTakeCap
	}

	docs, err := c.searchDocuments(ctx, payload)
	if err != nil {
		var statusErr *StatusError
		if legacyQuery == "" || !errors.As(err, &statusErr) || statusErr.Code != http.StatusInternalServerError {
			return nil, err
		}
		docs, err = c.searchDocuments(ctx, map[string]any{"q": legacyQuery})
		if err != nil {
			return nil, err
		}
	}

	// Wrap into SearchHit{ID, Type, Data}
	wantTypes := make(map[string]bool, len(types))
	for _, t := range types {
		wantTypes[strings.TrimSpace(t)] = true
	}
	hits := make([]SearchHit, 0, take)
	for _, doc := range docs {
		hit := SearchHit{Data: json.RawMessage("{}")}
		if rawID, ok := doc["id"]; ok {
			_ = json.Unmarshal(rawID, &hit.ID)
		}
		if rawCol, ok := doc["collection"]; ok {
			_ = json.Unmarshal(rawCol, &hit.Type)
		}
		// Client-side type filter (replaces server-side "type" param)
		if len(wantTypes) > 0 && !wantTypes[hit.Type] {
			continue
		}
		// Pagination: skip-leading, take-capped.
		if skip > 0 {
			skip--
			continue
		}
		// Re-marshal the full doc as Data (take == 0 means unbounded, so
		// the cap only applies once the first hit lands).
		if full, err := json.Marshal(doc); err == nil {
			hit.Data = full
		}
		hits = append(hits, hit)
		if take > 0 && len(hits) >= take {
			break
		}
	}
	return &SearchResponse{Results: hits}, nil
}

// searchDocuments sends one POST /search payload and decodes the bare array
// of search documents returned by the catalog.
func (c *Client) searchDocuments(ctx context.Context, payload map[string]any) ([]map[string]json.RawMessage, error) {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/search", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build search request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	var docs []map[string]json.RawMessage
	if err := c.do(ctx, req, &docs); err != nil {
		return nil, err
	}
	return docs, nil
}

// GetBook calls GET /books/{id} and returns the book. The include parameter
// controls which relations are expanded (comma-separated).
func (c *Client) GetBook(ctx context.Context, id string, include string) (*Book, error) {
	// Path-escape the id: it is caller-controlled (a query parameter on the
	// match-evidence route) and is sent to the catalog with the client's
	// configured credentials. Raw interpolation let a caller inject a slash,
	// query, or fragment and move the credentialed request off the intended
	// /books/{id} endpoint.
	escapedID := url.PathEscape(id)
	url := fmt.Sprintf("%s/books/%s", c.baseURL, escapedID)
	if include != "" {
		url += "?include=" + include
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build book request: %w", err)
	}

	var book Book
	if err := c.do(ctx, req, &book); err != nil {
		return nil, err
	}
	return &book, nil
}

// GetRelease calls GET /releases/{id} and returns the release. The include
// parameter controls which relations are expanded (comma-separated).
func (c *Client) GetRelease(ctx context.Context, id string, include string) (*Release, error) {
	// Path-escape the id, as in GetBook: caller-controlled, credentialed.
	escapedID := url.PathEscape(id)
	url := fmt.Sprintf("%s/releases/%s", c.baseURL, escapedID)
	if include != "" {
		url += "?include=" + include
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build release request: %w", err)
	}

	var release Release
	if err := c.do(ctx, req, &release); err != nil {
		return nil, err
	}
	return &release, nil
}

// GetBookByASIN calls GET /audiobooks/external/audible/{asin} and returns
// the book. The upstream endpoint returns a full book payload (releases,
// people, genres, tags, images) by default; the ?include= param has no
// effect. An ASIN that does not match the Audible shape returns
// ErrInvalidASIN before any request is sent. A 404 (ASIN not in the
// catalog) returns ErrNotFound; any other status returns the *StatusError.
func (c *Client) GetBookByASIN(ctx context.Context, asin string) (*Book, error) {
	if !IsValidASIN(asin) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidASIN, asin)
	}
	url := fmt.Sprintf("%s/audiobooks/external/audible/%s", c.baseURL, asin)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build ASIN request: %v", err)
	}
	var book Book
	if err := c.do(ctx, req, &book); err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Code == http.StatusNotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &book, nil
}
