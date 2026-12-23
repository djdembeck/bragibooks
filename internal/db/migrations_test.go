package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// testMigrations is a forced-failure suite used only by this test: v1
// creates a table, and v2 halves its columns (the second statement on the
// same table makes a prior fixpoint impossible; v3 is a bare ADD COLUMN to
// exercise the column guard).
var testMigrations = []migration{
	{version: 1,
		sql: `CREATE TABLE itest (
			id INTEGER PRIMARY KEY,
			a TEXT,
			b TEXT,
			c TEXT
		);
		CREATE INDEX idx_itest_a ON itest(a);`,
	},
	{version: 2,
		sql: `ALTER TABLE itest ADD COLUMN d TEXT DEFAULT '';`,
	},
	{version: 3,
		sql: `ALTER TABLE itest ADD COLUMN e TEXT DEFAULT '';`,
	},
}

// TestRunMigrationsRealShape runs the production migration list on a fresh
// DB and asserts the resulting table shapes, so a schema change always has
// to be reflected here. It runs before the tests below that swap the
// package's `migrations` var (in-file order), so it must not be moved after
// them.
func TestRunMigrationsRealShape(t *testing.T) {
	if len(migrations) < 11 {
		t.Fatalf("migrations = %d entries, want the production migrations (run before the test var mutations)", len(migrations))
	}
	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d", n, len(migrations))
	}
	if !hasColumn(t, db, "settings", "api_enabled") {
		t.Error("settings.api_enabled missing after v5")
	}
	if !hasColumn(t, db, "settings", "api_key_digest") {
		t.Error("settings.api_key_digest missing after v5")
	}
	if !hasColumn(t, db, "settings", "legacy_token_migrated") {
		t.Error("settings.legacy_token_migrated missing after v6")
	}
	if !hasColumn(t, db, "settings", "output_codec") {
		t.Error("settings.output_codec missing after v35")
	}
	if !hasColumn(t, db, "settings", "output_bitrate_kbps") {
		t.Error("settings.output_bitrate_kbps missing after v35")
	}
	if hasColumn(t, db, "books", "output_dir_override") {
		t.Error("books.output_dir_override must be dropped after v10")
	}
	if hasColumn(t, db, "books", "path_format_override") {
		t.Error("books.path_format_override must be dropped after v10")
	}
	if !hasColumn(t, db, "output_profiles", "name") {
		t.Fatal("output_profiles.name missing (v10)")
	}
	for _, col := range []string{"id", "output_dir", "output_scheme", "created_at", "updated_at"} {
		if !hasColumn(t, db, "output_profiles", col) {
			t.Errorf("output_profiles.%s missing (v10)", col)
		}
	}
	if !hasColumn(t, db, "settings", "audiobookdb_base_url") {
		t.Error("settings.audiobookdb_base_url missing (v3 regression)")
	}
	if !hasColumn(t, db, "books", "converted") {
		t.Error("books.converted missing (v2 regression)")
	}
	if !hasColumn(t, db, "processing_jobs", "action") {
		t.Error("processing_jobs.action missing (v7 regression)")
	}
	if !hasColumn(t, db, "processing_jobs", "detail") {
		t.Error("processing_jobs.detail missing (v8 regression)")
	}
	if !hasColumn(t, db, "people", "asin") {
		t.Error("people.asin missing (v4 regression)")
	}
	for _, col := range []string{"book_id", "payload", "extracted_at"} {
		if !hasColumn(t, db, "book_source_metadata", col) {
			t.Errorf("book_source_metadata.%s missing (v11)", col)
		}
	}
	if !hasColumn(t, db, "processing_jobs", "book_pre_status") {
		t.Error("processing_jobs.book_pre_status missing (v13 regression)")
	}
	if !hasColumn(t, db, "book_snapshots", "asin") {
		t.Error("book_snapshots.asin missing (v22)")
	}
	if !hasColumn(t, db, "asin_region_state", "applied_registry_url") {
		t.Error("asin_region_state.applied_registry_url missing after v34")
	}
	// Re-applying is a no-op (columns are idempotently skipped).
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations re-apply: %v", err)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied after re-apply = %d, want no new rows (%d)", n, len(migrations))
	}
}

// TestRunMigrationsReplayRecreatesAsinRegionStateWithAppliedURL verifies
// recovery when v34 is already logged but a partial schema is missing the
// state table. Replaying v32 must recreate the table in its current shape so
// the service's startup query can read applied_registry_url.
func TestRunMigrationsReplayRecreatesAsinRegionStateWithAppliedURL(t *testing.T) {
	original := migrations
	migrations = append([]migration(nil), original...)
	t.Cleanup(func() { migrations = original })

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	var v34Logged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM migration_log WHERE name = 'v34'`).Scan(&v34Logged); err != nil {
		t.Fatalf("check v34 migration log: %v", err)
	}
	if v34Logged != 1 {
		t.Fatalf("v34 migration rows = %d, want 1", v34Logged)
	}
	if _, err := db.Exec(`DROP TABLE asin_region_state`); err != nil {
		t.Fatalf("drop partial state table: %v", err)
	}

	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations after state-table loss: %v", err)
	}
	if !hasColumn(t, db, "asin_region_state", "applied_registry_url") {
		t.Fatal("replayed asin_region_state is missing applied_registry_url")
	}
	if _, err := db.Exec(`
		INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at, applied_registry_url)
		VALUES (1, 'never', '', 0, 0, 0, 0, '', '')
	`); err != nil {
		t.Fatalf("write recovered state: %v", err)
	}
	var status, detail, lastRun, appliedURL string
	var generation, total, normalized, failed int
	if err := db.QueryRow(`
		SELECT status, detail, generation, total, normalized, failed, last_run_at,
		       COALESCE(applied_registry_url, '')
		FROM asin_region_state WHERE id = 1
	`).Scan(&status, &detail, &generation, &total, &normalized, &failed, &lastRun, &appliedURL); err != nil {
		t.Fatalf("read recovered service state: %v", err)
	}
	if status != "never" || appliedURL != "" {
		t.Errorf("recovered state = (%q, %q), want ('never', empty applied URL)", status, appliedURL)
	}
}

// TestRunMigrationsV33ToV34PreservesSettledMappings verifies the upgrade from
// the shipped v33 ASIN-region schema: persisted mappings and settings survive,
// while the new applied-registry identity starts empty so existing mappings
// are revalidated against the configured URL.
func TestRunMigrationsV33ToV34PreservesSettledMappings(t *testing.T) {
	old := migrations
	v34Index := -1
	for i, m := range old {
		if m.version == 34 {
			v34Index = i
			break
		}
	}
	if v34Index < 0 {
		t.Fatal("v34 migration not found")
	}
	migrations = append([]migration(nil), old[:v34Index]...)
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v33: %v", err)
	}
	if hasColumn(t, db, "asin_region_state", "applied_registry_url") {
		t.Fatal("v33 fixture already has applied_registry_url")
	}
	const registryURL = "http://registry-b.example"
	if _, err := db.Exec(`INSERT INTO settings (id, region_normalization_enabled, audnexus_base_url) VALUES (1, 0, ?)`, registryURL); err != nil {
		t.Fatalf("seed disabled v33 settings: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`); err != nil {
		t.Fatalf("seed settled v33 mapping: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO asin_region_state (id, status, detail, generation, total, normalized, failed, last_run_at) VALUES (1, 'done', '', 7, 1, 1, 0, '2026-12-19T00:00:00Z')`); err != nil {
		t.Fatalf("seed v33 scan state: %v", err)
	}

	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v33->v34: %v", err)
	}
	if !hasColumn(t, db, "asin_region_state", "applied_registry_url") {
		t.Fatal("asin_region_state.applied_registry_url missing after v34")
	}
	var gotRegion, gotUSAsin, appliedURL, gotRegistryURL string
	var enabled int
	if err := db.QueryRow(`SELECT region, us_asin FROM asin_region WHERE asin = 'B0JP000001'`).Scan(&gotRegion, &gotUSAsin); err != nil {
		t.Fatalf("read upgraded mapping: %v", err)
	}
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read applied registry: %v", err)
	}
	if err := db.QueryRow(`SELECT region_normalization_enabled, audnexus_base_url FROM settings WHERE id = 1`).Scan(&enabled, &gotRegistryURL); err != nil {
		t.Fatalf("read upgraded settings: %v", err)
	}
	if gotRegion != "jp" || gotUSAsin != "B0USKNOWN" {
		t.Errorf("settled mapping after v34 = (%q, %q), want preserved ('jp', 'B0USKNOWN')", gotRegion, gotUSAsin)
	}
	if appliedURL != "" {
		t.Errorf("v34 applied_registry_url = %q, want empty to force revalidation", appliedURL)
	}
	if enabled != 0 || gotRegistryURL != registryURL {
		t.Errorf("disabled v33 settings after upgrade = (%d, %q), want (0, %q)", enabled, gotRegistryURL, registryURL)
	}
	var status string
	var generation, total, normalized, failed int
	if err := db.QueryRow(`SELECT status, generation, total, normalized, failed FROM asin_region_state WHERE id = 1`).Scan(&status, &generation, &total, &normalized, &failed); err != nil {
		t.Fatalf("read upgraded scan state: %v", err)
	}
	if status != "done" || generation != 7 || total != 1 || normalized != 1 || failed != 0 {
		t.Errorf("v33 scan state after upgrade = (%q, %d, %d, %d, %d), want unchanged prior state", status, generation, total, normalized, failed)
	}
}

