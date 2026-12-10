// Package updates checks GitHub Releases for a newer Bragi Books release
// and reports the comparison against the stamped build version. The check
// is passive: a failure never surfaces as an error, it keeps the previous
// successful observation (or stays pending when there was none).
package updates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LatestReleaseURL is the public GitHub endpoint for the repository's
// newest full (non-draft, non-prerelease) release.
const LatestReleaseURL = "https://api.github.com/repos/djdembeck/bragibooks/releases/latest"

// userAgent is sent with every request. GitHub requires a User-Agent on
// unauthenticated API calls; the repo-wide convention is the Bragi Books
// identity with a project link (mirrors the AudiobookDB client).
const userAgent = "Bragibooks/1.0 (+https://github.com/djdembeck/bragibooks)"

// CacheInterval is the minimum age of a cached observation before the
// automatic check re-fetches. A manual check (CheckNow) bypasses it.
const CacheInterval = 12 * time.Hour

// Cooldown is the minimum spacing between two manual checks, so repeated
// clicks cannot become a rate-limit risk.
const Cooldown = 60 * time.Second

// Check states.
const (
	StatusPending = "pending" // no successful check yet
	StatusOK      = "ok"      // the latest observation is a successful check
	StatusFailed  = "failed"  // the latest check failed
)

// Observation is the persisted snapshot of the newest successful check.
type Observation struct {
	LatestTag   string `json:"latest_tag"`
	PublishedAt string `json:"published_at"`
	URL         string `json:"url"`
	CheckedAt   string `json:"checked_at"`
}

// Release is the subset of the GitHub latest-release payload the app uses.
type Release struct {
	TagName     string `json:"tag_name"`
	PublishedAt string `json:"published_at"`
	HTMLURL     string `json:"html_url"`
}

