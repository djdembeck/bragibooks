package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	_ "modernc.org/sqlite"

	"github.com/bragibooks/bragibooks/internal/api"
	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/db"
)

// newStartupTestEnv builds the startup half of main(): a migrated DB
// (schema v6), the default settings row, and a ConfigManager whose save
// target is a throwaway file — piped through the same environment the
// legacy-token migration runs against on a real upgrade.
func newStartupTestEnv(t *testing.T) (*sql.DB, *config.ConfigManager) {
	t.Helper()
	// Shared in-memory cache: file:memdb syntax, single logical DB.
	// The name is per-test so tests in this package cannot observe
	// each other's rows (the shared cache lives for the process).
	name := "startuptest-" + t.Name()
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' {
			return '_'
		}
		return r
	}, name)
	dbh, err := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() {
		if err := dbh.Close(); err != nil {
			t.Errorf("close test db: %v", err)
		}
	})
	if err := db.RunMigrations(dbh); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	if err := ensureDefaultSettings(dbh); err != nil {
		t.Fatalf("ensure default settings: %v", err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(t.TempDir() + "/config.yaml")
	return dbh, cm
}

// settingsState reads the (api_enabled, api_key_digest, legacy_token_migrated)
// triple from the row.
func settingsState(t *testing.T, dbh *sql.DB) (int, string, int) {
	t.Helper()
	var enabled int
	var digest string
	var marker int
	if err := dbh.QueryRow("SELECT api_enabled, api_key_digest, COALESCE(legacy_token_migrated, 0) FROM settings WHERE id = 1").Scan(&enabled, &digest, &marker); err != nil {
		t.Fatalf("read settings row: %v", err)
	}
	return enabled, digest, marker
}

// apiAuthRouter mounts one protected route behind the same auth middleware
// main() uses, so a test can prove which credentials the middleware
// accepts for a given (enabled, digest) live state.
func apiAuthRouter(t *testing.T, dbh *sql.DB, cm *config.ConfigManager) http.Handler {
	t.Helper()
	cfg := cm.Config()
	dbVal := new(atomic.Value)
	dbVal.Store(audiobookdb.NewClient("", cfg.APIKey.BaseURL))
	h := api.NewHandler(&api.Services{
		DB:          dbh,
		Config:      cm,
		Processor:   audio.NewProcessor(cfg.M4bMerge.Binary, cfg.Directories.OutputDir, cfg.Directories.CompletedDir, cfg.Processing.NumCPUs, cfg.Processing.PathFormat, "info", "", cfg.Directories.InputDir),
		AudiobookDB: dbVal,
	})
	r := chi.NewRouter()
	h.RegisterRoutes(r, api.RequireAdminWithState(cm.AdminAuthState))
	return r
}

func getWithAuth(t *testing.T, router http.Handler, remoteAddr, token string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/books", nil)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestLegacyTokenMigration pins the one-time cutover of
// BRAGIBOOKS_ADMIN_TOKEN into the settings-based external API key
// (finding: legacy token cutover): a fresh upgrade migrates and the
// legacy token works as the API key; a second restart never runs again;
// a user disable + restart never resurrects the token; the deployment
// pin suppresses the migration entirely.
func TestLegacyTokenMigration(t *testing.T) {
	const legacy = "legacytoken"

	// (a) Fresh upgrade: no state, no marker -> the migration seeds
	// enabled + the token's digest, and the token authenticates remote
	// requests.
	t.Run("fresh-upgrade-migrates", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, cm := newStartupTestEnv(t)

		migrated, digest, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("migration returned an error on a fresh upgrade: %v", err)
		}
		if !migrated {
			t.Fatal("migration did not apply on a fresh upgrade")
		}
		want := sha256hex(legacy)
		if digest != want {
			t.Fatalf("migrated digest = %q, want sha256(%q)", digest, legacy)
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if enabled != 1 || rowDigest != want || marker != 1 {
			t.Fatalf("row after migration = (enabled=%d, digest=%q, marker=%d), want (1, sha256(token), 1)", enabled, rowDigest, marker)
		}
		// main() swaps the live state from the migration result.
		cm.SetAPIEndpointState(true, digest)

		router := apiAuthRouter(t, dbh, cm)
		// A remote (non-LAN) client with the legacy token is admitted.
		if code := getWithAuth(t, router, "203.0.113.7:5000", legacy); code != http.StatusOK {
			t.Fatalf("remote GET with legacy token = %d, want 200", code)
		}
		// ...and the same client without a key is refused (401).
		if code := getWithAuth(t, router, "203.0.113.7:5000", ""); code != http.StatusUnauthorized {
			t.Fatalf("remote GET without key = %d, want 401", code)
		}
	})

	// (b) Second restart with the token still set in the environment:
	// the marker makes it a no-op; the first migration's digest is
	// untouched.
	t.Run("second-restart-no-respawn", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, _ := newStartupTestEnv(t)
		want := sha256hex(legacy)
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = 1, api_key_digest = ?, legacy_token_migrated = 1 WHERE id = 1", want); err != nil {
			t.Fatal(err)
		}

		migrated, digest, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("second restart returned an error: %v", err)
		}
		if migrated || digest != "" {
			t.Fatalf("second restart re-ran the migration (migrated=%v, digest=%q)", migrated, digest)
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if enabled != 1 || rowDigest != want || marker != 1 {
			t.Fatalf("row changed on second restart: (enabled=%d, digest=%q, marker=%d)", enabled, rowDigest, marker)
		}
	})

	// (c) User disable + restart: the disable clears the digest (state
	// looks fresh again), but the marker must keep the migration from
	// re-seeding the token.
	t.Run("disable-then-restart-no-resurrect", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, _ := newStartupTestEnv(t)
		// The row as the disable endpoint would have left it.
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = 0, api_key_digest = '', legacy_token_migrated = 1 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("restart post-disable returned an error: %v", err)
		}
		if migrated {
			t.Fatal("migration re-ran after a user disable — the token is resurrected")
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if enabled != 0 || rowDigest != "" || marker != 1 {
			t.Fatalf("row after restart post-disable = (enabled=%d, digest=%q, marker=%d), want (0, '', 1)", enabled, rowDigest, marker)
		}
	})

	// (e) Non-fresh upgrade (state already in the DB, marker unset):
	// the migration warns and ignores the token, but the observation
	// MUST consume the marker — otherwise a subsequent user disable
	// leaves the row reading "fresh" and the next boot re-seeds the
	// legacy token: resurrection after an explicit disable (P1).
	t.Run("nonfresh-warn-consumes-marker-disable-stays-inert", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, cm := newStartupTestEnv(t)
		// A populated row the user already manages: a different digest,
		// not the legacy token's.
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = 1, api_key_digest = ? WHERE id = 1", sha256hex("preexistingkey")); err != nil {
			t.Fatal(err)
		}
		const sentinelTS = "2020-01-02 03:04:05"
		if _, err := dbh.Exec("UPDATE settings SET created_at = ? WHERE id = 1", sentinelTS); err != nil {
			t.Fatal(err)
		}
		createdAtBefore := sentinelTS

		// Restart 1: warn-and-ignore; the marker flip must persist.
		migrated, digest, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("non-fresh observation returned an error: %v", err)
		}
		if migrated || digest != "" {
			t.Fatalf("migration seeded on a non-fresh row (migrated=%v, digest=%q)", migrated, digest)
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if marker != 1 {
			t.Fatalf("marker not consumed on the non-fresh warn path: (enabled=%d, digest=%q, marker=%d), want marker=1", enabled, rowDigest, marker)
		}
		if enabled != 1 || rowDigest != sha256hex("preexistingkey") {
			t.Fatalf("row state clobbered by the marker flip: (enabled=%d, digest=%q), want (1, sha256(preexistingkey))", enabled, rowDigest)
		}
		var createdAt string
		if err := dbh.QueryRow("SELECT created_at FROM settings WHERE id = 1").Scan(&createdAt); err != nil {
			t.Fatal(err)
		}
		if createdAt != createdAtBefore {
			t.Errorf("marker write reset created_at: %q -> %q", createdAtBefore, createdAt)
		}

		// The user then explicitly disables the API; the disable clears
		// the digest, so the row reads exactly like a fresh state.
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = 0, api_key_digest = '' WHERE id = 1"); err != nil {
			t.Fatal(err)
		}

		// Restart 2: NO re-seed; the legacy token stays inert.
		migrated, digest, err = migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("restart 2 returned an error: %v", err)
		}
		if migrated || digest != "" {
			t.Fatalf("legacy token re-seeded after an explicit disable (migrated=%v, digest=%q) — resurrection", migrated, digest)
		}
		enabled, rowDigest, marker = settingsState(t, dbh)
		if enabled != 0 || rowDigest != "" || marker != 1 {
			t.Fatalf("row after restart post-disable = (enabled=%d, digest=%q, marker=%d), want (0, '', 1)", enabled, rowDigest, marker)
		}
		// main() would have kept the live state from the migration's
		// (false, "") result: the endpoint is off, so even a client
		// presenting the legacy token is refused.
		cm.SetAPIEndpointState(false, "")
		router := apiAuthRouter(t, dbh, cm)
		if code := getWithAuth(t, router, "203.0.113.7:5000", legacy); code != http.StatusForbidden {
			t.Fatalf("remote GET with resurrected legacy token = %d, want 403 (endpoint disabled)", code)
		}
	})

	// (d) Deployment pin present: the deployment manages the flag — the
	// legacy var is ignored even on a fresh state. The observation still
	// consumes the marker (it can never seed under the pin), so a pin
	// removed later faces an already-consumed row: no re-seed.
	t.Run("pin-suppresses-migration", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		t.Setenv("SERVER_API_ENDPOINT_ENABLED", "true")
		dbh, _ := newStartupTestEnv(t)

		const sentinelTS = "2020-01-02 03:04:05"
		if _, err := dbh.Exec("UPDATE settings SET created_at = ? WHERE id = 1", sentinelTS); err != nil {
			t.Fatal(err)
		}

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("first observation under the pin returned an error: %v", err)
		}
		if migrated {
			t.Fatal("migration applied while the deployment pin is set")
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if enabled != 0 || rowDigest != "" || marker != 1 {
			t.Fatalf("row after first observation under the pin = (enabled=%d, digest=%q, marker=%d), want (0, '', 1) — state unchanged, marker consumed", enabled, rowDigest, marker)
		}
		var updatedAt1 string
		if err := dbh.QueryRow("SELECT updated_at FROM settings WHERE id = 1").Scan(&updatedAt1); err != nil {
			t.Fatal(err)
		}

		// The pin path consumes the marker on EVERY boot while the pin
		// is present; once the marker is set the second boot must be a
		// pure no-op — no row rewrite, no updated_at churn.
		migrated, _, err = migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("second boot under the pin returned an error: %v", err)
		}
		if migrated {
			t.Fatal("second boot under the pin ran the migration")
		}
		var createdAt, updatedAt2 string
		if err := dbh.QueryRow("SELECT created_at, updated_at FROM settings WHERE id = 1").Scan(&createdAt, &updatedAt2); err != nil {
			t.Fatal(err)
		}
		if createdAt != sentinelTS {
			t.Errorf("pin boot reset created_at: %q -> %q", sentinelTS, createdAt)
		}
		if updatedAt2 != updatedAt1 {
			t.Errorf("pin boot rewrote the row after the marker was consumed: updated_at %q -> %q", updatedAt1, updatedAt2)
		}
	})

	// (f) Pin removed on a later boot: the marker was already consumed
	// while the pin was set (condition (d)'s row), so the state stays
	// fresh-looking but unconsumed — no re-seed, the token is inert.
	t.Run("pin-removed-later-no-reseed", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, _ := newStartupTestEnv(t)
		// The row as (d)'s pin-observation bootstrap left it: marker
		// consumed, state untouched.
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = 0, api_key_digest = '', legacy_token_migrated = 1 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("pin-removed restart returned an error: %v", err)
		}
		if migrated {
			t.Fatal("token seeded after the pin was removed — the marker was already consumed")
		}
		enabled, rowDigest, marker := settingsState(t, dbh)
		if enabled != 0 || rowDigest != "" || marker != 1 {
			t.Fatalf("row after pin removal = (enabled=%d, digest=%q, marker=%d), want (0, '', 1)", enabled, rowDigest, marker)
		}
	})

	// (g) A failed marker-consumption write must fail closed — the
	// migration returns a fatal error so main() aborts startup. It does
	// NOT log-and-continue: continuing would leave the marker unset, and
	// a later user disable (or pin removal) would read as fresh and the
	// legacy token would re-seed on the next boot (finding: legacy token
	// cutover, P1). The broken DB layer is modelled by a read-only
	// connection: every observation-path read succeeds, the INSERT OR
	// REPLACE write fails.
	t.Run("marker-write-failure-aborts-startup", func(t *testing.T) {
		tmpPath := filepath.Join(t.TempDir(), "legacy.sqlite3")
		writable, err := sql.Open("sqlite", tmpPath)
		if err != nil {
			t.Fatalf("open writable test db: %v", err)
		}
		defer func() {
			if err := writable.Close(); err != nil {
				t.Errorf("close writable test db: %v", err)
			}
		}()
		if err := db.RunMigrations(writable); err != nil {
			t.Fatalf("run migrations: %v", err)
		}
		if err := ensureDefaultSettings(writable); err != nil {
			t.Fatalf("ensure default settings: %v", err)
		}
		// A non-fresh row: state present, marker unset — first
		// observation would consume the marker.
		if _, err := writable.Exec("UPDATE settings SET api_enabled = 1, api_key_digest = ? WHERE id = 1", sha256hex("preexistingkey")); err != nil {
			t.Fatal(err)
		}

		readonly, err := sql.Open("sqlite", "file:"+tmpPath+"?mode=ro")
		if err != nil {
			t.Fatalf("open read-only test db: %v", err)
		}
		defer func() {
			if err := readonly.Close(); err != nil {
				t.Errorf("close read-only test db: %v", err)
			}
		}()

		t.Run("non-fresh-observation", func(t *testing.T) {
			t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
			migrated, _, migErr := migrateLegacyAdminToken(readonly)
			if migrated {
				t.Fatal("migration seeded despite the marker write failing")
			}
			if migErr == nil {
				t.Fatal("marker write failed but no fatal error returned — startup would continue with the token un-marked")
			}
		})

		t.Run("pin-observation", func(t *testing.T) {
			t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
			t.Setenv("SERVER_API_ENDPOINT_ENABLED", "true")
			migrated, _, migErr := migrateLegacyAdminToken(readonly)
			if migrated {
				t.Fatal("migration seeded under the pin despite the marker write failing")
			}
			if migErr == nil {
				t.Fatal("pin-path marker write failed but no fatal error returned — startup would continue with the token un-marked")
			}
		})
	})
}

