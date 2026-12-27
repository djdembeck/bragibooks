package models

import "database/sql"

// Book represents an audiobook in the library.
type Book struct {
	ID                   int64          `db:"id" json:"id"`
	Title                string         `db:"title" json:"title"`
	ASIN                 sql.NullString `db:"asin" json:"asin"`
	AudiobookdbBookID    sql.NullString `db:"audiobookdb_book_id" json:"audiobookdb_book_id"`
	AudiobookdbReleaseID sql.NullString `db:"audiobookdb_release_id" json:"audiobookdb_release_id"`
	Description          string         `db:"description" json:"description"`
	ReleaseDate          string         `db:"release_date" json:"release_date"`
	Series               string         `db:"series" json:"series"`
	Publisher            string         `db:"publisher" json:"publisher"`
	Language             string         `db:"language" json:"language"`
	RuntimeLengthMinutes int            `db:"runtime_length_minutes" json:"runtime_length_minutes"`
	FormatType           string         `db:"format_type" json:"format_type"`
	SrcPath              string         `db:"src_path" json:"src_path"`
	DestPath             string         `db:"dest_path" json:"dest_path"`
	Status               string         `db:"status" json:"status"`
	StatusMessage        string         `db:"status_message" json:"status_message"`
	CoverImageURL        string         `db:"cover_image_url" json:"cover_image_url"`
	UpstreamOverride     *bool          `db:"upstream_override" json:"upstream_override"`
	CreatedAt            string         `db:"created_at" json:"created_at"`
	UpdatedAt            string         `db:"updated_at" json:"updated_at"`
	// The books.converted column (legacy migration provenance) is
	// intentionally NOT part of the API contract: no book-read query
	// selects it and nothing updates it, so it could only ever report
	// false. It stays in the schema for migration fidelity.
}

// Person represents an author or narrator linked to a book.
type Person struct {
	ID                  int64          `db:"id" json:"id"`
	BookID              int64          `db:"book_id" json:"book_id"`
	Name                string         `db:"name" json:"name"`
	Role                string         `db:"role" json:"role"` // "author" or "narrator"
	AudiobookdbPersonID sql.NullString `db:"audiobookdb_person_id" json:"audiobookdb_person_id"`
	CreatedAt           string         `db:"created_at" json:"created_at"`
}

// BookWithPeople is a Book enriched with its authors and narrators.
type BookWithPeople struct {
	Book
	Authors   []Person `json:"authors"`
	Narrators []Person `json:"narrators"`
	// SourceASIN is a read-only projection of the source metadata's ASIN
	// field, populated only in the pending list view. A nil value means
	// unknown (no row, malformed row, or incomplete snapshot). It never
	// writes to books.asin.
	SourceASIN *SourceASIN `json:"source_asin,omitempty"`
	// SourceAuthors is a read-only projection of the source metadata's
	// author credits (split on the credit separators), populated only in
	// the pending list view. Nil means no complete author evidence. It
	// lets the Match selection prefer a catalog record whose authors the
	// source agrees with, and never writes to the people table.
	SourceAuthors []string `json:"source_authors,omitempty"`
	// CatalogSearchQuery is a read-only projection composing the source's
	// embedded title, author, and narrator into one catalog-search string
	// (title first, then author, then narrator), populated only in the
	// pending list view. It falls back to the book's own title when the
	// source carries no title, so a book with a stored metadata row always
	// carries the query; it is empty only when the book has no stored
	// metadata row at all. It drives the Match page's automatic title
	// fallback and its manual "Search catalog" seed; it never writes to
	// the books table.
	CatalogSearchQuery string `json:"catalog_search_query,omitempty"`
	// CatalogDiscovery is a read-only projection of the source's clean
	// automatic catalog-search seed: the embedded title (or the
	// filename-derived book title when the source carries no embedded
	// title), plus one reliable author credit when the source carries it.
	// Narrators are deliberately absent from this seed (they pollute
	// automatic discovery); the manual CatalogSearchQuery keeps its full
	// title/author/narrator composition. It is populated only in the
	// pending list view, is nil when no usable title is available, and
	// never writes to the books table.
	CatalogDiscovery *CatalogDiscovery `json:"catalog_discovery,omitempty"`
	// SourceReleaseHints is a read-only projection of the source metadata's
	// release-distinguishing attributes (narrators, runtime, date, publisher,
	// language, volume). It is populated only in the pending list view and
	// is used by the client scorer to pick the closest catalog release. It
	// never writes to the books table.
	SourceReleaseHints *SourceReleaseHints `json:"source_release_hints,omitempty"`
	// SourceFormat is a narrow read-only projection of the source audio
	// format (codec label, bitrate, layout, sample rate, container). It is
	// derived from the stored source metadata and never writes to the books
	// table; format_type remains the container format column.
	SourceFormat *SourceFormat `json:"source_format,omitempty"`
	// MatchEvidence is the optional Match presentation report. The pending
	// list carries a source-only report (read status, no selection); the
	// per-selection report is served by GET /api/books/{id}/match-evidence.
	MatchEvidence *MatchEvidence `json:"match_evidence,omitempty"`
}

