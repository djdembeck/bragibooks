package updates

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// queuedFetchLocker exposes when a caller is actually waiting to acquire the
// fetch lock. Cond.Wait releases mu atomically, so observing waiters while
// holding mu proves the queued Lock call has yielded behind the owner.
type queuedFetchLocker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	locked  bool
	waiters int
	queued  chan struct{}
}

func newQueuedFetchLocker() *queuedFetchLocker {
	l := &queuedFetchLocker{queued: make(chan struct{})}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *queuedFetchLocker) Lock() {
	l.mu.Lock()
	if l.locked {
		l.waiters++
		if l.waiters == 1 {
			close(l.queued)
		}
		for l.locked {
			l.cond.Wait()
		}
		l.waiters--
	}
	l.locked = true
	l.mu.Unlock()
}

func (l *queuedFetchLocker) Unlock() {
	l.mu.Lock()
	l.locked = false
	l.cond.Broadcast()
	l.mu.Unlock()
}

func (l *queuedFetchLocker) waitForWaiter(t *testing.T) {
	t.Helper()
	select {
	case <-l.queued:
	case <-time.After(5 * time.Second):
		t.Fatal("no caller queued for the fetch lock")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiters == 0 {
		t.Fatal("fetch-lock queue signal had no waiting caller")
	}
}

// withFetch swaps the package fetch seam for the duration of a test.
func withFetch(t *testing.T, fn func(*http.Client) (Release, error)) {
	t.Helper()
	old := fetchLatest
	fetchLatest = fn
	t.Cleanup(func() { fetchLatest = old })
}

func okRelease(tag string) func(*http.Client) (Release, error) {
	return func(*http.Client) (Release, error) {
		return Release{TagName: tag, PublishedAt: "2026-12-01T00:00:00Z", HTMLURL: "https://github.com/djdembeck/bragibooks/releases/tag/" + tag}, nil
	}
}

func errFetch(err error) func(*http.Client) (Release, error) {
	return func(*http.Client) (Release, error) {
		return Release{}, err
	}
}

func TestNewerThan(t *testing.T) {
	cases := []struct {
		current, latest string
		want            bool
	}{
		{"1.3.2", "1.4.0", true},
		{"1.3.2", "1.3.2", false},
		{"1.3.2", "1.3.1", false},
		{"1.3.9", "1.3.10", true},
		{"1.9.0", "1.10.0", true},
		{"2.0.0", "1.9.9", false},
		// Unparseable current (dev builds, develop-era tags): never newer.
		{"dev", "1.4.0", false},
		{"dev-abc1234", "1.4.0", false},
		{"", "1.4.0", false},
		// Unparseable latest: never newer.
		{"1.3.2", "develop", false},
		{"1.3.2", "", false},
		{"1.3.2", "1.4", false},
		// Build metadata does not affect release ordering.
		{"v1.3.2+build.1", "v1.4.0+sha.abc", true},
		{"1.4.0+build.1", "1.4.0+build.2", false},
		// Core numbers must contain digits only; leading signs and
		// non-canonical leading zeroes are not semantic versions.
		{"1.+3.2", "1.4.0", false},
		{"1.03.2", "1.4.0", false},
		{"1.3.2", "1.4.0+", false},
	}
	for _, tc := range cases {
		if got := newerThan(tc.current, tc.latest); got != tc.want {
			t.Errorf("newerThan(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
		}
	}
}

func TestStatusPendingWithoutCheck(t *testing.T) {
	c := New("")
	st := c.Status("1.3.2", true, false)
	if st.CheckStatus != StatusPending {
		t.Fatalf("check_status = %q, want pending", st.CheckStatus)
	}
	if st.UpdateAvailable {
		t.Error("a never-checked build must not claim an update")
	}
	if st.Latest != "" {
		t.Errorf("latest = %q, want empty", st.Latest)
	}
}

func TestStatusDisabledReportsNoData(t *testing.T) {
	withFetch(t, okRelease("1.4.0"))
	c := New("")
	c.EnsureFresh()
	// The observation exists, but a disabled check reports nothing.
	st := c.Status("1.3.2", false, false)
	if st.CheckStatus != StatusPending {
		t.Fatalf("check_status = %q, want pending when disabled", st.CheckStatus)
	}
	if st.UpdateAvailable || st.Latest != "" {
		t.Errorf("disabled check leaked release data: %+v", st)
	}
}

func TestStatusComparability(t *testing.T) {
	c := New("")
	c.mu.Lock()
	c.obs = &Observation{LatestTag: "1.4.0+build.5", CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	c.mu.Unlock()

	comparable := c.Status("1.3.2+build.2", true, false)
	if !comparable.Comparable || !comparable.UpdateAvailable {
		t.Fatalf("comparable status = %+v, want comparable update available", comparable)
	}
	unknown := c.Status("dev", true, false)
	if unknown.Comparable || unknown.UpdateAvailable {
		t.Fatalf("uncomparable status = %+v, want no comparison", unknown)
	}
}

func TestEnsureFreshFetchesAndCaches(t *testing.T) {
	calls := 0
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		return Release{TagName: "1.4.0", PublishedAt: "2026-12-01T00:00:00Z", HTMLURL: "https://example.com/r"}, nil
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "update-check.json")
	c := New(path)
	c.EnsureFresh()
	if calls != 1 {
		t.Fatalf("fetch calls = %d, want 1", calls)
	}
	st := c.Status("1.3.2", true, false)
	if st.CheckStatus != StatusOK || !st.UpdateAvailable || st.Latest != "1.4.0" {
		t.Fatalf("status = %+v, want ok/available/1.4.0", st)
	}
	// A fresh observation is not re-fetched.
	c.EnsureFresh()
	if calls != 1 {
		t.Fatalf("fetch calls after fresh cache = %d, want 1", calls)
	}
	// The observation survives a restart (cache file round trip).
	c2 := New(path)
	st2 := c2.Status("1.3.2", true, false)
	if st2.CheckStatus != StatusOK || !st2.UpdateAvailable || st2.Latest != "1.4.0" {
		t.Fatalf("reloaded status = %+v, want ok/available/1.4.0", st2)
	}
}

func TestEnsureFreshSkipsWhenCacheIsRecent(t *testing.T) {
	calls := 0
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		return Release{TagName: "1.4.0"}, nil
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "update-check.json")
	// A cache file written a minute ago: recent, so no fetch runs.
	if err := os.WriteFile(path, []byte(`{"latest_tag":"1.4.0","published_at":"2026-12-01T00:00:00Z","url":"https://example.com/r","checked_at":"`+time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(path)
	c.EnsureFresh()
	if calls != 0 {
		t.Fatalf("fetch calls = %d, want 0 for a recent cache", calls)
	}
}

func TestFailedCheckKeepsPreviousObservation(t *testing.T) {
	calls := 0
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		if calls == 1 {
			return Release{TagName: "1.4.0", PublishedAt: "2026-12-01T00:00:00Z", HTMLURL: "https://example.com/r"}, nil
		}
		return Release{}, http.ErrHandlerTimeout
	})
	c := New("")
	c.EnsureFresh()
	st := c.Status("1.3.2", true, false)
	if st.CheckStatus != StatusOK || st.Latest != "1.4.0" {
		t.Fatalf("first check: %+v", st)
	}
	// Force staleness so the second check actually fetches.
	c.mu.Lock()
	c.obs.CheckedAt = time.Now().Add(-2 * CacheInterval).Format(time.RFC3339)
	c.mu.Unlock()
	c.EnsureFresh()
	st = c.Status("1.3.2", true, false)
	// The previous successful observation stands; the failure is recorded.
	if st.CheckStatus != StatusOK || st.Latest != "1.4.0" {
		t.Fatalf("after failure: %+v, want the cached ok observation", st)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}
}

func TestFailedFirstCheckReportsFailedSilent(t *testing.T) {
	withFetch(t, errFetch(http.ErrHandlerTimeout))
	c := New("")
	c.EnsureFresh()
	st := c.Status("1.3.2", true, false)
	if st.CheckStatus != StatusFailed {
		t.Fatalf("check_status = %q, want failed", st.CheckStatus)
	}
	if st.UpdateAvailable || st.Latest != "" {
		t.Errorf("a failed check must not claim an update: %+v", st)
	}
	if st.Error == "" {
		t.Error("failed check should carry the server-side error text")
	}
}

func TestCheckNowBypassesIntervalAndHonorsCooldown(t *testing.T) {
	calls := 0
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		return Release{TagName: "1.4.0"}, nil
	})
	c := New("")
	// A recent cache: EnsureFresh would skip, CheckNow must not.
	if err := os.WriteFile(filepath.Join(t.TempDir(), "x"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.obs = &Observation{LatestTag: "1.3.0", CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	st := c.CheckNow("1.3.2")
	if calls != 1 {
		t.Fatalf("CheckNow calls = %d, want 1", calls)
	}
	if st.Latest != "1.4.0" || !st.UpdateAvailable {
		t.Fatalf("CheckNow status = %+v, want 1.4.0 available", st)
	}
	// A second immediate CheckNow is cooldowned: no second fetch.
	st = c.CheckNow("1.3.2")
	if calls != 1 {
		t.Fatalf("cooldown bypassed: calls = %d, want 1", calls)
	}
	if st.Latest != "1.4.0" {
		t.Fatalf("cooldowned CheckNow status = %+v", st)
	}
}

func TestCheckNowQueuedBeforeDisableDoesNotFetch(t *testing.T) {
	calls := 0
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		return Release{TagName: "1.4.0"}, nil
	})
	lock := newQueuedFetchLocker()
	c := NewWithFetchLocker("", lock)
	lock.Lock()
	locked := true
	t.Cleanup(func() {
		if locked {
			lock.Unlock()
		}
	})
	result := make(chan Status, 1)
	go func() {
		result <- c.CheckNow("1.3.2")
	}()
	lock.waitForWaiter(t)

	// The manual call is confirmed waiting on the fetch lock before the live
	// preference turns off. It must re-check that preference after acquiring.
	c.SetEnabled(false)
	lock.Unlock()
	locked = false
	st := <-result
	if calls != 0 {
		t.Fatalf("manual check made %d requests after disable, want 0", calls)
	}
	if st.Enabled || st.CheckStatus != StatusPending || st.Latest != "" {
		t.Fatalf("disabled manual check status = %+v, want disabled/pending without release data", st)
	}
}

