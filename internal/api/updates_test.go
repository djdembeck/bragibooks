package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/updates"
)

// jsonReader builds an io.Reader for a request body.
func jsonReader(body string) *strings.Reader {
	return strings.NewReader(body)
}

// newUpdatesTestService builds a Handler with a real Checker pointed at a
// temp cache file, so the endpoints exercise the production path.
func newUpdatesTestService(t *testing.T, db *sql.DB) *Handler {
	t.Helper()
	h := newSettingsTestService(t, db)
	h.svc.Updates = updates.New(filepath.Join(t.TempDir(), "update-check.json"))
	return h
}

func updatesRouter(h *Handler) http.Handler {
	r := http.NewServeMux()
	r.HandleFunc("GET /api/updates", h.GetUpdates)
	r.HandleFunc("POST /api/updates/check", h.CheckUpdatesNow)
	return r
}

func decodeUpdates(t *testing.T, rec *httptest.ResponseRecorder) updates.Status {
	t.Helper()
	var st updates.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode updates status: %v (%s)", err, rec.Body.String())
	}
	return st
}

func TestGetUpdatesPendingWithoutCheck(t *testing.T) {
	h := newUpdatesTestService(t, newSettingsTestDB(t))
	r := updatesRouter(h)

	req := httptest.NewRequest("GET", "/api/updates", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/updates: %d %s", rec.Code, rec.Body.String())
	}
	st := decodeUpdates(t, rec)
	if st.CheckStatus != updates.StatusPending {
		t.Fatalf("check_status = %q, want pending", st.CheckStatus)
	}
	if st.UpdateAvailable || st.Latest != "" {
		t.Errorf("pending check leaked release data: %+v", st)
	}
	if !st.Enabled {
		t.Error("update checks default on")
	}
}