// SourceFormat is a narrow read-only codec projection: display-ready codec
// (USAC for an xHE-AAC/AOT 42 stream), the underlying container separately,
// and the measured audio properties that surfaces show beside it. It never
// exposes raw tags or the full source snapshot.
type SourceFormat struct {
	Codec              string `json:"codec,omitempty"`
	Profile            string `json:"profile,omitempty"`
	Container          string `json:"container,omitempty"`
	AudioBitrateBPS    int64  `json:"audio_bitrate_bps,omitempty"`
	Channels           int    `json:"channels,omitempty"`
	ChannelLayout      string `json:"channel_layout,omitempty"`
	SampleRate         int    `json:"sample_rate,omitempty"`
	AudioConfiguration string `json:"audio_configuration,omitempty"`
	StreamCount        int    `json:"stream_count,omitempty"`
}

// SourceASIN status values.
const (
	SourceASINPresent   = "present"
	SourceASINAmbiguous = "ambiguous"
	SourceASINMissing   = "missing"
	SourceASINUnknown   = "unknown"
)

// SourceASIN is the read-only source-ASIN projection attached to books in
// the pending list response. The raw source metadata payload is never
// exposed through this type.
type SourceASIN struct {
	Status         string `json:"status"` // "present" | "ambiguous" | "missing" | "unknown"
	Value          string `json:"value,omitempty"`
	Count          int    `json:"count,omitempty"`
	Source         string `json:"source,omitempty"` // "embedded" | "filename"
	CountTruncated bool   `json:"count_truncated,omitempty"`
	// USASIN is the stored US-region counterpart of Value, populated from
	// the asin_region registry when a normalization scan has settled this
	// ASIN. Empty when the ASIN is already US, when no US counterpart was
	// found, or when no mapping is stored. It is a read-only enrichment:
	// deriveSourceASIN stays pure and the projection is attached separately.
	USASIN string `json:"us_asin,omitempty"`
	// Region is the ASIN's own region (e.g. "jp"), populated from the
	// asin_region registry when a normalization scan has settled this ASIN.
	// Empty when no mapping is stored.
	Region string `json:"region,omitempty"`
}

// CatalogDiscovery is the clean automatic catalog-search seed projected
// from the source metadata: the embedded title (or the filename-derived
// fallback title) and, when reliable, one author credit in its raw
// spelling. Narrators are not part of this seed.
type CatalogDiscovery struct {
	Title  string `json:"title"`
	Author string `json:"author,omitempty"`
}

// SourceReleaseHints is the read-only projection of the source metadata's
// release-distinguishing attributes, used by the client scorer to pick the
// closest catalog release. It is a pure projection: never writes to the
// books table; never feeds the save path.
type SourceReleaseHints struct {
	// Narrators are the source's narrator credits, split on credit
	// separators and normalized like deriveSourceAuthors. Nil means no
	// complete narrator evidence.
	Narrators []string `json:"narrators,omitempty"`
	// RuntimeMs is the source's total runtime in milliseconds. 0 means
	// unknown (no duration data or incomplete pass).
	RuntimeMs int64 `json:"runtime_ms,omitempty"`
	// Date is the first value of the source's date field. Empty means
	// unknown.
	Date string `json:"date,omitempty"`
	// Publisher is the first value of the source's publisher field. Empty
	// means unknown.
	Publisher string `json:"publisher,omitempty"`
	// Language is the first value of the source's language field. Empty
	// means unknown.
	Language string `json:"language,omitempty"`
	// Volume is the source's volume assertion, read from the title text
	// or the raw `part` tag. 0 means no assertion. A conflicting assertion
	// across files yields 0.
	Volume int `json:"volume,omitempty"`
}