// TestRunMigrationsV35ToV36DefaultsExistingMappingsToNormalized verifies the
// v36 per-ASIN outcome upgrade: existing mappings keep their values and gain
// outcome normalized, so automatic scans treat them as settled.
func TestRunMigrationsV35ToV36DefaultsExistingMappingsToNormalized(t *testing.T) {
	old := migrations
	v35Index := -1
	for i, m := range old {
		if m.version == 35 {
			v35Index = i
			break
		}
	}
	if v35Index < 0 {
		t.Fatal("v35 migration not found")
	}
	migrations = append([]migration(nil), old[:v35Index+1]...)
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v35: %v", err)
	}
	if hasColumn(t, db, "asin_region", "outcome") {
		t.Fatal("v35 fixture already has asin_region.outcome")
	}
	if _, err := db.Exec(`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`); err != nil {
		t.Fatalf("seed v35 mapping: %v", err)
	}

	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v35->v36: %v", err)
	}
	if !hasColumn(t, db, "asin_region", "outcome") {
		t.Fatal("asin_region.outcome missing after v36")
	}
	var gotRegion, gotUSAsin, gotOutcome string
	if err := db.QueryRow(`SELECT region, us_asin, outcome FROM asin_region WHERE asin = 'B0JP000001'`).Scan(&gotRegion, &gotUSAsin, &gotOutcome); err != nil {
		t.Fatalf("read upgraded mapping: %v", err)
	}
	if gotRegion != "jp" || gotUSAsin != "B0USKNOWN" || gotOutcome != "normalized" {
		t.Errorf("upgraded mapping = (%q, %q, %q); want ('jp', 'B0USKNOWN', 'normalized')", gotRegion, gotUSAsin, gotOutcome)
	}
}

// TestRunMigrationsReplayBeforePendingV36AddsOutcomeOnce verifies the legacy
// repair path where a database has v31/v32 recorded, v36 not yet applied, and
// the asin_region table was lost: replay creates the table with outcome, and
// the pending v36 ALTER must skip the existing column instead of failing.
func TestRunMigrationsReplayBeforePendingV36AddsOutcomeOnce(t *testing.T) {
	old := migrations
	v36Index := -1
	for i, m := range old {
		if m.version == 36 {
			v36Index = i
			break
		}
	}
	if v36Index < 0 {
		t.Fatal("v36 migration not found")
	}
	migrations = append([]migration(nil), old[:v36Index]...)
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v35: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE asin_region`); err != nil {
		t.Fatalf("drop asin_region before replay: %v", err)
	}

	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations with v32 replay and pending v36: %v", err)
	}
	if !hasColumn(t, db, "asin_region", "outcome") {
		t.Fatal("asin_region.outcome missing after replay and pending v36")
	}
	if _, err := db.Exec(`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`); err != nil {
		t.Fatalf("insert repaired mapping: %v", err)
	}
	var outcome string
	if err := db.QueryRow(`SELECT outcome FROM asin_region WHERE asin = 'B0JP000001'`).Scan(&outcome); err != nil {
		t.Fatalf("read repaired mapping outcome: %v", err)
	}
	if outcome != "normalized" {
		t.Errorf("repaired mapping outcome = %q; want normalized", outcome)
	}
}

// TestRunMigrationsV5ToV6PinsTheOnUpgradePath pins the cutover from a
// pre-external-API-key v5 DB (no legacy_token_migrated column) to v6: the
// fresh column appears as unconsumed (0) on the EXISTING row, every
// pre-existing column value — including an api_enabled=1 state + digest —
// survives, and the row count is unchanged. A clobbering v6 (DROP/recreate,
// or an all-defaults INSERT OR REPLACE) would lose the stored key state.
// It runs before the tests that swap package `migrations` in this file,
// so it must not be moved after them.
func TestRunMigrationsV5ToV6PinsTheOnUpgradePath(t *testing.T) {
	// v5 shape: apply the production migrations up to (excluding) v6.
	old := migrations
	migrations = migrations[:5]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v5: %v", err)
	}

	const (
		rowKey    = "row5-key"
		rowBase   = "https://row5.example"
		rowBinary = "row5-m4b"
		rowIn     = "/v5/in"
		rowOut    = "/v5/out"
		rowDone   = "/v5/done"
		rowScheme = "{v5}/{scheme}"
		rowRegion = "eu"
		rowDigest = "9999999999999999999999999999999999999999999999999999999999999999"
	)
	if _, err := db.Exec(`INSERT INTO settings (id, audiobookdb_api_key, audiobookdb_base_url, m4b_merge_binary, input_dir, output_dir, completed_dir, num_cpus, output_scheme, region, api_enabled, api_key_digest)
		VALUES (1, ?, ?, ?, ?, ?, ?, 3, ?, ?, 1, ?)`,
		rowKey, rowBase, rowBinary, rowIn, rowOut, rowDone, rowScheme, rowRegion, rowDigest); err != nil {
		t.Fatal(err)
	}
	// The fixture must be the pre-cutover shape, or the test proves nothing.
	if hasColumn(t, db, "settings", "legacy_token_migrated") {
		t.Fatal("v5 fixture already has the marker column")
	}

	// Upgrade: restore the full list; only v6 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v5->v6: %v", err)
	}

	if !hasColumn(t, db, "settings", "legacy_token_migrated") {
		t.Fatal("legacy_token_migrated missing after v6")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM settings").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("row count after v6 = %d, want 1 (no re-seed, no drop)", n)
	}
	var apiKey, baseURL, binary, inDir, outDir, doneDir, scheme, region, digest string
	var numCPUs, apiEnabled, marker int
	if err := db.QueryRow(`SELECT audiobookdb_api_key, audiobookdb_base_url, m4b_merge_binary, input_dir, output_dir, completed_dir, num_cpus, output_scheme, region, api_enabled, api_key_digest, legacy_token_migrated FROM settings WHERE id = 1`).
		Scan(&apiKey, &baseURL, &binary, &inDir, &outDir, &doneDir, &numCPUs, &scheme, &region, &apiEnabled, &digest, &marker); err != nil {
		t.Fatal(err)
	}
	if marker != 0 {
		t.Errorf("new marker on the existing row = %d, want 0 (unconsumed)", marker)
	}
	if apiKey != rowKey || baseURL != rowBase || binary != rowBinary || inDir != rowIn ||
		outDir != rowOut || doneDir != rowDone || numCPUs != 3 || scheme != rowScheme ||
		region != rowRegion || apiEnabled != 1 || digest != rowDigest {
		t.Errorf("pre-existing row state lost by v6: (%q, %q, %q, %q, %q, %q, %d, %q, %q, %d, %q)",
			apiKey, baseURL, binary, inDir, outDir, doneDir, numCPUs, scheme, region, apiEnabled, digest)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d (fresh DB took the full list)", n, len(migrations))
	}
}

// TestRunMigrationsV6ToV7PinsTheOnUpgradePath pins the cutover from a
// pre-action v6 DB (processing_jobs rows without an action value) to v7:
// the fresh column backfills every pre-existing row with 'merge' (every
// legacy job was an m4b-merge run) while the row's id, status, and args
// survive. It runs before the tests that swap package `migrations` in this
// file, so it must not be moved after them.
func TestRunMigrationsV6ToV7PinsTheOnUpgradePath(t *testing.T) {
	// v6 shape: apply the production migrations up to (excluding) v7.
	old := migrations
	migrations = migrations[:6]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v6: %v", err)
	}

	const (
		rowArgs = `{"src_paths":["/v6/a.m4b"]}`
		rowOut  = `/v6/out/book.m4b`
	)
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Legacy Book', 'done')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, output) VALUES ('legacy-1', 1, ?, 'done', ?)`,
		rowArgs, rowOut); err != nil {
		t.Fatal(err)
	}
	// The fixture must be the pre-cutover shape, or the test proves nothing.
	if hasColumn(t, db, "processing_jobs", "action") {
		t.Fatal("v6 fixture already has the action column")
	}

	// Upgrade: restore the full list; only v7 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v6->v7: %v", err)
	}

	var id, status, args, out, action string
	if err := db.QueryRow(`SELECT id, status, m4b_merge_args, output, action FROM processing_jobs WHERE id = 'legacy-1'`).
		Scan(&id, &status, &args, &out, &action); err != nil {
		t.Fatal(err)
	}
	if id != "legacy-1" || status != "done" || args != rowArgs || out != rowOut {
		t.Errorf("pre-existing row state lost by v7: (%q, %q, %q, %q)", id, status, args, out)
	}
	if action != "merge" {
		t.Errorf("backfilled action = %q; want merge", action)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d", n, len(migrations))
	}
}