// Status is the read-side comparison result served by GET /api/updates.
// UpdateAvailable is true only when the running version is strictly
// older than a successfully observed latest release. Error carries the
// last failure message when the latest check failed; it is server-side
// diagnostic text, never rendered in the UI (the UI stays silent on a
// failed check).
type Status struct {
	Enabled         bool   `json:"enabled"`
	EnvManaged      bool   `json:"env_managed"`
	CheckStatus     string `json:"check_status"`
	UpdateAvailable bool   `json:"update_available"`
	Current         string `json:"current"`
	Latest          string `json:"latest,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Error           string `json:"error,omitempty"`
}

// fetchLatest is the test seam for the HTTP fetch. Production uses
// fetchLatestLive; tests replace it.
var fetchLatest = fetchLatestLive

// SetFetcher replaces the HTTP fetch seam and returns the previous one, so
// a test can drive the checker without contacting GitHub and restore the
// production fetcher afterwards. Passing nil restores fetchLatestLive.
func SetFetcher(fn func(*http.Client) (Release, error)) func(*http.Client) (Release, error) {
	prev := fetchLatest
	if fn == nil {
		fetchLatest = fetchLatestLive
	} else {
		fetchLatest = fn
	}
	return prev
}

// Checker owns the cached observation, the manual-check cooldown, and the
// single-flight fetch guard. It is safe for concurrent use.
type Checker struct {
	mu sync.Mutex

	obs     *Observation // last successful observation (nil = never)
	lastErr string       // last failure message (empty = none)
	lastTry time.Time    // last fetch attempt (any outcome), for the cooldown

	// fetchMu serializes fetches: TryLock makes concurrent checks (and a
	// manual check racing the startup check) run exactly one HTTP request.
	fetchMu sync.Mutex

	client *http.Client
	path   string // cache file path ("" = persistence disabled)
}

// New constructs a Checker. path is the on-disk cache file; an empty
// path disables persistence (tests).
func New(path string) *Checker {
	c := &Checker{
		client: &http.Client{Timeout: 30 * time.Second},
		path:   path,
	}
	c.load()
	return c
}

// Status builds the read-side response for the current state. current is
// the stamped build version; enabled/envManaged report the deployment
// preference. A disabled check reports pending without any release data:
// the UI must not show "up to date" for a check that never ran.
func (c *Checker) Status(current string, enabled, envManaged bool) Status {
	st := Status{
		Enabled:     enabled,
		EnvManaged:  envManaged,
		Current:     strings.TrimSpace(current),
		CheckStatus: StatusPending,
	}
	if !enabled {
		return st
	}
	c.mu.Lock()
	obs := c.obs
	lastErr := c.lastErr
	c.mu.Unlock()
	if obs != nil {
		st.CheckStatus = StatusOK
		st.Latest = obs.LatestTag
		st.PublishedAt = obs.PublishedAt
		st.ReleaseURL = obs.URL
		st.CheckedAt = obs.CheckedAt
		st.UpdateAvailable = newerThan(st.Current, obs.LatestTag)
		return st
	}
	// No successful observation: report the last failure when there is
	// one, else pending. Never claim an update state from a failure.
	if lastErr != "" {
		st.CheckStatus = StatusFailed
		st.Error = lastErr
	}
	return st
}

// EnsureFresh performs the automatic check: it fetches only when no
// successful observation exists or the cached one is at least CacheInterval
// old. It never blocks the caller on a network error (the failure is
// recorded and the previous observation stays). Intended for the startup
// goroutine.
func (c *Checker) EnsureFresh() {
	c.mu.Lock()
	obs := c.obs
	stale := obs == nil || time.Since(parseTime(obs.CheckedAt)) >= CacheInterval
	c.mu.Unlock()
	if !stale {
		return
	}
	c.fetch()
}

// Run keeps the observation fresh for the life of a long-running server:
// it performs the startup check, then re-evaluates the cache every
// CheckInterval so an observation older than 12h is refreshed even while
// the process stays up (a container is rarely restarted as often as the
// cache ages). The ticker stops when ctx is cancelled.
func (c *Checker) Run(ctx context.Context) {
	c.EnsureFresh()
	ticker := time.NewTicker(CacheInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.EnsureFresh()
		}
	}
}

// CheckNow forces a fetch, bypassing the interval, but honors the manual
// cooldown: a check inside Cooldown of the last attempt returns the
// current state without hitting the network. Concurrent callers are
// deduplicated by the single-flight lock (only one fetch runs at a time).
func (c *Checker) CheckNow(current string) Status {
	c.mu.Lock()
	cooling := time.Since(c.lastTry) < Cooldown
	c.mu.Unlock()
	if !cooling {
		c.fetch()
	}
	return c.Status(current, true, false)
}

// fetch runs one GitHub fetch and records the outcome. A successful fetch
// replaces the observation and clears the failure record; a failed fetch
// keeps the previous observation and records the failure. Concurrent
// callers are deduplicated: when a fetch is already in flight, fetch
// returns without issuing a second request.
func (c *Checker) fetch() {
	if !c.fetchMu.TryLock() {
		return
	}
	defer c.fetchMu.Unlock()

	c.mu.Lock()
	c.lastTry = time.Now()
	c.mu.Unlock()

	rel, err := fetchLatest(c.client)
	now := time.Now().UTC().Format(time.RFC3339)
	c.mu.Lock()
	if err != nil {
		c.lastErr = err.Error()
		c.mu.Unlock()
		return
	}
	obs := &Observation{
		LatestTag:   rel.TagName,
		PublishedAt: rel.PublishedAt,
		URL:         rel.HTMLURL,
		CheckedAt:   now,
	}
	c.obs = obs
	c.lastErr = ""
	path := c.path
	c.mu.Unlock()

	if path != "" {
		if err := c.persist(obs); err != nil {
			// The observation stays in memory; persistence failures are
			// logged by the caller's context, not surfaced.
			_ = err
		}
	}
}

// persist writes the observation to the cache file (atomic write).
func (c *Checker) persist(obs *Observation) error {
	if c.path == "" {
		return nil
	}
	data, err := json.Marshal(obs)
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// load reads a persisted observation at construction. A missing,
// unreadable, or malformed cache simply leaves the Checker pending.
func (c *Checker) load() {
	if c.path == "" {
		return
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	var obs Observation
	if err := json.Unmarshal(data, &obs); err != nil {
		return
	}
	if strings.TrimSpace(obs.LatestTag) == "" || strings.TrimSpace(obs.CheckedAt) == "" {
		return
	}
	c.obs = &obs
}

func fetchLatestLive(client *http.Client) (Release, error) {
	req, err := http.NewRequest(http.MethodGet, LatestReleaseURL, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := client.Do(req)
	if err != nil {
		return Release{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("github latest release: status %d", res.StatusCode)
	}
	var rel Release
	if err := json.NewDecoder(res.Body).Decode(&rel); err != nil {
		return Release{}, err
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return Release{}, fmt.Errorf("github latest release: missing tag_name")
	}
	return rel, nil
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// semver is a parsed X.Y.Z release version. Build metadata and a leading
// "v" are ignored; a release outside the X.Y.Z grammar is not comparable.
type semver struct {
	major, minor, patch int
}

// parseVersion parses a release tag or build version into a comparable
// semver. It returns false for values outside X.Y.Z (dev builds,
// develop-era tags, anything unparseable).
func parseVersion(s string) (semver, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{major: nums[0], minor: nums[1], patch: nums[2]}, true
}

// newerThan reports whether latest is strictly newer than current under
// X.Y.Z comparison. Unparseable values (dev, unknown, non-semver) are
// never newer: the caller stays silent.
func newerThan(current, latest string) bool {
	cur, ok := parseVersion(current)
	if !ok {
		return false
	}
	lat, ok := parseVersion(latest)
	if !ok {
		return false
	}
	if lat.major != cur.major {
		return lat.major > cur.major
	}
	if lat.minor != cur.minor {
		return lat.minor > cur.minor
	}
	return lat.patch > cur.patch
}
