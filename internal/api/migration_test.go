package api

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// --- Schema setup helpers ---

func setupLegacySchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS importer_status (
			id INTEGER PRIMARY KEY,
			status TEXT
		);
		CREATE TABLE IF NOT EXISTS importer_book (
			id INTEGER PRIMARY KEY,
			title TEXT,
			asin TEXT,
			short_desc TEXT,
			long_desc TEXT,
			release_date TEXT,
			series TEXT,
			publisher TEXT,
			lang TEXT,
			runtime_length_minutes INTEGER,
			format_type TEXT,
			src_path TEXT,
			dest_path TEXT,
			status_id INTEGER,
			cover_image_link TEXT,
			created_at TEXT,
			updated_at TEXT,
			converted BOOLEAN DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS importer_author (
			id INTEGER PRIMARY KEY,
			first_name TEXT,
			last_name TEXT,
			asin TEXT
		);
		CREATE TABLE IF NOT EXISTS importer_narrator (
			id INTEGER PRIMARY KEY,
			first_name TEXT,
			last_name TEXT
		);
		CREATE TABLE IF NOT EXISTS importer_author_books (
			id INTEGER PRIMARY KEY,
			book_id INTEGER,
			author_id INTEGER
		);
		CREATE TABLE IF NOT EXISTS importer_narrator_books (
			id INTEGER PRIMARY KEY,
			book_id INTEGER,
			narrator_id INTEGER
		);
		CREATE TABLE IF NOT EXISTS importer_setting (
			id INTEGER PRIMARY KEY,
			input_directory TEXT,
			output_directory TEXT,
			completed_directory TEXT,
			num_cpus INTEGER,
			output_scheme TEXT
		)
	`)
	return err
}

func setupNewSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS books (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL,
			asin TEXT,
			audiobookdb_book_id TEXT,
			audiobookdb_release_id TEXT,
			description TEXT DEFAULT '',
			release_date TEXT,
			series TEXT DEFAULT '',
			publisher TEXT DEFAULT '',
			language TEXT DEFAULT '',
			runtime_length_minutes INTEGER DEFAULT 0,
			format_type TEXT DEFAULT '',
			src_path TEXT DEFAULT '',
			dest_path TEXT DEFAULT '',
			status TEXT DEFAULT 'pending',
			status_message TEXT DEFAULT '',
			cover_image_url TEXT DEFAULT '',
			upstream_override INTEGER,
			created_at TEXT DEFAULT (datetime('now')),
			updated_at TEXT DEFAULT (datetime('now')),
			converted BOOLEAN DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS people (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			book_id INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			role TEXT NOT NULL CHECK(role IN ('author', 'narrator')),
			audiobookdb_person_id TEXT,
			asin TEXT DEFAULT '',
			created_at TEXT DEFAULT (datetime('now'))
		);
		CREATE TABLE IF NOT EXISTS settings (
			id INTEGER PRIMARY KEY CHECK(id = 1),
			audiobookdb_api_key TEXT DEFAULT '',
			audiobookdb_base_url TEXT DEFAULT 'https://audiobookdb.org/api',
			m4b_merge_binary TEXT DEFAULT 'm4b-merge',
			input_dir TEXT DEFAULT '',
			output_dir TEXT DEFAULT '',
			completed_dir TEXT DEFAULT '',
			num_cpus INTEGER DEFAULT 1,
			max_concurrent INTEGER NOT NULL DEFAULT 1,
			output_scheme TEXT DEFAULT '{author}/{title}',
			region TEXT DEFAULT 'us',
			api_enabled BOOLEAN NOT NULL DEFAULT 0,
			api_key_digest TEXT NOT NULL DEFAULT '',
			legacy_token_migrated BOOLEAN NOT NULL DEFAULT 0,
			indexing_enabled BOOLEAN NOT NULL DEFAULT 0,
			output_indexing_enabled BOOLEAN NOT NULL DEFAULT 0,
			metadata_fields TEXT NOT NULL DEFAULT '',
			metadata_chapters TEXT NOT NULL DEFAULT 'write',
			metadata_upstream_only TEXT NOT NULL DEFAULT '',
			metadata_extra_atoms TEXT NOT NULL DEFAULT '',
			file_mode TEXT NOT NULL DEFAULT 'copy',
			cover_resolution TEXT NOT NULL DEFAULT 'original',
			created_at TEXT DEFAULT (datetime('now')),
			updated_at TEXT DEFAULT (datetime('now'))
		)
	`)
	return err
}

func newLegacyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := setupLegacySchema(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func newEmptyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// --- TestMigrateBooks ---

func TestMigrateBooks(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	// Insert status rows
	_, err := legacy.Exec(`INSERT INTO importer_status (id, status) VALUES (1, 'Done'), (2, 'Processing'), (3, 'Error')`)
	if err != nil {
		t.Fatal(err)
	}

	// Insert 3 books with different statuses and converted values
	_, err = legacy.Exec(`INSERT INTO importer_book (id, title, asin, short_desc, long_desc,
		release_date, series, publisher, lang, runtime_length_minutes, format_type, src_path, dest_path,
		cover_image_link, created_at, updated_at, status_id, converted)
		VALUES
		(1, 'Book One', 'B001', 'short1', 'long1', '2024-01-01', '', 'PubA', 'en', 120, 'm4b', '', '', '', datetime('now'), datetime('now'), 1, 1),
		(2, 'Book Two', 'B002', 'short2', 'long2', '2024-02-01', '', 'PubB', 'en', 90, 'm4b', '', '', '', datetime('now'), datetime('now'), 2, 0),
		(3, 'Book Three', '', 'short3', '', '2024-03-01', '', 'PubC', 'en', 60, 'm4b', '', '', '', datetime('now'), datetime('now'), 3, 1)
	`)
	if err != nil {
		t.Fatal(err)
	}

	count, err := migrateBooks(legacy, newDB)
	if err != nil {
		t.Fatalf("migrateBooks error: %v", err)
	}
	if count != 3 {
		t.Errorf("migrateBooks count = %d, want 3", count)
	}

	type bookWant struct {
		title     string
		asin      sql.NullString
		desc      string
		publisher string
		status    string
		converted bool
	}
	wants := []bookWant{
		{title: "Book One", asin: sql.NullString{String: "B001", Valid: true}, desc: "short1 long1", publisher: "PubA", status: "done", converted: true},
		// "Processing" maps to "pending" (the new design keeps a
		// processing_jobs row per processing state; none is created for
		// migrated books, so "processing" would leave them stuck).
		{title: "Book Two", asin: sql.NullString{String: "B002", Valid: true}, desc: "short2 long2", publisher: "PubB", status: "pending", converted: false},
		{title: "Book Three", asin: sql.NullString{Valid: false}, desc: "short3", publisher: "PubC", status: "error", converted: true},
	}

	rows, err := newDB.Query("SELECT title, asin, description, publisher, status, converted FROM books ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	i := 0
	for rows.Next() {
		if i >= len(wants) {
			t.Error("more rows returned than expected")
			break
		}
		w := wants[i]
		var title, desc, publisher, status string
		var asin sql.NullString
		var convBool int64
		if err := rows.Scan(&title, &asin, &desc, &publisher, &status, &convBool); err != nil {
			t.Fatal(err)
		}
		converted := convBool == 1

		if title != w.title {
			t.Errorf("book %d title = %q, want %q", i+1, title, w.title)
		}
		if asin.Valid != w.asin.Valid || (asin.Valid && asin.String != w.asin.String) {
			t.Errorf("book %d asin = %+v, want %+v", i+1, asin, w.asin)
		}
		if desc != w.desc {
			t.Errorf("book %d description = %q, want %q", i+1, desc, w.desc)
		}
		if publisher != w.publisher {
			t.Errorf("book %d publisher = %q, want %q", i+1, publisher, w.publisher)
		}
		if status != w.status {
			t.Errorf("book %d status = %q, want %q", i+1, status, w.status)
		}
		if converted != w.converted {
			t.Errorf("book %d converted = %v, want %v (CRITICAL: converted field not preserved)", i+1, converted, w.converted)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if i != 3 {
		t.Errorf("got %d book rows, want 3", i)
	}
}

// --- TestMigratePeople ---

func TestMigratePeople(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	// Insert 3 books into legacy
	_, err := legacy.Exec(`INSERT INTO importer_book (id, title, asin)
		VALUES (1, 'Book One', 'B001'), (2, 'Book Two', 'B002'), (3, 'Book Three', '')`)
	if err != nil {
		t.Fatal(err)
	}

	// Insert 2 authors (one with ASIN, one without)
	_, err = legacy.Exec(`INSERT INTO importer_author (id, first_name, last_name, asin)
		VALUES (1, 'Jane', 'Doe', 'B08T7RLZJ4'), (2, 'John', 'Smith', '')`)
	if err != nil {
		t.Fatal(err)
	}

	// Insert 2 narrators
	_, err = legacy.Exec(`INSERT INTO importer_narrator (id, first_name, last_name)
		VALUES (1, 'Alice', 'Wonder'), (2, 'Bob', 'Builder')`)
	if err != nil {
		t.Fatal(err)
	}

	// Author-book M2M: Jane Doe -> Book One, John Smith -> Book Two
	_, err = legacy.Exec(`INSERT INTO importer_author_books (id, book_id, author_id)
		VALUES (1, 1, 1), (2, 2, 2)`)
	if err != nil {
		t.Fatal(err)
	}

	// Narrator-book M2M: Alice Wonder -> Book One, Bob Builder -> Book Three
	_, err = legacy.Exec(`INSERT INTO importer_narrator_books (id, book_id, narrator_id)
		VALUES (1, 1, 1), (2, 3, 2)`)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-insert books into new DB (migratePeople expects them to exist)
	_, err = newDB.Exec(`INSERT INTO books (id, title, asin)
		VALUES (1, 'Book One', 'B001'), (2, 'Book Two', 'B002'), (3, 'Book Three', '')`)
	if err != nil {
		t.Fatal(err)
	}

	count, err := migratePeople(legacy, newDB)
	if err != nil {
		t.Fatalf("migratePeople error: %v", err)
	}

	// 2 authors + 2 narrators = 4
	if count != 4 {
		t.Errorf("migratePeople count = %d, want 4", count)
	}

	type personWant struct {
		bookID int64
		name   string
		role   string
		asin   string
	}
	wants := []personWant{
		{bookID: 1, name: "Jane Doe", role: "author", asin: "B08T7RLZJ4"},
		{bookID: 2, name: "John Smith", role: "author", asin: ""},
		{bookID: 1, name: "Alice Wonder", role: "narrator", asin: ""},
		{bookID: 3, name: "Bob Builder", role: "narrator", asin: ""},
	}

	rows, err := newDB.Query("SELECT book_id, name, role, asin FROM people ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	i := 0
	for rows.Next() {
		if i >= len(wants) {
			t.Error("more person rows returned than expected")
			break
		}
		w := wants[i]
		var bookID int64
		var name, role, asin string
		if err := rows.Scan(&bookID, &name, &role, &asin); err != nil {
			t.Fatal(err)
		}
		if bookID != w.bookID {
			t.Errorf("person %d book_id = %d, want %d", i+1, bookID, w.bookID)
		}
		if name != w.name {
			t.Errorf("person %d name = %q, want %q", i+1, name, w.name)
		}
		if role != w.role {
			t.Errorf("person %d role = %q, want %q", i+1, role, w.role)
		}
		if asin != w.asin {
			t.Errorf("person %d asin = %q, want %q", i+1, asin, w.asin)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if i != 4 {
		t.Errorf("got %d person rows, want 4", i)
	}
}

// TestRecoverPeopleIdempotent verifies that re-running the people recovery
// pass does not append duplicate people rows.
func TestRecoverPeopleIdempotent(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	// One legacy book with an author and a narrator.
	_, err := legacy.Exec(`INSERT INTO importer_book (id, title, asin) VALUES (1, 'Book One', 'B001')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`INSERT INTO importer_author (id, first_name, last_name, asin) VALUES (1, 'Jane', 'Doe', '')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`INSERT INTO importer_narrator (id, first_name, last_name) VALUES (1, 'Alice', 'Wonder')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`INSERT INTO importer_author_books (id, book_id, author_id) VALUES (1, 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`INSERT INTO importer_narrator_books (id, book_id, narrator_id) VALUES (1, 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}

	// Books must already exist in the new DB for the recovery pass.
	_, err = newDB.Exec(`INSERT INTO books (id, title, asin) VALUES (1, 'Book One', 'B001')`)
	if err != nil {
		t.Fatal(err)
	}

	mapping, err := buildBookMapping(newDB)
	if err != nil {
		t.Fatalf("buildBookMapping: %v", err)
	}

	authors, narrators, err := recoverPeople(legacy, newDB, mapping)
	if err != nil {
		t.Fatalf("first recoverPeople: %v", err)
	}
	if authors != 1 || narrators != 1 {
		t.Errorf("first recovery = (%d authors, %d narrators), want (1, 1)", authors, narrators)
	}

	authors, narrators, err = recoverPeople(legacy, newDB, mapping)
	if err != nil {
		t.Fatalf("second recoverPeople: %v", err)
	}
	if authors != 0 || narrators != 0 {
		t.Errorf("second recovery = (%d authors, %d narrators), want (0, 0) — re-run must be a no-op", authors, narrators)
	}

	var count int
	if err := newDB.QueryRow("SELECT COUNT(*) FROM people").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("people rows after re-run = %d, want 2 (no duplicates)", count)
	}
}

// --- TestMigrateSettings ---

func TestMigrateSettings(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	_, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
		completed_directory, num_cpus, output_scheme)
		VALUES (1, '/tmp/input', '/tmp/output', '/tmp/done', 4, '{author}/{title}')`)
	if err != nil {
		t.Fatal(err)
	}

	err = migrateSettings(legacy, newDB, "")
	if err != nil {
		t.Fatalf("migrateSettings error: %v", err)
	}

	var id int
	var inputDir, outputDir, completedDir, outputScheme string
	var numCPUs, maxConcurrent int

	row := newDB.QueryRow("SELECT id, input_dir, output_dir, completed_dir, num_cpus, max_concurrent, output_scheme FROM settings WHERE id = 1")
	if err := row.Scan(&id, &inputDir, &outputDir, &completedDir, &numCPUs, &maxConcurrent, &outputScheme); err != nil {
		t.Fatal(err)
	}

	if id != 1 {
		t.Errorf("settings id = %d, want 1", id)
	}
	if inputDir != "/tmp/input" {
		t.Errorf("input_dir = %q, want %q", inputDir, "/tmp/input")
	}
	if outputDir != "/tmp/output" {
		t.Errorf("output_dir = %q, want %q", outputDir, "/tmp/output")
	}
	if completedDir != "/tmp/done" {
		t.Errorf("completed_dir = %q, want %q", completedDir, "/tmp/done")
	}
	if numCPUs != 4 {
		t.Errorf("num_cpus = %d, want 4", numCPUs)
	}
	if maxConcurrent != 1 {
		t.Errorf("max_concurrent = %d, want 1 (carry-through default)", maxConcurrent)
	}
	if outputScheme != "{author}/{title}" {
		t.Errorf("output_scheme = %q, want %q", outputScheme, "{author}/{title}")
	}
}

// --- TestMigrateSettingsCarriesNonDefaultMaxConcurrent ---

// The migration must not flatten a non-default concurrency: the settings row
// in the new DB already carries max_concurrent = 4, and migrateSettings must
// carry it through instead of resetting it to the DEFAULT 1.
func TestMigrateSettingsCarriesNonDefaultMaxConcurrent(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	_, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
		completed_directory, num_cpus, output_scheme)
		VALUES (1, '/tmp/input', '/tmp/output', '/tmp/done', 4, '{author}/{title}')`)
	if err != nil {
		t.Fatal(err)
	}
	// Seed the new-schema row with a non-default concurrency.
	if _, err := newDB.Exec(`INSERT INTO settings (id, max_concurrent) VALUES (1, 4)`); err != nil {
		t.Fatal(err)
	}

	err = migrateSettings(legacy, newDB, "")
	if err != nil {
		t.Fatalf("migrateSettings error: %v", err)
	}

	var maxConcurrent int
	if err := newDB.QueryRow("SELECT max_concurrent FROM settings WHERE id = 1").Scan(&maxConcurrent); err != nil {
		t.Fatal(err)
	}
	if maxConcurrent != 4 {
		t.Errorf("max_concurrent = %d, want 4 (carry-through, not the DEFAULT 1)", maxConcurrent)
	}
}

// --- TestMigrateSettingsNoRows ---

func TestMigrateSettingsNoRows(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })

	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}

	// No importer_setting row inserted
	err := migrateSettings(legacy, newDB, "")
	if err != nil {
		t.Fatalf("migrateSettings with no rows returned error: %v", err)
	}
}

// --- TestMigrateSettingsCarriesLiveCredentialValues (row 53) ---

// The new DB must arrive carrying an audiobookdb_api_key / base URL (DB row
// or live YAML/env value) and a settings migration must NOT wipe them:
// the existing row wins, and the live base URL is used when the row is
// empty.
func TestMigrateSettingsCarriesLiveCredentialValues(t *testing.T) {
	t.Run("existing row wins", func(t *testing.T) {
		legacy := newLegacyDB(t)
		t.Cleanup(func() { legacy.Close() })
		newDB := newEmptyDB(t)
		t.Cleanup(func() { newDB.Close() })
		if err := setupNewSchema(newDB); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
			completed_directory, num_cpus, output_scheme)
			VALUES (1, '/legacy/in', '/legacy/out', '/legacy/done', 2, '{author}/{title}')`); err != nil {
			t.Fatal(err)
		}
		// Row already present with the user's credentials and a live
		// external-API key (enabled + digest) that must survive the merge.
		if _, err := newDB.Exec(`INSERT INTO settings (id, audiobookdb_api_key, audiobookdb_base_url, m4b_merge_binary, api_enabled, api_key_digest)
			VALUES (1, 'db-key', 'https://audiobookdb.org/api', 'm4b-merge', 1, 'aabbccdd')`); err != nil {
			t.Fatal(err)
		}

		if err := migrateSettings(legacy, newDB, "https://live.example/api"); err != nil {
			t.Fatalf("migrateSettings: %v", err)
		}
		var apiKey, baseURL, inputDir, apiDigest string
		var apiEnabled int
		if err := newDB.QueryRow("SELECT audiobookdb_api_key, audiobookdb_base_url, input_dir, api_enabled, api_key_digest FROM settings WHERE id = 1").
			Scan(&apiKey, &baseURL, &inputDir, &apiEnabled, &apiDigest); err != nil {
			t.Fatal(err)
		}
		if apiEnabled != 1 {
			t.Errorf("api_enabled = %d, want 1 (external API key survived the merge)", apiEnabled)
		}
		if apiDigest != "aabbccdd" {
			t.Errorf("api_key_digest = %q, want aabbccdd (survived the merge)", apiDigest)
		}
		if apiKey != "db-key" {
			t.Errorf("api key = %q, want db-key (carried through)", apiKey)
		}
		if baseURL != "https://audiobookdb.org/api" {
			t.Errorf("base URL = %q, want existing row value (row wins over live)", baseURL)
		}
		if inputDir != "/legacy/in" {
			t.Errorf("input_dir = %q, want /legacy/in (legacy value migrated)", inputDir)
		}
	})

	t.Run("live base URL fills empty row", func(t *testing.T) {
		legacy := newLegacyDB(t)
		t.Cleanup(func() { legacy.Close() })
		newDB := newEmptyDB(t)
		t.Cleanup(func() { newDB.Close() })
		if err := setupNewSchema(newDB); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
			completed_directory, num_cpus, output_scheme)
			VALUES (1, '/legacy/in', '/legacy/out', '/legacy/done', 2, '{author}/{title}')`); err != nil {
			t.Fatal(err)
		}

		// No existing row → live base URL (YAML/env) is carried into the
		// merged row instead of the hard-coded default.
		if err := migrateSettings(legacy, newDB, "https://audiobookdb.org/api"); err != nil {
			t.Fatalf("migrateSettings: %v", err)
		}
		var baseURL string
		if err := newDB.QueryRow("SELECT audiobookdb_base_url FROM settings WHERE id = 1").Scan(&baseURL); err != nil {
			t.Fatal(err)
		}
		if baseURL != "https://audiobookdb.org/api" {
			t.Errorf("base URL = %q, want the live value", baseURL)
		}
	})
}

// --- TestMigrateSettingsPreservesLegacyTokenMarker ---

// A merge regression resetting legacy_token_migrated to 0 would re-arm the
// legacy-token migration: after a later user disable (which clears the
// digest) the row would read "fresh and unconsumed" and the next boot would
// re-seed the token into a running deployment. The surviving row's marker
// — like the api flag + digest next to it — must pass through the merge.
func TestMigrateSettingsPreservesLegacyTokenMarker(t *testing.T) {
	// The seeded row's (api_enabled, api_key_digest, marker) triple and the
	// value the merge must leave in the marker column.
	tests := []struct {
		name   string
		marker int
	}{
		{"marker-one-in-comes-out", 1},
		{"marker-zero-in-stays", 0}, // no magic consumption in the merge path
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			legacy := newLegacyDB(t)
			t.Cleanup(func() { legacy.Close() })
			newDB := newEmptyDB(t)
			t.Cleanup(func() { newDB.Close() })
			if err := setupNewSchema(newDB); err != nil {
				t.Fatal(err)
			}
			if _, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
				completed_directory, num_cpus, output_scheme)
				VALUES (1, '/legacy/in', '/legacy/out', '/legacy/done', 2, '{author}/{title}')`); err != nil {
				t.Fatal(err)
			}
			// Row with the external-API state + marker the merge must
			// carry through, mirroring the credential-preservation test.
			if _, err := newDB.Exec(`INSERT INTO settings (id, audiobookdb_api_key, audiobookdb_base_url, m4b_merge_binary, api_enabled, api_key_digest, legacy_token_migrated)
				VALUES (1, 'db-key', 'https://audiobookdb.org/api', 'm4b-merge', 1, 'aabbccdd', ?)`, tc.marker); err != nil {
				t.Fatal(err)
			}

			if err := migrateSettings(legacy, newDB, "https://live.example/api"); err != nil {
				t.Fatalf("migrateSettings: %v", err)
			}
			var apiKey, inputDir, apiDigest string
			var apiEnabled, marker int
			if err := newDB.QueryRow("SELECT audiobookdb_api_key, input_dir, api_enabled, api_key_digest, legacy_token_migrated FROM settings WHERE id = 1").
				Scan(&apiKey, &inputDir, &apiEnabled, &apiDigest, &marker); err != nil {
				t.Fatal(err)
			}
			if marker != tc.marker {
				t.Fatalf("legacy_token_migrated = %d, want %d (marker survived the merge)", marker, tc.marker)
			}
			// The credential assertions confirm the test proves the
			// merge ran on this row, not a no-op.
			if apiEnabled != 1 || apiDigest != "aabbccdd" || apiKey != "db-key" || inputDir != "/legacy/in" {
				t.Errorf("merged row disagreeing with the credential-preservation rule: (enabled=%d, digest=%q, key=%q, input_dir=%q)",
					apiEnabled, apiDigest, apiKey, inputDir)
			}
		})
	}
}

// TestMigrateSettingsCarriesIndexingEnabled pins the whole-row
// INSERT OR REPLACE against silently resetting the indexing opt-in: the
// new DB row's indexing_enabled (read as existingIndexingEnabled) must
// survive the merge, not be reset to the column DEFAULT 0, which would
// disable the index on every legacy migration.
func TestMigrateSettingsCarriesIndexingEnabled(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })
	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
		completed_directory, num_cpus, output_scheme)
		VALUES (1, '/legacy/in', '/legacy/out', '/legacy/done', 2, '{author}/{title}')`); err != nil {
		t.Fatal(err)
	}
	// The existing new-DB row carries the opt-in flag the merge must
	// preserve through the INSERT OR REPLACE.
	if _, err := newDB.Exec(`INSERT INTO settings (id, indexing_enabled) VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}

	if err := migrateSettings(legacy, newDB, ""); err != nil {
		t.Fatalf("migrateSettings: %v", err)
	}
	var enabled int
	if err := newDB.QueryRow("SELECT indexing_enabled FROM settings WHERE id = 1").Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 {
		t.Fatalf("indexing_enabled = %d after migration, want 1 (whole-row INSERT OR REPLACE reset the opt-in to DEFAULT 0)", enabled)
	}
}