// TestLegacyTokenMigrationIgnoresWhitespacePaddedTokens guards the
// TrimSpace on the env value: a padded token is migrated under its
// trimmed value (the same value the client presents).
func TestLegacyTokenMigrationTrimsToken(t *testing.T) {
	t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", "  legacytoken  ")
	dbh, _ := newStartupTestEnv(t)
	migrated, digest, err := migrateLegacyAdminToken(dbh)
	if !migrated || err != nil {
		t.Fatalf("padded token did not migrate (migrated=%v, err=%v)", migrated, err)
	}
	if digest != sha256hex("legacytoken") {
		t.Fatalf("digest = %q, want sha256(trimmed token)", digest)
	}
}

// TestDigestPresent pins the warning-helper's non-leaking rendering.
func TestDigestPresent(t *testing.T) {
	if got := digestPresent(""); got != "empty" {
		t.Errorf("digestPresent(\"\") = %q, want \"empty\"", got)
	}
	if got := digestPresent(strings.Repeat("ab", 32)); got != "present" {
		t.Errorf("digestPresent(digest) = %q, want \"present\"", got)
	}
}

// TestExternalAPIStatusLine pins the exact startup line each external-API
// state selects: disabled → the loopback/LAN line; enabled with a key
// digest → the authorized line; enabled without a key → the
// reissue-directing line.
func TestExternalAPIStatusLine(t *testing.T) {
	const digest = "1122222222222222222222222222222222222222222222222222222222222222"

	tests := []struct {
		name  string
		state config.AdminAuthState
		want  string
	}{
		{"enabled-with-key", config.AdminAuthState{Enabled: true, KeyDigest: digest},
			"External API enabled — remote access authorized with API key; LAN access unchanged."},
		{"enabled-without-key", config.AdminAuthState{Enabled: true, KeyDigest: ""},
			"External API enabled via env but no key exists — open Settings → External API → Reissue key to mint one for remote clients."},
		{"disabled", config.AdminAuthState{Enabled: false, KeyDigest: digest},
			"External API disabled — loopback/LAN access only."},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := externalAPIStatusLine(tc.state); got != tc.want {
				t.Errorf("externalAPIStatusLine(%+v) = %q, want %q", tc.state, got, tc.want)
			}
		})
	}
}

