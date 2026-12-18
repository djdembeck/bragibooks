// Package audnexus is a thin client for the audnexus registry, used by the
// ASIN region normalization service. It probes the two registry endpoints
// the service needs (book lookup and title/author search) against an
// operator-supplied base URL.
package audnexus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public audnexus registry endpoint the service
// defaults to. It is a public, shareable endpoint; operators may point the
// base URL at any other registry.
const DefaultBaseURL = "https://api.audnex.us"

// requestTimeout bounds a single registry request so a stalled registry
// cannot strand the worker.
const requestTimeout = 15 * time.Second

// maxResponseBytes bounds the response read so a misbehaving (or hostile)
// registry cannot stream an unbounded body into memory.
const maxResponseBytes = 1 << 20 // 1 MiB

// Regions is the ordered list of registry regions the scan probes. The US
// region is probed first.
var Regions = []string{"us", "uk", "ca", "de", "fr", "it", "es", "au", "in", "jp"}

// ErrRegionUnavailable reports a 404 whose body carries
// error.code == "REGION_UNAVAILABLE": the requested region does not serve
// this ASIN.
var ErrRegionUnavailable = errors.New("audnexus: region unavailable")

// ErrProductDelisted reports a 404 whose body carries
// error.code == "PRODUCT_DELISTED": the product is delisted (audnexus emits
// this separately from REGION_UNAVAILABLE).
var ErrProductDelisted = errors.New("audnexus: product delisted")

// Author is one author credit. The registry returns author OBJECTS
// ({"asin": ..., "name": ...}), not bare strings.
type Author struct {
	ASIN string `json:"asin"`
	Name string `json:"name"`
}

// Book is one registry book record returned by GetBook.
type Book struct {
	ASIN     string   `json:"asin"`
	Title    string   `json:"title"`
	Authors  []Author `json:"authors"`
	Region   string   `json:"region"`
	Delisted bool     `json:"delisted"`
}

// SearchResult is one row returned by Search.
type SearchResult struct {
	ASIN    string   `json:"asin"`
	Title   string   `json:"title"`
	Authors []Author `json:"authors"`
	Region  string   `json:"region"`
}

// errorBody is the JSON error shape audnexus returns on failure.
type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Client is a thin audnexus registry client.
type Client struct {
	baseURL    string
	httpClient *http.Client
	// requestTimeout bounds a single request. Nil means the default
	// (requestTimeout); tests set a short value to exercise the deadline
	// path in milliseconds. Set only before the client is shared.
	requestTimeout time.Duration
}

// NewClient builds a client for the given base URL. The httpClient disables
// redirects: the registry API answers with direct JSON, so a redirect is
// either an attacker-controlled repoint or a misconfiguration, never a
// valid response.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("audnexus: redirect refused")
			},
		},
	}
}

// WithRequestTimeout shortens the per-request deadline used by every request
// the client makes. It is unexported wiring for tests that must exercise the
// timeout path in milliseconds; production keeps the default. The client must
// not be shared across goroutines while this is called.
func (c *Client) WithRequestTimeout(d time.Duration) *Client {
	c.requestTimeout = d
	return c
}

// GetBook fetches the book record for asin in the given region. It returns
// *Book on a 200, ErrRegionUnavailable on a REGION_UNAVAILABLE 404,
// ErrProductDelisted on a PRODUCT_DELISTED 404, and an error for any other
// failure. The request is bounded by a finite per-request deadline derived
// from ctx.
func (c *Client) GetBook(ctx context.Context, asin, region string) (*Book, error) {
	u := fmt.Sprintf("%s/books/%s?region=%s", c.baseURL, url.PathEscape(asin), url.QueryEscape(region))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)")

	body, status, retryAfter, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		var book Book
		if err := json.Unmarshal(body, &book); err != nil {
			return nil, fmt.Errorf("audnexus: decode book: %w", err)
		}
		return &book, nil
	}
	if status == http.StatusNotFound {
		var eb errorBody
		if json.Unmarshal(body, &eb) == nil {
			switch eb.Error.Code {
			case "REGION_UNAVAILABLE":
				return nil, ErrRegionUnavailable
			case "PRODUCT_DELISTED":
				return nil, ErrProductDelisted
			}
		}
		return nil, fmt.Errorf("audnexus: unexpected 404 for %s in %s", asin, region)
	}
	return nil, rateLimitError(status, retryAfter)
}

// RateLimitError is a 429 rate-limit response. RetryAfter carries the
// registry's requested cooldown (zero when the header was absent or not a
// valid duration), so the caller can honor it instead of a fixed wait.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("audnexus: rate limited (429), retry-after %s", e.RetryAfter)
}

// IsRateLimit reports whether err is a *RateLimitError.
func IsRateLimit(err error) bool {
	_, ok := err.(*RateLimitError)
	return ok
}

// rateLimitError builds the error for a non-200/non-404 response. A 429 is a
// retryable rate limit carrying the registry's Retry-After; every other
// status is a generic failure.
func rateLimitError(status int, retryAfter time.Duration) error {
	if status == http.StatusTooManyRequests {
		return &RateLimitError{RetryAfter: retryAfter}
	}
	return fmt.Errorf("audnexus: unexpected status %d", status)
}

// Search runs a title/author search in the given region. It returns a bare
// array of search results. The request is bounded by a finite per-request
// deadline derived from ctx.
func (c *Client) Search(ctx context.Context, query, region string) ([]SearchResult, error) {
	u := fmt.Sprintf("%s/books/search?q=%s&region=%s", c.baseURL, url.QueryEscape(query), url.QueryEscape(region))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)")

	body, status, retryAfter, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, rateLimitError(status, retryAfter)
	}
	var results []SearchResult
	if err := json.Unmarshal(body, &results); err != nil {
		return nil, fmt.Errorf("audnexus: decode search: %w", err)
	}
	return results, nil
}

// do executes the request under a bounded, cancelable deadline and returns
// the (bounded) response body, status code, and the Retry-After header value
// (empty when absent or not a valid duration). The Retry-After lets the
// caller honor a registry-requested cooldown on a 429 instead of a fixed
// wait.
func (c *Client) do(req *http.Request) ([]byte, int, time.Duration, error) {
	timeout := c.requestTimeout
	if timeout <= 0 {
		timeout = requestTimeout
	}
	ctx := req.Context()
	// Always install the per-request bound. context.WithTimeout keeps the
	// MINIMUM of the new deadline and any parent deadline, so a parent with
	// a longer deadline no longer lets a stalled request run for the whole
	// parent budget, and a parent with a shorter deadline still wins.
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req = req.WithContext(reqCtx)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, 0, fmt.Errorf("audnexus: read response: %w", err)
	}
	return body, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

// parseRetryAfter converts a Retry-After header (seconds, per RFC 7231) to a
// duration. An absent, non-numeric, or negative value yields zero (no
// registry-requested cooldown).
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}