// TestMigrateSettingsCarriesCoverResolution pins the whole-row INSERT OR
// REPLACE against resetting the cover-resolution preference: the new-DB
// row's cover_resolution (a NON-DEFAULT value, so the assertion cannot be
// satisfied by the column DEFAULT) must survive the merge, and the legacy
// directory values must be copied into the migrated row. A test that only
// seeded the default would still pass if the replacement omitted
// cover_resolution and reset it to 'original'.
func TestMigrateSettingsCarriesCoverResolution(t *testing.T) {
	legacy := newLegacyDB(t)
	t.Cleanup(func() { legacy.Close() })
	newDB := newEmptyDB(t)
	t.Cleanup(func() { newDB.Close() })
	if err := setupNewSchema(newDB); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory,
		completed_directory, num_cpus, output_scheme)
		VALUES (1, '/legacy/in', '/legacy/out', '/legacy/done', 2, '{author}/{title}')`); err != nil {
		t.Fatal(err)
	}
	// The existing new-DB row carries the non-default cover resolution the
	// merge must preserve through the INSERT OR REPLACE.
	if _, err := newDB.Exec(`INSERT INTO settings (id, cover_resolution) VALUES (1, 'large')`); err != nil {
		t.Fatal(err)
	}

	if err := migrateSettings(legacy, newDB, ""); err != nil {
		t.Fatalf("migrateSettings: %v", err)
	}
	var coverRes, inputDir, outputDir, completedDir string
	if err := newDB.QueryRow("SELECT cover_resolution, input_dir, output_dir, completed_dir FROM settings WHERE id = 1").
		Scan(&coverRes, &inputDir, &outputDir, &completedDir); err != nil {
		t.Fatal(err)
	}
	if coverRes != "large" {
		t.Fatalf("cover_resolution = %q after migration, want 'large' (whole-row INSERT OR REPLACE reset the preference to the DEFAULT)", coverRes)
	}
	// The legacy directory values were copied into the migrated row.
	if inputDir != "/legacy/in" || outputDir != "/legacy/out" || completedDir != "/legacy/done" {
		t.Errorf("directories after migration = (%q, %q, %q); want (/legacy/in, /legacy/out, /legacy/done) (the legacy directories were not copied)", inputDir, outputDir, completedDir)
	}
}

// --- TestCheckLegacyTables ---

func TestCheckLegacyTables(t *testing.T) {
	t.Run("all tables present", func(t *testing.T) {
		db := newLegacyDB(t)
		t.Cleanup(func() { db.Close() })

		err := checkLegacyTables(db)
		if err != nil {
			t.Errorf("checkLegacyTables with all tables: unexpected error: %v", err)
		}
	})

	t.Run("no tables", func(t *testing.T) {
		db := newEmptyDB(t)
		t.Cleanup(func() { db.Close() })
		// Create empty schema without legacy table names — just create an unrelated table
		_, err := db.Exec("CREATE TABLE IF NOT EXISTS some_other_table (id INTEGER PRIMARY KEY)")
		if err != nil {
			t.Fatal(err)
		}

		err = checkLegacyTables(db)
		if err == nil {
			t.Error("checkLegacyTables with no legacy tables: expected error, got nil")
		}
	})

	t.Run("only importer_book", func(t *testing.T) {
		db := newEmptyDB(t)
		t.Cleanup(func() { db.Close() })
		_, err := db.Exec("CREATE TABLE IF NOT EXISTS importer_book (id INTEGER PRIMARY KEY)")
		if err != nil {
			t.Fatal(err)
		}

		err = checkLegacyTables(db)
		if err != nil {
			t.Errorf("checkLegacyTables with importer_book only: unexpected error: %v", err)
		}
	})
}

// --- TestRunLegacyMigration ---

// writeLegacyDB creates a temp file with the legacy Django schema and the
// given seed data, returning the file path.
func writeLegacyDB(t *testing.T, seed func(db *sql.DB)) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite3")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := setupLegacySchema(db); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(db)
	}
	db.Close()
	return path
}

// newFileDB creates a new SQLite DB at a temp path with the new schema.
func newFileDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "bragibooks.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := setupNewSchema(db); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestRunLegacyMigration(t *testing.T) {
	legacyPath := writeLegacyDB(t, func(db *sql.DB) {
		// Statuses
		_, _ = db.Exec(`INSERT INTO importer_status (id, status) VALUES (1, 'Done'), (2, 'Error')`)

		// Books
		_, _ = db.Exec(`INSERT INTO importer_book (id, title, asin, short_desc, long_desc,
			release_date, series, publisher, lang, runtime_length_minutes, format_type,
			src_path, dest_path, cover_image_link, created_at, updated_at, status_id, converted)
			VALUES
			(1, 'Book One', 'B001', 'short1', 'long1', '2024-01-01', 'Series A', 'PubA', 'en', 120, 'm4b', '/in/1', '/out/1', 'http://cover/1', '2024-01-01', '2024-01-02', 1, 1),
			(2, 'Book Two', 'B002', 'short2', '', '2024-02-01', '', 'PubB', 'en', 90, 'm4b', '/in/2', '/out/2', '', '2024-02-01', '2024-02-02', 2, 0),
			(3, 'Book Three', '', 'short3', '', '2024-03-01', '', 'PubC', 'en', 60, 'm4b', '/in/3', '/out/3', '', '2024-03-01', '2024-03-02', 1, 0)`)

		// Authors (with ASINs)
		_, _ = db.Exec(`INSERT INTO importer_author (id, first_name, last_name, asin) VALUES (1, 'Jane', 'Doe', 'B08T7RLZJ4'), (2, 'John', 'Smith', 'B01AY7PSG4')`)

		// Narrators
		_, _ = db.Exec(`INSERT INTO importer_narrator (id, first_name, last_name) VALUES (1, 'Alice', 'Wonder')`)

		// M2M
		_, _ = db.Exec(`INSERT INTO importer_author_books (id, book_id, author_id) VALUES (1, 1, 1), (2, 2, 2)`)
		_, _ = db.Exec(`INSERT INTO importer_narrator_books (id, book_id, narrator_id) VALUES (1, 1, 1)`)

		// Settings
		_, _ = db.Exec(`INSERT INTO importer_setting (id, input_directory, output_directory, completed_directory, num_cpus, output_scheme)
			VALUES (1, '/input', '/output', '/done', 4, '{author}/{title}')`)
	})

	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	result, err := RunLegacyMigration(legacyPath, newDB, "")
	if err != nil {
		t.Fatalf("RunLegacyMigration error: %v", err)
	}
	if result.Books != 3 {
		t.Errorf("books = %d, want 3", result.Books)
	}
	if result.People != 3 {
		t.Errorf("people = %d, want 3 (2 authors + 1 narrator)", result.People)
	}

	// Verify books
	var bookCount int
	if err := newDB.QueryRow("SELECT COUNT(*) FROM books").Scan(&bookCount); err != nil {
		t.Fatal(err)
	}
	if bookCount != 3 {
		t.Errorf("book count in DB = %d, want 3", bookCount)
	}

	// Verify a specific book's fields
	var title, status, srcPath string
	var converted bool
	err = newDB.QueryRow("SELECT title, status, src_path, converted FROM books WHERE asin = 'B001'").Scan(&title, &status, &srcPath, &converted)
	if err != nil {
		t.Fatal(err)
	}
	if title != "Book One" {
		t.Errorf("title = %q, want %q", title, "Book One")
	}
	if status != "done" {
		t.Errorf("status = %q, want %q", status, "done")
	}
	if srcPath != "/in/1" {
		t.Errorf("src_path = %q, want %q", srcPath, "/in/1")
	}
	if !converted {
		t.Error("converted = false, want true")
	}

	// Verify people
	var peopleCount int
	if err := newDB.QueryRow("SELECT COUNT(*) FROM people").Scan(&peopleCount); err != nil {
		t.Fatal(err)
	}
	if peopleCount != 3 {
		t.Errorf("people count in DB = %d, want 3", peopleCount)
	}

	// Verify author ASINs were migrated
	var authorASINCount int
	if err := newDB.QueryRow("SELECT COUNT(*) FROM people WHERE role = 'author' AND asin != ''").Scan(&authorASINCount); err != nil {
		t.Fatal(err)
	}
	if authorASINCount != 2 {
		t.Errorf("authors with ASIN = %d, want 2", authorASINCount)
	}

	// Verify specific author ASIN
	var janeASIN string
	err = newDB.QueryRow("SELECT asin FROM people WHERE name = 'Jane Doe' AND role = 'author'").Scan(&janeASIN)
	if err != nil {
		t.Fatal(err)
	}
	if janeASIN != "B08T7RLZJ4" {
		t.Errorf("Jane Doe asin = %q, want %q", janeASIN, "B08T7RLZJ4")
	}

	// Verify settings
	var inputDir, outputDir, completedDir, outputScheme string
	var numCPUs int
	err = newDB.QueryRow("SELECT input_dir, output_dir, completed_dir, num_cpus, output_scheme FROM settings WHERE id = 1").
		Scan(&inputDir, &outputDir, &completedDir, &numCPUs, &outputScheme)
	if err != nil {
		t.Fatal(err)
	}
	if inputDir != "/input" {
		t.Errorf("input_dir = %q, want %q", inputDir, "/input")
	}
	if outputDir != "/output" {
		t.Errorf("output_dir = %q, want %q", outputDir, "/output")
	}
	if completedDir != "/done" {
		t.Errorf("completed_dir = %q, want %q", completedDir, "/done")
	}
	if numCPUs != 4 {
		t.Errorf("num_cpus = %d, want 4", numCPUs)
	}
	if outputScheme != "{author}/{title}" {
		t.Errorf("output_scheme = %q, want %q", outputScheme, "{author}/{title}")
	}

	// Verify legacy DB file is untouched (still has data)
	legacyDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer legacyDB.Close()
	var legacyBookCount int
	if err := legacyDB.QueryRow("SELECT COUNT(*) FROM importer_book").Scan(&legacyBookCount); err != nil {
		t.Fatal(err)
	}
	if legacyBookCount != 3 {
		t.Errorf("legacy DB book count = %d, want 3 (legacy DB should be untouched)", legacyBookCount)
	}
}

func TestRunLegacyMigration_EmptyLegacy(t *testing.T) {
	// Legacy DB with schema but no rows
	legacyPath := writeLegacyDB(t, nil)

	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	result, err := RunLegacyMigration(legacyPath, newDB, "")
	if err != nil {
		t.Fatalf("RunLegacyMigration on empty legacy: %v", err)
	}
	if result.Books != 0 {
		t.Errorf("books = %d, want 0", result.Books)
	}
	if result.People != 0 {
		t.Errorf("people = %d, want 0", result.People)
	}

	// Settings should still have no row (migrateSettings returns nil for no rows)
	var count int
	if err := newDB.QueryRow("SELECT COUNT(*) FROM settings").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("settings count = %d, want 0", count)
	}
}

func TestRunLegacyMigration_InvalidLegacyPath(t *testing.T) {
	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	// Non-existent file — sql.Open succeeds but checkLegacyTables should fail
	_, err := RunLegacyMigration("/nonexistent/path/db.sqlite3", newDB, "")
	if err == nil {
		t.Fatal("expected error for non-existent legacy DB path, got nil")
	}
}

func TestRunLegacyMigration_NotALegacyDB(t *testing.T) {
	// Create a DB without legacy tables
	dir := t.TempDir()
	path := filepath.Join(dir, "notlegacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE random_table (id INTEGER PRIMARY KEY)")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	_, err = RunLegacyMigration(path, newDB, "")
	if err == nil {
		t.Fatal("expected error for non-legacy DB, got nil")
	}
}

func TestRunLegacyMigration_LegacyDBUntouched(t *testing.T) {
	legacyPath := writeLegacyDB(t, func(db *sql.DB) {
		_, _ = db.Exec(`INSERT INTO importer_status (id, status) VALUES (1, 'Done')`)
		_, _ = db.Exec(`INSERT INTO importer_book (id, title, asin, short_desc, long_desc, release_date, series, publisher, lang, runtime_length_minutes, format_type, src_path, dest_path, cover_image_link, created_at, updated_at, status_id, converted) VALUES (1, 'Test', 'B001', '', '', '', '', '', '', 0, '', '', '', '', '', '', 1, 0)`)
	})

	// Get file size before migration
	infoBefore, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}

	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	_, err = RunLegacyMigration(legacyPath, newDB, "")
	if err != nil {
		t.Fatalf("RunLegacyMigration error: %v", err)
	}

	// File size should be unchanged (read-only, no modifications)
	infoAfter, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if infoBefore.Size() != infoAfter.Size() {
		t.Errorf("legacy DB file size changed: before=%d, after=%d (should be untouched)", infoBefore.Size(), infoAfter.Size())
	}
}

// TestRunLegacyMigrationRollsBackPartialWrites covers the deferred-rollback
// path: migrateBooks writes rows into the transaction first, then
// migratePeople fails — the whole transaction must roll back, leaving the
// new database empty.
func TestRunLegacyMigrationRollsBackPartialWrites(t *testing.T) {
	legacyPath := writeLegacyDB(t, func(db *sql.DB) {
		_, _ = db.Exec(`INSERT INTO importer_status (id, status) VALUES (1, 'Done')`)
		_, _ = db.Exec(`INSERT INTO importer_book (id, title, asin, short_desc, long_desc, release_date, series, publisher, lang, runtime_length_minutes, format_type, src_path, dest_path, cover_image_link, created_at, updated_at, status_id, converted)
			VALUES (1, 'Book One', 'B001', 'short1', 'long1', '2024-01-01', '', 'PubA', 'en', 120, 'm4b', '/in/1', '/out/1', '', '2024-01-01', '2024-01-02', 1, 0)`)
		_, _ = db.Exec(`INSERT INTO importer_author (id, first_name, last_name, asin) VALUES (1, 'Jane', 'Doe', 'B001')`)
		_, _ = db.Exec(`INSERT INTO importer_narrator (id, first_name, last_name) VALUES (1, 'Alice', 'Wonder')`)
		_, _ = db.Exec(`INSERT INTO importer_author_books (id, book_id, author_id) VALUES (1, 1, 1)`)
		_, _ = db.Exec(`INSERT INTO importer_narrator_books (id, book_id, narrator_id) VALUES (1, 1, 1)`)
	})

	newDB, _ := newFileDB(t)
	t.Cleanup(func() { newDB.Close() })

	// Force every people insert to fail, after the books were already
	// written into the migration transaction.
	if _, err := newDB.Exec(`
		CREATE TRIGGER fail_people_insert
		BEFORE INSERT ON people
		BEGIN
			SELECT RAISE(ABORT, 'forced people insert failure');
		END
	`); err != nil {
		t.Fatal(err)
	}

	result, err := RunLegacyMigration(legacyPath, newDB, "")
	if err == nil {
		t.Fatal("expected RunLegacyMigration to fail on people insert, got nil error")
	}
	if result != nil {
		t.Errorf("expected nil result on failure, got %+v", result)
	}

	// The transaction must have rolled back: no books, no people.
	var booksCount, peopleCount int
	if err := newDB.QueryRow(`SELECT COUNT(*) FROM books`).Scan(&booksCount); err != nil {
		t.Fatal(err)
	}
	if booksCount != 0 {
		t.Errorf("books rows after rollback = %d, want 0", booksCount)
	}
	if err := newDB.QueryRow(`SELECT COUNT(*) FROM people`).Scan(&peopleCount); err != nil {
		t.Fatal(err)
	}
	if peopleCount != 0 {
		t.Errorf("people rows after rollback = %d, want 0", peopleCount)
	}
}