// TestRunMigrationsV7ToV8PinsTheOnUpgradePath pins the cutover from a
// pre-detail v7 DB (processing_jobs rows without a detail column) to v8:
// the fresh column lands NULL on every pre-existing row — merge jobs never
// had a detail, and pre-v8 audit details were stored in m4b_merge_args,
// which is legacy state the app no longer reads — while every pre-existing
// column value survives. It runs before the tests that swap package
// `migrations` in this file, so it must not be moved after them.
func TestRunMigrationsV7ToV8PinsTheOnUpgradePath(t *testing.T) {
	// v7 shape: apply the production migrations up to (excluding) v8.
	old := migrations
	migrations = migrations[:7]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v7: %v", err)
	}

	const (
		rowArgs = `{"src_paths":["/v7/a.m4b"]}`
		rowOut  = `/v7/out/book.m4b`
	)
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Legacy Book', 'done')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, output, action) VALUES ('legacy-1', 1, ?, 'done', ?, 'merge')`,
		rowArgs, rowOut); err != nil {
		t.Fatal(err)
	}
	// The fixture must be the pre-cutover shape, or the test proves nothing.
	if hasColumn(t, db, "processing_jobs", "detail") {
		t.Fatal("v7 fixture already has the detail column")
	}

	// Upgrade: restore the full list; only v8 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v7->v8: %v", err)
	}

	var id, status, args, out, action string
	var detail sql.NullString
	if err := db.QueryRow(`SELECT id, status, m4b_merge_args, output, action, detail FROM processing_jobs WHERE id = 'legacy-1'`).
		Scan(&id, &status, &args, &out, &action, &detail); err != nil {
		t.Fatal(err)
	}
	if id != "legacy-1" || status != "done" || args != rowArgs || out != rowOut || action != "merge" {
		t.Errorf("pre-existing row state lost by v8: (%q, %q, %q, %q, %q)", id, status, args, out, action)
	}
	if detail.Valid {
		t.Errorf("detail on the pre-existing row = %q; want NULL", detail.String)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d", n, len(migrations))
	}
}

// seedTestBook inserts a minimal books row and asserts it is visible; every
// column the migration under test touches must not be required here.
func seedTestBook(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec("INSERT INTO books (title, status) VALUES (?, 'matched')", "Kept Book"); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM books").Scan(&n); err != nil || n != 1 {
		t.Fatalf("seeded books count = %d (err %v), want 1", n, err)
	}
}

// TestRunMigrationsV9ToV10PinsTheProfileCutover pins the upgrade from a
// database that already ran the OLD unreleased v9 (books carried
// output_dir_override/path_format_override) to the empty v9 + v10: the book
// rows survive intact, both superseded columns are dropped, and the
// output_profiles table appears with its full column set.
func TestRunMigrationsV9ToV10PinsTheProfileCutover(t *testing.T) {
	old := migrations
	migrations = migrations[:9]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v9: %v", err)
	}
	// Emulate a database that ran the old v9 SQL before it was emptied.
	for _, col := range []string{"output_dir_override", "path_format_override"} {
		if _, err := db.Exec("ALTER TABLE books ADD COLUMN " + col + " TEXT DEFAULT ''"); err != nil {
			t.Fatalf("emulate old v9 column %s: %v", col, err)
		}
	}
	seedTestBook(t, db)

	// Upgrade: restore the full list; only v10 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v9->v10: %v", err)
	}
	if hasColumn(t, db, "books", "output_dir_override") {
		t.Error("books.output_dir_override still present after v10")
	}
	if hasColumn(t, db, "books", "path_format_override") {
		t.Error("books.path_format_override still present after v10")
	}
	for _, col := range []string{"id", "name", "output_dir", "output_scheme", "created_at", "updated_at"} {
		if !hasColumn(t, db, "output_profiles", col) {
			t.Errorf("output_profiles.%s missing after v10", col)
		}
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM books WHERE title = ?", "Kept Book").Scan(&n); err != nil || n != 1 {
		t.Fatalf("book row after v10: count = %d (err %v), want 1 (rows survive the drops)", n, err)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d", n, len(migrations))
	}

	// Re-applying v10 (lost log row) is a no-op: the CREATE is
	// IF NOT EXISTS, both drops see absent columns and are skipped.
	if _, err := db.Exec("DELETE FROM migration_log WHERE name = 'v10'"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations re-apply v10: %v", err)
	}
	if hasColumn(t, db, "books", "output_dir_override") || hasColumn(t, db, "books", "path_format_override") {
		t.Error("book override columns resurrected by v10 re-apply")
	}
	var nameCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM output_profiles").Scan(&nameCount); err != nil || nameCount != 0 {
		t.Fatalf("output_profiles rows = %d (err %v), want 0 (no reseed)", nameCount, err)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations after v10 heal = %d, want %d", n, len(migrations))
	}
}

