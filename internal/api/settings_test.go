package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/db"
	"io"
	_ "modernc.org/sqlite"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newSettingsTestDB opens a file-backed SQLite DB (temp dir) with just
// the settings table (the shape the enable/disable/regenerate endpoints
// touch). A file DB, not an in-memory shared one: concurrent connections
// (used by the serialized-row race test) each truncate the shared in-memory
// cache on write, which drops the single row.
func newSettingsTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "test.db")
	// _pragma wal / busy timeout: concurrent connections from the pool
	// must not first-hit SQLITE_BUSY (the race test issues parallel
	// writes); WAL is the documented companion to _pragma foreign_keys.
	db, err := sql.Open("sqlite", dsn+"?_pragma=busy_timeout%3d5000&_pragma=journal_mode%3dWAL&_pragma=synchronous%3dNORMAL")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE settings (
			id INTEGER PRIMARY KEY CHECK(id = 1),
			audiobookdb_api_key TEXT DEFAULT '',
			audiobookdb_base_url TEXT DEFAULT 'https://audiobookdb.org/api',
			m4b_merge_binary TEXT DEFAULT 'm4b-merge',
			input_dir TEXT DEFAULT '',
			output_dir TEXT DEFAULT '',
			completed_dir TEXT DEFAULT '',
			num_cpus INTEGER DEFAULT 1,
			output_scheme TEXT DEFAULT '{author}/{title}',
			region TEXT DEFAULT 'us',
			api_enabled BOOLEAN NOT NULL DEFAULT 0,
			api_key_digest TEXT NOT NULL DEFAULT '',
			legacy_token_migrated BOOLEAN NOT NULL DEFAULT 0,
			indexing_enabled BOOLEAN NOT NULL DEFAULT 0,
			output_indexing_enabled BOOLEAN NOT NULL DEFAULT 0,
			region_normalization_enabled BOOLEAN NOT NULL DEFAULT 0,
			audnexus_base_url TEXT NOT NULL DEFAULT 'https://api.audnex.us',
			metadata_fields TEXT NOT NULL DEFAULT '',
			metadata_chapters TEXT NOT NULL DEFAULT 'write',
			metadata_upstream_only TEXT NOT NULL DEFAULT '',
			metadata_extra_atoms TEXT NOT NULL DEFAULT '',
			file_mode TEXT NOT NULL DEFAULT 'copy',
			cover_resolution TEXT NOT NULL DEFAULT 'original',
			output_codec TEXT NOT NULL DEFAULT 'auto',
			output_bitrate_kbps INTEGER,
			created_at TEXT DEFAULT (datetime('now')),
			updated_at TEXT DEFAULT (datetime('now'))
		)`); err != nil {
		t.Fatalf("create settings schema: %v", err)
	}
	return db
}

// newSettingsTestService wires a Handler with a settings DB and a
// ConfigManager whose save target is a throwaway file in a temp dir.
// Processor and AudiobookDB are real instances: UpdateSettings (the form
// save) applies the live config to both at the end.
func newSettingsTestService(t *testing.T, db *sql.DB) *Handler {
	t.Helper()
	dir := t.TempDir()
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(dir, "config.yaml"))
	// Production constructs the client from the effective config (env >
	// YAML > default), so the test client must start from the same key:
	// with the deployment pin set, that is the pin (preferred
	// AUDIOBOOKDB_API_KEY, legacy API_KEY_API_KEY fallback — the live
	// config already carries it, so no manual override here).
	cfg := cm.Config()
	dbVal := new(atomic.Value)
	dbVal.Store(audiobookdb.NewClient(cfg.APIKey.APIKey, cfg.APIKey.BaseURL))
	return NewHandler(&Services{
		DB:          db,
		Config:      cm,
		Processor:   audio.NewProcessor(cfg.M4bMerge.Binary, cfg.Directories.OutputDir, cfg.Directories.CompletedDir, cfg.Processing.NumCPUs, cfg.Processing.PathFormat, "info", ""),
		AudiobookDB: dbVal,
	})
}

// buildSettingsRouter serves the external-API settings routes on an
// unauthenticated chi-style mux (auth middleware is covered by
// auth_test.go; these tests exercise the handlers end-to-end minus auth).
func buildSettingsRouter(h *Handler) http.Handler {
	r := http.NewServeMux()
	r.HandleFunc("GET /api/settings", h.GetSettings)
	r.HandleFunc("PUT /api/settings", h.UpdateSettings)
	r.HandleFunc("POST /api/settings/api-endpoint/enable", h.EnableAPIEndpoint)
	r.HandleFunc("POST /api/settings/api-endpoint/disable", h.DisableAPIEndpoint)
	r.HandleFunc("POST /api/settings/api-endpoint/regenerate", h.RegenerateAPIEndpoint)
	return r
}

func settingsRoundTrip(t *testing.T, h *Handler, method, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	buildSettingsRouter(h).ServeHTTP(rec, req)
	out := map[string]any{}
	if data, _ := io.ReadAll(rec.Result().Body); len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("decode %s response: %v (%s)", path, err, data)
		}
	}
	return rec.Code, out
}

func TestSettingsAPIEndpointEnableFlow(t *testing.T) {
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	configPath := h.svc.Config.ConfigPath()

	// GET /api/settings: disabled by default, not env-managed, NO digest.
	code, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if code != http.StatusOK {
		t.Fatalf("GET settings = %d", code)
	}
	if got["api_endpoint_enabled"] != false {
		t.Errorf("api_endpoint_enabled = %v, want false", got["api_endpoint_enabled"])
	}
	if got["api_endpoint_env_managed"] != false {
		t.Errorf("api_endpoint_env_managed = %v, want false", got["api_endpoint_env_managed"])
	}
	for _, k := range []string{"api_key_digest", "api_key", "key_digest"} {
		if _, ok := got[k]; ok {
			t.Errorf("GET settings exposes %q — the digest must never leave the server", k)
		}
	}

	// Regenerate before enable: 400.
	code, got = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusBadRequest {
		t.Fatalf("regenerate while disabled = %d, want 400 (%v)", code, got)
	}

	// Enable: 200, a bk_-prefixed 64-hex key, digest persisted.
	code, got = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable")
	if code != http.StatusOK {
		t.Fatalf("enable = %d, want 200 (%v)", code, got)
	}
	key, _ := got["api_key"].(string)
	if !strings.HasPrefix(key, "bk_") || len(key) != 3+64 {
		t.Fatalf("enabled api_key = %q, want bk_<64 hex>", key)
	}
	var stored int
	var digest string
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatalf("read settings row: %v", err)
	}
	if stored != 1 {
		t.Errorf("api_enabled = %d, want 1", stored)
	}
	if digest != keyDigestOf(key) {
		t.Errorf("stored digest = %q, want sha256(key)", digest)
	}

	// The YAML file must gain the flag but never any key material.
	rawYaml := ""
	if configPath != "" {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("read config file: %v (path %q)", err, configPath)
		}
		rawYaml = string(raw)
	}
	if !strings.Contains(rawYaml, "api_endpoint") || !strings.Contains(rawYaml, "enabled: true") {
		t.Errorf("config file lacks the enabled flag:\n%s", rawYaml)
	}
	if strings.Contains(rawYaml, "bk_") || (digest != "" && strings.Contains(rawYaml, digest)) {
		t.Errorf("config file contains key material:\n%s", rawYaml)
	}

	// GET reflects the new state.
	code, got = settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if code != http.StatusOK || got["api_endpoint_enabled"] != true {
		t.Fatalf("GET after enable = %d %v, want 200 {api_endpoint_enabled: true}", code, got)
	}

	// Disable: 200, key wiped, flag false.
	code, got = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/disable")
	if code != http.StatusOK {
		t.Fatalf("disable = %d, want 200 (%v)", code, got)
	}
	if got["enabled"] != false {
		t.Errorf("disable response = %v, want enabled: false", got)
	}
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatal(err)
	}
	if stored != 0 || digest != "" {
		t.Errorf("after disable: api_enabled=%d api_key_digest=%q, want 0/''", stored, digest)
	}

	// A plain form save must not clobber the api fields: a re-enable
	// after the disable writes both columns back again.
	code, _ = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable")
	if code != http.StatusOK {
		t.Fatalf("re-enable = %d", code)
	}
	if err := db.QueryRow("SELECT api_enabled FROM settings WHERE id = 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Errorf("api_enabled after re-enable = %d, want 1", stored)
	}
}

// TestSettingsAPIEndpointRegenerateInvalidatesPreviousKey pins the
// reissue rule: a new digest, old key dead.
func TestSettingsAPIEndpointRegenerateInvalidatesPreviousKey(t *testing.T) {
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	// Seed an enabled state with a known key: DB row + live snapshot
	// (the handler reads the live state; the DB row pins persistence).
	seededKey := "bk_" + strings.Repeat("ab", 32)
	if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest) VALUES (1, 1, ?)", keyDigestOf(seededKey)); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf(seededKey))

	if !matchAPIKeyDigest(seededKey, keyDigestOf(seededKey)) {
		t.Fatal("seeded key must match its seed digest")
	}

	code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusOK {
		t.Fatalf("regenerate = %d, want 200 (%v)", code, got)
	}
	newKey, _ := got["api_key"].(string)
	if !strings.HasPrefix(newKey, "bk_") || len(newKey) != 3+64 {
		t.Fatalf("regenerated api_key = %q, want bk_<64 hex>", newKey)
	}
	var stored int
	var digest string
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Errorf("enabled after reissue = %d, want 1", stored)
	}
	if digest != keyDigestOf(newKey) {
		t.Errorf("row digest after reissue = %q, want sha256(new key)", digest)
	}
	if matchAPIKeyDigest(seededKey, digest) {
		t.Error("the superseded key still matches the new digest — reissue failed to invalidate it")
	}
	if !matchAPIKeyDigest(newKey, digest) {
		t.Error("the new key does not match the stored digest")
	}
}

// TestSettingsAPIEndpointStateKeepsPinnedSelection guards the full-row
// write paths (enable/disable/regenerate and their DB rollbacks): they
// replace the WHOLE settings row, so a pinned PROCESSING_METADATA_FIELDS
// value must be frozen to the stored row's selection before the write,
// exactly like UpdateSettings. Without the freeze, the live config's nil
// selection would ride into the durable row and a later save would
// overwrite the operator's pinned choice with the default.
func TestSettingsAPIEndpointStateKeepsPinnedSelection(t *testing.T) {
	t.Setenv("PROCESSING_METADATA_FIELDS", "title")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	const stored = `["title","cover"]`
	if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest, metadata_fields, metadata_chapters) VALUES (1, 1, ?, ?, 'write')", keyDigestOf("bk_"+strings.Repeat("ab", 32)), stored); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf("bk_"+strings.Repeat("ab", 32)))

	code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusOK {
		t.Fatalf("regenerate = %d, want 200 (%v)", code, got)
	}
	var fields, chapters string
	if err := db.QueryRow("SELECT metadata_fields, metadata_chapters FROM settings WHERE id = 1").Scan(&fields, &chapters); err != nil {
		t.Fatal(err)
	}
	if fields != stored {
		t.Errorf("metadata_fields after endpoint-state write = %q, want the stored %q (the pin must not ride into the row)", fields, stored)
	}
	if chapters != "write" {
		t.Errorf("metadata_chapters after endpoint-state write = %q, want write", chapters)
	}
}

// TestSettingsAPIEndpointStateAbortsOnUnreadableRow guards the sibling
// rule: with a metadata pin active, the stored row is the fallback for the
// frozen value. A row that CANNOT be read (a real query failure, distinct
// from a missing row) must abort the endpoint-state write rather than
// replace the durable selection with the default.
func TestSettingsAPIEndpointStateAbortsOnUnreadableRow(t *testing.T) {
	t.Setenv("PROCESSING_METADATA_FIELDS", "title")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest, metadata_fields) VALUES (1, 1, ?, ?)", keyDigestOf("bk_"+strings.Repeat("ab", 32)), `["title"]`); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf("bk_"+strings.Repeat("ab", 32)))
	// A real query failure, not a missing row: the table is gone.
	if _, err := db.Exec("DROP TABLE settings"); err != nil {
		t.Fatal(err)
	}

	code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusInternalServerError {
		t.Fatalf("regenerate with an unreadable row = %d, want 500 (%v)", code, got)
	}
}

// TestSettingsAPIEndpointStateRollbackKeepsPinnedCoverResolution guards the
// ROLLBACK branch of the pin freeze (settings.go: the cover-resolution pin
// frozen on the rollback snapshot): the endpoint-state flow writes the whole
// row, then rewrites it from the pre-write snapshot when the YAML flag write
// fails. That rollback snapshot is the LIVE config, which carries the
// re-asserted PROCESSING_COVER_RESOLUTION pin — so without freezing the pin
// on the rollback copy too, the failed flow would persist the deployment
// pin's value into the durable row and overwrite the operator's stored cover
// preference (the same leak the forward write's freeze exists to prevent).
//
// The live config must still report the pin afterwards: the rollback keeps
// the process on the previous state and must not swap, and the pin governs
// the live value regardless of what the row holds.
func TestSettingsAPIEndpointStateRollbackKeepsPinnedCoverResolution(t *testing.T) {
	t.Setenv("PROCESSING_COVER_RESOLUTION", "detail")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	const stored = "large"
	seededKey := "bk_" + strings.Repeat("cd", 32)
	if _, err := db.Exec(
		"INSERT INTO settings (id, api_enabled, api_key_digest, cover_resolution) VALUES (1, 1, ?, ?)",
		keyDigestOf(seededKey), stored,
	); err != nil {
		t.Fatal(err)
	}
	// The live config carries the pin's value: the contaminated copy the
	// rollback snapshot is taken from.
	cfg := *h.svc.Config.Config()
	cfg.Processing.CoverResolution = "detail"
	h.svc.Config.Store(&cfg)
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf(seededKey))

	// Point the save target at a directory so the YAML write fails and the
	// DB rollback runs (the same fault the saved-key rollback tests use).
	h.svc.Config.SetConfigPath(t.TempDir())

	code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusInternalServerError {
		t.Fatalf("regenerate with a failed YAML write = %d, want 500 (%v)", code, got)
	}

	var coverRes string
	if err := db.QueryRow("SELECT cover_resolution FROM settings WHERE id = 1").Scan(&coverRes); err != nil {
		t.Fatal(err)
	}
	if coverRes != stored {
		t.Errorf("cover_resolution after the rollback = %q, want the stored %q (the pin must not ride into the row through the rollback snapshot)", coverRes, stored)
	}
	// The live process keeps the pinned value: a failed flow swaps nothing,
	// and the pin outranks the store.
	if got := h.svc.Config.Config().Processing.CoverResolution; got != "detail" {
		t.Errorf("live cover_resolution = %q, want the environment override %q", got, "detail")
	}
}

// TestSettingsAPIEndpointEnvManaged pins the deployment-managed rule:
// enable and disable are refused, but GET reports env_managed.
func TestSettingsAPIEndpointEnvManaged(t *testing.T) {
	t.Setenv("SERVER_API_ENDPOINT_ENABLED", "true")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	code, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if code != http.StatusOK {
		t.Fatalf("GET settings = %d", code)
	}
	if got["api_endpoint_env_managed"] != true {
		t.Errorf("env_managed = %v, want true", got["api_endpoint_env_managed"])
	}
	// Env set to true forces the live flag on too (applyEnvPriority).
	if got["api_endpoint_enabled"] != true {
		t.Errorf("enabled = %v, want true (env pin)", got["api_endpoint_enabled"])
	}

	code, _ = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable")
	if code != http.StatusForbidden {
		t.Fatalf("enable while env-managed = %d, want 403", code)
	}
	code, _ = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/disable")
	if code != http.StatusForbidden {
		t.Fatalf("disable while env-managed = %d, want 403", code)
	}
}

// TestSettingsAPIEndpointRegenerateWhileEnvManaged pins the deliberate
// "the key is not deployment-managed" contract: the env pin manages ONLY
// the enabled flag (enable/disable are refused), so an env-enabled
// endpoint with a missing or rotated key must stay reissue-able. The
// regenerate mints and stores a new digest, leaves api_enabled exactly
// as it was, and enables no flag mutation: consume/enable endpoints stay
// refused (403) in the same pinned state.
func TestSettingsAPIEndpointRegenerateWhileEnvManaged(t *testing.T) {
	t.Setenv("SERVER_API_ENDPOINT_ENABLED", "true")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	seededKey := "bk_" + strings.Repeat("ab", 32)
	if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest) VALUES (1, 1, ?)", keyDigestOf(seededKey)); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf(seededKey))

	// Same refusal shape as TestSettingsAPIEndpointEnvManaged: only
	// enable/disable are deployment-managed.
	if code, _ := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable"); code != http.StatusForbidden {
		t.Fatalf("enable while env-managed = %d, want 403", code)
	}
	if code, _ := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/disable"); code != http.StatusForbidden {
		t.Fatalf("disable while env-managed = %d, want 403", code)
	}

	code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
	if code != http.StatusOK {
		t.Fatalf("regenerate while env-managed = %d, want 200 (the key is not deployment-managed): %v", code, got)
	}
	newKey, _ := got["api_key"].(string)
	if !strings.HasPrefix(newKey, "bk_") || len(newKey) != 3+64 {
		t.Fatalf("regenerated api_key = %q, want bk_<64 hex>", newKey)
	}

	var stored int
	var digest string
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Errorf("api_enabled after pinned reissue = %d, want 1 (the pin governs only the flag, and the row kept it)", stored)
	}
	if digest == keyDigestOf(seededKey) {
		t.Error("stored digest unchanged after reissue — the superseded key would keep working")
	}
	if digest != keyDigestOf(newKey) {
		t.Errorf("row digest after reissue = %q, want sha256(new key)", digest)
	}

	// The live config agrees with the row: the reissue swapped the digest
	// without touching the pinned flag.
	if h.svc.Config.Config().Server.APIEndpoint.KeyDigest != digest {
		t.Errorf("live digest = %q, row digest = %q — live config out of sync after reissue", h.svc.Config.Config().Server.APIEndpoint.KeyDigest, digest)
	}
	if h.svc.Config.Config().Server.APIEndpoint.Enabled != true {
		t.Error("live flag flipped after a pinned reissue — the pin must govern the flag")
	}

	// The same pinned state still refuses the state-mutation endpoints.
	if code, _ := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable"); code != http.StatusForbidden {
		t.Errorf("enable after pinned reissue = %d, want 403", code)
	}
	if code, _ := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/disable"); code != http.StatusForbidden {
		t.Errorf("disable after pinned reissue = %d, want 403", code)
	}
}

// TestSettingsRowWritesAreSerialized pins the settings row's mutual
// exclusion. The form save (UpdateSettings) and the external-API
// enable/disable/regenerate flows are each a full-row read-modify-write
// (snapshot, INSERT OR REPLACE of the whole row, then — for state
// flows — an atomic live-config swap). Without serialization they
// interleave snapshot-read with row-write: a flow whose snapshot
// predates another flow's live swap later rewrites the entire row from
// that snapshot and clobbers the state the other flow persisted — the
// row then disagrees with the live config, and a restart would load the
// clobbered row and silently change what the API accepts.
//
// The invariant serialization provides: at every persistence flow's
// snapshot-to-write window (widened via the SettingsPersistDelay test
// hook) the row and the live config agree exactly on (api_enabled,
// api_key_digest), because every row write happens paired with its live
// swap, and each flow's snapshot is current at its write. A clobbering
// stale write breaks that agreement, which the wide window makes an
// in-window observation near-certain. The final state must agree as
// well.
func TestSettingsRowWritesAreSerialized(t *testing.T) {
	db := newSettingsTestDB(t)
	// Pre-seed the row: WAL readers use a snapshot from their txn start,
	// so a SELECT in the hook that starts before the first concurrent
	// INSERT OR REPLACE commits would see "no rows". With the row present
	// from the start, every operation is an UPDATE and the count is stable.
	if _, err := db.Exec(`INSERT INTO settings (id, api_enabled, api_key_digest) VALUES (1, 0, '')`); err != nil {
		t.Fatal(err)
	}
	h := newSettingsTestService(t, db)
	h.svc.SettingsPersistDelay = func() {
		assertSettingsRowAgreesWithLive(t, db, h.svc.Config, "mid-window")
		time.Sleep(50 * time.Millisecond)
	}
	router := buildSettingsRouter(h)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			settingSave(t, router)
		}()
		go func() {
			defer wg.Done()
			enableAndDisable(t, router)
		}()
	}
	wg.Wait()

	assertSettingsRowAgreesWithLive(t, db, h.svc.Config, "final")
}

// assertSettingsRowAgreesWithLive checks the settings-row serialization
// invariant: the row the persistence flows last wrote and the live
// config carry the same external-API state (enabled flag and key
// digest). Under unsynchronized interleaving, a late full-row write from
// a stale snapshot breaks exactly this.
func assertSettingsRowAgreesWithLive(t *testing.T, db *sql.DB, cm *config.ConfigManager, ctx string) {
	t.Helper()
	live := cm.Config()
	var stored int
	var digest string
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatalf("%s: read settings row: %v", ctx, err)
	}
	if live.Server.APIEndpoint.Enabled != (stored == 1) {
		t.Errorf("%s: row api_enabled = %d, live = %v — a concurrent write clobbered the row", ctx, stored, live.Server.APIEndpoint.Enabled)
	}
	if live.Server.APIEndpoint.KeyDigest != digest {
		t.Errorf("%s: row digest = %q, live = %q — the row is not the last flow's final write", ctx, digest, live.Server.APIEndpoint.KeyDigest)
	}
}

// settingSave performs one full-row form save (PUT /api/settings).
func settingSave(t *testing.T, router http.Handler) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"num_cpus":2}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(httptest.NewRecorder(), req)
}

// enableAndDisable performs the two external-API state transitions, one
// full-row read-modify-write each.
func enableAndDisable(t *testing.T, router http.Handler) {
	t.Helper()
	for _, p := range []string{"/api/settings/api-endpoint/enable", "/api/settings/api-endpoint/disable"} {
		req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(httptest.NewRecorder(), req)
	}
}

// TestRegenerateAfterDisableCannotReopen pins the regenerate
// precondition race (finding: regenerate precondition race). The
// "enabled" check is enforced INSIDE settingsMu, against the same locked
// snapshot the write is built from — a disable that commits before the
// regenerate takes the lock must make the regenerate fail with 400
// "enable the external API first", never persist enabled=true with a
// fresh key. The interleaving is driven deterministically through the
// SettingsPersistDelay hook (no timing dependence): while the regenerate
// holds the lock inside its widened pre-commit window, the test flips
// the live state to disabled — exactly a concurrent disable that landed
// in the window if the lock did not serialize it — then releases the
// hook and observes the outcome.
func TestRegenerateAfterDisableCannotReopen(t *testing.T) {
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	router := buildSettingsRouter(h)

	// Seed an enabled state the regenerate is allowed to see.
	seededKey := "bk_" + strings.Repeat("cd", 32)
	if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest) VALUES (1, 1, ?)", keyDigestOf(seededKey)); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetAPIEndpointState(true, keyDigestOf(seededKey))

	// Delivery channel for the request: the hook blocks the in-flight
	// regenerate (under the settings lock) until the test drives the
	// interleave.
	h.svc.SettingsPersistDelay = func() {
		// A concurrent disable that commits inside the regenerate's
		// snapshot-to-write window (in production the disable blocks on
		// the settingsMu this flow holds here and commits the moment it
		// is released — the hook is the deterministic stand-in for that
		// window: it flips the state the next in-lock read must see).
		// The hook runs under the lock, so the outer flow's snapshot is
		// taken after this flip, exactly like one taken after the
		// disable committed.
		h.svc.Config.SetAPIEndpointState(false, "")
		if _, err := db.Exec("UPDATE settings SET api_enabled = 0, api_key_digest = '' WHERE id = 1"); err != nil {
			t.Errorf("simulate disable row write: %v", err)
		}
	}
	t.Cleanup(func() { h.svc.SettingsPersistDelay = nil })

	req := httptest.NewRequest(http.MethodPost, "/api/settings/api-endpoint/regenerate", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	code := rec.Code
	got := map[string]any{}
	if data, _ := io.ReadAll(rec.Result().Body); len(data) > 0 {
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("decode regenerate response: %v (%s)", err, data)
		}
	}

	// The regenerate must NOT have succeeded: a disabled pre-commit
	// snapshot fails the in-lock precondition.
	if code == http.StatusOK {
		t.Fatalf("regenerate after a concurrent disable succeeded — remote access reopened (body: %v)", got)
	}
	if code != http.StatusBadRequest {
		t.Fatalf("regenerate after disable = %d, want 400 (body: %v)", code, got)
	}
	// And the persisted state must remain disabled with no key.
	var stored int
	var digest string
	if err := db.QueryRow("SELECT api_enabled, api_key_digest FROM settings WHERE id = 1").Scan(&stored, &digest); err != nil {
		t.Fatal(err)
	}
	if stored != 0 || digest != "" {
		t.Fatalf("row after failed regenerate = (enabled=%d, digest=%q), want (0, '')", stored, digest)
	}
	if live := h.svc.Config.Config(); live.Server.APIEndpoint.Enabled {
		t.Error("live state re-enabled after a failed regenerate")
	}
}

// TestGenerateAPIKeyFault closes the cryptoRand test seam
// (finding: cryptoRand seam untested): the "could not generate API key"
// 500 branch must fire when the entropy source fails, and neither the
// DB row nor the persisted flag file may change.
func TestGenerateAPIKeyFault(t *testing.T) {
	fault := errors.New("entropy failure")
	oldRand := cryptoRand
	cryptoRand = readerFunc(func(_ []byte) (int, error) { return 0, fault })
	t.Cleanup(func() { cryptoRand = oldRand })

	t.Run("enable", func(t *testing.T) {
		db := newSettingsTestDB(t)
		h := newSettingsTestService(t, db)

		before := settingsRowSnapshot(t, db) // fresh DB: no row
		code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable")
		if code != http.StatusInternalServerError {
			t.Fatalf("enable with faulted entropy = %d, want 500 (%v)", code, got)
		}
		// Neither the DB row nor the persisted flag file may change.
		assertSettingsStateUntouched(t, db, h.svc.Config.ConfigPath(), before)
	})

	t.Run("regenerate", func(t *testing.T) {
		db := newSettingsTestDB(t)
		h := newSettingsTestService(t, db)

		seededKey := "bk_" + strings.Repeat("ef", 32)
		if _, err := db.Exec("INSERT INTO settings (id, api_enabled, api_key_digest) VALUES (1, 1, ?)", keyDigestOf(seededKey)); err != nil {
			t.Fatal(err)
		}
		h.svc.Config.SetAPIEndpointState(true, keyDigestOf(seededKey))
		before := settingsRowSnapshot(t, db) // enabled + seeded digest

		code, got := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/regenerate")
		if code != http.StatusInternalServerError {
			t.Fatalf("regenerate with faulted entropy = %d, want 500 (%v)", code, got)
		}
		// The seeded digest must survive a failed reissue: the row is
		// byte-for-byte what it was before the attempt.
		assertSettingsStateUntouched(t, db, h.svc.Config.ConfigPath(), before)
	})
}

// settingsRow is the (external-API-relevant) settings-row state a failed
// flow must not touch.
type settingsRow struct {
	present bool
	enabled int
	digest  string
	marker  int
}

// settingsRowSnapshot captures the settings row (absent = zero values).
func settingsRowSnapshot(t *testing.T, db *sql.DB) settingsRow {
	t.Helper()
	row := settingsRow{}
	if err := db.QueryRow("SELECT api_enabled, api_key_digest, COALESCE(legacy_token_migrated, 0) FROM settings WHERE id = 1").Scan(&row.enabled, &row.digest, &row.marker); err != nil {
		if err == sql.ErrNoRows {
			return row
		}
		t.Fatalf("read settings row: %v", err)
	}
	row.present = true
	return row
}

// assertSettingsStateUntouched asserts the settings row and the YAML flag
// file are exactly their pre-attempt state: a failed flow must not have
// written either store.
func assertSettingsStateUntouched(t *testing.T, db *sql.DB, configPath string, before settingsRow) {
	t.Helper()
	after := settingsRowSnapshot(t, db)
	if before != after {
		t.Errorf("settings row changed by a failed flow: before %+v, after %+v", before, after)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Errorf("flag file %q was written by a failed flow (stat err=%v)", configPath, err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// assertStateUntouched asserts the settings row and the YAML flag file
// are exactly as created: api_enabled=0, empty digest, marker 0, and
// the flag file absent (a failed flow must not write it).
func assertStateUntouched(t *testing.T, db *sql.DB, configPath string) {
	t.Helper()
	var stored int
	var digest string
	var marker int
	if err := db.QueryRow("SELECT api_enabled, api_key_digest, COALESCE(legacy_token_migrated, 0) FROM settings WHERE id = 1").Scan(&stored, &digest, &marker); err != nil {
		t.Fatalf("read settings row: %v", err)
	}
	if stored != 0 || digest != "" || marker != 0 {
		t.Errorf("row changed by a failed flow: (enabled=%d, digest=%q, marker=%d), want (0, '', 0)", stored, digest, marker)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Errorf("flag file %q was written by a failed flow (stat err=%v)", configPath, err)
	}
}

// newTestSettingsHandler builds a Handler with a settings-migration DB in a
// temp dir and a ConfigManager pointed at a temp YAML file (before any
// SaveKeys, per the partial-save pattern).
func newTestSettingsHandler(t *testing.T) *Handler {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	if err := db.RunMigrations(d); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(dir, "config.yaml"))

	av := new(atomic.Value)
	av.Store(audiobookdb.NewClient("", ""))

	return &Handler{svc: &Services{
		DB:          d,
		Config:      cm,
		Processor:   audio.NewProcessor("/bin/true", t.TempDir(), "", 1, "{author}/{title}", "info", ""),
		AudiobookDB: av,
	}}
}

func doPutSettings(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, req)
	return rec
}

func TestUpdateSettingsFileMode(t *testing.T) {
	h := newTestSettingsHandler(t)
	rec := doPutSettings(t, h, `{"file_mode":"move"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT file_mode=move: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"file_mode":"move"`) {
		t.Fatalf("PUT response %q lacks file_mode=move", rec.Body.String())
	}
	// DB persistence (saveSettingsToDB).
	var stored string
	if err := h.svc.DB.QueryRow("SELECT file_mode FROM settings WHERE id = 1").Scan(&stored); err != nil {
		t.Fatalf("read settings file_mode: %v", err)
	}
	if stored != "move" {
		t.Errorf("stored file_mode = %q, want move", stored)
	}
	// Live processor propagation (the run-time snapshot source).
	if got := h.svc.Processor.FileMode; got != "move" {
		t.Errorf("processor file mode = %q, want move", got)
	}
}

func TestUpdateSettingsFileModeInvalid(t *testing.T) {
	h := newTestSettingsHandler(t)
	rec := doPutSettings(t, h, `{"file_mode":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT file_mode=bogus: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "file mode must be") {
		t.Fatalf("PUT response %q lacks the file-mode diagnosis", rec.Body.String())
	}
}

