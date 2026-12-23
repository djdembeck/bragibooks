package db

import (
	"database/sql"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
)

// migration is a single schema migration step.
type migration struct {
	version int
	sql     string
}

// migrations is the ordered list of all schema migrations.
// Each migration is idempotent — it uses IF NOT EXISTS where applicable.
var migrations = []migration{
	{
		version: 1,
		sql: `
CREATE TABLE IF NOT EXISTS migration_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT UNIQUE NOT NULL,
	applied_at TEXT DEFAULT (datetime('now'))
);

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
	created_at TEXT DEFAULT (datetime('now')),
	updated_at TEXT DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_books_status ON books(status);
CREATE INDEX IF NOT EXISTS idx_books_asin ON books(asin);
CREATE INDEX IF NOT EXISTS idx_books_audiobookdb_book_id ON books(audiobookdb_book_id);

CREATE TABLE IF NOT EXISTS people (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	book_id INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	role TEXT NOT NULL CHECK(role IN ('author', 'narrator')),
	audiobookdb_person_id TEXT,
	created_at TEXT DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_people_book_id ON people(book_id);

CREATE TABLE IF NOT EXISTS settings (
	id INTEGER PRIMARY KEY CHECK(id = 1),
	audiobookdb_api_key TEXT DEFAULT '',
	m4b_merge_binary TEXT DEFAULT 'm4b-merge',
	input_dir TEXT DEFAULT '',
	output_dir TEXT DEFAULT '',
	completed_dir TEXT DEFAULT '',
	num_cpus INTEGER DEFAULT 1,
	output_scheme TEXT DEFAULT '{author}/{title}',
	region TEXT DEFAULT 'us',
	created_at TEXT DEFAULT (datetime('now')),
	updated_at TEXT DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS processing_jobs (
	id TEXT PRIMARY KEY,
	book_id INTEGER REFERENCES books(id) ON DELETE SET NULL,
	m4b_merge_args TEXT,
	status TEXT DEFAULT 'queued',
	output TEXT DEFAULT '',
	error TEXT DEFAULT '',
	output_file TEXT,
	started_at TEXT,
	completed_at TEXT,
	created_at TEXT DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_processing_jobs_status ON processing_jobs(status);
CREATE INDEX IF NOT EXISTS idx_processing_jobs_book_id ON processing_jobs(book_id);
`,
	},
	{
		version: 2,
		sql: `
ALTER TABLE books ADD COLUMN converted BOOLEAN DEFAULT 0;

`,
	},
	{
		version: 3,
		sql: `
ALTER TABLE settings ADD COLUMN audiobookdb_base_url TEXT DEFAULT 'https://audiobookdb.org/api';

`,
	},
	{
		version: 4,
		sql: `
ALTER TABLE people ADD COLUMN asin TEXT DEFAULT '';

`,
	},
	{
		version: 5,
		sql: `
ALTER TABLE settings ADD COLUMN api_enabled BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE settings ADD COLUMN api_key_digest TEXT NOT NULL DEFAULT '';

`,
	},
	{
		version: 6,
		sql: `
ALTER TABLE settings ADD COLUMN legacy_token_migrated BOOLEAN NOT NULL DEFAULT 0;

`,
	},
	{
		version: 7,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN action TEXT NOT NULL DEFAULT 'merge';

`,
	},
	{
		// v8: the audit detail (import path, book title) lives in its own
		// column. Until v7 the detail was stuffed into m4b_merge_args as
		// {"detail": ...}, which collides with the merge args contract
		// ({"src_paths": [...]}) that processJob decodes. Pre-existing rows
		// keep NULL: they predate the audit rows the column exists for, and
		// the UI renders no detail for them — same as for merge jobs.
		version: 8,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN detail TEXT;

`,
	},
	{
		// v9 is an empty marker. Its original two book override columns were
		// replaced by named output profiles (v10) before the schema shipped,
		// so re-adding them here would resurrect columns v10 drops.
		version: 9,
		sql: `
`,
	},
	{
		version: 10,
		sql: `
CREATE TABLE IF NOT EXISTS output_profiles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL COLLATE NOCASE UNIQUE,
	output_dir TEXT NOT NULL DEFAULT '',
	output_scheme TEXT NOT NULL DEFAULT '',
	created_at TEXT DEFAULT (datetime('now')),
	updated_at TEXT DEFAULT (datetime('now'))
);

ALTER TABLE books DROP COLUMN output_dir_override;
ALTER TABLE books DROP COLUMN path_format_override;

`,
	},
	{
		// v11: durable enqueue order. created_at has second precision, so a
		// batch of jobs can share a timestamp; rowid supplies the insertion
		// order for existing rows, and every new row takes max+1.
		version: 11,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN queue_seq INTEGER;
UPDATE processing_jobs SET queue_seq = rowid WHERE queue_seq IS NULL;
CREATE INDEX IF NOT EXISTS idx_processing_jobs_queue_seq ON processing_jobs(queue_seq);

`,
	},
	{
		version: 12,
		sql: `
CREATE TABLE IF NOT EXISTS book_source_metadata (
    book_id INTEGER PRIMARY KEY REFERENCES books(id) ON DELETE CASCADE,
    payload TEXT NOT NULL,
    extracted_at TEXT NOT NULL DEFAULT (datetime('now'))
);
`,
	},
	{
		// v13: the book status the job found at queue time. Cancelling a
		// RUNNING job must restore the book to that pre-queue status, not to
		// a hard-coded 'matched' (which demotes a reprocessed 'done' book
		// and promotes a 'pending' one). Pre-v13 rows are NULL: the cancel
		// path falls back to the old 'matched' behavior for them.
		version: 13,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN book_pre_status TEXT;
`,
	},
	{
		// v14: opt-in input-directory index. source_index stores one row per
		// path under the input root (files + directories) with change-detection
		// signals (size, modtime) and a JSON payload of pre-extracted evidence;
		// index_state is a single id=1 row describing the last completed scan.
		version: 14,
		sql: `
CREATE TABLE IF NOT EXISTS source_index (
    path TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    type TEXT NOT NULL,
    size INTEGER NOT NULL DEFAULT 0,
    modtime TEXT NOT NULL DEFAULT '',
    payload TEXT NOT NULL DEFAULT '{}',
    indexed_at TEXT NOT NULL DEFAULT (datetime('now')),
    seen_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_source_index_modtime ON source_index(modtime);

CREATE TABLE IF NOT EXISTS index_state (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    root TEXT NOT NULL DEFAULT '',
    entries INTEGER NOT NULL DEFAULT 0,
    last_run_at TEXT,
    status TEXT NOT NULL DEFAULT 'never',
    detail TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE settings ADD COLUMN indexing_enabled BOOLEAN NOT NULL DEFAULT 0;
`,
	},
	{
		// v15: authoritative processing snapshots. book_snapshots stores the
		// operator's SELECTED catalog record per book, captured at Match
		// save / metadata edit: the effective metadata (title, ordered
		// authors/narrators — array order is the path/author order — series,
		// description, genres, year), the canonical AudiobookDB book id
		// ({book_id} token), the selected release id, an integer-millisecond
		// chapter list, and a local cover filename under the covers
		// directory (immutable artwork reference, staged into the job's own
		// staging root at run time). A job's m4b_merge_args now embeds a
		// copy of its book's snapshot (snapshot_version >= 1); jobs captured
		// before this column (snapshot_version = 0) are legacy and are
		// resolved explicitly at queue time, never guessed.
		version: 15,
		sql: `
CREATE TABLE IF NOT EXISTS book_snapshots (
    book_id INTEGER PRIMARY KEY REFERENCES books(id) ON DELETE CASCADE,
    audiobookdb_book_id TEXT NOT NULL DEFAULT '',
    audiobookdb_release_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    authors TEXT NOT NULL DEFAULT '[]',
    narrators TEXT NOT NULL DEFAULT '[]',
    series_name TEXT NOT NULL DEFAULT '',
    series_position TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    genres TEXT NOT NULL DEFAULT '[]',
    year INTEGER,
    cover_file TEXT NOT NULL DEFAULT '',
    chapters TEXT NOT NULL DEFAULT '[]',
    captured_at TEXT NOT NULL DEFAULT (datetime('now'))
);

ALTER TABLE processing_jobs ADD COLUMN snapshot_version INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		// v16: per-field metadata write selection (#518) and the subtitle
		// capture. settings.metadata_fields stores the explicit selection as
		// a JSON array ("[]" = write nothing); an EMPTY string means "not
		// set" and the all-supported-available default applies — the same
		// nil-vs-explicit distinction the Go config uses. book_snapshots
		// gains subtitle so the title and subtitle write selections are
		// backed by independently captured values (the engine's independent
		// title/subtitle component policies, M1, need the subtitle value to
		// write it and to preserve it across a title write).
		version: 16,
		sql: `
ALTER TABLE settings ADD COLUMN metadata_fields TEXT NOT NULL DEFAULT '';
ALTER TABLE settings ADD COLUMN metadata_chapters TEXT NOT NULL DEFAULT 'write';
ALTER TABLE book_snapshots ADD COLUMN subtitle TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v17: manual metadata overrides. One durable per-book override row,
		// separate from the book_snapshots catalog capture: the capture
		// records the selected catalog record (and re-takes it on every
		// match/save), while this row records the OPERATOR'S explicit
		// per-field intent on top of it — an edited value, an explicit clear
		// (remove the embedded tag), or no opinion (the catalog value
		// applies). Effective metadata = catalog capture with the override
		// layer applied, and only the effective values name the output and
		// feed the selected writes. Storage conventions per field:
		//   - scalar text (title, subtitle, series, description): '' = no
		//     override (the field's own "clear" lives in the cleared list,
		//     because a blank value is a legal catalog state);
		//   - people arrays (authors, narrators, genres): '' = no override,
		//     '[]' = explicitly empty;
		//   - year: NULL = no override, a value = the edited year; an
		//     explicit clear is the 'year' entry in cleared (the column
		//     alone cannot carry all three states);
		//   - cleared: JSON array of field names the operator explicitly
		//     cleared (remove the embedded tag from the output), distinct
		//     from resetting to the catalog value;
		//   - cover: cover_source '' = no override (the catalog cover
		//     applies), 'clear' = remove the cover from the output, 'file'
		//     = the operator's own artwork (cover_file, an immutable local
		//     asset under the covers directory);
		//   - chapters: '' = no override (the selected release's chapters
		//     and the chapter write policy apply), a JSON array (possibly
		//     empty = remove chapters) = the operator's explicit list.
		// A queued job embeds a copy of the row in its snapshot, so later
		// edits change future jobs only.
		version: 17,
		sql: `
CREATE TABLE IF NOT EXISTS book_metadata_overrides (
    book_id INTEGER PRIMARY KEY REFERENCES books(id) ON DELETE CASCADE,
    title TEXT NOT NULL DEFAULT '',
    subtitle TEXT NOT NULL DEFAULT '',
    authors TEXT NOT NULL DEFAULT '',
    narrators TEXT NOT NULL DEFAULT '',
    series_name TEXT NOT NULL DEFAULT '',
    series_position TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    genres TEXT NOT NULL DEFAULT '',
    year INTEGER,
    cleared TEXT NOT NULL DEFAULT '[]',
    cover_source TEXT NOT NULL DEFAULT '',
    cover_file TEXT NOT NULL DEFAULT '',
    cover_url TEXT NOT NULL DEFAULT '',
    chapters TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
`,
	},
	{
		// v18: persist the index partial-write guard. A scan that fails
		// mid-upsert leaves source_index partially written (bounded batches
		// commit independently); listings must fall back to the filesystem
		// on that root until a clean scan completes. The guard was
		// in-memory only, so a restart dropped it and the partial table was
		// served as authoritative until an operator triggered a clean scan.
		// Persisting it (root string, '' = clean) makes the guard survive a
		// restart; a clean terminal on the root clears it, same as before.
		version: 18,
		sql: `
ALTER TABLE index_state ADD COLUMN write_failed_root TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v19: the queue request that created the job (a per-request UUID
		// shared by every job the request enqueued). The queue page's
		// completion banner reports per request: queue_seq alone cannot
		// separate two requests enqueued back to back, because queue_seq
		// is MAX+1 per insert and completed rows are never pruned, so their
		// sequences stay contiguous. Audit rows and pre-v19 rows stay NULL
		// — the banner groups those by queue_seq adjacency as before.
		version: 19,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN batch_id TEXT;
`,
	},
	{
		// v20: index the batch_id lookups. v19 added the column only, so
		// the newest-batch probe (batch_id IS NOT NULL, highest queue_seq)
		// and the paged batch-row fetch (batch_id = ?, ordered by
		// queue_seq) both ran full table scans. (batch_id, queue_seq)
		// serves both: equality on batch_id with the queue_seq ordering,
		// and the IS NOT NULL probe via a reverse index scan. The
		// book-scoped batch fetch stays on idx_processing_jobs_book_id.
		version: 20,
		sql: `
CREATE INDEX IF NOT EXISTS idx_processing_jobs_batch_id ON processing_jobs(batch_id, queue_seq);
`,
	},
	{
		// v21: a batch is CLOSED once the request that created it has
		// finished enqueuing every job (StartProcessing sets this after its
		// final insert). The latest-batch aggregate's all_terminal is what
		// the completion banner reads, and it is computed over WHATEVER rows
		// currently share the batch_id — so a read that lands mid-enqueue
		// (a batch's early jobs already terminal, the rest not yet inserted)
		// would report all_terminal=true with a PARTIAL total and announce
		// completion for a batch that is not yet whole. all_terminal now
		// also requires the closure marker, so a mid-enqueue aggregate is
		// in-flight (the banner stays put) until the enqueue has finished.
		// Legacy/audit rows and any batch created before this column carry
		// 0; they never surface as a "newest batch" (batch_id is NULL), so
		// the marker's absence is inert for them.
		version: 21,
		sql: `
ALTER TABLE processing_jobs ADD COLUMN batch_closed INTEGER NOT NULL DEFAULT 0;
UPDATE processing_jobs SET batch_closed = 1 WHERE batch_id IS NOT NULL;
`,
	},
	{
		// v22: the authoritative snapshot gains the book's Audible ASIN,
		// captured EXPLICITLY at Match save (the selection's external ASIN)
		// or by a metadata update that names an ASIN — and cleared when the
		// catalog selection changes without an ASIN. It is never backfilled
		// from books.asin for historical rows: a row captured before this
		// column (or on a book whose ASIN was edited without a Match save)
		// stays '' until a Match save or an explicit ASIN update rewrites
		// it, so a stale books.asin can never name output the operator
		// never selected. Feeds the {asin} naming token (restored in
		// m4b-merge 2.3.0, resolver_version 2).
		version: 22,
		sql: `
ALTER TABLE book_snapshots ADD COLUMN asin TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v23: output file mode (#523). Settings choose how the finished
		// .m4b relates to the source: copy (default), move, hardlink, or
		// symlink. Non-copy modes apply only to single native-copy runs.
		version: 23,
		sql: `
ALTER TABLE settings ADD COLUMN file_mode TEXT NOT NULL DEFAULT 'copy';
`,
	},
	{
		// v24: upstream-metadata-only settings. metadata_upstream_only
		// makes the matched AudiobookDB metadata authoritative (an
		// embedded tag the upstream record does not carry is removed);
		// '' = the documented default (on — an absent stored value reads
		// as true at every consumer). metadata_extra_atoms selects the
		// engine's non-core atom policy: '' or "preserve" (default) or
		// "clear" (remove every unowned mp4ameta-named atom).
		version: 24,
		sql: `
ALTER TABLE settings ADD COLUMN metadata_upstream_only TEXT NOT NULL DEFAULT '';
ALTER TABLE settings ADD COLUMN metadata_extra_atoms TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v25: the authoritative snapshot gains the publisher, captured
		// from the selected release's publisher credits at Match save (the
		// same release.PublisherName() path the Match evidence uses). It
		// feeds the engine's publisher write policy (©pub). Existing rows
		// with a SELECTED RELEASE are backfilled from their book row so a
		// historical capture keeps its publisher; a book row with no
		// publisher leaves the snapshot '' (no publisher captured). A
		// snapshot with no selected release stays '' — new captures
		// deliberately leave those blank, so the backfill must not copy a
		// stale book-row publisher into them.
		version: 25,
		sql: `
ALTER TABLE book_snapshots ADD COLUMN publisher TEXT NOT NULL DEFAULT '';
UPDATE book_snapshots SET publisher = COALESCE((SELECT publisher FROM books WHERE books.id = book_snapshots.book_id), '') WHERE publisher = '' AND audiobookdb_release_id <> '';
`,
	},
	{
		// v26: the per-book upstream override. NULL follows the global
		// metadata_upstream_only setting; true/false overrides it for this
		// book (written by the focused-review Match save). It freezes onto
		// the job's write selection at queue time.
		version: 26,
		sql: `
ALTER TABLE books ADD COLUMN upstream_override INTEGER;
`,
	},
	{
		// v27: the import-page completion lookup scans
		// WHERE status = 'done' AND src_path IN (...). idx_books_status
		// alone leaves every status='done' row to probe against the IN
		// list; the composite (status, src_path) index serves that exact
		// predicate in one seek per listed path. Single-column
		// src_path would be wider without narrowing the status
		// predicate, so the composite is the small, exact fit. Lands
		// after develop's v26 (upstream override) so the two branches'
		// migrations no longer collide.
		version: 27,
		sql: `
CREATE INDEX IF NOT EXISTS idx_books_status_src_path ON books(status, src_path);
`,
	},
	{
		// v28: the catalog cover resolution. cover_resolution selects the
		// resolution of the catalog cover embedded into the output:
		// "original" (default) embeds the full-resolution AudiobookDB
		// original; "detail"/"large"/"medium"/"small" embed the matching
		// derivative. It is a capture-time property of the stored cover
		// file, not a queue-time freeze. Lands after develop's v27
		// (import-page completion index) so the two branches' migrations
		// no longer collide.
		//
		// The completion index is created here TOO: a database that ran
		// the previous PR revision's v27 (the cover_resolution column
		// only) has v27 in migration_log but no idx_books_status_src_path,
		// and RunMigrations skips v27 by name, so the index would never be
		// created on that upgrade path (finding: the import completion
		// lookup stayed on the slower status-only path). The statement is
		// IF NOT EXISTS, so the v27-history path that already ran the
		// index is unaffected and both v27 histories converge.
		version: 28,
		sql: `
ALTER TABLE settings ADD COLUMN cover_resolution TEXT NOT NULL DEFAULT 'original';
CREATE INDEX IF NOT EXISTS idx_books_status_src_path ON books(status, src_path);
`,
	},
	{
		// v29: the completion index, re-asserted for the both-logged
		// history. A database that ran BOTH of the previous PR revision's
		// migrations — the column-only v27 (cover_resolution) and the
		// column-add v28 — has v27 and v28 in migration_log but no
		// idx_books_status_src_path, and RunMigrations skips both by name,
		// so the index would never be created on that upgrade path. This
		// migration carries the same idempotent CREATE INDEX IF NOT EXISTS
		// statement, so it runs even when both v27 and v28 are logged;
		// the histories that already have the index are unaffected
		// (IF NOT EXISTS makes the statement a no-op there).
		version: 29,
		sql: `
CREATE INDEX IF NOT EXISTS idx_books_status_src_path ON books(status, src_path);
`,
	},
	{
		// v30: independent opt-in output-media index. Paths and metadata
		// remain read-only review evidence; per-root state records whether
		// a scan can support a meaningful absence result. Lands after
		// develop's v29 so the two histories do not collide.
		version: 30,
		sql: `
ALTER TABLE settings ADD COLUMN output_indexing_enabled BOOLEAN NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS output_index (
    candidate_id TEXT NOT NULL UNIQUE,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    size INTEGER NOT NULL DEFAULT 0,
    modtime TEXT NOT NULL DEFAULT '',
    file_identity TEXT NOT NULL DEFAULT '',
    payload TEXT NOT NULL DEFAULT '{}',
    indexed_at TEXT NOT NULL DEFAULT (datetime('now')),
    seen_at TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (root, path)
);
CREATE INDEX IF NOT EXISTS idx_output_index_root_path ON output_index(root, path);

CREATE TABLE IF NOT EXISTS output_index_state (
    root TEXT PRIMARY KEY,
    entries INTEGER NOT NULL DEFAULT 0,
    last_run_at TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'never',
    detail TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0
);
`,
	},
	{
		// v31: the portable-metadata snapshot columns. The snapshot's series
		// becomes a JSON array list column (the engine's series list, like
		// authors/genres/chapters), and the capture gains language, isbn, and
		// the full release date (display-only; it never crosses to the
		// engine). The scalar series_name/series_position columns are dropped:
		// the runner skips a drop when the column is already absent, and a
		// fresh database (v15 never applied) simply has no such columns.
		//
		// BEFORE the drop, the first scalar series entry is backfilled into
		// the list column (finding F1): a book queued after the upgrade
		// WITHOUT a Match save runs as a fresh resolver-4 job whose series
		// list is empty, so the {series_name}/{series_position} path segments
		// would vanish and an upstream-only job would clear the series atoms.
		// The backfill carries the operator's stored series across the
		// cutover; rows with no scalar series_name stay '[]' (re-captured on
		// the next Match save). The UPDATE is guarded (series = '[]' AND
		// series_name != '') so it is idempotent, and the runner skips it when
		// the scalar columns are already gone (a re-apply after a lost log row).
		version: 31,
		sql: `
ALTER TABLE book_snapshots ADD COLUMN language TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN isbn TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN release_date TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN series TEXT NOT NULL DEFAULT '[]';
-- MIGRATION-SKIP-UNLESS book_snapshots(series_name, series_position)
UPDATE book_snapshots SET series = json_array(json_object('name', series_name, 'position', series_position)) WHERE series = '[]' AND series_name != '';
ALTER TABLE book_snapshots DROP COLUMN series_name;
ALTER TABLE book_snapshots DROP COLUMN series_position;
`,
	},
	{
		// v32: ASIN region normalization settings. The two new columns
		// follow the same YAML → DB → defaults precedence as
		// indexing_enabled (no env pin): the bare ADD COLUMN statements
		// are auto-skipped when the column exists (idempotent re-apply).
		version: 32,
		sql: `
ALTER TABLE settings ADD COLUMN region_normalization_enabled BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE settings ADD COLUMN audnexus_base_url TEXT NOT NULL DEFAULT 'https://api.audnex.us';
`,
	},
	{
		// v33: ASIN region registry. asin_region maps a library ASIN to
		// its own region and its US counterpart; asin_region_state
		// persists the normalization scan's progress. region is the
		// ASIN's own region (us when the ASIN already resolves in the US
		// region); us_asin is the US counterpart (empty when the ASIN is
		// already US, or when no US counterpart was found).
		version: 33,
		sql: `
CREATE TABLE IF NOT EXISTS asin_region (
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
);
`,
	},
	{
		// v34: retain the exact registry URL whose complete revalidation
		// most recently settled. An empty value forces the first pass to
		// revalidate existing mappings after upgrading from v33.
		version: 34,
		sql: `
ALTER TABLE asin_region_state ADD COLUMN applied_registry_url TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v35: native USAC output selection. output_codec selects the output
		// codec policy (auto default, match, usac). output_bitrate_kbps is an
		// optional fixed total audio-stream bitrate in kbit/s; NULL keeps the
		// mode's preserved or legacy bitrate behavior. Existing rows keep the
		// legacy "auto" policy and no explicit target.
		version: 35,
		sql: `
ALTER TABLE settings ADD COLUMN output_codec TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE settings ADD COLUMN output_bitrate_kbps INTEGER;
`,
	},
	{
		// v36: per-ASIN normalization outcome. A completed pass can settle an
		// ASIN as normalized or failed; failed rows preserve any existing
		// mapping, and automatic scans skip both outcomes so only unprocessed
		// ASINs are probed. Existing rows default to normalized.
		version: 36,
		sql: `
ALTER TABLE asin_region ADD COLUMN outcome TEXT NOT NULL DEFAULT 'normalized';
`,
	},
}

// RunMigrations applies all pending schema migrations in order.
// It tracks applied migrations in the migration_log table.
//
// Each migration's SQL statements are executed inside a single
// transaction together with its migration_log INSERT, so a migration is
// either fully applied (schema + log row) or absent — a crash mid-migration
// cannot leave the schema half-applied with the log row already present.
// Within a migration, every statement is applied idempotently:
//   - statements containing "IF NOT EXISTS" or CREATE TRIGGER/INDEX are
//     skipped when the object already exists;
//   - bare "ALTER TABLE ... ADD COLUMN" statements are skipped when the
//     column already exists;
//   - bare "ALTER TABLE ... DROP COLUMN" statements are skipped when the
//     column is already absent.
//
// This makes a migration safe to re-apply even without its log row.
func RunMigrations(db *sql.DB) error {
	if err := ensureMigrationLogTable(db); err != nil {
		return fmt.Errorf("failed to ensure migration_log table: %w", err)
	}

	applied, err := getAppliedNames(db)
	if err != nil {
		return fmt.Errorf("failed to read applied migrations: %w", err)
	}

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].version < migrations[j].version
	})

	if applied["v31"] || applied["v32"] {
		for _, version := range []int{31, 32, 33} {
			if err := replayRenumberedMigration(db, version); err != nil {
				return err
			}
		}
	}

	for _, m := range migrations {
		name := fmt.Sprintf("v%d", m.version)
		if applied[name] {
			continue
		}

		log.Printf("Applying migration %s", name)

		if err := applyMigration(db, name, m.sql); err != nil {
			return fmt.Errorf("migration v%d failed: %w", m.version, err)
		}
	}

	return nil
}

// replayRenumberedMigration repairs databases that applied either side of
// the v31 version collision before the ASIN migrations were renumbered. Each
// object is checked independently so partial schemas can converge safely.
func replayRenumberedMigration(db *sql.DB, version int) error {
	var stmts string
	switch version {
	case 31:
		stmts = strings.Join(missingRegionNormalizationSettingsStatements(db), ";\n")
	case 32:
		replayStmts := missingRegionNormalizationSettingsStatements(db)
		if !tableExistsDB(db, "asin_region") {
			replayStmts = append(replayStmts, `CREATE TABLE IF NOT EXISTS asin_region (
    asin TEXT PRIMARY KEY,
    region TEXT NOT NULL DEFAULT '',
    us_asin TEXT NOT NULL DEFAULT '',
    normalized_at TEXT NOT NULL DEFAULT (datetime('now')),
    outcome TEXT NOT NULL DEFAULT 'normalized'
)`)
		}
		if !tableExistsDB(db, "asin_region_state") {
			replayStmts = append(replayStmts, `CREATE TABLE IF NOT EXISTS asin_region_state (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    status TEXT NOT NULL DEFAULT 'never',
    detail TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    total INTEGER NOT NULL DEFAULT 0,
    normalized INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0,
    last_run_at TEXT NOT NULL DEFAULT '',
    applied_registry_url TEXT NOT NULL DEFAULT ''
)`)
		}
		stmts = strings.Join(replayStmts, ";\n")
	case 33:
		if columnExistsDB(db, "book_snapshots", "language") && columnExistsDB(db, "book_snapshots", "isbn") && columnExistsDB(db, "book_snapshots", "release_date") && columnExistsDB(db, "book_snapshots", "series") && !columnExistsDB(db, "book_snapshots", "series_name") && !columnExistsDB(db, "book_snapshots", "series_position") {
			return nil
		}
		stmts = `
ALTER TABLE book_snapshots ADD COLUMN language TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN isbn TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN release_date TEXT NOT NULL DEFAULT '';
ALTER TABLE book_snapshots ADD COLUMN series TEXT NOT NULL DEFAULT '[]';
-- MIGRATION-SKIP-UNLESS book_snapshots(series_name, series_position)
UPDATE book_snapshots SET series = json_array(json_object('name', series_name, 'position', series_position)) WHERE series = '[]' AND series_name != '';
ALTER TABLE book_snapshots DROP COLUMN series_name;
ALTER TABLE book_snapshots DROP COLUMN series_position;
`
	default:
		return nil
	}

	if strings.TrimSpace(stmts) == "" {
		return nil
	}
	if err := applyMigration(db, fmt.Sprintf("replay-v%d", version), stmts); err != nil {
		return fmt.Errorf("replay renumbered migration v%d: %w", version, err)
	}
	return nil
}

func missingRegionNormalizationSettingsStatements(db *sql.DB) []string {
	var stmts []string
	if !columnExistsDB(db, "settings", "region_normalization_enabled") {
		stmts = append(stmts, "ALTER TABLE settings ADD COLUMN region_normalization_enabled BOOLEAN NOT NULL DEFAULT 0")
	}
	if !columnExistsDB(db, "settings", "audnexus_base_url") {
		stmts = append(stmts, "ALTER TABLE settings ADD COLUMN audnexus_base_url TEXT NOT NULL DEFAULT 'https://api.audnex.us'")
	}
	return stmts
}

func columnExistsDB(db *sql.DB, table, column string) bool {
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

func tableExistsDB(db *sql.DB, table string) bool {
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// applyMigration executes stmts in one transaction, ending with the
// migration_log INSERT, so schema change and log entry commit atomically.
func applyMigration(db *sql.DB, name, stmts string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	defer tx.Rollback()

	stmts = strings.TrimSpace(stmts)
	if stmts == "" {
		// Nothing to apply (e.g. an already-satisfied migration): just
		// record it so it is not re-attempted on the next run.
	}
	for _, stmt := range splitStatements(stmts) {
		if stmtIsSkippable(tx, stmt) {
			continue
		}
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("apply %q: %w", truncate(stmt, 60), err)
		}
	}

	if _, err := tx.Exec(
		"INSERT INTO migration_log (name) VALUES (?)",
		name,
	); err != nil {
		return fmt.Errorf("failed to record migration %s: %w", name, err)
	}

	return tx.Commit()
}

// splitStatements splits SQL on semicolons, ignoring semicolons inside
// string literals (the migration SQL has none today, but it keeps the
// splitter honest if a future migration needs to).
func splitStatements(sqlText string) []string {
	var out []string
	var cur strings.Builder
	inString := false
	for _, r := range sqlText {
		switch {
		case inString:
			cur.WriteRune(r)
			if r == '\'' {
				inString = false
			}
		case r == '\'':
			inString = true
			cur.WriteRune(r)
		case r == ';':
			s := strings.TrimSpace(cur.String())
			if s != "" {
				out = append(out, s)
			}
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// alterAddColumnRe recognizes a bare ALTER TABLE ... ADD COLUMN statement.
var alterAddColumnRe = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(\w+)\s+ADD\s+(?:COLUMN\s+)?(\w+)`)

// alterDropColumnRe recognizes a bare ALTER TABLE ... DROP COLUMN statement.
var alterDropColumnRe = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(\w+)\s+DROP\s+(?:COLUMN\s+)?(\w+)`)

// migrationSkipGuardRe recognizes the self-annotating skip guard a guarded
// data-migration statement carries: a leading line comment of the form
// "-- MIGRATION-SKIP-UNLESS <table>(<col>, <col>, ...)". It captures the
// target table and the comma-separated column list the statement requires.
var migrationSkipGuardRe = regexp.MustCompile(`(?is)^--\s*MIGRATION-SKIP-UNLESS\s+(\w+)\s*\(([^)]*)\)`)

// columnExistsInTable reports via pragma_table_info whether table carries
// the named column; false on any query error.
func columnExistsInTable(tx *sql.Tx, table, column string) bool {
	var n int
	if err := tx.QueryRow(
		"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?",
		table, column,
	).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// stmtIsSkippable reports whether the statement is already satisfied by the
// current schema and can be skipped (idempotent re-application).
//
// Statements carrying "IF NOT EXISTS" are self-guarding and MUST run (they
// are the idempotent form), so the only forms worth prechecking are the two
// bare ALTER TABLE column statements and the annotated guarded-UPDATE form:
//   - "ADD COLUMN" (migrations v2-v5): skipped when the column already
//     exists, making a re-invocation after a lost log row safe.
//   - "DROP COLUMN" (migration v10's cleanup of the superseded v9 book
//     columns): skipped when the column is already absent, so re-applying
//     v10 — or healing a lost v9 log row after v10 has run — never fails on
//     the already-dropped column. A fresh database (v9 never applied)
//     simply has no such columns and the drops are skipped too; a database
//     that already ran the old unreleased v9 gets them removed.
//   - a guarded UPDATE (migration v31's series backfill), annotated with a
//     leading "-- MIGRATION-SKIP-UNLESS <table>(<cols>)" line comment: the
//     comment names the columns the statement requires on <table>. When any
//     named column is already absent, the statement is a no-op on the
//     current schema and is skipped, so re-applying v31 after a lost log
//     row — with series_name/series_position already dropped — never fails
//     on the missing columns. The guard is explicit (it never guesses which
//     columns a bare UPDATE reads), so an unannotated UPDATE is never
//     skipped.
//
// Any other bare, non-idempotent statement is executed and would fail
// loudly if its object already exists — the intended behavior for a
// migration that is genuinely not idempotent.
func stmtIsSkippable(tx *sql.Tx, stmt string) bool {
	upper := strings.ToUpper(strings.TrimSpace(stmt))
	if strings.Contains(upper, "IF NOT EXISTS") {
		return false
	}
	if m := alterAddColumnRe.FindStringSubmatch(stmt); m != nil {
		return columnExistsInTable(tx, m[1], m[2])
	}
	if m := alterDropColumnRe.FindStringSubmatch(stmt); m != nil {
		return !columnExistsInTable(tx, m[1], m[2])
	}
	if m := migrationSkipGuardRe.FindStringSubmatch(stmt); m != nil {
		table, colList := m[1], m[2]
		for _, col := range strings.Split(colList, ",") {
			col = strings.TrimSpace(col)
			if col == "" {
				continue
			}
			if !columnExistsInTable(tx, table, col) {
				return true
			}
		}
	}
	return false
}

// truncate shortens s to n chars for readable migration errors.
func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ensureMigrationLogTable creates the tracking table if it doesn't exist.
func ensureMigrationLogTable(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS migration_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			applied_at TEXT DEFAULT (datetime('now'))
		)
	`)
	return err
}

// getAppliedNames returns a set of already-applied migration names.
func getAppliedNames(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query("SELECT name FROM migration_log ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	applied := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		applied[name] = true
	}
	return applied, rows.Err()
}
