# Changelog

All notable changes to this project will be documented in this file. See [standard-version](https://github.com/conventional-changelog/standard-version) for commit guidelines.

## [Unreleased]

### Added

- Import grays out sources already in the queue. A directory listing
  entry whose path is owned by a book that is pending, matched, or
  processing is marked `in_queue`, and the Import page renders it dimmed
  with a disabled checkbox and the plain word "Already in queue". Select
  all skips those entries, and a selected in-queue path stays out of the
  import payload, so the batch cannot re-add a source that already has a
  book in the pipeline. The listing carries the flag on the filesystem,
  stream, and indexed responses; a listing that cannot read the flag
  simply shows no graying, never a failure.
- Queue row actions: each "Ready to process" book on the Queue page now
  carries an **Unqueue** action and a **Remove…** action. Unqueue sends
  the book back to the previous stage (it needs a metadata match again)
  using the same status update the record page's Re-match action uses.
  Remove… opens a confirmation dialog scoped to that one book;
  confirming deletes the book record, and the files on disk are never
  touched — the book must be re-imported and matched again to return. A
  failed delete keeps the dialog open with the survivors listed, shows
  the failure inside the dialog, and the page alert's Retry reopens the
  dialog with the survivors. The delete runs only after the operator
  confirms again. A bulk bar appears whenever at least one
  book is checked, offering **Unqueue selected**, **Remove selected…**,
  and **Clear** over the whole selection; the row checkboxes still mean
  only "include in this batch". The confirmation dialog is now a shared
  `RemoveBooksDialog` component used by both the Books catalog and the
  Queue page (built on the shared `Modal` and `Button`), and the row
  actions use the shared `Button`, so the removal contract is solved
  once. Both paths reuse the existing `PUT /api/books/{id}` and
  `DELETE /api/books/{id}` endpoints; no new API surface is added.
- Queue completion banner: when the most recent merge batch finishes, the
  queue page now states the result up front ("Batch complete — 3 of 3
  processed", "Batch ended with 1 failure", "Batch failed",
  "Batch stopped") with the run's wall clock, instead of leaving a
  finished queue to be judged from Recent activity. A failed run carries
  a "Review N failures" action that opens Recent activity and scrolls to
  the first failed row; a single-book run links through to the book
  record. The banner is dismissible per run (a newer batch re-announces
  itself), and a fully failed run is announced with `role="alert"`
  rather than the polite `status` used by other outcomes. Each queue
  request is stamped with a durable batch id (`batch_id` on the
  `/api/process` response and job rows), so two requests enqueued back
  to back are reported as separate batches; pre-batch history rows have
  no id and keep grouping by queue position. Recent activity renders
  and hydrates only its newest rows (plus the banner's run, so the
  Review action always has a row to land on) instead of one book fetch
  and job card per history row. A single failed book reads "Book
  failed — nothing processed".
- Manual metadata editor (per book): a durable override layer on the book
  record exposing every supported engine value — title, subtitle, ordered
  author/narrator lists, series name/position, description, genres, year,
  cover (catalog, uploaded local asset, secure URL, or remove-from-output),
  and a millisecond-precision chapter editor with ordered-range diagnostics.
  Each field keeps the three states the engine needs: the catalog value, an
  explicit edited value, and an explicit clear (tag removed from the output),
  and the UI states which action it is taking. Saving records a database row
  only (the audit entry says so); tags are written when a processing job runs.
  The book's record page now carries an engine-backed live output-name
  preview of the draft, a "Reset to catalog" action that discards the manual
  layer without touching the chosen release, and cover uploads stored as
  immutable per-book assets that a queued job keeps even after later edits.
  A queued job's frozen metadata, write policy, and asset references are
  unchanged by later edits (verified by behavior tests).
- Output path naming gains the Audible ASIN and the selected AudiobookDB
  release id: the `{asin}` token is **restored** (lost in the engine
  cutover; the Python app supported it) and `{release_id}` is **added**.
  The authoritative snapshot gains an `asin` column (migration v22) that
  is captured explicitly at Match save and by updates that name an ASIN —
  never backfilled from the book row's `books.asin`, so a historical
  snapshot's ASIN stays empty until a Match save or an explicit ASIN
  update rewrites it, and a selection change that omits the ASIN clears
  it. Match saves and the metadata editor's preview send the same
  identifiers the queued job will use. The engine resolver pin moves to
  `"2"` (m4b-merge >= 2.3.0, schema_version stays 1): queued jobs
  captured under resolver `"1"` must be re-previewed and requeued; their
  stored identities are not rewritten.
- Output path naming gains a resolving `{metadata_id}`: the authoritative
  snapshot forwards its captured canonical AudiobookDB book id as the
  engine's supplied `metadata_id` (m4b-merge >= 2.3.1 accepts it in
  supplied mode, where it was previously always empty), so a
  `{metadata_id}` in the output path format writes the book's AudiobookDB
  id instead of nothing (#564). The engine resolver pin moves to
  `"3"` (m4b-merge >= 2.3.1, schema_version stays 1): queued jobs captured
  under resolver `"2"` must be re-previewed and requeued; the boot
  capability gate now also requires the engine to advertise the
  `{metadata_id}` token, and the pinned Docker image moves to m4b-merge
  v2.3.1, which carries the resolver-3 empty-segment fix (#511).
- Existing-media review before processing: an opt-in output index scans
  finished audio and records path identity, codec, bitrate, runtime, and
  size. Queue and reprocess resolve the exact destination through the
  engine before a job starts. When media already exists there, the operator
  compares the incoming book with each candidate and chooses Replace, Keep
  both, or Skip. Replace keeps the prior file in job-scoped recovery until
  the new output is published and restores it if the run fails. Keep both
  accepts a chosen folder and filename, and a stale or incomplete scan
  cannot authorize removal. Queued jobs request BragiBooks processing
  stamps when the engine advertises them, so the comparison can show how
  a file was produced.

### Fixed

- Settings path-format example: the preview sample now sends people as the
  ordered array a job supplies, splitting the plural capability sample at the
  engine's documented `", "` join. `{author}` and `{narrator}` preview one
  person instead of the whole joined author/narrator list, while `{authors}`
  and `{narrators}` still preview the plural sample (#585).
- Reprocessing a book now checks its computed destination before queueing.
  When media already exists there, the book record shows the same Replace /
  Keep both / Skip review as the queue, instead of starting a job that the
  engine refuses with an overwrite error. Confirming Replace moves the prior
  file into job-scoped recovery before the engine starts, and restores it if
  the run fails.
- The Settings save result now renders beside the Save button. A confirmed
  save shows "Settings saved." in green. A server failure shows "Settings not
  saved." in red, with the message and technical detail directly below the
  save bar so the button does not move. A save blocked by client-side
  validation shows "Settings not saved. Fix the highlighted fields above." A
  second save inside the 3 s success window restarts that countdown instead
  of letting the first timer end it (#576). On narrow screens the verdict
  sits above the button in a height-reserved row, so the stacked bar cannot
  put it below the viewport.
- Settings path-format example: the preview sample now sends a Bragi-shaped
  12-character AudiobookDB book id for `{book_id}` instead of copying the
  engine's catalog-id capability example (`575`), so the example names the
  output the way a real job does (#555). `{metadata_id}` now resolves too:
  m4b-merge >= 2.3.1 accepts a supplied `metadata_id`, so the preview sends
  the same Bragi-shaped sample and a `{metadata_id}` format previews the
  segment a queued job writes (#555, #564).
- Authoritative processing hardening (post-review):
  - Every engine run re-verifies the exact binary it launches (version floor and protocol) before starting, so a re-pointed or swapped engine binary can no longer run queued jobs past the fail-closed gate; saving a new engine binary runs the same gate before the save is accepted, and a passing change refreshes the stored capabilities and token registry.
  - The boot capability gate now also requires the engine to report the pinned resolver_version (`"2"`; an empty value is rejected) and to advertise the cover policy values `write_url`, `preserve`, and `clear` (plus the scalar write policies), so an engine that dropped one fails at startup with a nameable diagnosis instead of refusing the matching jobs at run time.
  - Published-artifact containment is checked component by component: a symlinked directory (or file) that resolves outside the output root is rejected, not just a symlinked final file.
  - Post-success staging cleanup is scoped to the run's own engine process ID, so a concurrently running job's in-flight staging in the same output root is never deleted; the per-run staged cover carries the job ID, the output root is created before staging, and the staged cover is removed after the run in every case.
  - An authorless snapshot now sends an empty `authors` array (the engine rejects JSON `null` for it), and a blank title uses the `preserve` write policy instead of an unconditional write.
  - Path formats containing a brace token the engine does not know are rejected at save time (server and Settings UI) instead of surfacing as an engine failure at run time.
  - Re-pointing the engine binary in a settings save revalidates the effective global path format and every saved output-profile scheme against the CANDIDATE engine's token set before the save is accepted: a scheme the new engine rejects refuses the save with 400, naming the offending profile, instead of becoming a run-time failure for every job that resolves through it.
  - Match's proposed output name now feeds the engine the same series normalization a save captures (all named series, re-split by the last ` #`), so the previewed name cannot diverge from the stored snapshot's name.
  - The Match page now previews every selected row in batch mode (bounded concurrency of 3, a failed fetch requeues its row, and a settled slot advances the queue) with a "Resolving…" pending state, and the preview payload carries the subtitle with the same precedence as server capture (the selected release's own subtitle when present, then the book's, then the book's disambiguation), so a `{subtitle}` scheme previews the path the queued job will publish.
  - Round 2: the path-format token registry is published atomically, so a binary re-point can no longer be read mid-replacement by a concurrent validation; a re-pointed engine binary's verified capabilities are published together with the binary swap (no stale-registry window, no second probe); the UI's unsupported-token check scans the serialized template so an expression split across parts cannot bypass the server's E0 rule; Match's series re-parse trims with the server's Go whitespace set (U+0085 included); snapshot cover fetches connect only to the public IP addresses that passed validation (DNS-rebinding resistant), with unspecified and CGNAT addresses rejected; and the per-run version probe now runs under the run's context so a cancelled run kills the probe's process tree.
  - Round 3: a re-pointed engine binary's verified capabilities and token registry are now published BEFORE the binary swap, so a concurrent reader can no longer pair the new binary with the previous binary's capabilities (a job captured under the old identity that runs on the new binary trips the identity check, fails closed, and recovers by re-queue); the cover fetch client no longer follows redirects internally, so every 3xx reaches the per-hop loop that validates and pins each destination; and a single path-format validation no longer spans two registry generations.
  - Snapshot cover downloads only follow HTTPS URLs: a non-HTTPS cover is refused, the host is resolved and every address must be public (private/loopback/link-local/multicast refused), on the initial URL and on every redirect hop.
  - Engine preview errors no longer expose the server's temporary job-file path.
  - Round 4: a job's COMPLETE destination (output root, relative path format, and completed directory) is frozen into the job row at enqueue time for every job — profile, override, and plain global alike — so a settings change after enqueue can no longer redirect or re-format a queued job; a job row with no frozen destination cannot run and fails with a clear re-queue message. The stored global path format is validated against the engine's token vocabulary at boot, and an invalid global format now fails startup with a nameable diagnosis instead of refusing jobs one by one. Every stored output-profile format is validated at boot as well, but an invalid profile does not stop the server: the boot log records the diagnosis, the Settings UI exposes the bad profile for repair, and enqueue refuses work that uses the profile with the same diagnosis. A book's processing snapshot now degrades instead of silently losing data when the catalog is down: the row is refreshed with the new local fields while retaining the previously captured genres, chapters, and cover, and the catalog round trip is skipped entirely for pipeline-only updates (status/paths/format). A hard snapshot-capture failure (a database error) invalidates the row and reports 500 — the book is refused at queue time with an explicit re-preview message, never run on stale data. Snapshot covers are written to capture-specific immutable filenames (`<bookID>-<nano>.jpg`): a later capture can no longer overwrite, or remove on its own failure, the file an active queued job's snapshot references, and superseded legacy cover files are pruned only when the book has no active job.
  - Round 5: saving a global output path format now applies the same relative-path rules as boot and enqueue (an absolute path or a `..` segment is refused at save time, not made fatal at the next startup); reprocess locates a run's inputs against the FROZEN completed directory recorded on that run (falling back to the live global only for legacy rows), so a setting changed after the run no longer makes reprocess report the inputs missing; cover pruning is now per-file, book-scoped, and race-safe — it removes only THIS book's own snapshot-cover files (the capture-specific images and the legacy shared name) that no live snapshot references, never source covers (`<bookID>.jpg`) or other books' covers; a file some active job's snapshot names is always kept, and the sweep is skipped entirely if the active-reference scan fails; the whole capture critical section (cover download + snapshot write + prune) runs under a per-book lock also held by the enqueue's snapshot read→insert, so the prune can no longer delete a file the paired job names, and a hard snapshot-capture failure now reports 500 and names the state (the book can never run on a stale snapshot), including when the invalidating delete itself fails; and the cover fetch's DNS resolution is bound to the capture deadline so a stuck name lookup dies on the same clock as the download.
  - Round 6 (PR review threads): the Settings path-format example now sends the engine the same payload shape a real job does — people as arrays selected from the capability vocabulary (plural tokens preferred, singular only when the engine reports no plural token), genres as an array, and no `metadata_id` (which the supplied-metadata struct silently dropped) — so the displayed preview can no longer lie for formats that use those tokens; a degraded (catalog-down) capture now retains previously captured catalog content only when it belongs to the same selection — book-level genres and cover only on an unchanged AudiobookDB book id, release-level chapters only on an unchanged book AND release id — so a re-match to a different book, an unlink, or a changed release starts those fields empty instead of carrying over the previous selection's content; and reprocess's live-global completed-directory fallback is now legacy-row-only (a stored row with no snapshot), so a post-cutover job that deliberately froze completion to empty keeps its frozen empty directory and can never locate an unrelated same-basename file in a directory the run never used.
- The engine preview request body is capped at 1 MiB: `POST /api/engine/preview` refuses a larger body with 413, so an oversized payload can no longer be decoded into memory before validation.
- The chapter write contract distinguishes an explicit empty chapter list from an absent one: a job that carries `[]` writes no chapters into the output, while a job with no chapter list at all leaves the embedded chapters of a natively chaptered input untouched. The snapshot stores the distinction, and the job payload carries it through to the engine.

- Source index steady state: directories whose stored snapshot hit the
  probe caps (box sets with more than 100 files) were treated as
  incomplete on every refresh and re-extracted (~100 ffprobe calls per
  directory per pass), which spent the scan budget before the rest of
  the tree was touched and kept the index from settling — every page
  visit then triggered a multi-minute rescan. A non-degraded truncated
  directory snapshot is now accepted as stable for an unchanged subtree
  (the child-change rule still re-extracts it when its contents
  gain/lose/modify files, and degraded directories still self-heal on
  every refresh).
- Source index partial-write safety: an index write that fails partway
  can leave the table half-written. Until a scan completes cleanly,
  indexed listings fall back to the filesystem, and the guard is
  persisted, so the fallback survives a restart.
- Source index steady state (non-audio files): a non-audio file stored
  with a degraded snapshot (as the pre-fix binary did for `.cue`,
  `.txt`, …) was re-extracted on every refresh and stored back as
  degraded with a misleading "budget exhausted" marker, so it never
  settled. Such a row now re-enters the extract set with the complete
  empty snapshot (nothing to probe), and the budget-failure marker is
  only applied to rows that would actually have been probed.
- The app-wide source-index progress strip now shows only when a scan
  is genuinely adding new sources: the scan counts paths with no stored
  row from a prior scan, and the strip stays hidden for a refresh that
  finds nothing new (the no-op rescan a page visit triggers).
- Test isolation: the API test suite unsets deployment environment
  variables (e.g. `DIRECTORIES_OUTPUT_DIR`) before running, so a shell
  that exports container paths can no longer make the queue-time
  write-access probes fail on machines where those paths do not exist.
- Source index ASIN extraction: a canonical ASIN carried by a book
  folder name was dropped whenever the folder name contained a dot
  before the ASIN (e.g. `M.R. Forbes - … {B0GVPM58JP}`) — the filename
  scan stripped the "extension" with `filepath.Ext`, which cut the name
  at the first interior dot and destroyed the ASIN. The strip now matches
  only the known audio container extensions, so non-audio names (folders)
  are scanned whole. A folder with no audio files (a book folder holding
  only a `.cue`/`.txt`) now also surfaces a folder-name ASIN instead of
  reading "—".
- The Match page's proposed AudiobookDB card shows the release's language instead of "Language Unavailable". AudiobookDB sends a release language as a name-only reference (`{"name":"English"}`); the client decoded it as `{id,title}`, so the value was always empty. The card, the saved `language` field, and the source-vs-catalog language comparison now read the real release language.
- The Match page's **Source details** panel now reflects the stored source-metadata snapshot instead of always reporting "Source metadata not read". `GET /api/books?status=pending` carries a source-only `match_evidence` report whose read status comes from snapshot completeness (a complete current-schema pass, a partial pass, a degraded pass, or no row), and `GET /api/books/{id}/match-evidence?book_id=…&release_id=…` resolves the snapshot's ASIN and AudiobookDB IDs against the selected catalog record and builds per-field source-vs-catalog comparisons. A failed catalog lookup degrades the report (`lookup_failed` / `unavailable`) rather than inventing agreement; `books.asin` and the save path are untouched.
- Release workflow now creates the draft release record in the `reserve`
  job, up front, and treats a release record that the listing does not
  return as an empty asset store (every artifact is a fresh upload)
  instead of failing with "Release vX.Y.Z does not exist". A draft create
  rejected as "already exists" is likewise tolerated when the listing
  lags behind the record. The v2.1.0 run hit exactly this: the asset
  step ran seconds after the draft was created, the listing had not
  reflected it, and the already-published image was left with no assets.
- Release assets are uploaded with their plain file names
  (`bragibooks_2.0.0_checksums.txt`, `bragibooks_Darwin_arm64.tar.gz`, …).
  New uploads no longer attach a `bragibooks-publish-v1;…` display label,
  which the GitHub web UI rendered as the asset name and made the release
  page show long, unreadable names. The v2.0.0 archives previously carried
  such labels, which a one-time manual API cleanup cleared; with no label,
  a retry now reconciles them through the strict content-digest branch —
  a GoReleaser rebuild is not bit-reproducible, so a v2.0.0 publication
  retry after a partial failure fails closed unless the preserved archive
  bytes match the rebuild exactly (stale assets resolve out of band). No
  code path re-uploads or relabels them.
- Release draft titles are the bare version (`vX.Y.Z`) instead of
  `Release vX.Y.Z`.
- Resume contract: a new unlabeled asset is reused on a partial-upload
  retry only when its content digest matches the freshly built artifact.
  An existing unlabeled archive that differs from a rebuild still fails
  the run before any upload; that rule, previously pinned for the legacy
  path only, now applies to every plain-named asset, so the stale asset
  must be resolved out of band. Labeled historical assets keep the
  provenance-bound reuse that tolerates a byte-differing rebuild.
- The Match page's proposed AudiobookDB card shows the release's publisher
  instead of "Publisher Unavailable". AudiobookDB sends publisher credits
  as a `publishers` array, and the singular `publisher` key is null. The
  client decoded the singular key, so the value was always empty. The card,
  the saved `publisher` field, and the source-vs-catalog publisher
  comparison now read the credited publishers in upstream order. A rematch
  to an edition without credits clears the stored publisher, and the book
  page compares the saved edition instead of the first catalog release.
  The comparison rejects a saved edition the catalog book does not list,
  does not request malformed catalog IDs, omits edition rows when no
  edition loaded, and ignores superseded lookups so a stale response
  cannot replace the current edition.

### Features & Improvements

- **Per-field metadata write selection in Settings** (#518)
  - Settings gains a "Metadata writes" section: checkboxes for each embedded field the engine supports (title, subtitle, authors, narrators, series, description, genres, year, cover) plus a chapter write policy (write / preserve). The field vocabulary comes from the engine's capability document, so no field the engine cannot write is ever offered.
  - The selection persists through the existing config precedence (`processing.metadata_fields` / `PROCESSING_METADATA_FIELDS`, `processing.metadata_chapters` / `PROCESSING_METADATA_CHAPTERS`, Settings UI, DB row; migration v16). No saved selection is the documented default: every supported field the job carries is written, matching previous behavior. A deployment pin (the two env vars above) stays authoritative for jobs while present: the Settings UI renders the pinned controls read-only, the server ignores saves of the pinned value (unrelated settings in the same save still land), and the pin never reaches the durable stores, so it stops applying the moment it is removed. If the durable stores themselves are unreadable while a pin is set, the save is refused with a nameable diagnosis instead of writing the pin. Matches the API-endpoint env-managed contract.
  - The selection is frozen into each job's queue-time snapshot (queue, process, and reprocess paths), so a settings change after enqueue cannot alter a queued job's policy. Unselected fields are left exactly as embedded in the source; title and subtitle are independent selections backed by the engine's component preservation, so a title-only run cannot erase the subtitle and vice versa.
  - Cover and chapters follow their policies: a preserved cover/chapters skips all mutation (and generates no chapter sidecar) — supported for a single natively-copyable input; the engine reports an explicit diagnosed error otherwise. Output naming always uses the selected/edited metadata, even when nothing is selected for writes.
- **Authoritative processing jobs: engine-owned naming and previews** (#479, #480)
  - A processing job is captured as a durable, versioned snapshot of the effective metadata (ordered authors and narrators, canonical AudiobookDB book ID, release year, series, genres, title/subtitle) together with the engine's schema/resolver identity. The worker hands the engine a structured `--job` file and consumes its `--machine` result; Bragi no longer re-matches the catalog at worker time and no longer performs its own path substitution. The engine owns sanitization, tagging, and naming.
  - People are ordered arrays end to end: the capture order in the UI is the order that names the output (the plural `{authors}` / `{narrators}` tokens join with ", "), and the path format gains the canonical AudiobookDB book ID token `{book_id}`.
  - The path-token vocabulary now comes from the engine's capability document instead of local registries: the Settings builder, profile validation, and Match's proposed output name all derive from `GET /api/engine/capabilities`.
  - `POST /api/engine/preview` runs the engine's non-mutating job preview, and Match's proposed output name is that preview over the exact payload a save records, so the name shown is the name the job will publish.
  - The worker verifies the pinned engine's capabilities (accepted schema/resolver identity, non-empty token list) before executing, and a published machine result that reports a different identity fails the job and preserves its staging for re-queue.
  - The production and dev Docker images pin the `m4b-merge` v2.2.0 image by its immutable multi-arch index digest; the startup check verifies schema, resolver, and token capabilities (including the supplied-mode `{book_id}` token), not just the version string.
- A Windows amd64 release archive is now built alongside the existing
  Linux and macOS amd64/arm64 archives. On Windows, process cancellation
  kills the spawned m4b-merge tree through a job object (kill-on-close),
  the platform equivalent of the POSIX process-group kill used elsewhere.
- Release archives embed the version and use lowercase platform names
  (`bragibooks_2.1.0_linux-amd64.tar.gz`, `bragibooks_2.1.0_darwin-arm64.tar.gz`,
  …) instead of `bragibooks_Linux_x86_64.tar.gz` / `bragibooks_Darwin_arm64.tar.gz`.
- Kept the container's default HTTP port at `8000`, the same port the Python image used, so existing Docker port mappings keep working after upgrading; `SERVER_PORT` still overrides it.
- Narrowed development Docker media access to configurable input/output directories rather than mounting the developer home directory; pinned Docker build, runtime, and media-tool image digests for reproducible builds, with Renovate digest updates.
- **Opt-in input-directory source index**
  - Settings gains a "Source index" toggle (off by default, `directories.indexing_enabled` / `DIRECTORIES_INDEXING_ENABLED`). When on, a background worker walks the input directory and stores one row per path with change-detection signals and the same pre-extracted source metadata intake would compute (embedded/filename ASINs, derived title, ffprobe tags), so Import renders from the index in milliseconds instead of re-walking the filesystem.
  - The Import page shows the pre-extracted ASIN (monospace badge for one valid value, `N ASINs` for ambiguous, `—` for missing/unknown) and derived title per entry, a status line ("N indexed · <when>"), and a dismissible first-run banner that enables the index and points to Settings for turning it off. New and changed files are appended on visit: a stale index (never run, >60 s old, or pointing at a different root) triggers a non-blocking refresh and re-lists when it lands. Columns are hidden on narrow viewports.
  - While a scan is in flight, an app-wide banner under the nav names the operation and shows the live progress ("Source index · Reading audio files — N of M") on every page, including Settings, where the Source index section's status line carries the same count; the banner hides at the terminal state. Its observer stays resident (1 s while the index is enabled, 10 s while disabled), so a scan started on any page is visible app-wide without a reload; reduced-motion users see a static activity mark instead of the sweeping rail. The settings row now spans the section's full width. `GET /api/index` reports the in-flight `extracted`/`total` pair (in-memory, absent once the scan ends).
  - Failed, incomplete, and interrupted index runs are surfaced instead of reading as freshness: the Settings status line and Import status line name the condition (truncated, interrupted, error) and point at Refresh, the Import enable button shows its in-flight and failure states, and a settings draft that turns the index on before saving shows "Enable takes effect after you save settings." instead of the live status controls. `PUT /api/settings` returns `indexing_enabled` so that saved truth comes from the response, matching `GET`.
  - Indexing is incremental: unchanged complete rows are kept (size + modtime match), changed/new rows are re-extracted, vanished rows are pruned — a truncated walk never prunes, and degraded rows (ffprobe missing, scan budget exhausted) are retried on each refresh (a refresh alone does not guarantee they complete). A non-terminal state left by a hard crash is recovered at boot.
  - ffprobe runs at most once per audio file: a file under a directory extracted in the same pass is not probed on its own — its row is derived from the folder's single pass (same tags, fields, ASIN, and duration a standalone probe would produce). Files at the input root and files under an incomplete parent probe on their own, and a truncated pass self-heals on the next refresh. Non-audio files keep their pre-built complete empty snapshot instead of a failed ffprobe pass, so they classify stable on every later refresh.
  - Intake reuses the stored complete snapshot, so importing an indexed folder skips the ffprobe pass entirely; any miss falls back to live probing.
  - New API surface: `GET /api/index` (status + generation), `POST /api/index/refresh` (202, coalesced; 400 while disabled), and `GET /api/directories?path=…&index=1` (index-backed listing with per-entry evidence). Disabled deployments behave exactly as before.
- **Per-book selection and bulk book actions on the catalog** (#506)
  - The Books catalog selects books individually: every row carries a checkbox, and the header checkbox is tri-state (all / some / none) that selects or clears every book matching the current filter and search (server-capped at 1,000 via the `GET /books?all_ids=1` ID list). The bulk bar's count follows that selection, and the bulk actions act on that explicit selection only — never on an implicit whole-catalog scope.
  - The bulk bar offers three operations over the selected books: requeue for processing (with the chosen output profile's summary rendered under its picker as a caption, so the bar's actions stay on one line), mark as done, and remove. The bar reflows to a full-width stack on narrow screens.
  - Removal is confirm-gated: the red Remove… action opens a dialog that lists the affected book titles, loads off-page titles with a capped fetch pool, and deletes only after that confirmation. The dialog's close control is disabled while deletes run, and files on disk are never touched.
  - Server-side, `DELETE /api/books/:id` refuses to delete a book whose processing job is still queued or running, so a bulk removal cannot orphan a live job.
  - Bulk done and remove re-fetch the catalog afterward so badges, totals, and pagination match the new state, and a failed operation releases the bar's lock instead of leaving it stuck. A failed pre-removal title fetch gets its own Retry that rebuilds the confirmation list.
- **Missing-release handoff on Match**
  - When an active source has no usable catalog record, Match offers a "Missing from AudiobookDB?" link. A complete, unambiguous source ASIN is carried to `audiobookdb.org/add` for prefill; absent, multiple, incomplete, or unreadable evidence opens the bare add page with truthful copy.
  - The projection is read-only from `book_source_metadata` on the pending list; `books.asin` and processing are unchanged. Batch no-match rows, focused no-match, and the zero-result search repeat expose the handoff only after a settled lookup; search failures never suggest adding. The wrong-match editor footer remains an operator escape while a search is pending or failed.
  - The focused search repeat and the wrong-match footer use the short “Add to AudiobookDB” label; the batch no-match rows use the sentence label “add it to AudiobookDB”. The block keeps the full “Add this audiobook…” phrase and ASIN evidence, and the wrong-match footer describes the source audiobook rather than an edition. A ≤370px wrap safety keeps the compact actions inside a 320px viewport.

### Security

- Validate Host authorities before all HTTP routes to reject DNS-rebinding names, malformed hosts, and forwarded-host spoofing. Preserve auth-free LAN literal-address access (including published container ports), external API keys, and CSRF; add exact DNS/public-address opt-ins through `SERVER_ALLOWED_HOSTS` / `server.allowed_hosts` and reuse non-wildcard listener hosts. The development Compose profile explicitly allows its `bragibooks-dev` backend service authority so Vite's API and cover proxies keep working.

### Major Updates

- **Django 5.2 LTS Modernization** (#407)
  - Upgraded from Django 4.2 to Django 5.2 LTS
  - Fixed wildcard ALLOWED_HOSTS security issue
  - Improved CSRF_TRUSTED_ORIGINS parsing
  - Added production security headers
  - Migrated packaging to modern `pyproject.toml` format
  - Switched from python-Levenshtein to rapidfuzz for better performance

- **m4b-merge migrated to Rust** (#406)
  - Replaced Python m4b-merge library with high-performance Rust binary
  - Added multi-stage Docker build for Rust compilation
  - Improved processing speed and reliability
  - Added retry logic for subprocess operations

### Features & Improvements

- **Unified release publication on reserved versions** (#484)
  - Release lifecycle and asset lookups are now draft-aware and paginated with an exact `tag_name` match; duplicate records fail closed, and a 403/5xx/page failure stops the run before any create or upload.
  - `--latest` is computed from published non-draft non-prerelease numeric SemVer: a new highest stable advances GitHub Latest, a delayed lower stable publishes with `--latest=false`, and an already-published retry is a no-op. Mutable `latest`/major/minor Docker aliases are no longer written.
  - Before any upload, the complete planned asset set (preserved immutable archives plus the pending build) is built and the checksum manifest is verified against those actual bytes. An existing labelled archive may differ from a rebuild and is preserved; a missing manifest is generated from the combined verified digests so a valid partial retry can finish; an immutable manifest that cannot describe the combined set stops the run with no writes. Existing unlabelled-mismatch and provenance rejections are preserved.

- **Recorded activity shows what happened** (#440)
  - `processing_jobs` now carries a stable `action` key (`merge` | `metadata_update` | `import`); the migration backfills existing rows as `merge`.
  - Imports and metadata saves write terminal `done` audit rows, so the record's activity list no longer only shows processing runs. These rows never affect queuing or the orphan sweep, which key on `queued`/`running`.
  - `GET /api/jobs` and `GET /api/jobs/:id` expose `action`; the Queue cards and the book record's activity list show a quiet sentence-case operation label (M4B merge / Metadata update / Import) beside the status chip. Unknown stored operations read "Unknown action" instead of being guessed as merges.
  - `processing_jobs` gains a `detail` column (migration v8) exposed by `GET /api/jobs` and `GET /api/jobs/:id`; pre-v8 rows are NULL, and import rows show their source path.
  - Job completion reads "Completed" across merges, imports, and metadata saves; an empty record reads "No recorded activity yet."

- **Live Queue output and real destinations**
  - Active Queue cards now stream `m4b-merge` stdout over SSE as it runs, with a reconnect snapshot from the in-memory job state instead of waiting for the terminal row.
  - Queue cards show the book cover and author, an indeterminate processing rail and the current engine stage, and the destination `m4b-merge` reports (the completed `output_file`, or the live path with its per-job `.tmp` segment removed). Until the engine resolves the path, the queue-time profile is labeled "Output profile", never "Destination".
  - `GET /api/jobs` and `GET /api/jobs/:id` expose a profiled job's stored output directory and path format, so a restored active job keeps its destination context.
  - The live log stays where the operator scrolls it (re-pinning only at the bottom) and is keyboard-scrollable; running jobs lead the active section, queued jobs keep their enqueue order across reloads, and a book with a queued job no longer remains selectable in Ready to process.
  - A transient stream drop reconnects with the server's accumulated output instead of freezing the log, and cancelling a running job keeps the output it produced before the process was killed.

- **Saved output profiles with queue-time snapshots**
  - Added named output profiles (output directory and/or relative path format) managed on the Settings page via `/api/output-profiles` (list, create, update, delete). Blank fields inherit the global values.
  - The Queue page and the Books bulk requeue action select one profile per batch. The selection is resolved once at queue time, snapshotted into each created job's arguments, so already-queued jobs are unaffected by later profile or Settings changes; no profile is stored on a book.
  - Removed the obsolete per-book and per-import output override fields, UI, and migrations (migration v8 adds the `output_profiles` table and drops the unreleased per-book columns).

- **Record workspace rollout**
  - Restored the original gold palette, stacked-books logo, and favicon; applied the shared top navigation, neutral work surfaces, and self-hosted Public Sans headings across Overview, Import, Match, Queue, Books, book detail, and Settings.
  - Added counted batch match approval with explicit inclusion and optional focused review. Source and proposed output names stay visible; the processor's actual output path remains distinct from the preview.
  - Expanded selected metadata, responsive description disclosure, and catalog choices with author, narrator, runtime, and available release details. Preserved distinct credits that share a display name and the selected release when reselecting a record.
  - Retained Queue's ready-work, active-processing, and history hierarchy; corrected partial Select all, reactive job updates, and book titles after reload.
  - Preserved keyboard selection, source-removal confirmation, error recovery, and folder-picker cancellation. Added truthful loading/removal states, executed-search labels, and same-folder retry after a directory error.
  - Kept catalog publication dates stable across time zones, made mobile Overview and Books titles readable on two lines, and rebalanced helper-text wrapping.
  - Corrected AudiobookDB book links to `/books/{id}` and account-creation links to `/users/signup`.
  - Queue job cards and book job history now show elapsed time per job. Queued jobs report time spent waiting, running jobs tick each second, and finished jobs keep second precision up to an hour.

- **Match comparison hierarchy**
  - Replaced the filename-led Before/After block with a direct Source → Proposed match comparison in batch and focused review. Output naming is a secondary preview with accessible full paths and configuration states.
  - Made narrator, runtime, publisher, release date, language, and available edition distinctions visible in batch review. Kept focused catalog metadata and source artwork, including on phones.
  - Replaced successful match chips with plain selection-method text and an unboxed AudiobookDB link. Grouped inclusion and editing controls outside the comparison; per-source Remove now lives under More and still requires confirmation.
  - Prioritized narrator/runtime over secondary release metadata, consolidated focused editing into one disclosure, and separated mobile entries with clear boundaries and gaps. Kept Remove in the same toolbar position in both modes; automatic choices are explicitly title-based, not confidence scores.
  - On phones, shortened the Match intro to the record-check reminder and handed focused review to the selected inspector after a source or Review is chosen; the focused Proposed match header now uses the same direction cue as batch.
  - Announced per-row lookup and search failures, kept the Technical detail disclosure at a 24px target, and made the header and Match commit row reflow at 200% text. The nav height now follows the rendered header so sticky offsets stay correct when labels wrap.
  - Unified disabled buttons at 0.45 opacity across variants and centered the active destination in the scrollable nav at narrow or large-text widths.

- **Source-evidence presentation**
  - Added a small match-origin badge beside Proposed match and subtle supplied-evidence field indicators, with independent source/catalog values in the existing Source details disclosure.
  - Current records remain explicitly "metadata not read" with no agreement checks. Optional candidate-scoped reports suppress stale verification when a book or edition changes; exact book identity never implies edition certainty.
  - Aligned origin labels and evidence icons, explained exact-ID scope and runtime approximation, and added a neutral information indicator for incomparable runtime. Tooltips use concise production-facing copy; full provenance, reasons, and preview diagnostics stay in Source details. Explanations work on hover, keyboard focus, or tap.
  - Runtime popups now align source/catalog durations, show longer/shorter direction, and distinguish gap severity in whole minutes. Explicit measurement precision prevents rounding artifacts from becoming confident differences; equality, sub-minute gaps, overlapping rounded measurements, and unavailable comparisons remain neutral. These presentation bands do not change matching confidence.
  - Separated Source and Catalog values onto aligned rows in all differing-field popups, including narrator, and in formatted-only or unavailable-precision runtime comparisons. Long credits wrap without merging the two values.
  - Added a dotted underline and a 24px transparent hit area to inline evidence triggers, so the comparison reads as actionable on touch without boxing the field. Per-field agreement checks are unchanged.
  - This is visual wiring only: no source tag extraction, ID lookup, or backend transport was added. Match-entry extraction is tracked separately in #488.

- **Match removal**
  - Remove a single source through More, or open Remove… in the page header and select records in the independent removal dialog. Only Bragi Books records are deleted; files on disk stay untouched.
  - When two sources share a folder name, the removal list adds a distinguishing parent-folder breadcrumb and includes that context in the checkbox's accessible name; unique names keep the compact row.
  - Failed deletions keep the survivors selected and report the count and cause, so a partial batch can be retried. The removal selection is separate from "included in this save" and never changes inclusion.

- **Selectable output path format**
  - Replaced the free-text output path format field in Settings with a token builder: token/text/separator parts, live example resolved against a real sample record, and keyboard reorder (Alt+Arrows) with wrap-around selection.
  - Warns when literal text joins an adjacent token in the same path segment, annotates the example when the format is invalid, and documents the keyboard model in a help line.
  - Rejects settings updates with an invalid format server-side with an HTTP 400.
  - Mutes the non-substituted `{asin}` chip; on touch, parts show a persistent removal control and 40px minimum targets.

- **Loading States** (#409)
  - Added loading indicators to the import page for better UX
  - Users can now see when operations are in progress

- **Performance Optimizations**
  - Skip chown operations when file ownership is already correct
  - Reduced container startup time

- **Dependency Updates**
  - Upgraded kombu to v5.6.2
  - Upgraded whitenoise to v6.11.0
  - Migrated Levenshtein to rapidfuzz for faster fuzzy matching

- **Docker Improvements**
  - Fixed gosu installation for Alpine v3.15 compatibility
  - Fixed Docker container startup failures
  - Improved file permission handling

### Bug Fixes

- Fixed output path parsing regex for Rust m4b-merge binary
- Fixed installation to use pyproject.toml for all Django dependencies
- Fixed ALLOWED_HOSTS to use environment variable with sensible defaults
- Fixed CSRF_TRUSTED_ORIGINS to return empty list instead of string when not set

---

## [1.2.3](https://github.com/djdembeck/bragibooks/compare/v1.2.2...v1.2.3) (2024-08-07)


### Bug Fixes

* 🐛 fix redirect check ([#321](https://github.com/djdembeck/bragibooks/issues/321)) ([5a9429d](https://github.com/djdembeck/bragibooks/commit/5a9429dbdd6859509761eff1054d57168ea1616a))
* 🐛 required attr was in the wrong place  ([#319](https://github.com/djdembeck/bragibooks/issues/319)) ([1cd064a](https://github.com/djdembeck/bragibooks/commit/1cd064aad41a192a42c2697bf665198f6a8770c6))

## [1.2.2](https://github.com/djdembeck/bragibooks/compare/v1.2.1...v1.2.2) (2024-08-07)


### Bug Fixes

* :bug: avoid using split for url checking ([c934c61](https://github.com/djdembeck/bragibooks/commit/c934c61dc674bfa62de70d1a140d87caa1f7b489))

### [1.2.1](https://github.com/djdembeck/bragibooks/compare/v1.2.0...v1.2.1) (2023-06-09)


### Bug Fixes

* button disabled bug [#178](https://github.com/djdembeck/bragibooks/issues/178) ([#183](https://github.com/djdembeck/bragibooks/issues/183)) ([ab378d5](https://github.com/djdembeck/bragibooks/commit/ab378d518b37c22535ef4ccae5a2832b093e94b2))

## [1.2.0](https://github.com/djdembeck/bragibooks/compare/v1.0.0...v1.2.0) (2023-05-18)


### Features

* add 'x' to remove search selection ([#166](https://github.com/djdembeck/bragibooks/issues/166)) ([f1f8f6d](https://github.com/djdembeck/bragibooks/commit/f1f8f6ddfcf30a945f263a69ac949c9ed728b460))
* add cover images to search results ([#167](https://github.com/djdembeck/bragibooks/issues/167)) ([e5acbc0](https://github.com/djdembeck/bragibooks/commit/e5acbc0e32b2a3e4d2803994f2352db0763080d0))
* updated the file picker ([#153](https://github.com/djdembeck/bragibooks/issues/153)) ([aed75dd](https://github.com/djdembeck/bragibooks/commit/aed75ddbffc939e0b394fe7fc063fcc92cffeac4))


### Bug Fixes

* :bug: entrypoint wasn't setting user permissions for processes ([b3bd8a7](https://github.com/djdembeck/bragibooks/commit/b3bd8a765c040ce14d57e0b483fdf689669b976b))
* updates to Dockerfile and fix bugs ([#163](https://github.com/djdembeck/bragibooks/issues/163)) ([3e0a7b3](https://github.com/djdembeck/bragibooks/commit/3e0a7b3f13b96307e43ad47222f1b3d4fd1fc726))

## [1.0.0](https://github.com/djdembeck/bragibooks/compare/v0.3.7...v1.0.0) (2023-04-18)


### Features

* Add auto search for books and Add Celery queue and task runner ([#145](https://github.com/djdembeck/bragibooks/issues/145)) ([fb17706](https://github.com/djdembeck/bragibooks/commit/fb17706b9e8e3a50546545ff16d730b7affedcde)), closes [#27](https://github.com/djdembeck/bragibooks/issues/27) [#85](https://github.com/djdembeck/bragibooks/issues/85)


### Bug Fixes

* :bug: search single file now removes extension ([d05a97a](https://github.com/djdembeck/bragibooks/commit/d05a97a322ba8873d63ea55b7e59bc24fe70f229))
* :bug: searches with `&` character could fail ([3ac90c1](https://github.com/djdembeck/bragibooks/commit/3ac90c1c8196db2b63242c9e52af23ca69e6500c))

### [0.3.7](https://github.com/djdembeck/bragibooks/compare/v0.3.6...v0.3.7) (2023-02-24)

### [0.3.6](https://github.com/djdembeck/bragibooks/compare/v0.3.5...v0.3.6) (2022-09-21)


### Features

* allow setting CSRF_TRUSTED_ORIGINS via envvar ([f5c68c4](https://github.com/djdembeck/bragibooks/commit/f5c68c46ab3747f340a048ee96781bda7fa70303))


### Bug Fixes

* :bug: pass original path to `m4b-merge` so it knows what to move to the completed folder ([101e8f2](https://github.com/djdembeck/bragibooks/commit/101e8f25b6c2ecae5715e129e33f425ac485e048))

### [0.3.5](https://github.com/djdembeck/bragibooks/compare/v0.3.4...v0.3.5) (2022-06-12)


### Features

* :sparkles: Allow setting CSRF origins for reverse proxies ([ad91f25](https://github.com/djdembeck/bragibooks/commit/ad91f25050d796ca8ea5bda1e5416f50df4fa1a5))


### Bug Fixes

* :bug: fix cpu count not being set correctly ([748f980](https://github.com/djdembeck/bragibooks/commit/748f98005e8ce0a7852ce84b9ffad48d49f1fba1))
* **docker:** :bug: fix for Docker permissions initialization ([8b8386f](https://github.com/djdembeck/bragibooks/commit/8b8386f7a22c43c6b6532cebbbc8fa65cfc1e277))

### [0.3.4](https://github.com/djdembeck/bragibooks/compare/v0.3.3...v0.3.4) (2022-01-11)


### Features

* :lipstick: add versions to footer ([0969087](https://github.com/djdembeck/bragibooks/commit/0969087b1f96e3dd4e81960e938329e1758dc9b2))

### [0.3.3](https://github.com/djdembeck/bragibooks/compare/v0.3.2...v0.3.3) (2021-12-06)


### Features

* :sparkles: connect output scheme setting to m4b-merge path format ([5521be4](https://github.com/djdembeck/bragibooks/commit/5521be486a260222f01b9ac492f16223b6cdc524))

### [0.3.2](https://github.com/djdembeck/bragibooks/compare/v0.3.1...v0.3.2) (2021-11-18)


### Features

* :sparkles: add settings page ([bf90b57](https://github.com/djdembeck/bragibooks/commit/bf90b57fed20e57ed1f23ef82bad0a378a80cc10))


### Bug Fixes

* :bug: fix order of setting import ([100853a](https://github.com/djdembeck/bragibooks/commit/100853a6202a1d54cc0e8b9538500f26f521566b))
* :bug: show durations longer than 24hrs ([098f376](https://github.com/djdembeck/bragibooks/commit/098f37672ce3f0a1677b016811c0d70c88c26b97))
* **docker:** :ambulance: fix pip package location ([644a422](https://github.com/djdembeck/bragibooks/commit/644a4221512abf844877e56dcdac5b90df3acb3e))
* **model:** :bug: allow runtime to be 0 for podcasts ([8e99513](https://github.com/djdembeck/bragibooks/commit/8e99513643ddaebe27e4c66b73cf4bd673993363))

### [0.4.1](https://github.com/djdembeck/bragibooks/compare/v0.3.1...v0.4.1) (2021-10-18)


### Bug Fixes

* :bug: show durations longer than 24hrs ([098f376](https://github.com/djdembeck/bragibooks/commit/098f37672ce3f0a1677b016811c0d70c88c26b97))
* **model:** :bug: allow runtime to be 0 for podcasts ([8e99513](https://github.com/djdembeck/bragibooks/commit/8e99513643ddaebe27e4c66b73cf4bd673993363))