// TestRunMigrationsV9HealCannotResurrectColumns pins the empty-v9 marker:
// on a database where v10 has already run, re-applying v9 after a lost v9
// log row must NOT re-add the superseded book columns that the old v9 SQL
// would have created.
func TestRunMigrationsV9HealCannotResurrectColumns(t *testing.T) {
	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	seedTestBook(t, db)

	// Lose the v9 log row, then heal.
	if _, err := db.Exec("DELETE FROM migration_log WHERE name = 'v9'"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations heal v9: %v", err)
	}
	if hasColumn(t, db, "books", "output_dir_override") {
		t.Error("v9 heal re-added books.output_dir_override (old v9 would have)")
	}
	if hasColumn(t, db, "books", "path_format_override") {
		t.Error("v9 heal re-added books.path_format_override (old v9 would have)")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM books WHERE title = ?", "Kept Book").Scan(&n); err != nil || n != 1 {
		t.Fatalf("book row after v9 heal: count = %d (err %v), want 1", n, err)
	}
	if n := appliedCount(t, db); n != len(migrations) {
		t.Errorf("applied migrations = %d, want all %d", n, len(migrations))
	}
}

// TestRunMigrationsV11CascadesSourceMetadata pins the production v11
// DDL: deleting a book removes its book_source_metadata row via the real
// ON DELETE CASCADE (not a hand-written test schema). It runs the full
// production migration list, so it must not be moved after the tests that
// swap the package's `migrations` var.
func TestRunMigrationsV11CascadesSourceMetadata(t *testing.T) {
	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	seedTestBook(t, db)

	var bookID int64
	if err := db.QueryRow(`SELECT id FROM books WHERE title = 'Kept Book'`).Scan(&bookID); err != nil {
		t.Fatalf("read book id: %v", err)
	}
	const payload = `{"schema":1}`
	if _, err := db.Exec(`INSERT INTO book_source_metadata (book_id, payload) VALUES (?, ?)`, bookID, payload); err != nil {
		t.Fatalf("insert metadata row: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?`, bookID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("metadata rows before delete = %d (err %v), want 1", n, err)
	}

	if _, err := db.Exec(`DELETE FROM books WHERE id = ?`, bookID); err != nil {
		t.Fatalf("delete book: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?`, bookID).Scan(&n); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if n != 0 {
		t.Errorf("book_source_metadata rows after book delete = %d, want 0 (v11 ON DELETE CASCADE)", n)
	}
}

// TestRunMigrationsV14AddsInputDirectoryIndex applies the full real
// migration set and checks the v14 additions: the source_index table with
// its columns and modtime index, the index_state single-row table with its
// CHECK(id=1) constraint, and the settings.indexing_enabled column.
func TestRunMigrationsV14AddsInputDirectoryIndex(t *testing.T) {
	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	for _, col := range []string{"path", "name", "type", "size", "modtime", "payload", "indexed_at", "seen_at"} {
		if !hasColumn(t, db, "source_index", col) {
			t.Errorf("source_index missing column %s", col)
		}
	}

	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_source_index_modtime'`,
	).Scan(&n); err != nil {
		t.Fatalf("query index: %v", err)
	}
	if n != 1 {
		t.Errorf("idx_source_index_modtime count = %d, want 1", n)
	}

	for _, col := range []string{"id", "root", "entries", "last_run_at", "status", "detail", "generation"} {
		if !hasColumn(t, db, "index_state", col) {
			t.Errorf("index_state missing column %s", col)
		}
	}

	// CHECK(id=1): a second id must be rejected.
	if _, err := db.Exec(`INSERT INTO index_state (id) VALUES (2)`); err == nil {
		t.Error("index_state accepted id=2, want CHECK(id=1) to reject it")
	}

	if !hasColumn(t, db, "settings", "indexing_enabled") {
		t.Error("settings missing column indexing_enabled")
	}

	// Re-running the full migration set must be a no-op: v14's
	// ALTER TABLE ... ADD COLUMN is not IF NOT EXISTS-guarded, so a
	// regression in the migration-log gate would fail here.
	if err := RunMigrations(db); err != nil {
		t.Fatalf("re-run RunMigrations: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM migration_log`).Scan(&n); err != nil {
		t.Fatalf("count migration_log: %v", err)
	}
	if n != len(migrations) {
		t.Errorf("migration_log rows after re-run = %d, want %d", n, len(migrations))
	}
}

// TestRunMigrationsV20ToV21PinsTheOnUpgradePath pins the v21 cutover from a
// pre-closure-mark DB (processing_jobs rows WITH a batch_id, no
// batch_closed column) to v21: the new column is added AND the backfill
// marks every pre-existing batched row closed (batch_closed = 1), so a
// completed batch is not reported in-flight forever after an upgrade. Rows
// without a batch (legacy/audit) keep the default 0.
func TestRunMigrationsV20ToV21PinsTheOnUpgradePath(t *testing.T) {
	// v20 shape: apply the production migrations up to (excluding) v21.
	old := migrations
	migrations = migrations[:20]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v20: %v", err)
	}
	// The fixture must be the pre-closure shape, or the test proves nothing.
	if hasColumn(t, db, "processing_jobs", "batch_closed") {
		t.Fatal("v20 fixture already has the batch_closed column")
	}
	// One batched row (the backfill target) and one unbatched row (the
	// control that must keep the default 0). The book row satisfies the
	// foreign key (the db package enables foreign keys).
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Legacy Book', 'done')`); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO processing_jobs (id, book_id, status, action, created_at, queue_seq, batch_id)
		 VALUES ('b1-1', 1, 'done', 'merge', '2026-01-01 00:00:00', 1, 'b1')`,
	); err != nil {
		t.Fatalf("seed batched row: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO processing_jobs (id, book_id, status, action, created_at, queue_seq)
		 VALUES ('audit-1', 1, 'done', 'merge', '2026-01-01 00:00:00', 1)`,
	); err != nil {
		t.Fatalf("seed unbatched row: %v", err)
	}

	// Upgrade: restore the full list; only v21 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v20->v21: %v", err)
	}

	if !hasColumn(t, db, "processing_jobs", "batch_closed") {
		t.Fatal("batch_closed missing after v21")
	}
	var batched, unbatched int
	if err := db.QueryRow(`SELECT batch_closed FROM processing_jobs WHERE id = 'b1-1'`).Scan(&batched); err != nil {
		t.Fatalf("read batched row: %v", err)
	}
	if batched != 1 {
		t.Errorf("pre-existing batched row batch_closed = %d, want 1 (backfilled closed)", batched)
	}
	if err := db.QueryRow(`SELECT batch_closed FROM processing_jobs WHERE id = 'audit-1'`).Scan(&unbatched); err != nil {
		t.Fatalf("read unbatched row: %v", err)
	}
	if unbatched != 0 {
		t.Errorf("unbatched row batch_closed = %d, want 0 (the default, not backfilled)", unbatched)
	}
}