func TestGetUpdatesReportsObservedRelease(t *testing.T) {
	// The fetch seam is package-private in internal/updates; seed the
	// observation through the checker's public CheckNow path by pointing
	// the seam at a fixed release. The seam lives in the updates package,
	// so this test exercises the API layer against a checker whose fetch
	// is already satisfied: construct the checker with a cache file that
	// already holds a successful observation.
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "update-check.json")
	seed := updates.Observation{
		LatestTag:   "1.4.0",
		PublishedAt: "2026-12-01T00:00:00Z",
		URL:         "https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0",
		CheckedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	h := newSettingsTestService(t, newSettingsTestDB(t))
	h.svc.Updates = updates.New(cachePath)

	r := updatesRouter(h)
	req := httptest.NewRequest("GET", "/api/updates", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	st := decodeUpdates(t, rec)
	if st.CheckStatus != updates.StatusOK {
		t.Fatalf("check_status = %q, want ok", st.CheckStatus)
	}
	if st.Latest != "1.4.0" {
		t.Fatalf("status = %+v, want latest 1.4.0", st)
	}
	if st.ReleaseURL == "" {
		t.Error("release url missing")
	}
	// The test binary stamps version.Version = "dev", which is never
	// newer than a release; availability for a real stamp is covered by
	// the updates package tests (TestNewerThan).
	if st.UpdateAvailable {
		t.Errorf("a dev build must not claim an update: %+v", st)
	}
}

func TestCheckUpdatesNowReturnsState(t *testing.T) {
	// Drive the checker through a deterministic fetcher: the handler must
	// never contact live GitHub, and the response must reflect the fetch.
	prev := updates.SetFetcher(func(*http.Client) (updates.Release, error) {
		return updates.Release{
			TagName:     "1.4.0",
			PublishedAt: "2026-12-01T00:00:00Z",
			HTMLURL:     "https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0",
		}, nil
	})
	t.Cleanup(func() { updates.SetFetcher(prev) })

	h := newUpdatesTestService(t, newSettingsTestDB(t))
	r := updatesRouter(h)

	req := httptest.NewRequest("POST", "/api/updates/check", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/updates/check: %d %s", rec.Code, rec.Body.String())
	}
	st := decodeUpdates(t, rec)
	if st.CheckStatus != updates.StatusOK {
		t.Fatalf("check_status = %q, want ok after a successful fetch", st.CheckStatus)
	}
	if st.Latest != "1.4.0" {
		t.Fatalf("latest = %q, want 1.4.0", st.Latest)
	}
}

func TestGetUpdatesNilCheckerReportsPending(t *testing.T) {
	h := newSettingsTestService(t, newSettingsTestDB(t))
	r := updatesRouter(h)

	req := httptest.NewRequest("GET", "/api/updates", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/updates: %d %s", rec.Code, rec.Body.String())
	}
	st := decodeUpdates(t, rec)
	if st.CheckStatus != updates.StatusPending {
		t.Fatalf("check_status = %q, want pending", st.CheckStatus)
	}
}

func TestCheckUpdatesNowNilChecker503(t *testing.T) {
	h := newSettingsTestService(t, newSettingsTestDB(t))
	r := updatesRouter(h)

	req := httptest.NewRequest("POST", "/api/updates/check", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /api/updates/check with nil checker: %d, want 503", rec.Code)
	}
}

func TestUpdateCheckSettingRoundTrip(t *testing.T) {
	h := newUpdatesTestService(t, newSettingsTestDB(t))
	r := buildSettingsRouter(h)

	// The default is on.
	req := httptest.NewRequest("GET", "/api/settings", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if on, ok := body["update_check_enabled"].(bool); !ok || !on {
		t.Fatalf("update_check_enabled = %v, want true by default", body["update_check_enabled"])
	}

	// A save of false persists and is echoed.
	req = httptest.NewRequest("PUT", "/api/settings", jsonReader(`{"update_check_enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
	}
	body = map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if on, ok := body["update_check_enabled"].(bool); !ok || on {
		t.Fatalf("update_check_enabled after save = %v, want false", body["update_check_enabled"])
	}

	// An unrelated save must not reset the stored preference (the
	// INSERT OR REPLACE full-row write carries the column).
	req = httptest.NewRequest("PUT", "/api/settings", jsonReader(`{"region":"us"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT unrelated: %d %s", rec.Code, rec.Body.String())
	}
	body = map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if on, ok := body["update_check_enabled"].(bool); !ok || on {
		t.Fatalf("update_check_enabled after unrelated save = %v, want false preserved", body["update_check_enabled"])
	}

	// The DB row carries the stored value.
	var stored int
	if err := h.svc.DB.QueryRow(`SELECT update_check_enabled FROM settings WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("stored update_check_enabled = %d, want 0", stored)
	}
}

func TestUpdateCheckEnvPinOverridesSave(t *testing.T) {
	t.Setenv("SERVER_UPDATE_CHECK_ENABLED", "false")
	h := newUpdatesTestService(t, newSettingsTestDB(t))
	r := buildSettingsRouter(h)

	// GET reports the pin as managed and the pinned value as off.
	req := httptest.NewRequest("GET", "/api/settings", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if managed, ok := body["update_check_env_managed"].(bool); !ok || !managed {
		t.Fatalf("update_check_env_managed = %v, want true", body["update_check_env_managed"])
	}
	if on, ok := body["update_check_enabled"].(bool); !ok || on {
		t.Fatalf("update_check_enabled under a false pin = %v, want false", body["update_check_enabled"])
	}

	// A save submitting true is dropped: the pin stays authoritative.
	req = httptest.NewRequest("PUT", "/api/settings", jsonReader(`{"update_check_enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT under pin: %d %s", rec.Code, rec.Body.String())
	}
	body = map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if on, ok := body["update_check_enabled"].(bool); !ok || on {
		t.Fatalf("update_check_enabled after pinned save = %v, want false (pin wins)", body["update_check_enabled"])
	}
}

func TestUpdateCheckPinPreservedByDatabaseRollbacks(t *testing.T) {
	t.Setenv("SERVER_UPDATE_CHECK_ENABLED", "true")
	for _, path := range []string{"/api/settings", "/api/settings/api-endpoint/enable"} {
		t.Run(path, func(t *testing.T) {
			h := newUpdatesTestService(t, newSettingsTestDB(t))
			if _, err := h.svc.DB.Exec("INSERT INTO settings (id, update_check_enabled) VALUES (1, 0)"); err != nil {
				t.Fatal(err)
			}
			live := *h.svc.Config.Config()
			live.Server.UpdateCheckEnabled = true
			h.svc.Config.Store(&live)
			// An existing directory cannot be read as the YAML config file,
			// so SaveKeys fails after the forward database write.
			h.svc.Config.SetConfigPath(t.TempDir())

			method, body := http.MethodPut, `{"region":"ca"}`
			if path != "/api/settings" {
				method, body = http.MethodPost, `{}`
			}
			req := httptest.NewRequest(method, path, jsonReader(body))
			rec := httptest.NewRecorder()
			buildSettingsRouter(h).ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("request status = %d, want 500 after config write failure: %s", rec.Code, rec.Body.String())
			}
			var stored int
			if err := h.svc.DB.QueryRow("SELECT update_check_enabled FROM settings WHERE id = 1").Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != 0 {
				t.Fatalf("stored update_check_enabled after rollback = %d, want saved false preference", stored)
			}
		})
	}
}

func TestEnablingUpdateChecksWakesLiveScheduler(t *testing.T) {
	t.Setenv("SERVER_UPDATE_CHECK_ENABLED", "")
	h := newUpdatesTestService(t, newSettingsTestDB(t))
	if _, err := h.svc.DB.Exec("INSERT INTO settings (id, update_check_enabled) VALUES (1, 0)"); err != nil {
		t.Fatal(err)
	}
	live := *h.svc.Config.Config()
	live.Server.UpdateCheckEnabled = false
	h.svc.Config.Store(&live)
	h.svc.Updates.SetEnabled(false)

	fetchStarted := make(chan struct{}, 1)
	var enabledAtFetch bool
	previous := updates.SetFetcher(func(*http.Client) (updates.Release, error) {
		enabledAtFetch = h.svc.Config.Config().Server.UpdateCheckEnabled
		fetchStarted <- struct{}{}
		return updates.Release{TagName: "1.4.0"}, nil
	})
	t.Cleanup(func() { updates.SetFetcher(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.Updates.Run(ctx)
	}()

	req := httptest.NewRequest(http.MethodPut, "/api/settings", jsonReader(`{"update_check_enabled":true}`))
	rec := httptest.NewRecorder()
	buildSettingsRouter(h).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		cancel()
		<-done
		t.Fatalf("enable update checks: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-fetchStarted:
		if !enabledAtFetch {
			cancel()
			<-done
			t.Fatal("scheduler fetched while the saved preference was disabled")
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("enabling update checks did not wake the scheduler")
	}
	cancel()
	<-done
}