// TestLoadSettingsFromDBRestoresAPIState pins the restart restoration in
// loadSettingsFromDB: the stored digest has no deployment source and is
// ALWAYS restored from the DB row (a lost digest would kill the key on
// every restart); the enabled flag follows the usual YAML/env gate — a
// deployment pin wins over the stored state, and without a pin the stored
// state is restored.
func TestLoadSettingsFromDBRestoresAPIState(t *testing.T) {
	const digest = "1122222222222222222222222222222222222222222222222222222222222222"

	tests := []struct {
		name        string
		envPin      string // value for SERVER_API_ENDPOINT_ENABLED; "" = unset
		rowEnabled  int
		rowDigest   string
		wantEnabled bool
	}{
		// (a) Unpinned: the stored enabled state is restored.
		{"unpinned-restores-enabled-state", "", 1, digest, true},
		// (b) Pin present: the pin governs ONLY the flag — it pins the
		// state to true over a stored disabled row, and the digest still
		// comes from the DB row.
		{"pin-pins-flag-digest-still-restored", "true", 0, digest, true},
		// (c) No pin, DB says enabled: restored.
		{"no-pin-db-enabled-restored", "", 1, digest, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envPin != "" {
				t.Setenv("SERVER_API_ENDPOINT_ENABLED", tc.envPin)
			}
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec("UPDATE settings SET api_enabled = ?, api_key_digest = ? WHERE id = 1", tc.rowEnabled, tc.rowDigest); err != nil {
				t.Fatal(err)
			}

			loadSettingsFromDB(dbh, cm)

			apiState := cm.Config().Server.APIEndpoint
			if apiState.Enabled != tc.wantEnabled {
				t.Fatalf("Enabled = %v, want %v (pin=governs flag only, DB governs state)", apiState.Enabled, tc.wantEnabled)
			}
			if apiState.KeyDigest != tc.rowDigest {
				t.Fatalf("KeyDigest = %q, want the DB row's digest restored", apiState.KeyDigest)
			}
		})
	}
}