// TestRunMigrationsV21ToV22PinsTheSnapshotASIN pins the explicit-capture
// cutover: a pre-v22 book_snapshots row (no asin column) upgrades with the
// column present and DEFAULTING TO EMPTY — a historical snapshot must NOT
// be backfilled from books.asin, so an existing row with a non-empty
// books.asin still reads an empty asin after the upgrade, until a Match save or
// an explicit ASIN update rewrites it.
func TestRunMigrationsV21ToV22PinsTheSnapshotASIN(t *testing.T) {
	// v21 shape: apply the production migrations up to (excluding) v22.
	old := migrations
	migrations = migrations[:21]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v21: %v", err)
	}
	if hasColumn(t, db, "book_snapshots", "asin") {
		t.Fatal("v21 fixture already has the asin column")
	}
	// A book whose books.asin is set (the tempting backfill source) and a
	// snapshot row captured before the column existed.
	if _, err := db.Exec(`INSERT INTO books (id, title, status, asin) VALUES (1, 'Legacy Book', 'matched', 'B0LEGACY123')`); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators) VALUES (1, 'Legacy Book', '[]', '[]')`); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	// Upgrade: restore the full list; only v22 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v21->v22: %v", err)
	}

	if !hasColumn(t, db, "book_snapshots", "asin") {
		t.Fatal("asin missing after v22")
	}
	var asin string
	if err := db.QueryRow(`SELECT asin FROM book_snapshots WHERE book_id = 1`).Scan(&asin); err != nil {
		t.Fatalf("read snapshot asin: %v", err)
	}
	if asin != "" {
		t.Errorf("historical snapshot asin = %q, want '' (no backfill from books.asin)", asin)
	}
}

// TestRunMigrationsV24ToV25BackfillsPublisher pins the snapshot
// publisher backfill: a book row whose publisher is NULL (the legacy
// Django import can leave NULL even though the column defaults to ”)
// makes the backfill subquery yield NULL — a plain assignment would
// violate book_snapshots.publisher NOT NULL and abort the whole
// migration. The COALESCE wrap must complete it with ”.
func TestRunMigrationsV24ToV25BackfillsPublisher(t *testing.T) {
	// v24 shape: apply the production migrations up to (excluding) v25.
	old := migrations
	migrations = migrations[:24]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v24: %v", err)
	}
	if hasColumn(t, db, "book_snapshots", "publisher") {
		t.Fatal("v24 fixture already has the publisher column")
	}
	// A book whose publisher is NULL — the plain backfill subquery yields
	// NULL for it and the NOT NULL column rejects the row.
	if _, err := db.Exec(`INSERT INTO books (id, title, status, publisher) VALUES (1, 'NULL Pub Book', 'matched', NULL)`); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators) VALUES (1, 'NULL Pub Book', '[]', '[]')`); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	// A second book carrying a real publisher AND a selected release: its
	// snapshot backfills (the release filter admits it).
	if _, err := db.Exec(`INSERT INTO books (id, title, status, publisher) VALUES (2, 'Pub Book', 'matched', 'Royal Guard Publishing LLC')`); err != nil {
		t.Fatalf("seed book 2: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators, audiobookdb_release_id) VALUES (2, 'Pub Book', '[]', '[]', 'rel-2')`); err != nil {
		t.Fatalf("seed snapshot 2: %v", err)
	}
	// A third book with a real publisher but NO selected release: its
	// snapshot stays '' — new captures leave release-less snapshots blank,
	// so the backfill must not copy a stale book-row publisher into them.
	if _, err := db.Exec(`INSERT INTO books (id, title, status, publisher) VALUES (3, 'No Release Book', 'matched', 'Stale Publisher')`); err != nil {
		t.Fatalf("seed book 3: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators) VALUES (3, 'No Release Book', '[]', '[]')`); err != nil {
		t.Fatalf("seed snapshot 3: %v", err)
	}

	// Upgrade: restore the full list; only v25 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v24->v25: %v", err)
	}

	if !hasColumn(t, db, "book_snapshots", "publisher") {
		t.Fatal("publisher missing after v25")
	}
	var pub string
	if err := db.QueryRow(`SELECT publisher FROM book_snapshots WHERE book_id = 1`).Scan(&pub); err != nil {
		t.Fatalf("read snapshot publisher: %v", err)
	}
	if pub != "" {
		t.Errorf("NULL-publisher book snapshot publisher = %q, want '' (COALESCE wrap)", pub)
	}
	if err := db.QueryRow(`SELECT publisher FROM book_snapshots WHERE book_id = 2`).Scan(&pub); err != nil {
		t.Fatalf("read snapshot publisher: %v", err)
	}
	if pub != "Royal Guard Publishing LLC" {
		t.Errorf("snapshot publisher = %q, want 'Royal Guard Publishing LLC' (backfilled from the book row)", pub)
	}
	if err := db.QueryRow(`SELECT publisher FROM book_snapshots WHERE book_id = 3`).Scan(&pub); err != nil {
		t.Fatalf("read snapshot 3 publisher: %v", err)
	}
	if pub != "" {
		t.Errorf("release-less snapshot publisher = %q, want '' (the backfill must not copy a stale book-row publisher)", pub)
	}
}

// TestMigrationV23FileModeDefault pins the output file mode column (#523):
// a fresh-DB settings row defaults to 'copy', and a pre-v23 row (no
// file_mode column) is backfilled to 'copy' on upgrade.
func TestMigrationV23FileModeDefault(t *testing.T) {
	// v22 shape: apply the production migrations up to (excluding) v23.
	old := migrations
	migrations = migrations[:22]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v22: %v", err)
	}
	if hasColumn(t, db, "settings", "file_mode") {
		t.Fatal("v22 fixture already has the file_mode column")
	}
	// A settings row captured before the column existed.
	if _, err := db.Exec(`INSERT INTO settings (id) VALUES (1)`); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}

	// Upgrade: restore the full list; only v23 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v22->v23: %v", err)
	}
	if !hasColumn(t, db, "settings", "file_mode") {
		t.Fatal("file_mode missing after v23")
	}
	var fm string
	if err := db.QueryRow(`SELECT file_mode FROM settings WHERE id = 1`).Scan(&fm); err != nil {
		t.Fatalf("read settings file_mode: %v", err)
	}
	if fm != "copy" {
		t.Errorf("upgraded row file_mode = %q, want 'copy'", fm)
	}

	// Fresh DB: a brand-new row (inserted after all migrations) carries
	// the column's DEFAULT.
	fresh := openTestDB(t)
	if err := RunMigrations(fresh); err != nil {
		t.Fatalf("RunMigrations fresh: %v", err)
	}
	if _, err := fresh.Exec(`INSERT INTO settings (id) VALUES (1)`); err != nil {
		t.Fatalf("seed fresh settings row: %v", err)
	}
	if err := fresh.QueryRow(`SELECT file_mode FROM settings WHERE id = 1`).Scan(&fm); err != nil {
		t.Fatalf("read fresh file_mode: %v", err)
	}
	if fm != "copy" {
		t.Errorf("fresh row file_mode = %q, want 'copy'", fm)
	}
}

// TestMigrationV24OutputIndexDefaults checks the independent opt-in flag and
// the tables used to store compact metadata and per-root scan coverage.
func TestMigrationV24OutputIndexDefaults(t *testing.T) {
	old := migrations
	migrations = migrations[:23]
	defer func() { migrations = old }()

	dbh := openTestDB(t)
	if err := RunMigrations(dbh); err != nil {
		t.Fatalf("RunMigrations to v23: %v", err)
	}
	if _, err := dbh.Exec(`INSERT INTO settings (id) VALUES (1)`); err != nil {
		t.Fatalf("seed pre-v24 settings: %v", err)
	}

	migrations = old
	if err := RunMigrations(dbh); err != nil {
		t.Fatalf("RunMigrations v23->v24: %v", err)
	}
	if !hasColumn(t, dbh, "settings", "output_indexing_enabled") {
		t.Fatal("settings missing output_indexing_enabled")
	}
	var enabled int
	if err := dbh.QueryRow(`SELECT output_indexing_enabled FROM settings WHERE id = 1`).Scan(&enabled); err != nil {
		t.Fatalf("read output_indexing_enabled: %v", err)
	}
	if enabled != 0 {
		t.Fatalf("upgraded output_indexing_enabled = %d, want disabled default 0", enabled)
	}
	for _, table := range []string{"output_index", "output_index_state"} {
		var count int
		if err := dbh.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if count != 1 {
			t.Errorf("table %s count = %d, want 1", table, count)
		}
	}
	for _, col := range []string{"candidate_id", "root", "path", "size", "modtime", "file_identity", "payload"} {
		if !hasColumn(t, dbh, "output_index", col) {
			t.Errorf("output_index missing column %s", col)
		}
	}
}