// ProcessingJob tracks an m4b-merge processing job.
type ProcessingJob struct {
	ID           string        `db:"id" json:"id"`
	BookID       sql.NullInt64 `db:"book_id" json:"book_id"`
	M4bMergeArgs string        `db:"m4b_merge_args" json:"-"` // serialized CLI args
	Action       string        `db:"action" json:"action"`    // merge | metadata_update | import
	Detail       *string       `db:"detail" json:"detail,omitempty"`
	Status       string        `db:"status" json:"status"`
	Output       string        `db:"output" json:"output"`
	Error        *string       `db:"error" json:"error"`
	OutputFile   *string       `db:"output_file" json:"output_file"`
	StartedAt    *string       `db:"started_at" json:"started_at"`
	CompletedAt  *string       `db:"completed_at" json:"completed_at"`
	CreatedAt    string        `db:"created_at" json:"created_at"`
	// QueueSeq is the durable enqueue order. SQLite's created_at is only
	// second-precision, so a batch would otherwise have no stable FIFO tie.
	QueueSeq int64 `db:"queue_seq" json:"queue_seq"`
	// BatchID is the queue request that created the job, shared by every
	// job one request enqueues. The queue page's completion banner reports
	// per request, so back-to-back requests never merge into one batch.
	// NULL for pre-v19 rows (batch_id was introduced by migration v19),
	// which the banner groups by queue_seq adjacency; the jobs API omits
	// the field for those.
	BatchID *string `db:"batch_id" json:"-"`
	// BookPreStatus is the book's status at queue time; cancelling a running
	// job restores the book to this (not a hard-coded 'matched'), so a
	// reprocessed 'done' book is not demoted and a 'pending' one is not
	// promoted. NULL for jobs queued before v13.
	BookPreStatus sql.NullString `db:"book_pre_status" json:"-"`
}

// OutputProfile is a named, reusable output destination for queue batches:
// an optional output-directory override (empty inherits the global output
// directory at queue time) and an optional relative path format (empty
// inherits the global format at queue time). Profiles are settings, not
// book attributes: jobs store fully-resolved snapshots of the selected
// profile, never profile references.
type OutputProfile struct {
	ID           int64  `db:"id" json:"id"`
	Name         string `db:"name" json:"name"`
	OutputDir    string `db:"output_dir" json:"output_dir"`
	OutputScheme string `db:"output_scheme" json:"output_scheme"`
	CreatedAt    string `db:"created_at" json:"created_at"`
	UpdatedAt    string `db:"updated_at" json:"updated_at"`
}

// Settings holds application configuration persisted in the database.
type Settings struct {
	AudiobookdbAPIKey  string `db:"audiobookdb_api_key" json:"-"`
	AudiobookdbBaseURL string `db:"audiobookdb_base_url" json:"audiobookdb_base_url"`
	M4bMergeBinary     string `db:"m4b_merge_binary" json:"m4b_merge_binary"`
	InputDir           string `db:"input_dir" json:"input_dir"`
	OutputDir          string `db:"output_dir" json:"output_dir"`
	CompletedDir       string `db:"completed_dir" json:"completed_dir"`
	NumCPUs            int    `db:"num_cpus" json:"num_cpus"`
	OutputScheme       string `db:"output_scheme" json:"output_scheme"`
	Region             string `db:"region" json:"region"`
	APIEndpointEnabled bool   `db:"api_enabled" json:"-"`
	APIKeyDigest       string `db:"api_key_digest" json:"-"`
	// LegacyTokenMigrated marks that the one-time BRAGIBOOKS_ADMIN_TOKEN
	// migration has run; it never changes again (finding: one-shot marker).
	LegacyTokenMigrated bool `db:"legacy_token_migrated" json:"-"`
	// RegionNormalizationEnabled turns on the background ASIN region
	// normalization service. Follows the same YAML → DB → defaults
	// precedence as IndexingEnabled (no env pin).
	RegionNormalizationEnabled bool `db:"region_normalization_enabled" json:"region_normalization_enabled"`
	// AudnexusBaseURL is the audnexus registry endpoint the normalization
	// service probes. Defaults to the public api.audnex.us instance; the
	// operator may point it at any other registry URL.
	AudnexusBaseURL string `db:"audnexus_base_url" json:"audnexus_base_url"`
	CreatedAt       string `db:"created_at" json:"created_at"`
	UpdatedAt       string `db:"updated_at" json:"updated_at"`
}