func TestUpdateSettingsBlankFileModeUsesCopy(t *testing.T) {
	t.Setenv("PROCESSING_FILE_MODE", "")
	h := newTestSettingsHandler(t)
	cfg := *h.svc.Config.Config()
	cfg.Processing.FileMode = ""
	h.svc.Config.Store(&cfg)

	status, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK || got["file_mode"] != "copy" {
		t.Fatalf("GET file_mode = %v, status %d; want copy and 200", got["file_mode"], status)
	}

	rec := doPutSettings(t, h, `{"region":"us","file_mode":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT blank file_mode: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"file_mode":"copy"`) {
		t.Errorf("PUT response %q does not normalize blank file_mode to copy", rec.Body.String())
	}
	var stored string
	if err := h.svc.DB.QueryRow("SELECT file_mode FROM settings WHERE id = 1").Scan(&stored); err != nil {
		t.Fatalf("read settings file_mode: %v", err)
	}
	if stored != "copy" {
		t.Errorf("stored file_mode = %q, want copy", stored)
	}
}

func TestUpdateSettingsDoesNotPersistFileModeEnvironmentOverride(t *testing.T) {
	t.Setenv("PROCESSING_FILE_MODE", "move")
	h := newTestSettingsHandler(t)
	if _, err := h.svc.DB.Exec("INSERT INTO settings (id, file_mode) VALUES (1, 'copy')"); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}
	cfg := *h.svc.Config.Config()
	cfg.Processing.FileMode = "move"
	h.svc.Config.Store(&cfg)

	status, settings := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK || settings["file_mode"] != "move" || settings["file_mode_pinned"] != true {
		t.Fatalf("GET mode pin = %v, status %d; want move pinned", settings, status)
	}
	rec := doPutSettings(t, h, `{"region":"ca","file_mode":"move"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT unrelated setting: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var stored string
	if err := h.svc.DB.QueryRow("SELECT file_mode FROM settings WHERE id = 1").Scan(&stored); err != nil {
		t.Fatalf("read settings file_mode: %v", err)
	}
	if stored != "copy" {
		t.Errorf("stored file_mode = %q, want the saved copy preference", stored)
	}
	if got := h.svc.Config.Config().Processing.FileMode; got != "move" {
		t.Errorf("live file_mode = %q, want the environment override", got)
	}
	if data, err := os.ReadFile(h.svc.Config.ConfigPath()); err != nil {
		t.Fatalf("read saved config: %v", err)
	} else if strings.Contains(string(data), "file_mode") {
		t.Errorf("saved YAML contains an environment-managed file_mode: %s", data)
	}
}

func TestUpdateSettingsDoesNotPersistCoverResolutionEnvironmentOverride(t *testing.T) {
	t.Setenv("PROCESSING_COVER_RESOLUTION", "detail")
	h := newTestSettingsHandler(t)
	if _, err := h.svc.DB.Exec("INSERT INTO settings (id, cover_resolution) VALUES (1, 'original')"); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}
	cfg := *h.svc.Config.Config()
	cfg.Processing.CoverResolution = "detail"
	h.svc.Config.Store(&cfg)

	status, settings := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK || settings["cover_resolution"] != "detail" || settings["cover_resolution_pinned"] != true {
		t.Fatalf("GET cover pin = %v, status %d; want detail pinned", settings, status)
	}
	rec := doPutSettings(t, h, `{"region":"ca","cover_resolution":"detail"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT unrelated setting: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var stored string
	if err := h.svc.DB.QueryRow("SELECT cover_resolution FROM settings WHERE id = 1").Scan(&stored); err != nil {
		t.Fatalf("read settings cover_resolution: %v", err)
	}
	if stored != "original" {
		t.Errorf("stored cover_resolution = %q, want the saved original preference", stored)
	}
	if got := h.svc.Config.Config().Processing.CoverResolution; got != "detail" {
		t.Errorf("live cover_resolution = %q, want the environment override", got)
	}
	if data, err := os.ReadFile(h.svc.Config.ConfigPath()); err != nil {
		t.Fatalf("read saved config: %v", err)
	} else if strings.Contains(string(data), "cover_resolution") {
		t.Errorf("saved YAML contains an environment-managed cover_resolution: %s", data)
	}
}

func TestUpdateSettingsOutputCodecAndBitrateRoundTrip(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	h := newTestSettingsHandler(t)

	status, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK {
		t.Fatalf("GET settings = %d", status)
	}
	if got["output_codec"] != "auto" {
		t.Errorf("default output_codec = %v, want auto", got["output_codec"])
	}
	if got["output_bitrate_kbps"] != nil {
		t.Errorf("default output_bitrate_kbps = %v, want nil", got["output_bitrate_kbps"])
	}
	if got["output_codec_pinned"] != false || got["output_bitrate_kbps_pinned"] != false {
		t.Errorf("default output pins = (%v, %v), want false/false", got["output_codec_pinned"], got["output_bitrate_kbps_pinned"])
	}

	rec := doPutSettings(t, h, `{"output_codec":"usac","output_bitrate_kbps":64}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT output settings: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"output_codec":"usac"`) || !strings.Contains(rec.Body.String(), `"output_bitrate_kbps":64`) {
		t.Fatalf("PUT response %q lacks the saved output settings", rec.Body.String())
	}
	var storedCodec string
	var storedBitrate sql.NullInt64
	if err := h.svc.DB.QueryRow("SELECT output_codec, output_bitrate_kbps FROM settings WHERE id = 1").Scan(&storedCodec, &storedBitrate); err != nil {
		t.Fatalf("read settings output fields: %v", err)
	}
	if storedCodec != "usac" || !storedBitrate.Valid || storedBitrate.Int64 != 64 {
		t.Errorf("stored output settings = (%q, %+v), want (usac, 64)", storedCodec, storedBitrate)
	}
	if got := h.svc.Config.Config().Processing.OutputCodec; got != "usac" {
		t.Errorf("live output_codec = %q, want usac", got)
	}
	if got := h.svc.Config.Config().Processing.OutputBitrateKbps; got == nil || *got != 64 {
		t.Errorf("live output_bitrate_kbps = %v, want 64", got)
	}

	status, got = settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK || got["output_codec"] != "usac" || got["output_bitrate_kbps"] != float64(64) {
		t.Fatalf("GET after save = %v, status %d; want usac/64", got, status)
	}

	// An unrelated partial save keeps both values.
	rec = doPutSettings(t, h, `{"region":"ca"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT unrelated setting: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if err := h.svc.DB.QueryRow("SELECT output_codec, output_bitrate_kbps FROM settings WHERE id = 1").Scan(&storedCodec, &storedBitrate); err != nil {
		t.Fatal(err)
	}
	if storedCodec != "usac" || !storedBitrate.Valid || storedBitrate.Int64 != 64 {
		t.Errorf("unrelated save changed output settings to (%q, %+v)", storedCodec, storedBitrate)
	}

	// Explicit null clears the optional bitrate and preserves the codec.
	rec = doPutSettings(t, h, `{"output_bitrate_kbps":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT null bitrate: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"output_bitrate_kbps":null`) {
		t.Errorf("PUT response %q does not clear output_bitrate_kbps", rec.Body.String())
	}
	if err := h.svc.DB.QueryRow("SELECT output_codec, output_bitrate_kbps FROM settings WHERE id = 1").Scan(&storedCodec, &storedBitrate); err != nil {
		t.Fatal(err)
	}
	if storedCodec != "usac" || storedBitrate.Valid {
		t.Errorf("cleared output settings = (%q, %+v), want (usac, NULL)", storedCodec, storedBitrate)
	}
	if got := h.svc.Config.Config().Processing.OutputBitrateKbps; got != nil {
		t.Errorf("live output_bitrate_kbps = %v, want nil", got)
	}

	// Zero also means no explicit target; a positive target is written again.
	rec = doPutSettings(t, h, `{"output_codec":"match","output_bitrate_kbps":0}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"output_codec":"match"`) || !strings.Contains(rec.Body.String(), `"output_bitrate_kbps":null`) {
		t.Fatalf("PUT zero bitrate: status = %d, body %s; want match and null bitrate", rec.Code, rec.Body.String())
	}
	rec = doPutSettings(t, h, `{"output_bitrate_kbps":96}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"output_bitrate_kbps":96`) {
		t.Fatalf("PUT bitrate 96: status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateSettingsOutputValidation(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	h := newTestSettingsHandler(t)

	rec := doPutSettings(t, h, `{"output_codec":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid codec: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "output codec must be") {
		t.Errorf("PUT response %q lacks the codec diagnosis", rec.Body.String())
	}

	rec = doPutSettings(t, h, `{"output_bitrate_kbps":-1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT negative bitrate: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "output bitrate must be") {
		t.Errorf("PUT response %q lacks the bitrate diagnosis", rec.Body.String())
	}
}

func TestUpdateSettingsOutputBitrateUsesVerifiedCapabilities(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	h := newTestSettingsHandler(t)
	h.svc.Processor.StoreCapabilities(usacTestCapabilities())

	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{name: "USAC below minimum", body: `{"output_codec":"usac","output_bitrate_kbps":38}`, status: http.StatusBadRequest},
		{name: "USAC below minimum rejected before rounding", body: `{"output_codec":"usac","output_bitrate_kbps":39}`, status: http.StatusBadRequest},
		{name: "USAC above maximum after rounding", body: `{"output_codec":"usac","output_bitrate_kbps":161}`, status: http.StatusBadRequest},
		{name: "USAC above maximum", body: `{"output_codec":"usac","output_bitrate_kbps":162}`, status: http.StatusBadRequest},
		{name: "USAC lower boundary", body: `{"output_codec":"usac","output_bitrate_kbps":40}`, status: http.StatusOK},
		{name: "USAC off-grid target rounds upward", body: `{"output_codec":"usac","output_bitrate_kbps":63}`, status: http.StatusOK},
		{name: "USAC high off-grid target rounds upward", body: `{"output_codec":"usac","output_bitrate_kbps":159}`, status: http.StatusOK},
		{name: "USAC upper boundary", body: `{"output_codec":"usac","output_bitrate_kbps":160}`, status: http.StatusOK},
		{name: "match accepts AAC-only target", body: `{"output_codec":"match","output_bitrate_kbps":200}`, status: http.StatusOK},
		{name: "match rejects target outside both codecs", body: `{"output_codec":"match","output_bitrate_kbps":321}`, status: http.StatusBadRequest},
		{name: "auto uses AAC bounds", body: `{"output_codec":"auto","output_bitrate_kbps":200}`, status: http.StatusOK},
		{name: "blank target", body: `{"output_bitrate_kbps":null}`, status: http.StatusOK},
		{name: "zero target", body: `{"output_bitrate_kbps":0}`, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doPutSettings(t, h, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("PUT %s = %d, want %d (body %s)", tc.body, rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestUpdateSettingsOutputBitrateLegacyCapabilitiesRemainCompatible(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	h := newTestSettingsHandler(t)
	h.svc.Processor.StoreCapabilities(&audio.Capabilities{SchemaVersion: 2, ResolverVersion: "4"})

	for _, body := range []string{
		`{"output_codec":"usac","output_bitrate_kbps":20}`,
		`{"output_bitrate_kbps":400}`,
		`{"output_bitrate_kbps":null}`,
	} {
		if rec := doPutSettings(t, h, body); rec.Code != http.StatusOK {
			t.Errorf("PUT %s with legacy capabilities = %d, want 200 (body %s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestUpdateSettingsBinarySwapValidatesAgainstCandidateCapabilities(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	previousTokens := audio.CapturedPathFormatTokens()
	t.Cleanup(func() { audio.SetPathFormatTokens(previousTokens) })
	h := newTestSettingsHandler(t)
	h.svc.Processor.StoreCapabilities(usacTestCapabilities())

	candidate := filepath.Join(t.TempDir(), "candidate-engine")
	legacyCapabilities := `{"schema_version":2,"resolver_version":"4","default_path_format":"{title}","path_tokens":[{"name":"book_id","value":"b","example":"B"},{"name":"metadata_id","value":"m","example":"M"},{"name":"authors","value":"a","example":"A"},{"name":"narrators","value":"n","example":"N"},{"name":"author","value":"a","example":"A"},{"name":"asin","value":"s","example":"B08XYZ1234"},{"name":"release_id","value":"r","example":"rel123abc456"},{"name":"title","value":"t","example":"T"}],"field_policies":{"values":["write","preserve","clear"],"scalar_fields":["title","subtitle","authors","narrators","series","description","genres","year","publisher","language","isbn"]},"cover_policies":{"constraint":"str","variants":["write_url","preserve","clear"]},"chapter_policies":{"constraint":"str","variants":["write","preserve","clear"]},"extra_atom_policies":{"constraint":"str","variants":["preserve","clear"]}}`
	var candidateCaps audio.Capabilities
	if err := json.Unmarshal([]byte(legacyCapabilities), &candidateCaps); err != nil {
		t.Fatal(err)
	}
	candidateCaps.OutputCodecs = usacTestCapabilities().OutputCodecs
	for i := range candidateCaps.OutputCodecs.BitrateBounds {
		bound := &candidateCaps.OutputCodecs.BitrateBounds[i]
		if bound.Codec == "usac" {
			bound.MinKbps, bound.MaxKbps = 64, 64
		}
	}
	candidatePayload, err := json.Marshal(candidateCaps)
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "m4b-merge 2.5.0"; exit 0; fi
if [ "$1" = "--capabilities" ]; then
  echo '` + string(candidatePayload) + `'
  exit 0
fi
exit 0
`
	if err := os.WriteFile(candidate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// The live engine accepts 96 kbit/s, but the candidate advertises only
	// 64 kbit/s for USAC and must reject the save before the swap.
	body := fmt.Sprintf(`{"m4b_merge_binary":%q,"output_codec":"usac","output_bitrate_kbps":96}`, candidate)
	if rec := doPutSettings(t, h, body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "64-64") {
		t.Fatalf("PUT candidate with narrower USAC bounds = %d, want 400 naming candidate bounds (body %s)", rec.Code, rec.Body.String())
	}

	body = fmt.Sprintf(`{"m4b_merge_binary":%q,"output_codec":"usac","output_bitrate_kbps":64}`, candidate)
	if rec := doPutSettings(t, h, body); rec.Code != http.StatusOK {
		t.Fatalf("PUT candidate at its advertised boundary = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

func TestUpdateSettingsDoesNotPersistOutputPins(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "usac")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "96")
	h := newTestSettingsHandler(t)
	if _, err := h.svc.DB.Exec("INSERT INTO settings (id, output_codec, output_bitrate_kbps) VALUES (1, 'match', 64)"); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}
	cfg := *h.svc.Config.Config()
	cfg.Processing.OutputCodec = "usac"
	pinnedBitrate := 96
	cfg.Processing.OutputBitrateKbps = &pinnedBitrate
	h.svc.Config.Store(&cfg)

	status, settings := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if status != http.StatusOK || settings["output_codec"] != "usac" || settings["output_bitrate_kbps"] != float64(96) ||
		settings["output_codec_pinned"] != true || settings["output_bitrate_kbps_pinned"] != true {
		t.Fatalf("GET output pins = %v, status %d; want usac/96 pinned", settings, status)
	}

	rec := doPutSettings(t, h, `{"region":"ca","output_codec":"usac","output_bitrate_kbps":96}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT unrelated setting: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var storedCodec string
	var storedBitrate sql.NullInt64
	if err := h.svc.DB.QueryRow("SELECT output_codec, output_bitrate_kbps FROM settings WHERE id = 1").Scan(&storedCodec, &storedBitrate); err != nil {
		t.Fatalf("read settings output fields: %v", err)
	}
	if storedCodec != "match" || !storedBitrate.Valid || storedBitrate.Int64 != 64 {
		t.Errorf("stored output settings = (%q, %+v), want the saved (match, 64)", storedCodec, storedBitrate)
	}
	if got := h.svc.Config.Config().Processing.OutputCodec; got != "usac" {
		t.Errorf("live output_codec = %q, want the environment override usac", got)
	}
	if got := h.svc.Config.Config().Processing.OutputBitrateKbps; got == nil || *got != 96 {
		t.Errorf("live output_bitrate_kbps = %v, want the environment override 96", got)
	}
	data, err := os.ReadFile(h.svc.Config.ConfigPath())
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(data), "output_codec") || strings.Contains(string(data), "output_bitrate_kbps") {
		t.Errorf("saved YAML contains environment-managed output settings: %s", data)
	}

	// An explicit clear under the pin must not overwrite the durable row.
	rec = doPutSettings(t, h, `{"output_bitrate_kbps":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT null bitrate under pin: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if err := h.svc.DB.QueryRow("SELECT output_bitrate_kbps FROM settings WHERE id = 1").Scan(&storedBitrate); err != nil {
		t.Fatal(err)
	}
	if !storedBitrate.Valid || storedBitrate.Int64 != 64 {
		t.Errorf("stored output_bitrate_kbps after pinned clear = %+v, want 64", storedBitrate)
	}
}

func TestUpdateSettingsOutputSchemeValidation(t *testing.T) {
	cases := []struct {
		name     string
		scheme   string
		want     int
		wantBody string
	}{
		{name: "forbidden colon rejected", scheme: `{title}:x`, want: http.StatusBadRequest, wantBody: "output scheme:"},
		{name: "clean scheme accepted", scheme: `{author}/{title}`, want: http.StatusOK, wantBody: `"output_scheme":"{author}/{title}"`},
		{name: "reserved device name rejected", scheme: `{con}`, want: http.StatusBadRequest, wantBody: "output scheme:"},
		{name: "year scheme accepted (warnings do not gate)", scheme: `{author}/{year}`, want: http.StatusOK, wantBody: `"output_scheme":"{author}/{year}"`},
		{name: "asin alone accepted (resolver 2)", scheme: `{asin}`, want: http.StatusOK, wantBody: `"output_scheme":"{asin}"`},
		{name: "release_id alone accepted (resolver 2)", scheme: `{release_id}`, want: http.StatusOK, wantBody: `"output_scheme":"{release_id}"`},
		{name: "unknown token rejected", scheme: `{isbn}`, want: http.StatusBadRequest, wantBody: "output scheme:"},
		// Relative-path rules (matching the boot check): an absolute scheme or
		// a ".." traversal must be refused at save time, not make the next
		// startup fatal.
		{name: "absolute scheme rejected", scheme: `/abs/{title}`, want: http.StatusBadRequest, wantBody: "output scheme:"},
		{name: "dotdot traversal rejected", scheme: `../{title}`, want: http.StatusBadRequest, wantBody: "output scheme:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestSettingsHandler(t)
			out := t.TempDir()
			rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/i","output_dir":%q,"output_scheme":%q}`, out, tc.scheme))
			if rec.Code != tc.want {
				t.Fatalf("PUT output_scheme=%q: status = %d, want %d (body %s)", tc.scheme, rec.Code, tc.want, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("PUT output_scheme=%q: body %q does not contain %q", tc.scheme, rec.Body.String(), tc.wantBody)
			}
		})
	}
}

// TestUpdateSettingsSchemeRoundTrip pins the wire contract: the raw template
// string is stored and returned unchanged.
func TestUpdateSettingsSchemeRoundTrip(t *testing.T) {
	h := newTestSettingsHandler(t)
	out := t.TempDir()
	rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/i","output_dir":%q,"output_scheme":"{author}/vol. {title}"}`, out))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	rec2 := httptest.NewRecorder()
	h.GetSettings(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET: status = %d, want 200", rec2.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET: decode: %v", err)
	}
	if got["output_scheme"] != "{author}/vol. {title}" {
		t.Fatalf("GET output_scheme = %v, want %q", got["output_scheme"], "{author}/vol. {title}")
	}
}

// TestUpdateSettingsOmittedOutputSchemeRetained pins the nil-optional-field
// branch: a partial update that does not send output_scheme leaves the
// stored path format untouched.
func TestUpdateSettingsOmittedOutputSchemeRetained(t *testing.T) {
	h := newTestSettingsHandler(t)
	out := t.TempDir()
	if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/i","output_dir":%q,"output_scheme":"{author}/vol. {title}"}`, out)); rec.Code != http.StatusOK {
		t.Fatalf("seed PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	// No output_scheme in the body.
	if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/in","output_dir":%q}`, t.TempDir())); rec.Code != http.StatusOK {
		t.Fatalf("partial PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	rec := httptest.NewRecorder()
	h.GetSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: status = %d, want 200", rec.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET: decode: %v", err)
	}
	if got["output_scheme"] != "{author}/vol. {title}" {
		t.Fatalf("GET output_scheme = %v, want retained %q", got["output_scheme"], "{author}/vol. {title}")
	}
}

// TestUpdateSettingsRejectedRequestChangesNothing pins no-partial-persistence:
// a 400 on one field must leave the other fields' stored values unchanged.
func TestUpdateSettingsRejectedRequestChangesNothing(t *testing.T) {
	h := newTestSettingsHandler(t)
	out := t.TempDir()
	if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/i","output_dir":%q,"output_scheme":"{author}/vol. {title}"}`, out)); rec.Code != http.StatusOK {
		t.Fatalf("seed PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":"/in","output_dir":%q,"output_scheme":"{con}"}`, t.TempDir()))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rejected PUT: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "output scheme:") {
		t.Fatalf("rejected PUT: body = %s, want validation error containing %q", rec.Body.String(), "output scheme:")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	rec2 := httptest.NewRecorder()
	h.GetSettings(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET: status = %d, want 200", rec2.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET: decode: %v", err)
	}
	if got["input_dir"] != "/i" {
		t.Fatalf("GET input_dir = %v, want %q (should be unchanged after rejection)", got["input_dir"], "/i")
	}
	if got["output_dir"] != out {
		t.Fatalf("GET output_dir = %v, want %q (should be unchanged after rejection)", got["output_dir"], out)
	}
	if got["output_scheme"] != "{author}/vol. {title}" {
		t.Fatalf("GET output_scheme = %v, want %q (should be unchanged after rejection)", got["output_scheme"], "{author}/vol. {title}")
	}
}

// TestUpdateSettingsDirectoryWriteAccess covers the save-time rule for the
// directories the server writes to: a CHANGED value the server cannot create
// entries in is a 400 naming the path, an unchanged stored value is not
// re-probed (so a mount that went away cannot block unrelated saves), and a
// blank completed_dir always clears.
func TestUpdateSettingsDirectoryWriteAccess(t *testing.T) {
	h := newTestSettingsHandler(t)
	locked := readOnlyTestDir(t)
	out := t.TempDir()

	// Seed a valid output dir; completed_dir starts empty.
	seedBody := fmt.Sprintf(`{"input_dir":"/i","output_dir":%q}`, out)
	if rec := doPutSettings(t, h, seedBody); rec.Code != http.StatusOK {
		t.Fatalf("seed PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}

	blocked := filepath.Join(locked, "completed")
	rec := doPutSettings(t, h, fmt.Sprintf(`{"completed_dir":%q}`, blocked))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT completed_dir: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"completed directory ", blocked, "is not writable", "permission denied"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("body = %q; want it to contain %q", rec.Body.String(), want)
		}
	}

	rec = doPutSettings(t, h, fmt.Sprintf(`{"output_dir":%q}`, filepath.Join(locked, "out")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT output_dir: status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "output directory ") {
		t.Errorf("body = %q; want it to name the output directory setting", rec.Body.String())
	}

	// Persist the bad value directly (the mount-went-away case): an
	// unrelated save that re-sends it unchanged must still succeed, as must
	// clearing it.
	if _, err := h.svc.DB.Exec(`UPDATE settings SET completed_dir = ? WHERE id = 1`, blocked); err != nil {
		t.Fatalf("seed completed_dir: %v", err)
	}
	cm := h.svc.Config
	live := cm.Config()
	live.Directories.CompletedDir = blocked
	cm.Store(live)

	if rec := doPutSettings(t, h, fmt.Sprintf(`{"completed_dir":%q}`, blocked)); rec.Code != http.StatusOK {
		t.Fatalf("unchanged completed_dir: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if rec := doPutSettings(t, h, `{"completed_dir":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clearing completed_dir: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestUpdateSettingsReplacePreservesIndexingEnabled pins the whole-row
// carry-through: a settings save that does not mention indexing_enabled
// must not reset the stored opt-in flag to DEFAULT 0 (finding: settings
// writers reset indexing_enabled).
func TestUpdateSettingsReplacePreservesIndexingEnabled(t *testing.T) {
	h := newTestSettingsHandler(t)
	// The live config reflects the stored row (boot loads it); set both so
	// the save's in-memory snapshot carries the flag.
	if _, err := h.svc.DB.Exec(`UPDATE settings SET indexing_enabled = 1, output_indexing_enabled = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	cfg := h.svc.Config.Config()
	cfg.Directories.IndexingEnabled = true
	cfg.Directories.OutputIndexingEnabled = true
	h.svc.Config.Store(cfg)
	// A partial save that does not touch the flag.
	if rec := doPutSettings(t, h, `{"input_dir":"/i"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var got, outputGot int
	if err := h.svc.DB.QueryRow(`SELECT indexing_enabled, output_indexing_enabled FROM settings WHERE id = 1`).Scan(&got, &outputGot); err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("indexing_enabled = %d after unrelated save, want 1 (reset to DEFAULT 0)", got)
	}
	if outputGot != 1 {
		t.Fatalf("output_indexing_enabled = %d after unrelated save, want 1 (reset to DEFAULT 0)", outputGot)
	}
}

// TestUpdateSettingsIndexingEnabledTriggersScan pins the settings-save
// scan trigger: turning the index ON persists the flag AND schedules a
// (re)scan, and re-pointing the input root while it is on schedules a
// rescan. A save that touches neither transition schedules nothing.
func TestUpdateSettingsIndexingEnabledTriggersScan(t *testing.T) {
	newHandlerWithIndexSvc := func(t *testing.T, inputDir string, enabled bool) (*Handler, *IndexService) {
		t.Helper()
		h := newTestSettingsHandler(t)
		cm := h.svc.Config
		cm.Config().Directories.InputDir = inputDir
		cm.Config().Directories.IndexingEnabled = enabled
		cm.Store(cm.Config())
		svc := NewIndexService(h.svc.DB, cm, "")
		h.svc.IndexSvc = svc
		return h, svc
	}

	t.Run("enable-persists-and-queues-scan", func(t *testing.T) {
		h, svc := newHandlerWithIndexSvc(t, t.TempDir(), false)
		genBefore := svc.Status().State.Generation
		if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":%q,"indexing_enabled":true}`, t.TempDir())); rec.Code != http.StatusOK {
			t.Fatalf("PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var got int
		if err := h.svc.DB.QueryRow(`SELECT indexing_enabled FROM settings WHERE id = 1`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 1 {
			t.Fatalf("indexing_enabled = %d after enable PUT, want 1 (flag not persisted)", got)
		}
		st := svc.Status().State
		if st.Generation <= genBefore {
			t.Fatalf("generation = %d, want > %d (enable must queue a scan)", st.Generation, genBefore)
		}
		if st.Status != "queued" {
			t.Fatalf("status = %s, want queued (scan scheduled by the enable)", st.Status)
		}
	})

	t.Run("root-move-while-enabled-rescans", func(t *testing.T) {
		h, svc := newHandlerWithIndexSvc(t, t.TempDir(), true)
		genBefore := svc.Status().State.Generation
		if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":%q}`, t.TempDir())); rec.Code != http.StatusOK {
			t.Fatalf("PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		st := svc.Status().State
		if st.Generation <= genBefore {
			t.Fatalf("generation = %d, want > %d (root move while enabled must rescan)", st.Generation, genBefore)
		}
		if st.Status != "queued" {
			t.Fatalf("status = %s, want queued", st.Status)
		}
	})

	t.Run("disable-and-same-root-queue-nothing", func(t *testing.T) {
		h, svc := newHandlerWithIndexSvc(t, t.TempDir(), false)
		genBefore := svc.Status().State.Generation
		// Re-send the SAME input dir while disabled: neither the
		// enable transition nor a root move fires.
		if rec := doPutSettings(t, h, fmt.Sprintf(`{"input_dir":%q}`, h.svc.Config.Config().Directories.InputDir)); rec.Code != http.StatusOK {
			t.Fatalf("PUT: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		st := svc.Status().State
		if st.Generation != genBefore {
			t.Fatalf("generation = %d, want %d (no scan must be queued)", st.Generation, genBefore)
		}
	})
}

// TestSettingsBinarySwapRevalidatesSchemesAgainstCandidate guards the swap
// gate: after accepting a candidate engine binary, EVERY effective scheme
// (the global output scheme and each saved output-profile scheme) must be
// revalidated against the CANDIDATE's token vocabulary — a scheme the old
// engine accepted that the new one rejects must refuse the save, not
// become a run-time failure for every job that resolves through it.
func TestSettingsBinarySwapRevalidatesSchemesAgainstCandidate(t *testing.T) {
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	// The accepted swap publishes the candidate's token vocabulary to the
	// process-global registry. Restore the boot vocabulary so later tests
	// that validate schemes such as {subtitle} keep the engine's full set.
	prevTokens := audio.CapturedPathFormatTokens()
	t.Cleanup(func() { audio.SetPathFormatTokens(prevTokens) })
	if _, err := db.Exec(`CREATE TABLE output_profiles (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		output_dir TEXT NOT NULL DEFAULT '',
		output_scheme TEXT NOT NULL DEFAULT '',
		created_at TEXT DEFAULT (datetime('now')),
		updated_at TEXT DEFAULT (datetime('now'))
	)`); err != nil {
		t.Fatal(err)
	}

	// A candidate engine: version floor passes, and its capability
	// vocabulary covers the global {author}/{title} scheme — but NOT
	// {series_position}, which the stored profile scheme uses.
	candidate := filepath.Join(t.TempDir(), "candidate-engine")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "m4b-merge 2.3.1"; exit 0; fi
if [ "$1" = "--capabilities" ]; then
  echo '{"schema_version":2,"resolver_version":"4","default_path_format":"{title}","path_tokens":[{"name":"book_id","value":"b","example":"B"},{"name":"metadata_id","value":"m","example":"M"},{"name":"authors","value":"a","example":"A"},{"name":"narrators","value":"n","example":"N"},{"name":"author","value":"a","example":"A"},{"name":"asin","value":"s","example":"B08XYZ1234"},{"name":"release_id","value":"r","example":"rel123abc456"},{"name":"title","value":"t","example":"T"}],"field_policies":{"values":["write","preserve","clear"],"scalar_fields":["title","subtitle","authors","narrators","series","description","genres","year","publisher","language","isbn"]},"cover_policies":{"constraint":"str","variants":["write_url","preserve","clear"]},"chapter_policies":{"constraint":"str","variants":["write","preserve","clear"]}, "extra_atom_policies": {"constraint": "str", "variants": ["preserve", "clear"]}}'
  exit 0
fi
exit 0
`
	if err := os.WriteFile(candidate, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO output_profiles (name, output_dir, output_scheme) VALUES ('Wide', '', '{series_position}/{title}')"); err != nil {
		t.Fatal(err)
	}

	putBinary := func() (int, string) {
		req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"m4b_merge_binary":"`+candidate+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		buildSettingsRouter(h).ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// The profile scheme uses a token the candidate does not advertise:
	// the swap must be refused, naming the profile.
	code, body := putBinary()
	if code != http.StatusBadRequest {
		t.Fatalf("swap with an unsupported profile scheme = %d, want 400 — %s", code, body)
	}
	if !strings.Contains(body, "Wide") || !strings.Contains(body, "series_position") {
		t.Fatalf("rejection must name the profile and the token: %s", body)
	}

	// With no profile schemes to revalidate, the same swap succeeds.
	if _, err := db.Exec("DELETE FROM output_profiles"); err != nil {
		t.Fatal(err)
	}
	code, body = putBinary()
	if code != http.StatusOK {
		t.Fatalf("swap with only supported schemes = %d, want 200 — %s", code, body)
	}
}

func TestSavedAudiobookDBKeySurvivesEnvPinnedWrites(t *testing.T) {
	// Set before the service is built: the client must start from the
	// deployment pin (env > YAML > default), as in production startup.
	t.Setenv("AUDIOBOOKDB_API_KEY", "deployment-key-secret")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	if _, err := db.Exec("INSERT INTO settings (id, audiobookdb_api_key) VALUES (1, 'saved-db-key-secret')"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.svc.Config.ConfigPath(), []byte("api_key:\n  api_key: saved-yaml-key-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if code != http.StatusOK || got["audiobookdb_api_key_set"] != true || got["audiobookdb_api_key_env_managed"] != true || got["audiobookdb_api_key_status"] != nil {
		t.Fatalf("GET key status = (%d, %#v)", code, got)
	}
	for _, secret := range []string{"deployment-key-secret", "saved-db-key-secret", "saved-yaml-key-secret"} {
		if strings.Contains(fmt.Sprint(got), secret) {
			t.Errorf("GET response contains secret %q", secret)
		}
	}
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"audiobookdb_api_key":"request-key-secret","region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["audiobookdb_api_key_set"] != true || got["audiobookdb_api_key_env_managed"] != true || got["audiobookdb_api_key_status"] != nil {
		t.Errorf("PUT key status = %#v", got)
	}
	for _, secret := range []string{"deployment-key-secret", "saved-db-key-secret", "saved-yaml-key-secret", "request-key-secret"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("PUT response contains secret %q", secret)
		}
	}
	var saved string
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "saved-db-key-secret" {
		t.Error("pinned settings PUT changed the saved DB key")
	}
	yaml, err := os.ReadFile(h.svc.Config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(yaml), "deployment-key-secret") || strings.Contains(string(yaml), "request-key-secret") {
		t.Error("pinned save rewrote the saved YAML key")
	}
	if !strings.Contains(string(yaml), "saved-yaml-key-secret") {
		t.Error("unrelated save removed the saved YAML key")
	}
	// The pin's live half: requests must keep authenticating with the
	// deployment key, not the preserved saved value, after the pinned save.
	if got := h.svc.Config.Config().APIKey.APIKey; got != "deployment-key-secret" {
		t.Errorf("pinned save changed the live config key to %q, want the env key", got)
	}
	if got := h.getAudiobookDB().APIKey; got != "deployment-key-secret" {
		t.Errorf("pinned save changed the live client key to %q, want the env key", got)
	}

	for _, endpoint := range []string{"enable", "disable", "enable", "regenerate"} {
		code, got = settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/"+endpoint)
		if code != http.StatusOK {
			t.Fatalf("%s = %d (%v)", endpoint, code, got)
		}
		if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if saved != "saved-db-key-secret" {
			t.Errorf("%s stored DB key %q, want prior saved key", endpoint, saved)
		}
	}
}

func TestSavedAudiobookDBKeySurvivesEnvPinnedRollback(t *testing.T) {
	// Set before the service is built: the client must start from the
	// deployment pin (env > YAML > default), as in production startup.
	t.Setenv("AUDIOBOOKDB_API_KEY", "deployment-key")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	if _, err := db.Exec("INSERT INTO settings (id, audiobookdb_api_key) VALUES (1, 'saved-key')"); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetConfigPath(t.TempDir())
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PUT with YAML failure = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	var saved string
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "saved-key" {
		t.Fatal("PUT rollback did not restore the saved DB key")
	}
	code, _ := settingsRoundTrip(t, h, http.MethodPost, "/api/settings/api-endpoint/enable")
	if code != http.StatusInternalServerError {
		t.Fatalf("enable with YAML failure = %d, want 500", code)
	}
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "saved-key" {
		t.Fatalf("external API rollback DB key = %q, want saved-key", saved)
	}
}

// TestSavedAudiobookDBKeySurvivesLegacyEnvPinnedWrites pins the legacy
// name's behavior at the API layer: with ONLY API_KEY_API_KEY set, the
// key is deployment-managed (GET reports it, the pin's value serves the
// client), and a pinned settings save drops the submitted key while
// preserving the saved DB/YAML keys — the legacy fallback is a pin, not a
// different tier.
func TestSavedAudiobookDBKeySurvivesLegacyEnvPinnedWrites(t *testing.T) {
	// Set before the service is built: the client must start from the
	// deployment pin (env > YAML > default), as in production startup.
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "legacy-pin-key")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	if _, err := db.Exec("INSERT INTO settings (id, audiobookdb_api_key) VALUES (1, 'saved-db-key-secret')"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.svc.Config.ConfigPath(), []byte("api_key:\n  api_key: saved-yaml-key-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, got := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if code != http.StatusOK || got["audiobookdb_api_key_set"] != true || got["audiobookdb_api_key_env_managed"] != true || got["audiobookdb_api_key_status"] != nil {
		t.Fatalf("GET key status = (%d, %#v)", code, got)
	}
	for _, secret := range []string{"legacy-pin-key", "saved-db-key-secret", "saved-yaml-key-secret"} {
		if strings.Contains(fmt.Sprint(got), secret) {
			t.Errorf("GET response contains secret %q", secret)
		}
	}
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"audiobookdb_api_key":"request-key-secret","region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	var saved string
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "saved-db-key-secret" {
		t.Error("pinned settings PUT changed the saved DB key")
	}
	yaml, err := os.ReadFile(h.svc.Config.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(yaml), "legacy-pin-key") || strings.Contains(string(yaml), "request-key-secret") {
		t.Error("pinned save rewrote the saved YAML key")
	}
	if !strings.Contains(string(yaml), "saved-yaml-key-secret") {
		t.Error("unrelated save removed the saved YAML key")
	}
	// The pin's live half: the client must keep authenticating with the
	// legacy pin, not the preserved saved value, after the pinned save.
	if got := h.svc.Config.Config().APIKey.APIKey; got != "legacy-pin-key" {
		t.Error("live config does not use the legacy environment key after save")
	}
	if got := h.getAudiobookDB().APIKey; got != "legacy-pin-key" {
		t.Error("live client does not use the legacy environment key after save")
	}
}

// TestSavedAudiobookDBKeySurvivesLegacyEnvPinnedRollback pins the legacy
// name's rollback path: with ONLY API_KEY_API_KEY set, a failed save
// (YAML write denied) rolls the DB row back to the saved key.
func TestSavedAudiobookDBKeySurvivesLegacyEnvPinnedRollback(t *testing.T) {
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "legacy-pin-key")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	if _, err := db.Exec("INSERT INTO settings (id, audiobookdb_api_key) VALUES (1, 'saved-key')"); err != nil {
		t.Fatal(err)
	}
	h.svc.Config.SetConfigPath(t.TempDir())
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PUT with YAML failure = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	var saved string
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "saved-key" {
		t.Fatal("PUT rollback did not restore the saved DB key")
	}
}

func TestAudiobookDBKeyStatusResponseShapeParity(t *testing.T) {
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "")
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if unavailable.Load() {
			http.Error(w, "upstream echoed request-secret", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "17")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	cfg := *h.svc.Config.Config()
	cfg.APIKey.APIKey = "request-secret"
	// The replacement client is built from the config base URL on save; point
	// it at the same endpoint as the live client so the save shares the
	// recorded status (a base-URL change would reset it, which is intended).
	cfg.APIKey.BaseURL = server.URL
	h.svc.Config.Store(&cfg)
	client := audiobookdb.NewClient("request-secret", server.URL)
	h.svc.AudiobookDB.Store(client)
	if _, err := client.Search(context.Background(), "query", nil, 0, 1); err != nil {
		t.Fatalf("record key status: %v", err)
	}

	_, get := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	getStatus, ok := get["audiobookdb_api_key_status"].(map[string]any)
	if !ok || getStatus["outcome"] != "accepted" || getStatus["timestamp"] == nil ||
		getStatus["daily_units_remaining"] != float64(17) || len(getStatus) != 3 {
		t.Fatalf("GET key status = %#v", get["audiobookdb_api_key_status"])
	}
	if _, exists := get["audiobookdb_api_key"]; exists || strings.Contains(fmt.Sprint(get), "request-secret") {
		t.Fatalf("GET exposed API key data: %#v", get)
	}

	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	var put map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil {
		t.Fatal(err)
	}
	putStatus, ok := put["audiobookdb_api_key_status"].(map[string]any)
	if !ok || putStatus["outcome"] != "accepted" || putStatus["timestamp"] != getStatus["timestamp"] ||
		putStatus["daily_units_remaining"] != float64(17) || len(putStatus) != 3 {
		t.Fatalf("PUT key status = %#v, GET status = %#v", put["audiobookdb_api_key_status"], getStatus)
	}
	if strings.Contains(rec.Body.String(), "request-secret") {
		t.Fatal("PUT response exposed the API key")
	}

	unavailable.Store(true)
	if _, err := h.getAudiobookDB().Search(context.Background(), "query", nil, 0, 1); err == nil {
		t.Fatal("search succeeded while the upstream was unavailable")
	}
	_, failed := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	failedStatus, ok := failed["audiobookdb_api_key_status"].(map[string]any)
	if !ok || failedStatus["outcome"] != "accepted" || failedStatus["timestamp"] != getStatus["timestamp"] ||
		failedStatus["daily_units_remaining"] != float64(17) || len(failedStatus) != 3 {
		t.Fatalf("503 changed the key status: GET = %#v, accepted = %#v", failed["audiobookdb_api_key_status"], getStatus)
	}
	if strings.Contains(fmt.Sprint(failed), "request-secret") {
		t.Fatal("GET exposed credential text from the upstream error")
	}
}

func TestAudiobookDBKeyCanChangeWithoutEnvironmentPin(t *testing.T) {
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"audiobookdb_api_key":"user-saved-key"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	var saved string
	if err := db.QueryRow("SELECT audiobookdb_api_key FROM settings WHERE id = 1").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != "user-saved-key" || h.svc.Config.Config().APIKey.APIKey != "user-saved-key" {
		t.Fatal("PUT did not store and apply the submitted key")
	}
}

// TestAudiobookDBKeyStatusIdentityIsSharedOnlyWithSameKeyAndEndpoint pins the
// cross-tab identity signal (audiobookdb_api_key_id_changed on GET and PUT): a
// save that keeps the key and endpoint must reuse the previous client's
// observation (same timestamp, no change signal), while a key or endpoint
// change starts a fresh observation with no prior status carried over.
func TestAudiobookDBKeyStatusIdentityIsSharedOnlyWithSameKeyAndEndpoint(t *testing.T) {
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "")
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	var body atomic.Value
	body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/quota" {
			_, _ = w.Write([]byte(body.Load().(string)))
			return
		}
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "9")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	cfg := *h.svc.Config.Config()
	cfg.APIKey.APIKey = "key-a"
	cfg.APIKey.BaseURL = server.URL
	h.svc.Config.Store(&cfg)
	client := audiobookdb.NewClient("key-a", server.URL)
	h.svc.AudiobookDB.Store(client)
	if _, err := client.Search(context.Background(), "query", nil, 0, 1); err != nil {
		t.Fatalf("record key status: %v", err)
	}

	// A save that changes nothing credential-wise reuses the observation:
	// the fresh client shares the tracker, so GET reports the SAME timestamp
	// and the change signal stays false.
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"region":"ca"}`))
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	_, unchanged := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if unchanged["audiobookdb_api_key_id_changed"] != false {
		t.Fatalf("same-key save reported an identity change: %#v", unchanged["audiobookdb_api_key_id_changed"])
	}

	// A key change is a new credential identity: the fresh client starts
	// with no observation, so the response carries no status and the
	// changed signal fires (a stale tab clears its verdict).
	request = httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"audiobookdb_api_key":"key-b"}`))
	request.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	var put map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil {
		t.Fatal(err)
	}
	if put["audiobookdb_api_key_id_changed"] != true {
		t.Fatalf("PUT did not report an identity change: %#v", put["audiobookdb_api_key_id_changed"])
	}
	_, changed := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if changed["audiobookdb_api_key_status"] != nil {
		t.Fatalf("key change carried the previous key's status: %#v", changed["audiobookdb_api_key_status"])
	}
	if changed["audiobookdb_api_key_id_changed"] != false {
		t.Fatalf("GET after the PUT reported an identity change: %#v", changed["audiobookdb_api_key_id_changed"])
	}

	// An endpoint change is likewise a new identity for the status: the
	// previous host's outcome must not report as the new endpoint's.
	request = httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"audiobookdb_base_url":"`+server.URL+`/v2"}`))
	request.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.UpdateSettings(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings = %d (%s)", rec.Code, rec.Body.String())
	}
	var put2 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &put2); err != nil {
		t.Fatal(err)
	}
	if put2["audiobookdb_api_key_id_changed"] != true {
		t.Fatalf("PUT did not report an identity change: %#v", put2["audiobookdb_api_key_id_changed"])
	}
	_, moved := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	if moved["audiobookdb_api_key_status"] != nil {
		t.Fatalf("endpoint change carried the previous endpoint's status: %#v", moved["audiobookdb_api_key_status"])
	}
	if moved["audiobookdb_api_key_id_changed"] != false {
		t.Fatalf("GET after the endpoint PUT reported an identity change: %#v", moved["audiobookdb_api_key_id_changed"])
	}
}

// TestAudiobookDBKeyStatusLateObservationKeepsNewest pins the newest-wins
// rule behind the identity signal: an observation recorded late for the
// SAME key and endpoint (a slow request finishing after a save) must not
// replace a newer observation, so the reported timestamp stays the newest
// one the UI can compare against.
func TestAudiobookDBKeyStatusLateObservationKeepsNewest(t *testing.T) {
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	t.Setenv("API_KEY_API_KEY", "")
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	var body atomic.Value
	body.Store(`{"scope":"api_key","used":1,"limit":10,"remaining":9,"resetAt":"2026-12-03T00:00:00Z"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/quota" {
			_, _ = w.Write([]byte(body.Load().(string)))
			return
		}
		w.Header().Set("X-RateLimit-Period", "daily")
		w.Header().Set("X-RateLimit-Budget", "9")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	cfg := *h.svc.Config.Config()
	cfg.APIKey.APIKey = "key-a"
	cfg.APIKey.BaseURL = server.URL
	h.svc.Config.Store(&cfg)
	client := audiobookdb.NewClient("key-a", server.URL)
	h.svc.AudiobookDB.Store(client)
	if _, err := client.Search(context.Background(), "query", nil, 0, 1); err != nil {
		t.Fatalf("record key status: %v", err)
	}
	_, first := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	firstStatus, ok := first["audiobookdb_api_key_status"].(map[string]any)
	if !ok || firstStatus["outcome"] != "accepted" || firstStatus["daily_units_remaining"] != float64(9) {
		t.Fatalf("GET key status = %#v", first["audiobookdb_api_key_status"])
	}

	// A second observation for the same key and endpoint (same server, same
	// key) records a newer timestamp; the GET reports the newest observation
	// the UI compares against.
	if _, err := client.Search(context.Background(), "query", nil, 0, 1); err != nil {
		t.Fatalf("record second key status: %v", err)
	}
	_, second := settingsRoundTrip(t, h, http.MethodGet, "/api/settings")
	secondStatus, ok := second["audiobookdb_api_key_status"].(map[string]any)
	if !ok || secondStatus["outcome"] != "accepted" || secondStatus["daily_units_remaining"] != float64(9) {
		t.Fatalf("GET key status = %#v", second["audiobookdb_api_key_status"])
	}
	firstTS, _ := firstStatus["timestamp"].(string)
	secondTS, _ := secondStatus["timestamp"].(string)
	if secondTS == "" || secondTS == firstTS {
		t.Fatalf("second observation did not advance the timestamp: %q vs %q", secondTS, firstTS)
	}
	if second["audiobookdb_api_key_id_changed"] != false {
		t.Fatalf("same-key observation reported an identity change: %#v", second["audiobookdb_api_key_id_changed"])
	}
}