// captureMigrations temporarily swaps the package's migration list so a
// failing migration can be injected. Returns a restore function.
func captureMigrations(t *testing.T) func() {
	t.Helper()
	old := migrations
	migrations = testMigrations
	return func() { migrations = old }
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "itest.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestRunMigrationsIdempotent applies the test migrations twice (simulating
// a second startup) and checks the schema counts don't change and no
// errors occur, i.e. a re-invocation is a no-op (row: idempotency).
func TestRunMigrationsIdempotent(t *testing.T) {
	defer captureMigrations(t)()
	db := openTestDB(t)

	if err := RunMigrations(db); err != nil {
		t.Fatalf("first RunMigrations: %v", err)
	}
	cols := columnCount(t, db, "itest")
	if cols != 6 { // id, a, b, c (v1) + d (v2) + e (v3)
		t.Fatalf("columns after first run = %d, want 6", cols)
	}

	if err := RunMigrations(db); err != nil {
		t.Fatalf("second RunMigrations must be a no-op, got: %v", err)
	}
	if again := columnCount(t, db, "itest"); again != cols {
		t.Errorf("columns after second run = %d, want %d", again, cols)
	}
	if n := appliedCount(t, db); n != 3 {
		t.Errorf("applied migrations = %d, want 3", n)
	}
}

// TestRunMigrationsAtomicRollback forces a failure in the middle of a
// migration (v2's first statement succeeds, then a bad statement follows)
// and checks that NOTHING from the failed migration is visible: the log
// row is absent and the column was rolled back.
func TestRunMigrationsAtomicRollback(t *testing.T) {
	restore := captureMigrations(t)
	defer restore()
	// Start from a pristine copy AFTER capturing: the shared testMigrations
	// var must not accumulate injections across tests.
	migrations = append([]migration(nil), testMigrations...)
	// Inject a genuinely non-idempotent failing statement as v2's second
	// statement: a bare duplicate index name (the CREATE statement's name
	// matches one v1 made, so sqlite rejects it).
	migrations[1].sql += `
	CREATE INDEX idx_itest_a ON itest(b);`
	db := openTestDB(t)

	if err := RunMigrations(db); err == nil {
		t.Fatal("RunMigrations succeeded, want a forced failure")
	}

	// Rollback invariants:
	// 1. No log row for the failed migration v2.
	if n := appliedCount(t, db); n != 1 {
		t.Errorf("applied after failure = %d, want only v1", n)
	}
	// 2. The schema change made by the first statement of v2 is gone.
	if hasColumn(t, db, "itest", "d") {
		t.Error("column d should have been rolled back")
	}
	// 3. The database itself is still usable.
	var one int
	if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
		t.Errorf("db unusable after rollback: %v", err)
	}
}

// TestRunMigrationsHealsMissingLogRow reproduces the observed production
// bug: the log row for v2 was lost (e.g. process killed mid-migration)
// while column d exists. Re-run must succeed as a no-op for v2.
func TestRunMigrationsHealsMissingLogRow(t *testing.T) {
	// Fresh copy: sibling tests may have appended failing statements to
	// the shared testMigrations vars. The shared var is restored on exit
	// (defer), or later tests in the same run see the 3-entry test list
	// instead of the production list.
	old := migrations
	migrations = append([]migration(nil), testMigrations...)
	defer func() { migrations = old }()
	db := openTestDB(t)

	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	// Simulate the lost log row for v2.
	if _, err := db.Exec("DELETE FROM migration_log WHERE name = 'v2'"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("re-run with missing log row must heal, got: %v", err)
	}
	if !hasColumn(t, db, "itest", "d") {
		t.Fatal("column d missing after heal")
	}
	if n := appliedCount(t, db); n != 3 {
		t.Errorf("applied after heal = %d, want 3", n)
	}
}

func appliedCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM migration_log").Scan(&n); err != nil {
		t.Fatalf("count migration_log: %v", err)
	}
	return n
}

func hasColumn(t *testing.T, db *sql.DB, table, col string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, col,
	).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	return n > 0
}

func columnCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?)", table).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	return n
}

// indexExists reports whether the named index is present in sqlite_master.
func indexExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name,
	).Scan(&n); err != nil {
		t.Fatalf("query index %s: %v", name, err)
	}
	return n > 0
}

// TestRunMigrationsV27V28Converge pins the v27/v28 convergence (finding: a
// database that ran the previous PR revision's v27 — the cover_resolution
// column only — has v27 in migration_log but no idx_books_status_src_path,
// and v28's column add is skipped because the column already exists, so the
// completion index was never created). Both v27 histories must converge on
// the index: the old-path DB (v27 logged, column present, index absent)
// converges through v28, the both-logged DB (v27 AND v28 logged, index
// absent) converges through v29 (RunMigrations skips v27 and v28 by name),
// and the current-path DB (v27 ran the index) is unaffected because the
// index statements are IF NOT EXISTS.
func TestRunMigrationsV27V28Converge(t *testing.T) {
	// The package's migrations var is shared and earlier tests truncate it
	// (the [:20]-[:24] fixtures); capture and restore so this test always
	// runs the FULL production list, independent of in-file order.
	old := migrations
	t.Cleanup(func() { migrations = old })

	t.Run("old v27 path converges through v28", func(t *testing.T) {
		db := openTestDB(t)
		// Simulate the old-path history: every migration through v27 has
		// run, but v27 was the cover_resolution column, NOT the index.
		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations: %v", err)
		}
		if !hasColumn(t, db, "settings", "cover_resolution") {
			t.Fatal("settings.cover_resolution missing: the fixture is not the old-path shape")
		}
		// Remove the index v28 created and un-log v28 so the upgrade path
		// re-runs exactly what the old-path DB sees: v27 logged, column
		// present, index absent, v28 pending.
		if _, err := db.Exec("DROP INDEX IF EXISTS idx_books_status_src_path"); err != nil {
			t.Fatalf("drop index: %v", err)
		}
		if _, err := db.Exec("DELETE FROM migration_log WHERE name = 'v28'"); err != nil {
			t.Fatalf("delete v28 log row: %v", err)
		}
		if indexExists(t, db, "idx_books_status_src_path") {
			t.Fatal("index still present after the drop: the fixture is not the old-path shape")
		}

		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations convergence: %v", err)
		}
		if !indexExists(t, db, "idx_books_status_src_path") {
			t.Error("idx_books_status_src_path missing after convergence: v28 must create it for both v27 histories")
		}
		if !hasColumn(t, db, "settings", "cover_resolution") {
			t.Error("settings.cover_resolution missing after convergence")
		}
	})

	t.Run("both-logged path converges through v29", func(t *testing.T) {
		db := openTestDB(t)
		// Simulate the both-logged history: every migration through v28
		// has run (v27 AND v28 logged), but the completion index is
		// absent — the previous PR revision's v27 was the cover_resolution
		// column only and its v28 was the column add only. RunMigrations
		// skips v27 and v28 by name, so only v29 can create the index.
		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations: %v", err)
		}
		if _, err := db.Exec("DROP INDEX IF EXISTS idx_books_status_src_path"); err != nil {
			t.Fatalf("drop index: %v", err)
		}
		// v27 and v28 stay logged (both-logged history); v29 is un-logged
		// so the upgrade path re-runs exactly what that DB sees.
		if _, err := db.Exec("DELETE FROM migration_log WHERE name = 'v29'"); err != nil {
			t.Fatalf("delete v29 log row: %v", err)
		}
		if indexExists(t, db, "idx_books_status_src_path") {
			t.Fatal("index still present after the drop: the fixture is not the both-logged shape")
		}

		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations convergence: %v", err)
		}
		if !indexExists(t, db, "idx_books_status_src_path") {
			t.Error("idx_books_status_src_path missing after convergence: v29 must create it for the both-logged history")
		}
	})

	t.Run("current v27 path is unaffected", func(t *testing.T) {
		db := openTestDB(t)
		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations: %v", err)
		}
		// The current-path v27 already created the index; v28's IF NOT
		// EXISTS statement must not fail or duplicate it.
		if !indexExists(t, db, "idx_books_status_src_path") {
			t.Error("idx_books_status_src_path missing after a fresh run")
		}
		var n int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_books_status_src_path'`,
		).Scan(&n); err != nil {
			t.Fatalf("count index: %v", err)
		}
		if n != 1 {
			t.Errorf("idx_books_status_src_path count = %d, want exactly 1", n)
		}
		// Re-applying is a no-op.
		if err := RunMigrations(db); err != nil {
			t.Fatalf("RunMigrations re-apply: %v", err)
		}
	})
}