// TestLoadSettingsFromDBIndexingEnabledGate pins the on-only env gate in
// loadSettingsFromDB: only a true value of DIRECTORIES_INDEXING_ENABLED
// force-enables; ANY other value — including "false" — must fall through
// to the persisted setting (a non-true pin that skipped the DB row would
// override a saved true on every restart).
func TestLoadSettingsFromDBIndexingEnabledGate(t *testing.T) {
	tests := []struct {
		name  string
		env   string // "" = unset
		saved int
		want  bool
	}{
		// (a) Unset: the stored setting is restored.
		{"unset-stored-enabled", "", 1, true},
		// (b) The reported bug: env=false must NOT pin disabled over a
		// saved true.
		{"env-false-stored-enabled", "false", 1, true},
		// (c) env=false with no saved value: default disabled.
		{"env-false-stored-disabled", "false", 0, false},
		// (d) Non-true value is case-insensitively non-true: same
		// fall-through.
		{"env-false-case-insensitive-stored-enabled", "FALSE", 1, true},
		// (e) Only a true value force-enables over a saved disabled row.
		{"env-true-stored-disabled", "true", 0, true},
		// (f) The pin is EXACT "true": an uppercase variant is not a pin,
		// so a saved disabled row stays disabled (no case-insensitive
		// match, unlike the false case in (d) which also fell through).
		{"env-true-uppercase-stored-disabled", "TRUE", 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("DIRECTORIES_INDEXING_ENABLED", tc.env)
			}
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec("UPDATE settings SET indexing_enabled = ? WHERE id = 1", tc.saved); err != nil {
				t.Fatal(err)
			}

			loadSettingsFromDB(dbh, cm)

			if got := cm.Config().Directories.IndexingEnabled; got != tc.want {
				t.Fatalf("IndexingEnabled = %v, want %v (only a true env value pins; anything else falls through to the stored row)", got, tc.want)
			}
		})
	}
}