func TestAutomaticRefreshCadenceAvoidsNearDayOldCache(t *testing.T) {
	if CheckInterval <= 0 || CacheInterval+CheckInterval >= 24*time.Hour {
		t.Fatalf("cache interval plus scheduler cadence = %s, want less than 24h", CacheInterval+CheckInterval)
	}
}

func TestConcurrentEnsureFreshRechecksCacheAfterLock(t *testing.T) {
	var calls int
	started := make(chan struct{})
	release := make(chan struct{})
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		close(started)
		<-release
		return Release{TagName: "1.4.0"}, nil
	})
	c := New("")
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.EnsureFresh()
		}()
	}
	<-started
	close(release)
	wg.Wait()
	if calls != 1 {
		t.Fatalf("concurrent automatic checks issued %d requests, want 1", calls)
	}
}

func TestConcurrentChecksIssueOneRequest(t *testing.T) {
	var calls int
	releaseCh := make(chan struct{})
	startedCh := make(chan struct{})
	withFetch(t, func(*http.Client) (Release, error) {
		calls++
		close(startedCh)
		<-releaseCh
		return Release{TagName: "1.4.0"}, nil
	})
	c := New("")
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.CheckNow("1.3.2")
		}()
	}
	<-startedCh
	close(releaseCh)
	wg.Wait()
	if calls != 1 {
		t.Fatalf("concurrent checks issued %d requests, want 1", calls)
	}
}

func TestLoadRejectsMalformedCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "update-check.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(path)
	if c.obs != nil {
		t.Fatalf("malformed cache loaded: %+v", c.obs)
	}
	// A cache with an empty tag is also rejected.
	if err := os.WriteFile(path, []byte(`{"latest_tag":"","checked_at":"2026-12-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := New(path)
	if c2.obs != nil {
		t.Fatalf("empty-tag cache loaded: %+v", c2.obs)
	}
}

func TestLoadRejectsInvalidAndFutureCacheTimestamps(t *testing.T) {
	cases := []struct {
		name      string
		checkedAt string
	}{
		{name: "malformed", checkedAt: "not-a-time"},
		{name: "future", checkedAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "update-check.json")
			data, err := json.Marshal(Observation{LatestTag: "1.4.0", CheckedAt: tc.checkedAt})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if c := New(path); c.obs != nil {
				t.Fatalf("invalid cache timestamp loaded: %+v", c.obs)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchLatestLiveParses(t *testing.T) {
	const payload = `{"tag_name":"v1.4.0","published_at":"2026-12-01T00:00:00Z","html_url":"https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0"}`
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != LatestReleaseURL {
			t.Errorf("request = %s %s, want GET %s", req.Method, req.URL, LatestReleaseURL)
		}
		if req.Header.Get("User-Agent") != userAgent {
			t.Errorf("User-Agent = %q, want %q", req.Header.Get("User-Agent"), userAgent)
		}
		if req.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("Accept = %q, want GitHub JSON", req.Header.Get("Accept"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(payload)),
			Request:    req,
		}, nil
	})}

	rel, err := fetchLatestLive(client)
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v1.4.0" || rel.PublishedAt != "2026-12-01T00:00:00Z" || rel.HTMLURL == "" {
		t.Fatalf("release = %+v", rel)
	}
}