// TestRunMigrationsV30ToV31PinsThePortableSnapshotColumns pins the v31
// portable-metadata cutover: a pre-v31 book_snapshots row (scalar
// series_name/series_position, no language/isbn/release_date/series columns)
// upgrades with the new columns present and the scalar columns dropped. The
// FIRST scalar series entry is backfilled into the list column before the
// drop (finding F1): a book queued after the upgrade WITHOUT a Match save
// would otherwise run as a fresh resolver-4 job with an empty series list,
// dropping the {series_name}/{series_position} path segments and clearing the
// series atoms under upstream-only. language/isbn/release_date stay ” (they
// are re-captured on the next Match save, not backfilled).
func TestRunMigrationsV30ToV31PinsThePortableSnapshotColumns(t *testing.T) {
	// v30 shape: apply the production migrations up to (excluding) v31.
	old := migrations
	migrations = migrations[:30]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v30: %v", err)
	}
	if hasColumn(t, db, "book_snapshots", "language") {
		t.Fatal("v30 fixture already has the language column")
	}
	if !hasColumn(t, db, "book_snapshots", "series_name") {
		t.Fatal("v30 fixture must still carry the scalar series_name column")
	}
	// A book with a scalar series value (the backfill source) and a snapshot
	// row captured before the portable columns existed.
	if _, err := db.Exec(`INSERT INTO books (id, title, status, series) VALUES (1, 'Legacy Book', 'matched', 'The Series, 2')`); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators, series_name, series_position)
		VALUES (1, 'Legacy Book', '[]', '[]', 'The Series', '2')`); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	// A second snapshot with NO scalar series (the empty-name guard): its
	// list column must stay '[]', not gain a blank-named entry.
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (2, 'No Series Book', 'matched')`); err != nil {
		t.Fatalf("seed book 2: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators, series_name, series_position)
		VALUES (2, 'No Series Book', '[]', '[]', '', '')`); err != nil {
		t.Fatalf("seed snapshot 2: %v", err)
	}

	// Upgrade: restore the full list; only v31 is pending.
	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v30->v31: %v", err)
	}

	for _, col := range []string{"language", "isbn", "release_date", "series"} {
		if !hasColumn(t, db, "book_snapshots", col) {
			t.Errorf("book_snapshots.%s missing after v31", col)
		}
	}
	for _, col := range []string{"series_name", "series_position"} {
		if hasColumn(t, db, "book_snapshots", col) {
			t.Errorf("book_snapshots.%s must be dropped after v31", col)
		}
	}
	// The scalar series is backfilled into the list column; the other
	// portable columns stay '' (re-captured, not backfilled).
	var (
		language, isbn, releaseDate, series string
	)
	if err := db.QueryRow(
		`SELECT language, isbn, release_date, series FROM book_snapshots WHERE book_id = 1`,
	).Scan(&language, &isbn, &releaseDate, &series); err != nil {
		t.Fatalf("read snapshot portable columns: %v", err)
	}
	if language != "" || isbn != "" || releaseDate != "" {
		t.Errorf("historical snapshot language/isbn/release_date = %q/%q/%q, want all '' (re-captured, not backfilled)", language, isbn, releaseDate)
	}
	if series != `[{"name":"The Series","position":"2"}]` {
		t.Errorf("historical snapshot series = %q, want the backfilled first scalar entry", series)
	}
	// The empty-scalar-name row stays '[]' (the guard skips it).
	if err := db.QueryRow(`SELECT series FROM book_snapshots WHERE book_id = 2`).Scan(&series); err != nil {
		t.Fatalf("read snapshot 2 series: %v", err)
	}
	if series != "[]" {
		t.Errorf("no-scalar-series snapshot series = %q, want '[]' (the backfill guard skips a blank series_name)", series)
	}
}

// TestMigrationV35OutputDefaults checks the native-USAC settings columns:
// existing rows gain the legacy "auto" policy and no explicit bitrate target,
// existing values survive, and fresh rows carry the same defaults.
func TestMigrationV35OutputDefaults(t *testing.T) {
	// v34 shape: apply the production migrations up to (excluding) v35.
	old := migrations
	migrations = migrations[:34]
	defer func() { migrations = old }()

	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations to v34: %v", err)
	}
	if hasColumn(t, db, "settings", "output_codec") || hasColumn(t, db, "settings", "output_bitrate_kbps") {
		t.Fatal("v34 fixture already has the output settings columns")
	}
	if _, err := db.Exec(`INSERT INTO settings (id, region) VALUES (1, 'uk')`); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}

	migrations = old
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations v34->v35: %v", err)
	}
	var codec, region string
	var bitrate sql.NullInt64
	if err := db.QueryRow(`SELECT output_codec, output_bitrate_kbps, region FROM settings WHERE id = 1`).
		Scan(&codec, &bitrate, &region); err != nil {
		t.Fatalf("read settings output fields: %v", err)
	}
	if codec != "auto" || bitrate.Valid {
		t.Errorf("upgraded output settings = (%q, %+v), want (auto, NULL)", codec, bitrate)
	}
	if region != "uk" {
		t.Errorf("existing region = %q after upgrade, want uk preserved", region)
	}

	fresh := openTestDB(t)
	if err := RunMigrations(fresh); err != nil {
		t.Fatalf("RunMigrations fresh: %v", err)
	}
	if _, err := fresh.Exec(`INSERT INTO settings (id) VALUES (1)`); err != nil {
		t.Fatalf("seed fresh settings row: %v", err)
	}
	if err := fresh.QueryRow(`SELECT output_codec, output_bitrate_kbps FROM settings WHERE id = 1`).Scan(&codec, &bitrate); err != nil {
		t.Fatalf("read fresh output fields: %v", err)
	}
	if codec != "auto" || bitrate.Valid {
		t.Errorf("fresh output settings = (%q, %+v), want (auto, NULL)", codec, bitrate)
	}
}

// TestRunMigrationsV31ReapplyAfterDropsIsSafe pins the migration runner's
// idempotency for the v31 series backfill: on a database where v31 has
// already run and the scalar series_name/series_position columns are already
// dropped, re-applying v31 (simulating a lost migration_log row) must NOT
// fail on the missing columns — the guarded UPDATE is skipped and the
// backfilled series list survives intact.
func TestRunMigrationsV31ReapplyAfterDropsIsSafe(t *testing.T) {
	// Apply the full production set once (v31 runs, scalars dropped, series
	// backfilled), then seed a row and re-run with the v31 log row removed so
	// v31 is re-attempted against the already-migrated schema.
	db := openTestDB(t)
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations (first pass): %v", err)
	}
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Backfilled Book', 'matched')`); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO book_snapshots (book_id, title, authors, narrators, series)
		VALUES (1, 'Backfilled Book', '[]', '[]', '[{"name":"The Series","position":"2"}]')`); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	// Drop the v31 log row so the next RunMigrations re-attempts v31.
	if _, err := db.Exec(`DELETE FROM migration_log WHERE name = 'v31'`); err != nil {
		t.Fatalf("drop v31 log row: %v", err)
	}
	// The scalar columns are already gone, so the guarded UPDATE must be
	// skipped (not fail). Re-applying must succeed and leave the backfilled
	// series list intact.
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations re-apply after drops: %v", err)
	}
	var series string
	if err := db.QueryRow(`SELECT series FROM book_snapshots WHERE book_id = 1`).Scan(&series); err != nil {
		t.Fatalf("read series after re-apply: %v", err)
	}
	if series != `[{"name":"The Series","position":"2"}]` {
		t.Errorf("series after re-apply = %q, want the intact backfilled list", series)
	}
}

// TestRunMigrationsRepairsPreMergeVersionLogs verifies both historical v31/v32
// migration histories converge to the current production schema.
func TestRunMigrationsRepairsPreMergeVersionLogs(t *testing.T) {
	productionMigrations := append([]migration(nil), migrations...)
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *sql.DB)
	}{
		{
			name: "develop portable metadata",
			setup: func(t *testing.T, db *sql.DB) {
				old := migrations
				migrations = append([]migration(nil), old[:31]...)
				migrations[30].version = 31
				migrations[30].sql = `ALTER TABLE book_snapshots ADD COLUMN language TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN isbn TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN release_date TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN series TEXT NOT NULL DEFAULT '[]';
-- MIGRATION-SKIP-UNLESS book_snapshots(series_name, series_position)
UPDATE book_snapshots SET series = json_array(json_object('name', series_name, 'position', series_position)) WHERE series = '[]' AND series_name != '';
ALTER TABLE book_snapshots DROP COLUMN series_name;
ALTER TABLE book_snapshots DROP COLUMN series_position;`
				defer func() { migrations = old }()
				if err := RunMigrations(db); err != nil {
					t.Fatalf("apply develop migrations: %v", err)
				}
				migrations = old
			},
		},
		{
			name: "feature ASIN region",
			setup: func(t *testing.T, db *sql.DB) {
				old := migrations
				migrations = append([]migration(nil), old[:32]...)
				migrations[30].version = 31
				migrations[30].sql = `ALTER TABLE settings ADD COLUMN region_normalization_enabled BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE settings ADD COLUMN audnexus_base_url TEXT NOT NULL DEFAULT 'https://api.audnex.us';`
				migrations[31].version = 32
				migrations[31].sql = `CREATE TABLE IF NOT EXISTS asin_region (
    asin TEXT PRIMARY KEY,
    region TEXT NOT NULL DEFAULT '',
    us_asin TEXT NOT NULL DEFAULT '',
    normalized_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS asin_region_state (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    status TEXT NOT NULL DEFAULT 'never',
    detail TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    total INTEGER NOT NULL DEFAULT 0,
    normalized INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0,
    last_run_at TEXT NOT NULL DEFAULT ''
);`
				defer func() { migrations = old }()
				if err := RunMigrations(db); err != nil {
					t.Fatalf("apply feature migrations: %v", err)
				}
				migrations = old
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			tc.setup(t, db)
			if err := RunMigrations(db); err != nil {
				t.Fatalf("upgrade pre-merge database: %v", err)
			}
			for _, col := range []string{"language", "isbn", "release_date", "series"} {
				if !hasColumn(t, db, "book_snapshots", col) {
					t.Errorf("book_snapshots.%s missing after upgrade", col)
				}
			}
			for _, col := range []string{"region_normalization_enabled", "audnexus_base_url"} {
				if !hasColumn(t, db, "settings", col) {
					t.Errorf("settings.%s missing after upgrade", col)
				}
			}
			for _, table := range []string{"asin_region", "asin_region_state"} {
				var count int
				if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != 1 {
					t.Errorf("table %s count = %d, want 1", table, count)
				}
			}
		})
	}
	if len(migrations) != len(productionMigrations) {
		t.Fatalf("production migration count after repair fixtures = %d, want %d", len(migrations), len(productionMigrations))
	}
	for i, want := range productionMigrations {
		if got := migrations[i]; got != want {
			t.Errorf("production migration %d changed after repair fixtures: got v%d, want v%d", i, got.version, want.version)
		}
	}
}

// TestRunMigrationsRegionNormalizationIdempotent verifies v32/v33 apply
// idempotently and repair partial replays: v31 must add only a missing
// settings column, while v32 must recreate a missing registry table even
// when both settings columns already exist.
func TestRunMigrationsRegionNormalizationIdempotent(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	if err := RunMigrations(db); err != nil {
		t.Fatalf("first RunMigrations: %v", err)
	}
	// v31's settings migration must repair a missing column independently
	// from the sibling column that remains present.
	if _, err := db.Exec("ALTER TABLE settings DROP COLUMN audnexus_base_url"); err != nil {
		t.Fatalf("drop settings column for partial v31 replay: %v", err)
	}
	if err := replayRenumberedMigration(db, 31); err != nil {
		t.Fatalf("replay partial v31: %v", err)
	}

	// Mixed v32 state: both settings columns exist, but the registry tables
	// are missing. Replay must create them with the latest columns without
	// re-adding either settings column.
	if _, err := db.Exec("DROP TABLE asin_region_state"); err != nil {
		t.Fatalf("drop registry state table for partial v32 replay: %v", err)
	}
	if _, err := db.Exec("DROP TABLE asin_region"); err != nil {
		t.Fatalf("drop registry table for partial v32 replay: %v", err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("repair mixed partial schema: %v", err)
	}
	// The repaired schema is then a no-op on a further startup.
	if err := RunMigrations(db); err != nil {
		t.Fatalf("re-apply RunMigrations: %v", err)
	}

	for _, check := range []struct {
		query string
		want  int
	}{
		{"SELECT COUNT(*) FROM pragma_table_info('settings') WHERE name='region_normalization_enabled'", 1},
		{"SELECT COUNT(*) FROM pragma_table_info('settings') WHERE name='audnexus_base_url'", 1},
		{"SELECT COUNT(*) FROM pragma_table_info('asin_region') WHERE name='outcome'", 1},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='asin_region'", 1},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='asin_region_state'", 1},
	} {
		var n int
		if err := db.QueryRow(check.query).Scan(&n); err != nil {
			t.Fatalf("check %q: %v", check.query, err)
		}
		if n != check.want {
			t.Errorf("%s = %d; want %d", check.query, n, check.want)
		}
	}
}