// TestLoadSettingsFromDBOutputIndexingEnabledGate keeps the output index
// preference independent from the input index and verifies its exact on-only
// deployment pin.
func TestLoadSettingsFromDBOutputIndexingEnabledGate(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		saved int
		want  bool
	}{
		{"stored-enabled", "", 1, true},
		{"env-false-keeps-stored", "false", 1, true},
		{"env-true-enables", "true", 0, true},
		{"uppercase-is-not-pin", "TRUE", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DIRECTORIES_OUTPUT_INDEXING_ENABLED", tc.env)
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec("UPDATE settings SET output_indexing_enabled = ? WHERE id = 1", tc.saved); err != nil {
				t.Fatal(err)
			}
			loadSettingsFromDB(dbh, cm)
			if got := cm.Config().Directories.OutputIndexingEnabled; got != tc.want {
				t.Fatalf("OutputIndexingEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLoadSettingsFromDBMetadataFieldsNullKeepsDefault guards the corrupt-
// row rule in loadSettingsFromDB: a stored `null` unmarshals to a nil
// slice WITHOUT a JSON error, and taking its address would make it a
// non-nil pointer — the "explicit write-nothing" selection — collapsing a
// corrupt row into a durable preserve-everything default. `null` must be
// rejected like invalid JSON: the default selection stands.
func TestLoadSettingsFromDBMetadataFieldsNullKeepsDefault(t *testing.T) {
	for name, stored := range map[string]string{
		"json null":      "null",
		"invalid json":   "not-json",
		"explicit empty": "[]",
	} {
		t.Run(name, func(t *testing.T) {
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec("UPDATE settings SET metadata_fields = ? WHERE id = 1", stored); err != nil {
				t.Fatal(err)
			}
			loadSettingsFromDB(dbh, cm)
			got := cm.Config().Processing.MetadataFields
			switch name {
			case "explicit empty":
				// A valid `[]` IS the explicit write-nothing selection.
				if got == nil || len(*got) != 0 {
					t.Fatalf("MetadataFields = %v, want a non-nil empty slice", got)
				}
			default:
				// `null` and invalid JSON keep the default (nil =
				// all-supported-available), never a non-nil slice.
				if got != nil {
					t.Fatalf("MetadataFields = %v, want nil (the default)", *got)
				}
			}
		})
	}
}

// TestLegacyTokenMigrationFreshSeedWriteFailure pins the fresh-path fail-
// closed rule (the read-only failure subtest for the observation path,
// extended to the seed): with the legacy var set and the settings row in
// its FRESH state (enabled=0, empty digest, unconsumed marker — exactly
// what ensureDefaultSettings creates), a write-denied DB makes the
// migration return a fatal error and persist nothing. main() fatals on
// that error; a partial seed (enabled=1 with the marker, enabled=1 with
// the marker unconsumed) would be exactly the resurrectable state this
// test must rule out.
func TestLegacyTokenMigrationFreshSeedWriteFailure(t *testing.T) {
	const legacy = "legacytoken"
	t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)

	tmpPath := filepath.Join(t.TempDir(), "fresh.sqlite3")
	writable, err := sql.Open("sqlite", tmpPath)
	if err != nil {
		t.Fatalf("open writable test db: %v", err)
	}
	defer func() {
		if err := writable.Close(); err != nil {
			t.Errorf("close writable test db: %v", err)
		}
	}()
	if err := db.RunMigrations(writable); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	// The default row IS the fresh state the seed writes into.
	if err := ensureDefaultSettings(writable); err != nil {
		t.Fatalf("ensure default settings: %v", err)
	}

	readonly, err := sql.Open("sqlite", "file:"+tmpPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open read-only test db: %v", err)
	}
	defer func() {
		if err := readonly.Close(); err != nil {
			t.Errorf("close read-only test db: %v", err)
		}
	}()

	migrated, digest, migErr := migrateLegacyAdminToken(readonly)
	if migrated || digest != "" {
		t.Fatalf("migration seeded despite the seed write failing (migrated=%v, digest=%q)", migrated, digest)
	}
	if migErr == nil {
		t.Fatal("fresh seed write failed but no fatal error returned — startup would continue with the token unseeded")
	}

	// Nothing partial persisted: the row stays in its exact fresh state —
	// no enabled flag, no digest, no unconsumed-marker half-state.
	enabled, rowDigest, marker := settingsState(t, readonly)
	if enabled != 0 || rowDigest != "" || marker != 0 {
		t.Fatalf("partial state persisted on a failed fresh seed: (enabled=%d, digest=%q, marker=%d), want (0, '', 0)", enabled, rowDigest, marker)
	}
}

// TestStartupSettingsRowRewritesPreserveIndexingEnabled pins the
// whole-row carry-through in every legacy-token startup flow that
// REWRITES the settings row (fresh seed, observation marker-consumption):
// a saved indexing_enabled=1 must survive, not be reset to the column
// DEFAULT 0 that a rewrite forgetting the column would write.
func TestStartupSettingsRowRewritesPreserveIndexingEnabled(t *testing.T) {
	const legacy = "legacytoken"

	seed := func(t *testing.T, enabled int, digest string, marker int) *sql.DB {
		t.Helper()
		dbh, _ := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET indexing_enabled = 1, output_indexing_enabled = 1 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		if _, err := dbh.Exec("UPDATE settings SET api_enabled = ?, api_key_digest = ?, legacy_token_migrated = ? WHERE id = 1",
			enabled, digest, marker); err != nil {
			t.Fatal(err)
		}
		return dbh
	}

	assertEnabled := func(t *testing.T, dbh *sql.DB) {
		t.Helper()
		var enabled, outputEnabled int
		if err := dbh.QueryRow("SELECT indexing_enabled, output_indexing_enabled FROM settings WHERE id = 1").Scan(&enabled, &outputEnabled); err != nil {
			t.Fatal(err)
		}
		if enabled != 1 {
			t.Fatalf("indexing_enabled = %d after startup rewrite, want 1 (whole-row rewrite reset the opt-in)", enabled)
		}
		if outputEnabled != 1 {
			t.Fatalf("output_indexing_enabled = %d after startup rewrite, want 1 (whole-row rewrite reset the opt-in)", outputEnabled)
		}
	}

	t.Run("fresh-seed-rewrite", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh := seed(t, 0, "", 0)

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("fresh seed returned an error: %v", err)
		}
		if !migrated {
			t.Fatal("fresh seed did not migrate — the rewrite path was not exercised")
		}
		assertEnabled(t, dbh)
	})

	t.Run("observation-marker-consumption-rewrite", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		// A populated row (api state present, marker unconsumed): the
		// observation consumes the marker, rewriting the whole row.
		dbh := seed(t, 1, sha256hex("preexistingkey"), 0)

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("observation returned an error: %v", err)
		}
		if migrated {
			t.Fatal("observation seeded the token — wrong path")
		}
		if _, _, marker := settingsState(t, dbh); marker != 1 {
			t.Fatalf("marker = %d after observation, want 1 (rewrite path not exercised)", marker)
		}
		assertEnabled(t, dbh)
	})

	t.Run("no-rewrite-noop", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		// Marker already consumed: the observation is a no-op (no write).
		dbh := seed(t, 1, sha256hex("preexistingkey"), 1)

		if migrated, _, err := migrateLegacyAdminToken(dbh); err != nil || migrated {
			t.Fatalf("no-op path migrated=%v err=%v", migrated, err)
		}
		assertEnabled(t, dbh)
	})

	t.Run("fresh-seed-rewrite-preserves-metadata-prefs", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		dbh, _ := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET metadata_upstream_only = ?, metadata_extra_atoms = ?, api_enabled = 0, api_key_digest = '', legacy_token_migrated = 0 WHERE id = 1",
			"false", "clear"); err != nil {
			t.Fatal(err)
		}

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("fresh seed returned an error: %v", err)
		}
		if !migrated {
			t.Fatal("fresh seed did not migrate — the rewrite path was not exercised")
		}
		var upstream, extra string
		if err := dbh.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&upstream, &extra); err != nil {
			t.Fatal(err)
		}
		if upstream != "false" || extra != "clear" {
			t.Fatalf("metadata prefs after fresh-seed rewrite = (%q, %q), want (\"false\", \"clear\") — the row rewrite reset them", upstream, extra)
		}
	})

	t.Run("observation-marker-consumption-preserves-metadata-prefs", func(t *testing.T) {
		t.Setenv("BRAGIBOOKS_ADMIN_TOKEN", legacy)
		// A populated row (api state present, marker unconsumed): the
		// observation consumes the marker, rewriting the whole row.
		dbh, _ := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET metadata_upstream_only = ?, metadata_extra_atoms = ?, api_enabled = 1, api_key_digest = ?, legacy_token_migrated = 0 WHERE id = 1",
			"true", "clear", sha256hex("preexistingkey")); err != nil {
			t.Fatal(err)
		}

		migrated, _, err := migrateLegacyAdminToken(dbh)
		if err != nil {
			t.Fatalf("observation returned an error: %v", err)
		}
		if migrated {
			t.Fatal("observation seeded the token — wrong path")
		}
		var upstream, extra string
		if err := dbh.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&upstream, &extra); err != nil {
			t.Fatal(err)
		}
		if upstream != "true" || extra != "clear" {
			t.Fatalf("metadata prefs after observation rewrite = (%q, %q), want (\"true\", \"clear\") — the row rewrite reset them", upstream, extra)
		}
	})
}

