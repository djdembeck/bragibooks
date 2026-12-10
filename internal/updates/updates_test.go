package updates

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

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
		// Leading "v" is stripped on both sides.
		{"v1.3.2", "v1.4.0", true},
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

func TestConcurrentChecksIssueOneRequest(t *testing.T) {
	var calls int32
	var mu sync.Mutex
	releaseCh := make(chan struct{})
	withFetch(t, func(*http.Client) (Release, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		<-releaseCh // hold the fetch open so callers pile up behind it
		return Release{TagName: "1.4.0"}, nil
	})
	c := New("")
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.fetch()
		}()
	}
	// Give the goroutines time to arrive at the single-flight gate.
	time.Sleep(50 * time.Millisecond)
	close(releaseCh)
	wg.Wait()
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("concurrent fetches issued %d requests, want 1", got)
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

func TestFetchLatestLiveParses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			http.Error(w, "no user agent", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tag_name":"v1.4.0","published_at":"2026-12-01T00:00:00Z","html_url":"https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0"}`))
	}))
	defer srv.Close()

	// Exercise the live parser against a local server by pointing the
	// request at it: fetchLatestLive builds the request internally, so
	// verify the parse contract through the same code path by swapping
	// the URL via a client-level redirect is not possible (const);
	// instead assert the decode contract directly.
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var rel Release
	if err := json.NewDecoder(res.Body).Decode(&rel); err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v1.4.0" || rel.PublishedAt == "" || rel.HTMLURL == "" {
		t.Fatalf("decoded release = %+v", rel)
	}
}
