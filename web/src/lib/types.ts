import type { MatchEvidenceReport } from './matchEvidence.js';

/**
 * Wire shape of Go's `sql.NullString` fields: a plain string for valid
 * values, or the serialized struct `{String, Valid}` (with `Valid: false`
 * for an unset value). Field stays camelCase from JSON; `undefined` also
 * covers absent keys on some envelopes.
 */
export type NullString = string | { String: string; Valid: boolean } | null | undefined;

/** Coerce a `NullString` wire value to a plain display string ('' when unset). */
export function normStr(value: NullString): string {
	if (value == null) return '';
	if (typeof value === 'string') return value;
	return value.Valid ? value.String : '';
}

/** Decode the named/numeric HTML entities stored descriptions carry. */
export function decodeHtmlEntities(value: string): string {
	return value
		.replace(/&nbsp;/gi, ' ')
		.replace(/&quot;/gi, '"')
		.replace(/&#39;|&apos;/gi, "'")
		.replace(/&lt;/gi, '<')
		.replace(/&gt;/gi, '>')
		.replace(/&amp;/gi, '&');
}

export interface Book {
	id: number;
	title: string;
	asin: NullString;
	audiobookdb_book_id: NullString;
	audiobookdb_release_id: NullString;
	description: string;
	release_date: string;
	series: string;
	publisher: string;
	language: string;
	runtime_length_minutes: number;
	format_type: string;
	src_path: string;
	dest_path: string;
	status: 'pending' | 'matched' | 'processing' | 'done' | 'error';
	upstream_override?: boolean | null;
	status_message: string;
	cover_image_url: string;
	created_at: string;
	updated_at: string;
}

export interface Person {
	id: number;
	book_id: number;
	name: string;
	role: 'author' | 'narrator';
	audiobookdb_person_id: NullString;
	created_at: string;
}

export type SourceASINStatus = 'present' | 'ambiguous' | 'missing' | 'unknown';

/** Read-only evidence about the ASIN found in the source itself. The value is
 *  only present when one valid, unambiguous identifier was detected in a
 *  complete extraction pass; `books.asin` remains the matched catalog ASIN. */
export interface SourceASINEvidence {
	status: SourceASINStatus;
	value?: string;
	count?: number;
	source?: 'embedded' | 'filename' | string;
	count_truncated?: boolean;
	/** The stored US-region counterpart of `value`, populated from the
	 *  asin_region registry when a normalization scan has settled this ASIN.
	 *  Absent when the ASIN is already US, no US counterpart was found, or
	 *  no mapping is stored. */
	us_asin?: string;
	/** The ASIN's own region (e.g. "jp"), populated from the asin_region
	 *  registry when a normalization scan has settled this ASIN. Absent when
	 *  no mapping is stored. */
	region?: string;
}

/** Clean automatic catalog-search seed from the pending-books list
 *  projection: the embedded title or filename-derived fallback title, plus
 *  one reliable author credit in its raw spelling when available.
 *  Narrators are absent from this seed. */
export interface CatalogDiscovery {
	title: string;
	author?: string;
}

/** Read-only edition evidence from the source, not from the selected catalog record. */
export interface SourceReleaseHints {
	narrators?: string[];
	runtime_ms?: number;
	date?: string;
	publisher?: string;
	language?: string;
	volume?: number;
}

/** Narrow read-only source audio projection from the API. USAC is the
 *  display codec; the MP4/M4B container remains a separate value. */
export interface SourceFormat {
	codec?: string;
	profile?: string;
	container?: string;
	audio_bitrate_bps?: number;
	channels?: number;
	channel_layout?: string;
	sample_rate?: number;
	audio_configuration?: string;
	stream_count?: number;
}

export interface BookWithPeople {
	/** Optional Match presentation report. The pending list carries the
	 *  source read state only; GET /api/books/:id/match-evidence fills the
	 *  identifiers and comparisons for the selected catalog record. */
	match_evidence?: MatchEvidenceReport;
	/** Populated only by the pending-books list response. */
	source_asin?: SourceASINEvidence | null;
	/** Populated only by the pending-books list response: the source's
	 *  own author credits, split into distinct names. Nil/absent = no
	 *  complete author evidence. Never the matched catalog authors. */
	source_authors?: string[];
	source_release_hints?: SourceReleaseHints;
	/** Read-only source audio projection; absent when no metadata was stored. */
	source_format?: SourceFormat | null;
	/** Populated only by the pending-books list response: one composed
	 *  catalog-search string built from the source's embedded title,
	 *  author, and narrator (title first). Empty only when the book has
	 *  no stored metadata row (the server then falls back to the book's
	 *  own title, so a metadata row with no source title still carries
	 *  that title). Never the matched catalog title. */
	catalog_search_query?: string;
	/** Populated only by the pending-books list response: the clean
	 *  automatic search seed (embedded title or the filename-derived title
	 *  without its audio extension, plus reliable author when available,
	 *  never narrator). Absent when no usable title exists; the client
	 *  then falls back to the filename-derived title. Never the matched
	 *  catalog title. */
	catalog_discovery?: CatalogDiscovery;
	id: number;
	title: string;
	asin: NullString;
	audiobookdb_book_id: NullString;
	audiobookdb_release_id: NullString;
	description: string;
	release_date: string;
	series: string;
	publisher: string;
	language: string;
	runtime_length_minutes: number;
	format_type: string;
	src_path: string;
	dest_path: string;
	status: 'pending' | 'matched' | 'processing' | 'done' | 'error';
	upstream_override?: boolean | null;
	status_message: string;
	cover_image_url: string;
	created_at: string;
	updated_at: string;
	authors: Person[];
	narrators: Person[];
}

export interface BooksListResponse {
	books: BookWithPeople[];
	total: number;
	page: number;
	limit: number;
}

export interface CreateBooksRequest {
	books: { src_path: string; title?: string }[];
}

export interface CreateBooksResponse {
	books: BookWithPeople[];
}

export interface UpdateBookRequest {
	title?: string;
	asin?: string;
	audiobookdb_book_id?: string;
	audiobookdb_release_id?: string;
	description?: string;
	release_date?: string;
	series?: string;
	publisher?: string;
	language?: string;
	runtime_length_minutes?: number;
	format_type?: string;
	src_path?: string;
	dest_path?: string;
	status?: 'pending' | 'matched' | 'processing' | 'done' | 'error';
	upstream_override?: boolean | null;
	status_message?: string;
	cover_image_url?: string;
	authors?: { name: string; audiobookdb_person_id?: string | null }[];
	narrators?: { name: string; audiobookdb_person_id?: string | null }[];
}

export type JobAction = 'merge' | 'metadata_update' | 'import';

export interface ProcessingJob {
	id: string;
	book_id: number | null;
	status: 'queued' | 'running' | 'done' | 'error' | 'cancelled';
	action: JobAction;
	/** Audit detail (import source path, book title). Absent for merge jobs. */
	detail?: string | null;
	output: string;
	error: string | null;
	output_file: string | null;
	started_at: string | null;
	completed_at: string | null;
	created_at: string;
	/** Durable enqueue order; SQLite created_at is second-precision. */
	queue_order?: number;
	/** The queue request that created the job; groups a batch's rows. Absent for pre-batch history. */
	batch_id?: string;
	/** Queue-time destination snapshot (profiled batches only). */
	output_dir?: string;
	output_scheme?: string;
}

/** Bounded latest-batch rollup in the /jobs response: the completion
 *  banner reads only this (counts, wall clock, row ids), so it stays small
 *  and whole for a batch of any size. The batch's full rows are fetched on
 *  demand via `/jobs?batch_id=ID&limit=&offset=`. */
export interface BatchAggregate {
	batch_id: string;
	total: number;
	done: number;
	failed: number;
	cancelled: number;
	in_flight: number;
	all_terminal: boolean;
	started_at?: string | null;
	finished_at?: string | null;
	/** The batch's newest queue order: the banner's dismissal identity marker. */
	last_seq: number;
	/** The batch's row ids in queue order. */
	job_ids: string[];
}

export interface JobsListResponse {
	jobs: ProcessingJob[];
	/** Absent when no batched job exists or the probe degraded. */
	batch?: BatchAggregate | null;
}

export interface StatusCounts {
	counts: {
		pending: number;
		matched: number;
		processing: number;
		done: number;
		error: number;
	};
}

export interface AudiobookDBAPIKeyStatus {
	outcome:
		| 'accepted'
		| 'rejected'
		| 'rate_limited'
		| 'connection_error'
		| 'service_error'
		| 'unexpected_response'
		| 'request_rejected'
		| 'missing_scope';
	timestamp: string;
	daily_units_remaining?: number;
}

export type AudiobookDBQuotaResult =
	| { state: 'available'; remaining: number; limit: number; reset_at: string; granted_scopes?: string[] }
	| { state: 'unsupported' | 'rejected' | 'rate_limited' | 'unavailable' | 'no_key' };

export interface Settings {
	audiobookdb_api_key?: string;
	audiobookdb_api_key_set?: boolean;
	audiobookdb_api_key_env_managed?: boolean;
	audiobookdb_api_key_status?: AudiobookDBAPIKeyStatus | null;
	/** Non-secret key-identity signal (an opaque per-client token, never
	 *  derived from the key). Distinct whenever a save built a new client
	 *  with a different key or target; paired with _changed so a stale tab
	 *  can clear its verdict. */
	audiobookdb_api_key_id?: string;
	/** True when this response first reports the live client's identity:
	 *  the credential changed since the last read. */
	audiobookdb_api_key_id_changed?: boolean;
	audiobookdb_base_url?: string;
	m4b_merge_binary: string;
	input_dir: string;
	output_dir: string;
	completed_dir: string;
	num_cpus: number;
	output_scheme: string;
	region: string;
	api_endpoint_enabled?: boolean;
	api_endpoint_env_managed?: boolean;
	/** Opt-in input-directory index (pre-extracted ASIN/title evidence). */
	indexing_enabled?: boolean;
	/** Independent opt-in index of finished audio for Queue's existing-media review. */
	output_indexing_enabled?: boolean;
	/** Opt-in background ASIN region normalization service. */
	region_normalization_enabled?: boolean;
	/** The audnexus registry endpoint the normalization service probes. */
	audnexus_base_url?: string;
	/** Per-field embedded-metadata write selection (#518); absent = all supported. */
	metadata_fields?: string[];
	/** Chapter write policy for the engine's chapter path (#518): write | preserve. */
	metadata_chapters?: string;
	/** True while PROCESSING_METADATA_FIELDS pins the selection deployment-side. */
	metadata_fields_pinned?: boolean;
	/** True while PROCESSING_METADATA_CHAPTERS pins the policy deployment-side. */
	metadata_chapters_pinned?: boolean;
	metadata_upstream_only?: boolean;
	metadata_extra_atoms?: string;
	metadata_upstream_only_pinned?: boolean;
	metadata_extra_atoms_pinned?: boolean;
	/** Output file mode (#523): copy | move | hardlink | symlink. */
	file_mode?: string;
	/** True while PROCESSING_FILE_MODE sets the deployment mode. */
	file_mode_pinned?: boolean;
	/** Catalog cover resolution: original | detail | large | medium | small. */
	cover_resolution?: string;
	/** True while PROCESSING_COVER_RESOLUTION sets the deployment resolution. */
	cover_resolution_pinned?: boolean;
	/** Output audio codec policy: auto (default) | match | usac. */
	output_codec?: string;
	/** Optional fixed total audio-stream bitrate in kbit/s; null/absent keeps
	 *  the mode's preserved or legacy bitrate behavior. */
	output_bitrate_kbps?: number | null;
	/** True while PROCESSING_OUTPUT_CODEC sets the deployment codec. */
	output_codec_pinned?: boolean;
	/** True while PROCESSING_OUTPUT_BITRATE_KBPS sets the deployment bitrate. */
	output_bitrate_kbps_pinned?: boolean;
	/** Stored profiles the current engine rejects (empty when clean). The
	 *  Settings page renders this as a fixable list. */
	invalid_output_profiles?: InvalidOutputProfile[];
	created_at?: string;
	updated_at?: string;
	bragibooks_version?: string;
	m4b_merge_version?: string;
}

export interface DirectoryEntry {
	name: string;
	type: 'file' | 'dir';
	path: string;
	size: number;
	mod_time: string;
	/** The server's classification of THIS source: a done book alone is
	 *  not enough — the server returns false for a newer source at the
	 *  same path (the stale book no longer covers it). Optional, so
	 *  older responses without the flag parse as undefined; the Import
	 *  page hides completed entries by default. */
	completed?: boolean;
	/** The server's classification of THIS source as in the pipeline: a
	 *  book at this path is already pending, matched, or processing.
	 *  Optional, so older responses without the flag parse as
	 *  undefined; the Import page grays in-queue entries out and
	 *  excludes them from selection. */
	in_queue?: boolean;
}

export interface DirectoriesResponse {
	path: string;
	entries: DirectoryEntry[];
}

/** Per-path ASIN + derived-title evidence served by the indexed listing.
 *  `asin` is `SourceASINEvidence` (present/ambiguous/missing/unknown); a
 *  null `asin` means the stored snapshot could not be decoded. */
export interface IndexEvidence {
	asin?: SourceASINEvidence | null;
	title?: string;
	format?: SourceFormat | null;
}

/** A directory entry augmented with index evidence (index mode only). */
export interface IndexedDirectoryEntry extends DirectoryEntry {
	evidence?: IndexEvidence;
}

/** Last completed (or in-flight) input-directory index scan. */
export interface IndexState {
	root: string;
	entries: number;
	last_run_at: string; // "" if never
	/** Transient: paths with no stored row before this scan (0 when the
	 *  count is not known yet — queued, mid-walk — or nothing is new). */
	added?: number;
	status: 'never' | 'queued' | 'running' | 'done' | 'truncated' | 'interrupted' | 'error';
	detail: string;
	generation: number;
	// In-memory progress while a scan is running: total = paths needing
	// (re-)extraction this scan, extracted = how many are done. Absent (0)
	// while the fast directory walk is in flight and once the scan ends.
	total?: number;
	extracted?: number;
}

/** GET /api/index response. */
export interface IndexStatus {
	enabled: boolean;
	state: IndexState;
}

/** Last completed (or in-flight) ASIN region normalization scan. */
export interface AsinRegionState {
	status: 'never' | 'queued' | 'running' | 'done' | 'interrupted' | 'error';
	detail: string;
	generation: number;
	total: number;
	normalized: number;
	failed: number;
	last_run_at: string; // "" if never
}

/** GET /api/asin-region response. */
export interface AsinRegionStatus {
	enabled: boolean;
	state: AsinRegionState;
}

export type OutputIndexCoverageState =
	| 'disabled'
	| 'queued'
	| 'running'
	| 'complete'
	| 'incomplete'
	| 'stale'
	| 'failed';

export interface OutputIndexRootStatus {
	root: string;
	status: OutputIndexCoverageState;
	entries: number;
	last_run_at?: string;
	detail?: string;
	generation: number;
}

/** GET /api/output-index response and candidate-query coverage. */
export interface OutputIndexStatus {
	enabled: boolean;
	status: OutputIndexCoverageState;
	generation: number;
	detail?: string;
	roots: OutputIndexRootStatus[];
}

/** Indexed variant of the directory listing (GET /api/directories?index=1). */
export interface IndexedDirectoriesResponse {
	path: string;
	entries: IndexedDirectoryEntry[];
	index?: IndexState;
}

export interface SearchHit {
	id: string;
	type: string;
	data: AudiobookDBBook | AudiobookDBRelease | Record<string, unknown>;
}

export interface SearchResponse {
	results: SearchHit[];
}

export interface AudiobookDBImage {
	id: string;
	url: string;
	width: number;
	height: number;
}

export interface AudiobookDBPersonRole {
	role: { name: string };
	person: { id: string; name: string };
}

export interface AudiobookDBExternal {
	type?: string;
	id?: string;
	url?: string;
	/** The identifier the external category stores (Audible's ASIN).
	 *  Upstream sends the category label and the identifier here instead
	 *  of a flat `type`/`id` pair; `extractAsin` reads both shapes. */
	itemId?: string;
	category?: { title?: string; url?: string } | null;
}

export interface AudiobookDBBook {
	id: string;
	title: string;
	description: string | null;
	/**
	 * Search-hit payloads carry a single preselected cover (`image`,
	 * absolute CDN URL) instead of the `images[]` array that detail
	 * payloads include. Both fields are optional in practice.
	 */
	image?: { url: string; width: number; height: number; blurdata?: string } | null;
	/** The book's own subtitle; the server capture's fallback after the
	 *  selected release's own subtitle (subtitleFromCatalog precedence). */
	subtitle: string | null;
	disambiguation: string | null;
	type?: string;
	originallyPublishedAt?: string;
	/** The release the catalog resolved from the requested ASIN (the
	 *  by-ASIN endpoint's answer to "which edition is this file"). The
	 *  Match page selects it instead of the book's first release. */
	matchedReleaseId?: string | null;
	images: AudiobookDBImage[];
	people: AudiobookDBPersonRole[];
	releases: { id: string; title: string }[];
	/** Upstream sends two shapes. Detail payloads carry series entries as
	 *  objects with the relation nested under `series` ({id,title}) and the
	 *  position possibly object-shaped; the Go detail decoder preserves
	 *  both. Search hits re-marshal raw: `series` is the bare NAMES and
	 *  `seriesWithId` carries the objects. A position is a number, a numeric
	 *  string, or a {value,label} object (the same shapes the Go detail
	 *  decoder's flexInt accepts). */
	series: (
		| string
		| {
				seriesId?: string;
				id?: string;
				ordinal?: string;
				title?: string;
				series?: { id?: string; title?: string; name?: string };
				position?: number | string | { value?: unknown; label?: unknown; sortKey?: unknown };
		  }
	)[];
	/** Search-hit-only sibling of `series`: the same records with their IDs. */
	seriesWithId?: (
		| {
				id?: string;
				seriesId?: string;
				ordinal?: string;
				title?: string;
				position?: number | string | { value?: unknown; label?: unknown; sortKey?: unknown };
		  }
		| string
	)[];
	external: AudiobookDBExternal[];
	genres: { id: string; title: string }[];
	tags: { id: string; title: string }[];
}

export interface AudiobookDBRelease {
	id: string;
	title: string;
	duration: string;
	runtimeLengthMs: number;
	runtimeLengthSec: number;
	isbn: string | null;
	releaseDate: string | null;
	/** The release's own subtitle; it wins over the book-level value in
	 *  the server capture (subtitleFromCatalog precedence). */
	subtitle: string;
	chapterDetail?: {
		chapters: { title: string; ordinal: number; startOffsetMs: number; lengthMs: number; lengthString: string }[];
	};
	people: AudiobookDBPersonRole[];
	publishers: { id: string; name: string }[];
	language: { name: string };
	/** The release's own external relations. Every production AudiobookDB
	 *  Audible link is release-scoped, so this is where the ASIN lives. */
	external?: AudiobookDBExternal[];
	images: AudiobookDBImage[];
}

export interface ProcessingRequest {
	book_ids: number[];
	src_dirs: string[];
	output_profile_id?: number;
}

export interface ProcessingResponse {
	jobs: Array<{ id: string; book_id: number; output_dir?: string; output_scheme?: string }>;
	/** Identity of the queue request, shared by every job it created; the completion banner groups runs by it. */
	batch_id: string;
	/** Queue-time destination snapshot of the started batch (profile-backed batches only); absent for global-settings batches. */
	output_dir?: string;
	output_scheme?: string;
}

/** Wire shape of GET /api/books/{id}/reprocess: the record-page dialog's pre-run preview. */
export interface ReprocessPreview {
	available: boolean;
	reason?: string;
	completed_dir?: string;
	last_run?: { job_id: string; created_at: string; output_dir: string; output_scheme: string };
	inputs?: {
		total: number;
		found: number;
		found_in_moved_output: number;
		found_in_completed: number;
		found_in_original: number;
		missing: string[];
	};
}

/** Wire shape of POST /api/process/reprocess: only book_id is required; blank-inherit overrides. */
export interface ReprocessRequest {
	book_id: number;
	output_profile_id?: number;
	output_dir?: string;
	path_format?: string;
}

/** Wire shape of POST /api/process/reprocess: the queued single job plus the
 *  effective destination pair. A reprocess is not a request batch (no
 *  batch_id): the queue page groups it by queue-order adjacency. */
export interface ReprocessResponse {
	jobs: Array<{ id: string; book_id: number }>;
	output_dir?: string;
	output_scheme?: string;
}

/** Wire shape of GET /api/books/{id}/metadata (the manual editor state). */
export interface SnapshotChapter {
	title: string;
	start_millis: number;
	duration_millis: number;
}

export interface BookMetadataSnapshot {
	book_id: number;
	audiobookdb_book_id: string;
	audiobookdb_release_id: string;
	asin: string;
	title: string;
	subtitle: string;
	authors: string[];
	narrators: string[];
	/** The captured series list (the engine's wire shape): each entry is a
	 *  name and an optional position. The first non-blank entry is the
	 *  canonical one the engine writes. Empty when the book carries none. */
	series: { name: string; position: string }[];
	language: string;
	isbn: string;
	/** The selected release's full release date, captured for display only;
	 *  it never crosses to the engine. */
	release_date: string;
	description: string;
	genres: string[];
	year: number | null;
	cover_file: string;
	chapters: SnapshotChapter[] | null;
	captured_at: string;
}

/** The stored manual override layer. Absent (null) = no overrides saved. */
export interface BookMetadataOverrides {
	title: string;
	subtitle: string;
	authors: string[] | null;
	narrators: string[] | null;
	series_name: string;
	series_position: string;
	description: string;
	genres: string[] | null;
	year: number | null;
	cleared: string[];
	cover_source: '' | 'clear' | 'file' | 'url';
	cover_file: string;
	cover_url: string;
	chapters: SnapshotChapter[] | null;
	updated_at: string;
}

/** PUT /api/books/{id}/metadata body: the editor's full override draft.
 *  Field conventions: '' = no scalar override; null array = no array
 *  override; null year = no year override; cleared = explicit tag removal. */
export interface BookMetadataDraft {
	title: string;
	subtitle: string;
	authors: string[] | null;
	narrators: string[] | null;
	series_name: string;
	series_position: string;
	description: string;
	genres: string[] | null;
	year: number | null;
	cleared: string[];
	cover_source: '' | 'clear' | 'file' | 'url';
	cover_file: string;
	cover_url: string;
	chapters: SnapshotChapter[] | null;
}

export interface BookMetadataResponse {
	snapshot: BookMetadataSnapshot | null;
	overrides: BookMetadataOverrides | null;
	effective: BookMetadataSnapshot | null;
	effective_chapters: SnapshotChapter[] | null;
}

/** Wire shape of POST /api/engine/preview. */
export interface EnginePreviewResponse {
	relative_path: string;
}

/** Wire shape of POST /api/books/{id}/metadata/cover. */
export interface CoverUploadResponse {
	cover_file: string;
}

/** Wire shape of models.OutputProfile. */
export interface OutputProfile {
	id: number;
	name: string;
	output_dir: string;
	output_scheme: string;
	created_at: string;
	updated_at: string;
}

/** A stored output profile whose format the current engine rejects, as
 *  found at boot (or after a profile mutation). The server starts anyway;
 *  the Settings UI is the repair path, so the list is surfaced there. */
export interface InvalidOutputProfile {
	id: number;
	name: string;
	format: string;
	error: string;
}

export interface OutputProfilesResponse {
	profiles: OutputProfile[];
}

export interface OutputProfileRequest {
	name: string;
	output_dir: string;
	output_scheme: string;
}

export interface MigrationResult {
	migrated: { books: number; people: number };
	backup: string;
}

/**
 * Audio container extensions a single-file source may use. Kept in sync with
 * `audioExtensions` in `internal/api/books.go` so the title shown here matches
 * the title the API derived at intake. A period that is not one of these
 * belongs to the name — author initials ("Ursula K. Le Guin"), abbreviations
 * ("Dr."), or volume numbers ("Vol. 2") must survive, otherwise catalog
 * searches run against a truncated title.
 */
export const AUDIO_FILE_EXTS = /\.(mp3|m4a|m4b|mp4|aac|ogg|oga|opus|flac|wav|wma|mka)$/i;

export function formatRuntime(minutes: number): string {
	if (!minutes || minutes <= 0) return '';
	const h = Math.floor(minutes / 60);
	const m = minutes % 60;
	return `${h}h ${m}m`;
}

/**
 * Book cover URL at the right derivative size for where it renders.
 *
 * ADB cover URLs are storage keys — fetching as-is 404s; append a
 * derivative per the API docs (small 192 / medium 384 / large 768 /
 * detail 1200, .jpg or .webp). If the URL already carries a derivative,
 * it is swapped for the requested one. Anything that is not an ADB
 * storage key (local `/covers/…`, absolute non-CDN images) passes
 * through untouched.
 */
const ADB_COVER_RE = /\/(small|medium|large|detail)\.(jpg|webp)$/i;

export function adbCoverUrl(url: string | null | undefined, size: 'small' | 'medium' | 'large' | 'detail' = 'medium'): string {
	if (!url) return '';
	// Derivative-ready ADB key: swap the size suffix. Covers bare keys
	// (no extension yet) and already-sized ones.
	if (/\/[a-f0-9]{16,}$/i.test(url) || ADB_COVER_RE.test(url)) {
		return url.replace(ADB_COVER_RE, '') + `/${size}.jpg`;
	}
	// Local asset or foreign absolute URL — render as-is.
	return url;
}

/**
 * Preselected search-hit cover (books carry `image` in hit payloads,
 * `images[]` in detail payloads).
 */
export function hitCoverUrl(image: { url: string } | null | undefined, size: 'small' | 'medium' | 'large' | 'detail' = 'small'): string {
	return adbCoverUrl(image?.url, size);
}

export function pickCover(images: AudiobookDBImage[] | undefined): string {
	if (!images || images.length === 0) return '';
	// Prefer the largest image that isn't absurdly huge.
	const img = [...images]
		.sort((a, b) => (b.width || 0) - (a.width || 0))
		.find((img) => (img.width || 0) <= 1200) || images[0];
	return adbCoverUrl(img.url, 'medium');
}

export function extractAsin(external: AudiobookDBExternal[] | undefined): string | null {
	if (!external) return null;
	const amazon = external.find(
		(e) => e.type === 'amazon' || e.type === 'asin' || e.category?.title === 'Audible'
	);
	if (!amazon) return null;
	// The identifier is the value, in whichever shape upstream sent it: a
	// flat `id`, or an Audible relation whose `id` is the relation's own
	// storage key and whose `itemId` carries the ASIN.
	if (amazon.type === 'amazon' || amazon.type === 'asin') {
		if (amazon.id) return amazon.id;
	} else if (amazon.itemId) {
		return amazon.itemId;
	}
	// Fallback: extract an ASIN-looking string from the URL path.
	if (amazon.url) {
		const m = amazon.url.match(/(?:dp|gp\/product)\/([A-Z0-9]{10})/);
		if (m) return m[1];
	}
	return null;
}

export function peopleByRole(
	people: AudiobookDBPersonRole[] | undefined,
	role: string
): { name: string; audiobookdb_person_id?: string | null }[] {
	if (!people) return [];
	return people
		.filter((p) => p.role.name.toLowerCase() === role.toLowerCase())
		.map((p) => ({ name: p.person.name, audiobookdb_person_id: p.person.id || null }));
}

function normalizeSourceASIN(value: unknown): SourceASINEvidence | undefined {
	if (!value || typeof value !== 'object') return undefined;
	const v = value as Record<string, unknown>;
	const status = v.status;
	if (status !== 'present' && status !== 'ambiguous' && status !== 'missing' && status !== 'unknown') {
		return undefined;
	}
	const evidence: SourceASINEvidence = { status };
	if (typeof v.value === 'string' && v.value.trim()) {
		evidence.value = v.value.trim().toUpperCase();
	}
	if (typeof v.count === 'number' && Number.isFinite(v.count) && v.count > 0) {
		evidence.count = Math.floor(v.count);
	}
	if (typeof v.source === 'string' && v.source) {
		evidence.source = v.source;
	}
	if (v.count_truncated === true) {
		evidence.count_truncated = true;
	}
	if (typeof v.us_asin === 'string' && v.us_asin.trim()) {
		evidence.us_asin = v.us_asin.trim().toUpperCase();
	}
	if (typeof v.region === 'string' && v.region.trim()) {
		evidence.region = v.region.trim();
	}
	return evidence;
}

/**
 * Normalize a raw API book payload (which may contain sql.Null* wrappers)
 * into a BookWithPeople with plain values.
 */
export function normalizeBook(raw: unknown): BookWithPeople {
	const r = raw as Record<string, unknown>;
	const unwrap = (v: unknown): string | null => {
		if (v == null) return null;
		if (typeof v === 'object' && 'String' in (v as Record<string, unknown>)) {
			const w = v as { String: string; Valid: boolean };
			return w.Valid ? w.String : null;
		}
		return v as string;
	};
	const unwrapNum = (v: unknown): number =>
		typeof v === 'number' ? v : Number(v) || 0;
	const str = (v: unknown): string => unwrap(v) ?? '';
	const people = (Array.isArray(r.authors) ? r.authors : [])
		.concat(Array.isArray(r.narrators) ? r.narrators : []);
	const toPerson = (p: Record<string, unknown>): Person => ({
		id: unwrapNum(p.id),
		book_id: unwrapNum(p.book_id),
		name: String(p.name ?? ''),
		role: p.role === 'narrator' ? 'narrator' : 'author',
		audiobookdb_person_id: unwrap(p.audiobookdb_person_id),
		created_at: String(p.created_at ?? ''),
	});
	return {
		id: unwrapNum(r.id),
		title: String(r.title ?? ''),
		asin: unwrap(r.asin),
		source_asin: normalizeSourceASIN(r.source_asin),
		source_format: (r.source_format ?? undefined) as SourceFormat | null | undefined,
		audiobookdb_book_id: unwrap(r.audiobookdb_book_id),
		audiobookdb_release_id: unwrap(r.audiobookdb_release_id),
		description: str(r.description),
		release_date: str(r.release_date),
		series: str(r.series),
		publisher: str(r.publisher),
		language: str(r.language),
		runtime_length_minutes: unwrapNum(r.runtime_length_minutes),
		format_type: str(r.format_type),
		src_path: str(r.src_path),
		dest_path: str(r.dest_path),
		status: (str(r.status) || 'pending') as BookWithPeople['status'],
		status_message: str(r.status_message),
		cover_image_url: str(r.cover_image_url),
		created_at: str(r.created_at),
		updated_at: str(r.updated_at),
		authors: people.filter((p) => p.role === 'author').map(toPerson),
		narrators: people.filter((p) => p.role === 'narrator').map(toPerson),
	};
}

/**
 * Cover for a stored book record: local `/covers/…` passes through,
 * ADB-stored keys get the requested derivative.
 */
export function bookCoverUrl(url: string | null | undefined, size: 'small' | 'medium' | 'large' | 'detail' = 'medium'): string {
	return adbCoverUrl(url, size);
}