// TestLoadSettingsFromFileMode pins the output file mode loader (#523):
// the stored value is restored from the DB row when no deployment source
// stands above it (the standard gate), and an invalid env value is
// passed through verbatim — the boot validation in main() is the single
// gate that refuses it, so the loader must not silently normalize. The
// env var is read at ConfigManager construction (loadWith), so each env
// case builds a fresh environment with the var already set.
func TestLoadSettingsFromFileMode(t *testing.T) {
	t.Run("db-restore", func(t *testing.T) {
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET file_mode = 'move' WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.FileMode; got != "move" {
			t.Fatalf("FileMode = %q, want the DB row's 'move'", got)
		}
	})

	t.Run("env-pins-over-row", func(t *testing.T) {
		t.Setenv("PROCESSING_FILE_MODE", "hardlink")
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET file_mode = 'move' WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.FileMode; got != "hardlink" {
			t.Fatalf("FileMode = %q, want the env pin's 'hardlink'", got)
		}
	})

	t.Run("invalid-env-passes-through", func(t *testing.T) {
		t.Setenv("PROCESSING_FILE_MODE", "bogus")
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET file_mode = 'move' WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.FileMode; got != "bogus" {
			t.Fatalf("FileMode = %q, want 'bogus' (pass-through — boot validation is the gate)", got)
		}
	})
}

