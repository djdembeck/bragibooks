package audiobookdb

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Quota states for the /api/settings/audiobookdb/quota response.
//
//	available    — upstream confirmed the key's daily quota
//	no_key       — no active key is configured; no upstream request was made
//	unsupported  — upstream answered 404 (a deployment predating /auth/quota)
//	rejected     — upstream answered 401/403
//	rate_limited — upstream answered 429 on the quota lookup
//	unavailable  — connectivity failure, any other upstream error, or an
//	               unexpected response shape
const (
	QuotaAvailable   = "available"
	QuotaNoKey       = "no_key"
	QuotaUnsupported = "unsupported"
	QuotaRejected    = "rejected"
	QuotaRateLimited = "rate_limited"
	QuotaUnavailable = "unavailable"
)

// quotaDeadline bounds the manual quota lookup independently of the
// catalog client's 30s timeout: the settings UI must not pin the request
// behind a hung upstream control-plane call.
const quotaDeadline = 10 * time.Second

// maxQuotaBody caps the quota response read. A body longer than this is
// rejected whole (State=unavailable) rather than parsed: io.LimitReader
// returns EOF at the limit without flagging truncation, so a prefix of an
// oversized document would parse as complete.
const maxQuotaBody = 1 << 20

// Quota is the daily quota for the client's API key. In State=available the
// numbers and ResetAt are always present (zero remaining is a real value,
// not a missing field); in every other state they are nil and omitted from
// the JSON. The numbers are capped at maxSafeJSInt (the shared JS-safe
// precision bound) so a very large upstream budget cannot lose precision in
// a browser JSON decoder.
type Quota struct {
	State         string    `json:"state"`
	Remaining     *int64    `json:"remaining,omitempty"`
	Limit         *int64    `json:"limit,omitempty"`
	ResetAt       string    `json:"reset_at,omitempty"`
	GrantedScopes *[]string `json:"granted_scopes,omitempty"`
}

var grantedScopePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}:[a-z][a-z0-9_-]{0,63}$`)

// GetQuota performs the key's daily-quota lookup (GET /auth/quota). It uses
// the client's own key (the active saved/environment key, exactly like
// every other request) and its own trusted-origin, credential-header,
// user-agent, and timeout machinery — but it deliberately does NOT route
// through do(): the lookup is a control-plane read that must never change
// the passive catalog-request key status, so nothing is recorded in the
// key status tracker, and no other upstream request is made as a fallback.
//
// An absent key returns State=no_key without touching the network.
func (c *Client) GetQuota(ctx context.Context) *Quota {
	if c == nil || c.APIKey == "" {
		return &Quota{State: QuotaNoKey}
	}
	ctx, cancel := context.WithTimeout(ctx, quotaDeadline)
	defer cancel()

	// The base URL is blanked at construction when it fails the
	// trusted-origin policy, so an untrusted target fails here as a
	// refused URL rather than a network call. The route is appended to
	// the PARSED path, never to the raw string: a configured base URL
	// that carries a query or fragment (or a trailing slash) must not
	// receive "/auth/quota" inside the query or fragment.
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return &Quota{State: QuotaUnavailable}
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/auth/quota"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return &Quota{State: QuotaUnavailable}
	}
	req.Header.Set("X-API-Key", c.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)")

	// The quota endpoint is checked only at the configured URL. Do not
	// forward credentials or follow a redirect to a quota-charging route.
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		// Transport failure, refused untrusted target, or the lookup
		// deadline: none of these classify the credential.
		return &Quota{State: QuotaUnavailable}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// Read one byte past the cap: a complete document at the cap
		// parses, anything longer is rejected instead of having its
		// truncated prefix parsed.
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotaBody+1))
		if err != nil {
			return &Quota{State: QuotaUnavailable}
		}
		if len(body) > maxQuotaBody {
			return &Quota{State: QuotaUnavailable}
		}
		return quotaFromPayload(body)
	case http.StatusNotFound:
		// A deployment that predates the quota endpoint.
		return &Quota{State: QuotaUnsupported}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &Quota{State: QuotaRejected}
	case http.StatusTooManyRequests:
		return &Quota{State: QuotaRateLimited}
	default:
		return &Quota{State: QuotaUnavailable}
	}
}

// quotaFromPayload accepts ONLY a scope=api_key document whose required
// rendered fields are all present and valid (zero is a real value). A
// session-scoped document, a missing field, a wrong type, or an
// unparseable resetAt all yield State=unavailable. No raw body text is
// ever kept.
func quotaFromPayload(body []byte) *Quota {
	var doc struct {
		Scope         *string         `json:"scope"`
		Used          *uint64         `json:"used"`
		Limit         *uint64         `json:"limit"`
		Remaining     *uint64         `json:"remaining"`
		ResetAt       *string         `json:"resetAt"`
		GrantedScopes json.RawMessage `json:"grantedScopes"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return &Quota{State: QuotaUnavailable}
	}
	if doc.Scope == nil || *doc.Scope != "api_key" ||
		doc.Used == nil || doc.Limit == nil || doc.Remaining == nil || doc.ResetAt == nil {
		return &Quota{State: QuotaUnavailable}
	}
	if _, err := time.Parse(time.RFC3339, *doc.ResetAt); err != nil {
		return &Quota{State: QuotaUnavailable}
	}
	remaining := safeJSInt(*doc.Remaining)
	limit := safeJSInt(*doc.Limit)
	return &Quota{
		State:         QuotaAvailable,
		Remaining:     &remaining,
		Limit:         &limit,
		ResetAt:       *doc.ResetAt,
		GrantedScopes: parseGrantedScopes(doc.GrantedScopes),
	}
}

// Omitted, null, or malformed metadata leaves permissions unknown without
// discarding the quota. An explicit empty array reports no grants.
func parseGrantedScopes(raw json.RawMessage) *[]string {
	var scopes *[]string
	if len(raw) == 0 || json.Unmarshal(raw, &scopes) != nil || scopes == nil {
		return nil
	}
	for _, scope := range *scopes {
		if !grantedScopePattern.MatchString(scope) {
			return nil
		}
	}
	return scopes
}

// safeJSInt caps a non-negative wire integer at maxSafeJSInt so the value
// stays exact in a browser JSON decoder, consistently with the daily-budget
// reading on the passive status.
func safeJSInt(n uint64) int64 {
	if n > uint64(maxSafeJSInt) {
		return maxSafeJSInt
	}
	return int64(n)
}
