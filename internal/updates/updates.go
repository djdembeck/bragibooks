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

// CacheInterval is the maximum age of a cached observation before the
// automatic check re-fetches. A manual check (CheckNow) bypasses it.
const CacheInterval = 12 * time.Hour

// CheckInterval bounds how long the scheduler waits before checking whether
// the cache needs a refresh. Checking twice per cache interval avoids letting
// a successful observation approach twice its freshness window.
const CheckInterval = CacheInterval / 2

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
	Enabled     bool   `json:"enabled"`
	EnvManaged  bool   `json:"env_managed"`
	CheckStatus string `json:"check_status"`
	// Comparable is true when both the running build and release tags use
	// the supported X.Y.Z version grammar.
	Comparable      bool   `json:"comparable"`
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

	// fetchMu serializes fetches and makes freshness/cooldown checks atomic
	// with respect to another caller beginning a request.
	fetchMu sync.Locker

	client *http.Client
	path   string // cache file path ("" = persistence disabled)

	// enabled gates automatic checks; wake prompts an immediate stale-cache
	// check after the preference changes from off to on.
	enabled bool
	wake    chan struct{}
}

// New constructs a Checker. path is the on-disk cache file; an empty
// path disables persistence (tests).
func New(path string) *Checker {
	return NewWithFetchLocker(path, &sync.Mutex{})
}

// NewWithFetchLocker constructs a Checker with the supplied fetch locker.
// New should be used unless a caller needs to coordinate lock acquisition.
func NewWithFetchLocker(path string, fetchLocker sync.Locker) *Checker {
	c := &Checker{
		client:  &http.Client{Timeout: 30 * time.Second},
		path:    path,
		fetchMu: fetchLocker,
		enabled: true,
		wake:    make(chan struct{}, 1),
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
		st.Comparable = versionsComparable(st.Current, obs.LatestTag)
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

// EnsureFresh performs an automatic check only when enabled and when no
// successful observation exists or the cached one is at least CacheInterval
// old. Freshness is checked after acquiring the fetch lock so queued callers
// do not repeat a request another caller just completed.
func (c *Checker) EnsureFresh() {
	c.check(false, false)
}

// SetEnabled updates the live scheduler preference. Enabling wakes Run so it
// can refresh a stale cache immediately instead of waiting for its next tick.
func (c *Checker) SetEnabled(enabled bool) {
	c.mu.Lock()
	changed := c.enabled != enabled
	c.enabled = enabled
	c.mu.Unlock()
	if changed {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *Checker) isEnabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enabled
}

// Run keeps the observation fresh for the life of a long-running server.
// The preference change channel wakes it immediately when checks are enabled;
// the shorter ticker keeps cached observations from approaching twice the
// freshness interval. The ticker stops when ctx is cancelled.
func (c *Checker) Run(ctx context.Context) {
	ticker := time.NewTicker(CheckInterval)
	defer ticker.Stop()
	if c.isEnabled() {
		c.EnsureFresh()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.wake:
		}
		if c.isEnabled() {
			c.EnsureFresh()
		}
	}
}

// CheckNow forces a fetch, bypassing the interval, but honors the manual
// cooldown. Both checks happen under the fetch lock, so concurrent manual
// calls cannot race past the cooldown.
func (c *Checker) CheckNow(current string) Status {
	c.check(true, true)
	return c.Status(current, c.isEnabled(), false)
}

// check serializes automatic and manual fetches. force bypasses freshness,
// cooldown applies only to manual checks, and all checks respect the live
// enabled preference. All decisions use state read after taking fetchMu.
func (c *Checker) check(force, cooldown bool) {
	c.fetchMu.Lock()
	defer c.fetchMu.Unlock()

	now := time.Now()
	c.mu.Lock()
	if !c.enabled {
		c.mu.Unlock()
		return
	}
	if cooldown && !c.lastTry.IsZero() && now.Sub(c.lastTry) < Cooldown {
		c.mu.Unlock()
		return
	}
	if !force && c.obs != nil {
		checkedAt := parseTime(c.obs.CheckedAt)
		if !checkedAt.IsZero() && !checkedAt.After(now) && now.Sub(checkedAt) < CacheInterval {
			c.mu.Unlock()
			return
		}
	}
	c.lastTry = now
	c.mu.Unlock()

	rel, err := fetchLatest(c.client)
	checkedAt := time.Now().UTC().Format(time.RFC3339)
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
		CheckedAt:   checkedAt,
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
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(c.path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, c.path)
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
	checkedAt := parseTime(obs.CheckedAt)
	if strings.TrimSpace(obs.LatestTag) == "" || checkedAt.IsZero() || checkedAt.After(time.Now()) {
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
// semver. Build metadata and a leading "v" are ignored; a release outside
// the X.Y.Z grammar is not comparable.
func parseVersion(s string) (semver, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}
	if core, build, hasBuild := strings.Cut(s, "+"); hasBuild {
		if !validBuildMetadata(build) {
			return semver{}, false
		}
		s = core
	}
	if strings.ContainsAny(s, "+-") {
		return semver{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var nums [3]int
	for i, p := range parts {
		if p == "" || (len(p) > 1 && p[0] == '0') {
			return semver{}, false
		}
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				return semver{}, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{major: nums[0], minor: nums[1], patch: nums[2]}, true
}

func validBuildMetadata(build string) bool {
	if build == "" {
		return false
	}
	for _, identifier := range strings.Split(build, ".") {
		if identifier == "" {
			return false
		}
		for i := range identifier {
			ch := identifier[i]
			if (ch < '0' || ch > '9') && (ch < 'A' || ch > 'Z') &&
				(ch < 'a' || ch > 'z') && ch != '-' {
				return false
			}
		}
	}
	return true
}

func versionsComparable(current, latest string) bool {
	_, currentOK := parseVersion(current)
	_, latestOK := parseVersion(latest)
	return currentOK && latestOK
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