// TestLoadSettingsFromFileModeYAMLOverride pins the YAML gate: a
// processing.file_mode key in the config file outranks the DB row.
func TestLoadSettingsFromFileModeYAMLOverride(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("processing:\n  file_mode: symlink\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbh, cm := newStartupTestEnv(t)
	cm.SetConfigPath(yamlPath)
	// Reload from the file so the YAML key lands in the live config and
	// the yamlKeys set (the DB row is seeded AFTER the load, so the gate
	// must come from the file, not the row).
	if _, err := cm.LoadFrom(yamlPath); err != nil {
		t.Fatalf("load YAML: %v", err)
	}
	if _, err := dbh.Exec("UPDATE settings SET file_mode = 'move' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}

	loadSettingsFromDB(dbh, cm)
	if got := cm.Config().Processing.FileMode; got != "symlink" {
		t.Fatalf("FileMode = %q, want the YAML key's 'symlink'", got)
	}
}

// TestLoadSettingsFromOutputCodecAndBitrate pins the startup loader for the
// native-USAC output settings: the stored row restores when no deployment
// source stands above it, and a non-empty env pin suppresses the row.
func TestLoadSettingsFromOutputCodecAndBitrate(t *testing.T) {
	t.Run("db-restore", func(t *testing.T) {
		t.Setenv("PROCESSING_OUTPUT_CODEC", "")
		t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET output_codec = 'usac', output_bitrate_kbps = 96 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.OutputCodec; got != "usac" {
			t.Fatalf("OutputCodec = %q, want the DB row's 'usac'", got)
		}
		if got := cm.Config().Processing.OutputBitrateKbps; got == nil || *got != 96 {
			t.Fatalf("OutputBitrateKbps = %v, want the DB row's 96", got)
		}
	})

	t.Run("env-pins-over-row", func(t *testing.T) {
		t.Setenv("PROCESSING_OUTPUT_CODEC", "match")
		t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "128")
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET output_codec = 'usac', output_bitrate_kbps = 96 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.OutputCodec; got != "match" {
			t.Fatalf("OutputCodec = %q, want the env pin's 'match'", got)
		}
		if got := cm.Config().Processing.OutputBitrateKbps; got == nil || *got != 128 {
			t.Fatalf("OutputBitrateKbps = %v, want the env pin's 128", got)
		}
	})

	t.Run("null-bitrate-stays-unset", func(t *testing.T) {
		t.Setenv("PROCESSING_OUTPUT_CODEC", "")
		t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
		dbh, cm := newStartupTestEnv(t)
		if _, err := dbh.Exec("UPDATE settings SET output_codec = 'auto', output_bitrate_kbps = NULL WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		loadSettingsFromDB(dbh, cm)
		if got := cm.Config().Processing.OutputBitrateKbps; got != nil {
			t.Fatalf("OutputBitrateKbps = %v, want nil for a NULL row", got)
		}
	})
}

func TestLoadSettingsFromOutputCodecYAMLOverride(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("processing:\n  output_codec: match\n  output_bitrate_kbps: 64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbh, cm := newStartupTestEnv(t)
	cm.SetConfigPath(yamlPath)
	if _, err := cm.LoadFrom(yamlPath); err != nil {
		t.Fatalf("load YAML: %v", err)
	}
	if _, err := dbh.Exec("UPDATE settings SET output_codec = 'usac', output_bitrate_kbps = 96 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	loadSettingsFromDB(dbh, cm)
	if got := cm.Config().Processing.OutputCodec; got != "match" {
		t.Fatalf("OutputCodec = %q, want the YAML key's 'match'", got)
	}
	if got := cm.Config().Processing.OutputBitrateKbps; got == nil || *got != 64 {
		t.Fatalf("OutputBitrateKbps = %v, want the YAML key's 64", got)
	}
}

func TestLoadAudiobookDBKeyPrecedenceAfterPinnedWrite(t *testing.T) {
	for _, tc := range []struct {
		name, yamlContent, dbKey, want string
	}{
		{name: "preserved YAML key", yamlContent: "api_key:\n  api_key: yaml-saved-key\n", dbKey: "db-saved-key", want: "yaml-saved-key"},
		{name: "preserved DB key without YAML key", yamlContent: "processing:\n  num_cpus: 1\n", dbKey: "db-saved-key", want: "db-saved-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("API_KEY_API_KEY", "")
			t.Setenv("AUDIOBOOKDB_API_KEY", "")
			dbh, cm := newStartupTestEnv(t)
			yamlPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(yamlPath, []byte(tc.yamlContent), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := cm.LoadFrom(yamlPath); err != nil {
				t.Fatalf("load YAML: %v", err)
			}
			if _, err := dbh.Exec("UPDATE settings SET audiobookdb_api_key = ? WHERE id = 1", tc.dbKey); err != nil {
				t.Fatal(err)
			}
			loadSettingsFromDB(dbh, cm)
			if got := cm.Config().APIKey.APIKey; got != tc.want {
				t.Fatalf("startup API key = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLoadAudiobookDBKeyEnvPrecedence pins the startup precedence for the
// deployment key pin across both env names: the preferred
// AUDIOBOOKDB_API_KEY wins when both are set, the legacy API_KEY_API_KEY
// stands alone, and ANY pin suppresses the DB row (the gate reads
// APIKeyEnvManaged, so the legacy name pins too).
func TestLoadAudiobookDBKeyEnvPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, newEnv, legacyEnv, want string
	}{
		{"new-only", "new-env-key", "", "new-env-key"},
		{"legacy-only", "", "legacy-env-key", "legacy-env-key"},
		{"both-set-new-wins", "new-env-key", "legacy-env-key", "new-env-key"},
		{"new-empty-falls-back-to-legacy", "", "legacy-env-key", "legacy-env-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUDIOBOOKDB_API_KEY", tc.newEnv)
			t.Setenv("API_KEY_API_KEY", tc.legacyEnv)
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec("UPDATE settings SET audiobookdb_api_key = ? WHERE id = 1", "db-saved-key"); err != nil {
				t.Fatal(err)
			}
			loadSettingsFromDB(dbh, cm)
			if got := cm.Config().APIKey.APIKey; got != tc.want {
				t.Fatalf("startup API key = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLoadAudiobookDBKeyDBRecoveryOnRestart pins the pin-less restart
// recovery: a key saved to the settings row (the durable store) is
// restored into the live config at the next startup when no deployment pin
// stands above it and the YAML file does not manage the key — a lost
// recovery would kill a user-saved key on every restart.
func TestLoadAudiobookDBKeyDBRecoveryOnRestart(t *testing.T) {
	t.Setenv("API_KEY_API_KEY", "")
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	dbh, cm := newStartupTestEnv(t)
	// The user-saved key in the durable store.
	if _, err := dbh.Exec("UPDATE settings SET audiobookdb_api_key = ? WHERE id = 1", "user-saved-key"); err != nil {
		t.Fatal(err)
	}
	// A config file that does NOT manage the key: its other settings must
	// not shadow the saved key.
	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("processing:\n  num_cpus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cm.LoadFrom(yamlPath); err != nil {
		t.Fatalf("load YAML: %v", err)
	}
	loadSettingsFromDB(dbh, cm)
	if got := cm.Config().APIKey.APIKey; got != "user-saved-key" {
		t.Fatalf("restart recovery API key = %q, want user-saved-key", got)
	}
}

// TestLoadSettingsFromDBRegionNormalizationEnvExclusion pins that the
// region-normalization keys are excluded from the env path entirely: BOTH a
// valid and a malformed REGION_NORMALIZATION_ENABLED /
// REGION_NORMALIZATION_AUDNEXUS_BASE_URL env value leave the loaded settings
// equal to the DB values and do not affect unrelated YAML keys. The DB row
// and YAML file are the sole readers; no env lookup is performed.
func TestLoadSettingsFromDBRegionNormalizationEnvExclusion(t *testing.T) {
	tests := []struct {
		name        string
		envEnabled  string // value for REGION_NORMALIZATION_ENABLED; "" = unset
		envBaseURL  string // value for REGION_NORMALIZATION_AUDNEXUS_BASE_URL; "" = unset
		dbEnabled   int
		dbBaseURL   string
		wantEnabled bool
		wantBaseURL string
	}{
		// (a) No env: the stored DB values are restored.
		{"no-env-restores-db", "", "", 1, "https://db.example.test", true, "https://db.example.test"},
		// (b) A VALID env value must NOT override the DB row (the keys are
		// excluded from the env path).
		{"valid-env-ignored", "true", "https://env.example.test", 0, "https://db.example.test", false, "https://db.example.test"},
		// (c) A MALFORMED env value must NOT affect the loaded settings and
		// must not fail the config load.
		{"malformed-env-ignored", "not-a-bool", "::::invalid::::", 1, "https://db.example.test", true, "https://db.example.test"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envEnabled != "" {
				t.Setenv("REGION_NORMALIZATION_ENABLED", tc.envEnabled)
			}
			if tc.envBaseURL != "" {
				t.Setenv("REGION_NORMALIZATION_AUDNEXUS_BASE_URL", tc.envBaseURL)
			}
			dbh, cm := newStartupTestEnv(t)
			if _, err := dbh.Exec(
				"UPDATE settings SET region_normalization_enabled = ?, audnexus_base_url = ? WHERE id = 1",
				tc.dbEnabled, tc.dbBaseURL,
			); err != nil {
				t.Fatal(err)
			}

			loadSettingsFromDB(dbh, cm)

			got := cm.Config().RegionNormalization
			if got.Enabled != tc.wantEnabled {
				t.Fatalf("Enabled = %v, want %v (env must be excluded; DB governs)", got.Enabled, tc.wantEnabled)
			}
			if got.AudnexusBaseURL != tc.wantBaseURL {
				t.Fatalf("AudnexusBaseURL = %q, want %q (env must be excluded; DB governs)", got.AudnexusBaseURL, tc.wantBaseURL)
			}
		})
	}
}
