package api

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/models"
)

// This file is the authoritative-snapshot half of the processing cutover.
// A book's SELECTED catalog record (the release the operator chose at Match,
// plus the operator's own edits to the fields Bragi already edits) is
// captured ONCE into a durable per-book row, and that capture is what a job
// runs on. The engine never re-looks-up the catalog at worker time: the
// snapshot is the source of truth for naming, tags, chapters and artwork.
//
// The capture is re-taken on every Match save and every metadata edit, so
// the stored row always reflects the current selection. Historical rows
// that predate this table are resolved explicitly at queue time (or refused
// when they cannot be), never guessed.

// SnapshotChapter is the stored form of one chapter: integer-millisecond
// times, the shape the engine's chapters write policy consumes verbatim.
type SnapshotChapter struct {
	Title          string `json:"title"`
	StartMillis    uint64 `json:"start_millis"`
	DurationMillis uint64 `json:"duration_millis"`
}

// SnapshotSeriesEntry is the stored form of one series the book belongs to:
// the series name and its optional position. The list order is the catalog
// order; the first non-blank entry is the canonical one the engine writes to
// the series/series-part atoms and the ©grp entry. It mirrors the engine's
// wire series entry, so the captured list crosses to the engine unchanged.
type SnapshotSeriesEntry struct {
	Name     string `json:"name"`
	Position string `json:"position"`
}

// BookSnapshot is the durable per-book capture. Authors/Narrators are
// ORDERED arrays: the engine joins them with ", " and orders path segments
// by array position, so the operator's ordering is the output ordering
// (#479). ADBBookID is the canonical AudiobookDB book id that feeds the
// {book_id} token (#480) and, in supplied mode, the {metadata_id} token
// (#564), distinct from the legacy ASIN. ASIN is the book's Audible ASIN
// captured EXPLICITLY at
// Match save (or by an update that names an ASIN): it feeds the {asin}
// naming token and is never backfilled from books.asin — a historical
// row stays ” until a Match save or an explicit ASIN update rewrites it.
type BookSnapshot struct {
	BookID       int64  `json:"book_id"`
	ADBBookID    string `json:"audiobookdb_book_id"`
	ADBReleaseID string `json:"audiobookdb_release_id"`
	ASIN         string `json:"asin"`
	Title        string `json:"title"`
	// Subtitle is the independently captured subtitle value: the selected
	// release's own subtitle, falling back to the book's, then the book's
	// disambiguation (the engine's documented precedence). It exists so the
	// title and subtitle write selections are backed by their own values —
	// a title-only write must preserve this component, not erase it (M1's
	// independent title/subtitle policies).
	Subtitle    string                `json:"subtitle"`
	Authors     []string              `json:"authors"`
	Narrators   []string              `json:"narrators"`
	Series      []SnapshotSeriesEntry `json:"series"`
	Description string                `json:"description"`
	Genres      []string              `json:"genres"`
	Year        *int                  `json:"year"`
	// Publisher is the captured publisher (the selected release's publisher
	// credits, the same release.PublisherName() path the Match evidence
	// uses). Empty means no publisher was captured. It feeds the engine's
	// publisher write policy (©pub).
	Publisher string `json:"publisher"`
	// Language is the captured language (the selected release's language,
	// falling back to the book's). Empty means no language was captured. It
	// feeds the engine's language write policy (the freeform language atom).
	Language string `json:"language"`
	// ISBN is the captured ISBN (the selected release's isbn). Empty means
	// no ISBN was captured. It feeds the engine's ISBN write policy (the
	// freeform isbn atom).
	ISBN string `json:"isbn"`
	// ReleaseDate is the selected release's full release date, captured
	// verbatim for Match-page display ONLY. It is deliberately NOT carried
	// to the engine (decision 7: ©day stays the year; a full-date atom would
	// overwrite the ©day-derived date key). Empty means no date was captured.
	ReleaseDate string `json:"release_date"`
	// CoverFile is a filename under the covers directory: an immutable
	// local artwork reference. At run time it is staged into the job's
	// staging root (the engine's asset root) and embedded by local-file
	// cover policy, so the selected release's art never depends on a live
	// catalog fetch.
	CoverFile  string            `json:"cover_file"`
	Chapters   []SnapshotChapter `json:"chapters"`
	CapturedAt string            `json:"captured_at"`
}

// SeriesName returns the first series entry's name, or "" when the list is
// empty. It is the scalar read the manual-metadata editor and the override
// layer use: the editor edits ONE series value, and the engine's canonical
// series/series-part atoms and ©grp entry take the first entry, so the first
// entry is the scalar the editor surfaces. A list with no entries reads as
// no series.
func (s *BookSnapshot) SeriesName() string {
	if len(s.Series) == 0 {
		return ""
	}
	return s.Series[0].Name
}

// SeriesPosition returns the first series entry's position, or "" when the
// list is empty or the first entry carries no position.
func (s *BookSnapshot) SeriesPosition() string {
	if len(s.Series) == 0 {
		return ""
	}
	return s.Series[0].Position
}

// SetSeries replaces the series list with a single entry (name, position).
// An empty name clears the list: the editor's "no series" state. It is the
// scalar write the override layer uses to apply an edited series value.
func (s *BookSnapshot) SetSeries(name, position string) {
	if strings.TrimSpace(name) == "" {
		s.Series = nil
		return
	}
	s.Series = []SnapshotSeriesEntry{{Name: name, Position: position}}
}

// toSupplied converts a snapshot into the engine's input_supplied payload.
// The captured ADBBookID is forwarded as book_id so the {book_id} naming
// token (#480) resolves to the canonical AudiobookDB book id; the engine
// (>= 2.2.0) accepts a supplied book_id directly. The same id is forwarded
// as metadata_id (engine >= 2.3.1, resolver "3") so the {metadata_id} token
// resolves in supplied mode too (#564). The explicitly captured ASIN and the
// selected release id are forwarded as asin/release_id (engine >= 2.3.0) so
// the {asin} and {release_id} naming tokens resolve to exactly what the
// snapshot captured: an empty (blank) value is omitted (nil), never sent as
// "", so a segment-less book stays segment-less.
func (s *BookSnapshot) toSupplied() audio.SuppliedMetadata {
	// authors must serialize as an array (even when empty): the engine's
	// SuppliedInput.authors is a Vec<String> whose serde default accepts a
	// MISSING field, not JSON null, so an authorless book would fail job
	// parsing with null. make(..., 0, ...) yields a non-nil empty slice.
	meta := audio.SuppliedMetadata{
		Title:     s.Title,
		Authors:   append(make([]string, 0, len(s.Authors)), s.Authors...),
		Narrators: append([]string(nil), s.Narrators...),
		Genres:    append([]string(nil), s.Genres...),
	}
	if strings.TrimSpace(s.Subtitle) != "" {
		sub := strings.TrimSpace(s.Subtitle)
		meta.Subtitle = &sub
	}
	// The series list crosses to the engine unchanged: each captured entry
	// becomes a wire entry, and a blank position is omitted (the engine
	// treats a blank/absent position as absent). ReleaseDate is deliberately
	// NOT carried: it is Match-page display only (decision 7).
	if len(s.Series) > 0 {
		series := make([]audio.SuppliedSeriesEntry, 0, len(s.Series))
		for _, entry := range s.Series {
			wire := audio.SuppliedSeriesEntry{Name: entry.Name}
			if pos := strings.TrimSpace(entry.Position); pos != "" {
				wire.Position = &pos
			}
			series = append(series, wire)
		}
		meta.Series = series
	}
	if s.Description != "" {
		meta.Description = &s.Description
	}
	if s.Year != nil {
		y := *s.Year
		meta.Year = &y
	}
	if p := strings.TrimSpace(s.Publisher); p != "" {
		meta.Publisher = &p
	}
	if lang := strings.TrimSpace(s.Language); lang != "" {
		meta.Language = &lang
	}
	if isbn := strings.TrimSpace(s.ISBN); isbn != "" {
		meta.ISBN = &isbn
	}
	if s.ADBBookID != "" {
		meta.BookID = &s.ADBBookID
		// The engine's ADB provider sets metadata_id to the resolved book's
		// canonical id (falling back to the caller's id); in supplied mode the
		// supplied value is what {metadata_id} resolves to. Bragi's snapshot
		// carries that canonical id, so it feeds both {book_id} and
		// {metadata_id} — the same value the provider mode would resolve.
		meta.MetadataID = &s.ADBBookID
	}
	if asin := strings.TrimSpace(s.ASIN); asin != "" {
		meta.ASIN = &asin
	}
	if releaseID := strings.TrimSpace(s.ADBReleaseID); releaseID != "" {
		meta.ReleaseID = &releaseID
	}
	return meta
}

// WriteSelection is the per-field embedded-metadata write policy frozen into
// a job's queue-time snapshot (#518). Fields is the EXPLICIT selection the
// operator saved at queue time: nil (absent) is the default
// all-supported-available behavior, and a non-nil slice (possibly empty)
// writes exactly those fields and preserves the rest. The nil-vs-explicit
// distinction must survive the JSON round trip, so Fields has no omitempty.
// Cover and Chapters are the engine policy strings for the two non-scalar
// write paths: cover is "write" (embed the captured cover), "preserve"
// (keep the source's cover; single natively-copyable input only — a job
// build on any other input shape degrades it to "clear"), "clear"
// (remove the cover — a per-book editor pin), or "write_url" (embed the
// operator's cover URL at run time — a per-book editor pin); chapters is
// "write" (embed the release's chapters + sidecar), "preserve" (skip all
// chapter mutation; single natively-copyable input only — a job build on
// any other input shape degrades it to an explicit clear), or "clear"
// (remove the chapters — a per-book editor pin). A none-selected
// selection sets both to preserve: no embedded tag/cover/chapter mutation
// and no generated chapter sidecar, while naming still uses the effective
// metadata.
//
// ScalarPins are the per-book editor's EXPLICIT clears (B3), frozen onto
// the selection: the scalar fields named there run under the engine's
// "clear" policy on top of the selection-derived baseline, independent of
// the Fields choice. Nil (absent) = no pins; a non-nil map carries only
// the pinned fields.
type WriteSelection struct {
	Fields   []string `json:"fields"`
	Cover    string   `json:"cover"`
	Chapters string   `json:"chapters"`
	// ScalarPins freezes the editor's cleared scalar fields. JSON object
	// form (field -> "clear"): an empty-but-present object round-trips as
	// an empty map, and a missing key is nil — the distinction
	// "no pins" vs "pins were present" is load-bearing for a future
	// re-derivation, and the map never carries a value other than
	// "clear".
	ScalarPins map[string]string `json:"scalar_pins,omitempty"`
	// CoverURL freezes the editor's operator cover URL for the job's
	// write_url cover policy ("" when no URL cover is pinned): the run
	// embeds it at execution time, so the URL must live on the frozen
	// selection, not in the mutable override row.
	CoverURL string `json:"cover_url,omitempty"`
	// UpstreamOnly freezes the upstream-metadata-only setting (or the
	// book's per-book override) at queue time. A POINTER so an explicit
	// false survives the JSON round trip: omitempty on a bool would drop
	// it, and the worker would then read the nil default (on) and keep a
	// subtitle the operator's record does not carry. Nil means "no frozen
	// value" — the job derives its policy the old way.
	UpstreamOnly *bool `json:"upstream_only,omitempty"`
	// ExtraAtoms freezes the engine's non-core atom policy at queue time
	// ("" or "preserve" = preserve; "clear" = remove every unowned
	// mp4ameta-named atom). Absent means the engine default (preserve).
	ExtraAtoms string `json:"extra_atoms,omitempty"`
}

// snapshotJSON is the wire/storage form of a job's captured snapshot. It is
// embedded in the job args so a queued job is immutable: settings, profile
// edits, and re-matches after enqueue cannot change a captured job.
type snapshotJSON struct {
	Version  int                  `json:"snapshot_version"`
	Engine   audio.EngineIdentity `json:"engine"`
	Snapshot BookSnapshot         `json:"snapshot"`
	// Selection is the write policy the job runs under, frozen at queue time
	// from the operator's saved setting (or the default). A settings change
	// after enqueue cannot alter a queued job's writes.
	Selection *WriteSelection `json:"selection,omitempty"`
}

// snapshotRelevantChanged reports whether the update touched any field the
// snapshot persists: the catalog round trip (one GetBook + the release
// chapters + the cover) is then worth it. Pipeline-only PUTs (status,
// dest path, format, ...) do not change the snapshot's catalog content, so
// they skip the catalog hit entirely and upsert the row with the unchanged
// cover_file.
func snapshotRelevantChanged(req *UpdateBookRequest) bool {
	return req.Title != nil || req.ASIN != nil || req.Description != nil ||
		req.ReleaseDate != nil || req.Series != nil || req.Publisher != nil ||
		req.AudiobookdbBookID != nil || req.AudiobookdbReleaseID != nil ||
		req.Authors != nil || req.Narrators != nil || req.CoverImageURL != nil
}

// captureSnapshot re-captures the book's authoritative snapshot from the
// stored book row, its ordered people, and (when the book is catalog-linked
// and the update touched snapshot-relevant fields) the selected release's
// details and cover, reusing ONE GetBook for genres and images. It is called
// after a Match save or a metadata edit.
//
// Failure classes (the documented degradation):
//   - Catalog unavailable (GetBook/GetRelease/download): catalog-derived
//     fields RETAIN the previously captured values from the existing row,
//     local fields are refreshed, the save succeeds. A catalog that is down
//     must not block a metadata save, and a degraded row must not silently
//     lose previously captured chapters/genres/cover.
//   - DB read/write failure: the capture hard-fails. The caller then
//     INVALIDATES the row (deletes it) and reports 500: a book with no
//     snapshot row is refused at queue time with an explicit re-match and
//     re-preview message, never run on stale data.
//
// The snapshotASIN parameter is nil: a historical capture (the editor's
// first-time row creation, save, and reset) stores the ASIN the capture
// itself names — which, with no Match save in flight, is the existing
// row's captured ASIN or empty for a first capture. It must NOT read
// books.asin: a stale books.asin from a pre-cutover edit would be
// promoted into the snapshot and name output the operator never selected
// through Match (the explicit-capture rule, migration v22).
func (h *Handler) captureSnapshot(ctx context.Context, bookID int64, changed bool) (catalogDegraded bool, err error) {
	// The per-book lock spans the WHOLE capture, starting with the reads:
	// the book row, the ordered people, and the existing snapshot are all
	// inputs to the row this capture writes, and a concurrent capture
	// writing between a read and the upsert would let a stale generation
	// land. It is the same lock QueueJob holds across its snapshot
	// read→insert, so a capture and an enqueue for one book never
	// interleave: a capture cannot prune the file a not-yet-inserted
	// enqueue already read (its active-job count is still zero in the
	// gap), and two captures cannot race so that one writes an
	// unreferenced file and the other prunes it before the first's upsert
	// references it. Holding it across the download (not just the
	// write+prune) is what closes the second race: the file a capture
	// writes is referenced by its own upsert before any other capture may
	// prune.
	if h.svc.ProcessingSvc != nil {
		defer h.svc.ProcessingSvc.lockBookCover(bookID)()
	}
	return h.captureSnapshotUnlocked(ctx, bookID, changed, nil)
}

// captureSnapshotUnlocked is the capture core with the per-book lock
// ALREADY held by the caller (UpdateBook holds it across the book+people
// writes AND the capture, so an enqueue in that window cannot freeze the
// pre-update snapshot; a sync.Mutex is not re-entrant, so the locked
// wrapper above must not call this while holding the lock).
//
// snapshotASIN is the AUTHORITATIVE snapshot ASIN for this capture:
// non-nil means "store this value (trimmed; empty clears)", nil means
// "preserve the existing snapshot's ASIN, or empty when there is no row".
// It is never read from books.asin here: the explicit-capture rule (v22)
// is that a historical capture must not promote a stale books.asin into
// the snapshot, and a Match save's ASIN is the request's own value, not
// the row the caller just wrote.
func (h *Handler) captureSnapshotUnlocked(ctx context.Context, bookID int64, changed bool, snapshotASIN *string) (catalogDegraded bool, err error) {
	var (
		title, description, releaseDate, language, coverURL string
		adbBook, adbRelease                                 sql.NullString
	)
	if err := h.svc.DB.QueryRow(
		"SELECT title, description, release_date, language, audiobookdb_book_id, audiobookdb_release_id, COALESCE(cover_image_url, '') FROM books WHERE id = ?",
		bookID,
	).Scan(&title, &description, &releaseDate, &language, &adbBook, &adbRelease, &coverURL); err == sql.ErrNoRows {
		return false, fmt.Errorf("book %d not found", bookID)
	} else if err != nil {
		return false, fmt.Errorf("load book for snapshot: %w", err)
	}

	// Ordered by id (= insert/rowid order), which is the operator's
	// requested order from Match: the array position is the path/author
	// ordering (#479), so the read MUST be ordered, not rely on scan order.
	people, err := h.getOrderedPeopleByBookID(bookID)
	if err != nil {
		return false, fmt.Errorf("load people for snapshot: %w", err)
	}
	authors := orderedNames(filterPeople(people, "author"))
	narrators := orderedNames(filterPeople(people, "narrator"))

	snap := &BookSnapshot{
		BookID:       bookID,
		ADBBookID:    adbBook.String,
		ADBReleaseID: adbRelease.String,
		Title:        title,
		Description:  description,
		Authors:      authors,
		Narrators:    narrators,
		Year:         parseYear(releaseDate),
		Language:     strings.TrimSpace(language),
		ReleaseDate:  strings.TrimSpace(releaseDate),
	}
	// The publisher is captured from the SELECTED release's publisher
	// credits (the same release.PublisherName() path the Match evidence
	// uses), so the snapshot's value is exactly what the operator saw at
	// Match. The book row's publisher column is the fallback, but ONLY
	// when a release is selected: with no release the selection has no
	// publisher, so the snapshot stays empty and an upstream-only job
	// clears ©pub. The fallback still serves the catalog-degraded case
	// (release id present but GetRelease failed): the book row holds the
	// Match-written publisher. The capture runs ONLY when the full
	// enrichment does (changed or a first capture): the local-only
	// backfill path must not fetch the release.
	if changed && snap.ADBReleaseID != "" {
		if rel, err := h.getAudiobookDB().GetRelease(ctx, snap.ADBReleaseID, "publishers"); err == nil && rel != nil {
			if p := strings.TrimSpace(rel.PublisherName()); p != "" {
				snap.Publisher = p
			}
		}
	}
	if snap.Publisher == "" && snap.ADBReleaseID != "" {
		var bookPublisher string
		if err := h.svc.DB.QueryRow("SELECT COALESCE(publisher, '') FROM books WHERE id = ?", bookID).Scan(&bookPublisher); err == nil {
			snap.Publisher = strings.TrimSpace(bookPublisher)
		}
	}

	existing, err := h.loadSnapshot(bookID)
	if err != nil {
		return false, fmt.Errorf("load existing snapshot: %w", err)
	}
	// The row's catalog-derived content survives a degraded capture, but ONLY
	// when it belongs to the SAME catalog selection the new row names:
	//   - genres and cover are BOOK-level content: retain only when the ADB
	//     book id is unchanged (a re-match to a different book, or an unlink,
	//     must start with empty genres/cover, not the previous book's);
	//   - chapters are RELEASE-level content: retain only when BOTH the book
	//     id and the release id are unchanged (a changed release with an
	//     unavailable chapter detail must start empty, not the old release's).
	// existing is nil for a first-time capture (nothing to retain).
	if existing != nil {
		sameBook := existing.ADBBookID != "" && existing.ADBBookID == snap.ADBBookID
		if sameBook {
			snap.Genres, snap.CoverFile = existing.Genres, existing.CoverFile
			// The series list is BOOK-level content: retain it across a
			// degraded capture or a skipped enrichment like genres/cover,
			// so a routine status flip does not erase the series atoms.
			if len(snap.Series) == 0 {
				snap.Series = existing.Series
			}
		}
		if sameBook && existing.ADBReleaseID != "" && existing.ADBReleaseID == snap.ADBReleaseID {
			snap.Chapters = existing.Chapters
			// ISBN is RELEASE-level content: retain it when the release id
			// is unchanged, like the chapters above.
			if snap.ISBN == "" {
				snap.ISBN = existing.ISBN
			}
			// Language is RELEASE-level content: retain the previously
			// captured language when the release id is unchanged (finding
			// F4). A status-only save skips the enrichment, so without this
			// the capture init's books.language fallback would replace the
			// catalog-captured language with the (possibly stale/empty) book
			// row value. The book-row fallback stays for the book-only /
			// first-capture case; a re-match to a DIFFERENT release does NOT
			// pre-fill, so the book row's language cannot leak across
			// editions.
			if snap.Language == "" {
				snap.Language = existing.Language
			}
		}
		// The subtitle is RELEASE-level content: retain it only when it
		// belongs to the SAME release this capture names (both release
		// ids empty = a book-only selection, which is "the same"). A
		// re-match to a DIFFERENT release does NOT pre-fill from the old
		// row: the enrichment precedence below resolves the subtitle for
		// the selection this capture names — the selected release's own
		// subtitle, then the book-level fallback — and a pre-filled value
		// from the previous release would shadow the book fallback and
		// survive a new release that carries none of its own. For an
		// UNCHANGED release the retained value is kept across a degraded
		// capture: a release-detail failure, or a successful release that
		// carries no subtitle of its own, must not replace the retained
		// release-specific subtitle with the book fallback.
		if sameBook && existing.ADBReleaseID == snap.ADBReleaseID {
			snap.Subtitle = existing.Subtitle
		}
	}

	// The snapshot ASIN follows the authoritative-capture rule (v22): a
	// non-nil snapshotASIN stores the trimmed value (empty clears — a
	// selection change that omitted the ASIN must not let the previous
	// one survive); a nil snapshotASIN preserves the existing row's
	// captured ASIN, or empty for a first capture. books.asin is NEVER
	// read here, so a historical first capture on a book whose books.asin
	// was hand-edited stays '' until a Match save names an ASIN.
	if snapshotASIN != nil {
		snap.ASIN = strings.TrimSpace(*snapshotASIN)
	} else if existing != nil {
		snap.ASIN = existing.ASIN
	}

	// Catalog enrichment for the SELECTED release: genres, chapters, and a
	// locally stored cover — one GetBook feeds genres AND the cover. It is
	// best-effort: a catalog that is down must not block a metadata save,
	// so on failure the row is refreshed with the new LOCAL fields while
	// retaining the previously captured catalog content (the values
	// pre-loaded above), and the degradation is reported to the caller.
	// A FIRST capture (existing == nil) always runs the full catalog round
	// trip, even with changed=false: the editor's first-time row creation
	// (save/reset on a historical book) and a match save both reach this
	// point without a prior row to retain, so the row this capture writes
	// IS the first — its catalog content cannot come from anywhere else.
	// Without the existing==nil term, a first capture ran the cover-only
	// backfill below and stored a row with genres=null, which every later
	// save then retained (a page that then crashed on the null join).
	if (changed || existing == nil) && snap.ADBBookID != "" {
		// The include list is an ALLOWLIST: "genres,images" alone omits the
		// series relation, so seriesFromBook would always see nil and every
		// capture would write an empty series list (clearing the series
		// atoms under upstream-only). "series" must be in the list.
		if book, err := h.getAudiobookDB().GetBook(ctx, snap.ADBBookID, "genres,images,series"); err == nil && book != nil {
			snap.Genres = genreTitles(book.Genres)
			// The series list is BOOK-level content: it lives on the
			// AudiobookDB book (Book.Series), NOT on the release (which
			// carries no series) and NOT in the books.series display string.
			// An empty book-level series list stays empty (decision 10:
			// recapture, no backfill from the old scalar columns).
			snap.Series = seriesFromBook(book)
			// Fetch the selected release's details (chapters + images) so
			// the cover can resolve to the SAME image Match selected: the
			// release's artwork wins over the book's, and the cover must be
			// produced AFTER this fetch so release artwork is available.
			var release *audiobookdb.Release
			if snap.ADBReleaseID != "" {
				// The include list is an ALLOWLIST: "language" must be
				// requested or rel.Language.Name is always empty in
				// production (finding F2). "chapterDetail,images" alone
				// omits the language relation.
				if rel, rerr := h.getAudiobookDB().GetRelease(ctx, snap.ADBReleaseID, "chapterDetail,images,language"); rerr == nil && rel != nil {
					release = rel
					if rel.ChapterDetail != nil {
						if chs, ok := chaptersFromADB(rel.ChapterDetail.Chapters); ok {
							snap.Chapters = chs
						} else {
							// Chapter rows existed but every row carried
							// an invalid time: the detail is corrupt, not
							// chapterless. Keep the retained catalog
							// chapters — writing the empty list would
							// freeze an explicit clear for a release that
							// merely has bad data.
							log.Printf("snapshot %d: release chapter detail has no usable rows; keeping previously captured chapters", bookID)
						}
					}
					if own := strings.TrimSpace(rel.Subtitle); own != "" {
						snap.Subtitle = own
					}
					// ISBN is RELEASE-level content: the selected release's
					// own isbn. On a SUCCESSFUL release lookup the release's
					// value ALWAYS wins — including a blank/nil one, so a
					// catalog that REMOVED the ISBN clears it (finding F3).
					// The previous same-release ISBN (pre-loaded above) is
					// kept ONLY when this enrichment is skipped or fails.
					if rel.ISBN != nil {
						snap.ISBN = strings.TrimSpace(*rel.ISBN)
					} else {
						snap.ISBN = ""
					}
					// Language is RELEASE-level content: the selected
					// release's language name. On a SUCCESSFUL lookup the
					// release's value ALWAYS wins — including a blank one, so
					// a catalog that REMOVED the language clears it (finding
					// F4). The book-row value is the fallback even when it is
					// empty (Match's buildUpdate sends '' to clear a stale
					// row); the retained same-release snapshot value survives
					// ONLY a skipped or failed enrichment, never a successful
					// lookup that reports the language is absent.
					if lang := strings.TrimSpace(rel.Language.Name); lang != "" {
						snap.Language = lang
					} else {
						snap.Language = strings.TrimSpace(language)
					}
				} else if rerr != nil {
					log.Printf("snapshot %d: release details unavailable: %v", bookID, rerr)
				}
			}
			if h.svc.CoversDir != "" {
				if file, ok := h.storeCoverForBookResolved(ctx, bookID, snap, book, release, coverURL); ok {
					snap.CoverFile = file
				}
			}
			if snap.Subtitle == "" {
				snap.Subtitle = subtitleFromCatalog(book, nil)
			}
		} else {
			log.Printf("snapshot %d: catalog unavailable, keeping previously captured catalog content: %v", bookID, err)
			catalogDegraded = true
		}
	} else if snap.ADBBookID != "" && snap.CoverFile == "" {
		// An EXISTING row with no cover: the catalog round trip above is
		// skipped for unchanged local-only saves (the metadata editor's
		// save and reset), but the run-time cover must not depend on it —
		// buildEngineJob would default to "clear" instead of embedding the
		// catalog artwork. Backfill the cover alone (no genres/chapters/
		// subtitle: the row exists, so those were retained from, or captured
		// by, an earlier full enrichment — a first capture took the branch
		// above). Best-effort, like the main path: a catalog failure keeps
		// the row coverless.
		if book, err := h.getAudiobookDB().GetBook(ctx, snap.ADBBookID, "genres,images,series"); err == nil && book != nil {
			if h.svc.CoversDir != "" {
				// No release fetch on this path: the local-only backfill
				// touches no release-derived field, and the persisted
				// cover_image_url (what Match selected) resolves the cover
				// without release artwork.
				if file, ok := h.storeCoverForBookResolved(ctx, bookID, snap, book, nil, coverURL); ok {
					snap.CoverFile = file
				}
			}
		} else if err != nil {
			log.Printf("snapshot %d: cover backfill: catalog unavailable: %v", bookID, err)
		}
	}

	// The snapshot write and the superseded-cover prune run under the per-book
	// lock acquired above (the whole capture critical section).
	if err := h.upsertSnapshot(snap); err != nil {
		return false, err
	}
	h.pruneSupersededCovers(bookID, snap)
	return catalogDegraded, nil
}

// pruneSupersededCovers deletes this book's cover files that are no longer
// referenced by its current snapshot NOR by any of its active (queued/running)
// jobs' queued snapshots. The active-job check is PER FILE, not a skip: a
// file some active job's snapshot names is kept; a file NO active job names
// (the pre-capture-specific legacy shared name, and older capture-specific
// images) is removed, so repeated captures do not accumulate orphan files.
//
// It must run under the per-book lock (acquired by captureSnapshot) so the
// reference read and the delete are atomic with the enqueue's snapshot
// read→insert: a job that already named a cover file can never see that file
// pruned, because by the time its row exists (status queued/running) the
// query above includes it.
func (h *Handler) pruneSupersededCovers(bookID int64, s *BookSnapshot) {
	// A capture with NO cover file prunes with an EMPTY current-reference
	// set: the previous capture's unreferenced covers are orphans (the
	// active-job references below still protect anything a queued/running
	// job names). An early return here leaked them: every capture that
	// lost its cover left the prior capture's file behind forever.
	keep := map[string]struct{}{}
	if s.CoverFile != "" {
		keep[s.CoverFile] = struct{}{}
	}
	// The set of cover filenames that must survive: the current snapshot's
	// reference plus every active job's queued snapshot reference. If the
	// active-reference scan itself fails, do NOT prune at all: deleting on an
	// incomplete keep-set would remove a file some active job names, so on a
	// query error the sweep is skipped (orphan covers simply accumulate).
	rows, err := h.svc.DB.Query(
		`SELECT m4b_merge_args FROM processing_jobs WHERE book_id = ? AND status IN ('queued','running')`, bookID,
	)
	if err != nil {
		return
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			// A row we cannot read may be an active job whose reference we
			// would miss from the keep-set: pruning against an incomplete
			// set can delete a file that job names, so abort (same as a
			// query error) rather than continue.
			rows.Close()
			return
		}
		var args struct {
			Snapshot *snapshotJSON `json:"snapshot"`
		}
		if json.Unmarshal([]byte(raw), &args) == nil && args.Snapshot != nil {
			if cf := args.Snapshot.Snapshot.CoverFile; cf != "" {
				keep[cf] = struct{}{}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return
	}
	// Housekeeping only: a covers-dir read failure leaves the files in place.
	dirEntries, err := os.ReadDir(h.svc.CoversDir)
	if err != nil {
		return
	}
	// Prune ONLY this book's snapshot-cover files: the capture-specific
	// "<bookID>-<unixnano>.jpg" images and the legacy "<bookID>-snapshot.jpg".
	// The covers directory is SHARED: source covers are stored as
	// "<bookID>.jpg" (attachSourceCover) and other books' snapshot covers live
	// here too, so a whole-directory sweep would delete files it does not own.
	prefix := fmt.Sprintf("%d-", bookID)
	legacy := fmt.Sprintf("%d-snapshot.jpg", bookID)
	for _, e := range dirEntries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) && name != legacy {
			continue
		}
		if _, ok := keep[name]; ok {
			continue
		}
		os.Remove(filepath.Join(h.svc.CoversDir, name))
	}
}

// upsertSnapshot persists the capture row (insert-or-replace on book_id).
func (h *Handler) upsertSnapshot(s *BookSnapshot) error {
	authors, _ := json.Marshal(s.Authors)
	narrators, _ := json.Marshal(s.Narrators)
	genres, _ := json.Marshal(s.Genres)
	chapters, _ := json.Marshal(s.Chapters)
	series, _ := json.Marshal(s.Series)
	var year sql.NullInt64
	if s.Year != nil {
		year = sql.NullInt64{Int64: int64(*s.Year), Valid: true}
	}
	_, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, asin,
	   title, subtitle, authors, narrators, series, description,
	   genres, year, publisher, language, isbn, release_date, cover_file, chapters, captured_at)
	 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'))
	 ON CONFLICT(book_id) DO UPDATE SET
	   audiobookdb_book_id=excluded.audiobookdb_book_id,
	   audiobookdb_release_id=excluded.audiobookdb_release_id,
	   asin=excluded.asin,
	   title=excluded.title,
	   subtitle=excluded.subtitle,
	   authors=excluded.authors, narrators=excluded.narrators,
	   series=excluded.series,
	   description=excluded.description, genres=excluded.genres, year=excluded.year,
	   publisher=excluded.publisher,
	   language=excluded.language, isbn=excluded.isbn, release_date=excluded.release_date,
	   cover_file=excluded.cover_file, chapters=excluded.chapters, captured_at=datetime('now')`,
		s.BookID, s.ADBBookID, s.ADBReleaseID, s.ASIN,
		s.Title, s.Subtitle,
		string(authors), string(narrators), string(series),
		s.Description, string(genres), year, s.Publisher, s.Language, s.ISBN, s.ReleaseDate,
		s.CoverFile, string(chapters),
	)
	if err != nil {
		return fmt.Errorf("upsert snapshot: %w", err)
	}
	return nil
}

// loadSnapshot reads the book's stored snapshot, or nil when no capture row
// exists (a historical book not yet matched through the new flow).
func (h *Handler) loadSnapshot(bookID int64) (*BookSnapshot, error) {
	return loadBookSnapshot(h.svc.DB, bookID)
}

// loadBookSnapshot is the shared database read for a book's authoritative
// capture, usable by both the API handler and the processing worker.
func loadBookSnapshot(db *sql.DB, bookID int64) (*BookSnapshot, error) {
	var (
		adbBook, adbRelease, asin, title, subtitle, description, language, isbn, releaseDate string
		authorsJSON, narratorsJSON, genresJSON, chaptersJSON, seriesJSON                     string
		coverFile, publisher                                                                 string
		year, bookIDCol                                                                      sql.NullInt64
		capturedAt                                                                           sql.NullString
	)
	err := db.QueryRow(
		`SELECT book_id, audiobookdb_book_id, audiobookdb_release_id, asin, title,
		        subtitle, authors, narrators, series, description, genres,
		        year, publisher, language, isbn, release_date, cover_file, chapters, captured_at
		 FROM book_snapshots WHERE book_id = ?`,
		bookID,
	).Scan(&bookIDCol, &adbBook, &adbRelease, &asin, &title, &subtitle, &authorsJSON,
		&narratorsJSON, &seriesJSON, &description, &genresJSON,
		&year, &publisher, &language, &isbn, &releaseDate, &coverFile, &chaptersJSON, &capturedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load snapshot: %w", err)
	}
	s := &BookSnapshot{
		BookID: bookIDCol.Int64, ADBBookID: adbBook, ADBReleaseID: adbRelease,
		ASIN: asin, Title: title, Subtitle: subtitle, Description: description,
		Language: language, ISBN: isbn, ReleaseDate: releaseDate,
		Publisher: publisher, CoverFile: coverFile, CapturedAt: capturedAt.String,
	}
	if year.Valid {
		v := int(year.Int64)
		s.Year = &v
	}
	// A stored "null" (a catalog book with NO genres, which the capture
	// writes for an empty list) unmarshals into a NIL slice without error;
	// normalize it to the empty slice so the snapshot's wire shape keeps
	// its string[] contract — a null genres payload crashed the metadata
	// editor for genreless books. A decode ERROR is corruption (like the
	// chapters arrays below), not a valid empty list: fail closed.
	if err := json.Unmarshal([]byte(authorsJSON), &s.Authors); err != nil {
		return nil, fmt.Errorf("decode authors: %w", err)
	}
	if s.Authors == nil {
		s.Authors = []string{}
	}
	if err := json.Unmarshal([]byte(narratorsJSON), &s.Narrators); err != nil {
		return nil, fmt.Errorf("decode narrators: %w", err)
	}
	if s.Narrators == nil {
		s.Narrators = []string{}
	}
	if err := json.Unmarshal([]byte(genresJSON), &s.Genres); err != nil {
		return nil, fmt.Errorf("decode genres: %w", err)
	}
	if s.Genres == nil {
		s.Genres = []string{}
	}
	// The series list is a JSON array column (like authors/genres/chapters).
	// A stored "null" normalizes to the empty slice; a MALFORMED value is
	// corruption and fails closed, like the chapters array below.
	if seriesJSON != "" {
		if err := json.Unmarshal([]byte(seriesJSON), &s.Series); err != nil {
			return nil, fmt.Errorf("load snapshot: corrupt series column for book %d: %w", bookID, err)
		}
	}
	if s.Series == nil {
		s.Series = []SnapshotSeriesEntry{}
	}
	// A MALFORMED chapters value is corruption, not a valid empty list: a
	// silent [] would read as the engine's explicit "clear" at run time and
	// wipe the source's chapters. Fail closed — the book must be re-matched
	// (or re-saved) before it can queue — rather than clearing chapters on
	// a corrupt row. A genuinely empty list ("[]") decodes to a non-nil
	// empty slice with no error and is left as the explicit clear.
	if chaptersJSON != "" {
		if err := json.Unmarshal([]byte(chaptersJSON), &s.Chapters); err != nil {
			return nil, fmt.Errorf("load snapshot: corrupt chapters column for book %d: %w", bookID, err)
		}
	}
	return s, nil
}

// validateWriteSelection checks a frozen queue-time write selection for the
// worker-side defense invariants: every field in the vocabulary, the
// cover/chapters policies in the Bragi-derived subset (write/preserve from
// the settings selection, plus the per-book editor's clear/write_url pins),
// and the scalar pins (only the editor's vocabulary, only "clear" values).
// A corrupted row must fail with a clear re-queue message, never run under a
// guessed policy.
func validateWriteSelection(sel *WriteSelection) error {
	if sel == nil {
		return nil // default behavior, nothing to validate
	}
	for _, f := range sel.Fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !slices.Contains(audio.SelectableFields, f) {
			return fmt.Errorf("stored write selection names unsupported field %q", f)
		}
	}
	if !slices.Contains([]string{
		audio.WritePolicyValueWrite, audio.WritePolicyValuePreserve,
		audio.WritePolicyValueClear, "write_url",
	}, sel.Cover) {
		return fmt.Errorf("stored cover write policy %q is not write/preserve/clear/write_url", sel.Cover)
	}
	if !slices.Contains([]string{
		audio.ChaptersPolicyValueWrite, audio.ChaptersPolicyValuePreserve,
		audio.WritePolicyValueClear,
	}, sel.Chapters) {
		return fmt.Errorf("stored chapter write policy %q is not write/preserve/clear", sel.Chapters)
	}
	for f, p := range sel.ScalarPins {
		if !validOverrideField(f) || f == "cover" || f == "chapters" {
			return fmt.Errorf("stored scalar pin names unsupported field %q", f)
		}
		if p != audio.WritePolicyValueClear {
			return fmt.Errorf("stored scalar pin %q carries policy %q (only clear is pinned)", f, p)
		}
	}
	return nil
}

// buildEngineJob assembles the structured engine job from a captured
// snapshot: the effective metadata becomes input_supplied, the destination
// and path format come from the resolved queue-time pair, and the immutable
// chapter/artwork references are staged for this run. The write policy is the
// job's frozen selection (args.Snapshot.Selection, #518): scalar fields come
// from it (nil selection = the default all-supported-available policy), and
// the cover/chapters engine policies follow its cover/chapters entries. The
// cover policy is the only per-run filesystem step: a write cover is staged
// into the output root (the engine's asset root) under a job-owned hidden
// name, then referenced by absolute path, because the engine requires a
// local cover file to live under the job's output root. A missing or
// unreadable cover degrades to "clear" (no cover) rather than failing the
// run: the selection's naming and chapters are the load-bearing parts, and
// artwork loss is reported on the snapshot capture, not hidden here.
// buildEngineJob returns the job file plus the absolute path of the cover
// Bragi staged into the output root for this run ("" when none was staged);
// the caller removes that file after RunJob in every case, since the engine
// has already copied the bytes into the output on success.
func buildEngineJob(ctx context.Context, args jobArgs, jobID string, snap BookSnapshot, outputRoot, pathFormat string) (audio.JobFile, string, error) {
	// The engine requires a local cover file under its asset root: create
	// the root up front so staging cannot write into a directory that only
	// the engine later creates (or never creates on an early failure).
	if err := os.MkdirAll(outputRoot, 0o755); err != nil {
		return audio.JobFile{}, "", fmt.Errorf("create output root %s: %w", outputRoot, err)
	}
	supplied := snap.toSupplied()
	// Production rows always carry a non-nil snapshot (the worker refuses
	// legacy rows before reaching here); a nil selection inside it — or a
	// nil snapshot in unit tests — is the default baseline.
	var sel *WriteSelection
	if args.Snapshot != nil {
		sel = args.Snapshot.Selection
	}
	// Normalize ONCE and derive the policies from the normalized list:
	// startup validation (ValidateWriteSelectionForEngine) trims field
	// names, so a stored value like ` title ` reaches here with padding.
	// WritePolicyFor compares literal names; feeding it the raw strings
	// would silently skip the recognized field's write.
	var normalizedFields []string
	if sel != nil && sel.Fields != nil {
		norm, err := audio.NormalizeSelectableFields(sel.Fields)
		if err != nil {
			return audio.JobFile{}, "", err
		}
		normalizedFields = norm
	}
	jf := audio.JobFile{
		SchemaVersion: audio.JobSchemaVersion,
		Inputs:        args.SrcPaths,
		InputSupplied: supplied,
		OutputRoot:    outputRoot,
		PathFormat:    audio.NormalizeEnginePathFormat(pathFormat),
	}
	if err := applyJobAudioPolicy(&jf, args); err != nil {
		return audio.JobFile{}, "", err
	}
	// The frozen selection owns the per-field policy: nil (no explicit
	// selection saved) derives the all-supported-available default. A
	// selection with nil Fields (a non-default chapter policy saved
	// alongside the default scalar selection) keeps the scalar default and
	// applies only its non-scalar policies below.
	jf.Policies = audio.AllSupportedWritePolicyFor(supplied)
	if normalizedFields != nil {
		jf.Policies = audio.WritePolicyFor(normalizedFields, supplied)
	}
	// Upstream-only (the frozen selection's UpstreamOnly, which the queue
	// freeze recorded from the global setting or the book's per-book
	// override): the matched AudiobookDB metadata is authoritative, so
	// EVERY scalar field is derived from the snapshot's presence of a
	// value — write when the effective metadata carries a non-blank value,
	// clear when it does not (never preserve, never a blank write). A book
	// whose record has no subtitle gets subtitle: clear, and the engine
	// removes the component. Upstream-only OVERRIDES the per-field
	// selection; the settings field grid is inactive while it is on.
	// Extra atoms: a frozen "clear" removes every unowned mp4ameta-named
	// atom; otherwise the key is omitted (the engine default is preserve).
	if sel != nil && sel.UpstreamOnly != nil && *sel.UpstreamOnly {
		jf.Policies = audio.UpstreamOnlyPolicies(supplied)
	}
	if sel != nil && sel.ExtraAtoms == "clear" {
		jf.ExtraAtoms = "clear"
	}
	// The per-book editor's EXPLICIT clears (B3) are authoritative on top
	// of the selection-derived baseline: a cleared field runs under the
	// engine's "clear" policy regardless of the selection (the operator
	// deliberately removed that tag; the selection checkbox never
	// re-enables it).
	if sel != nil {
		for f, p := range sel.ScalarPins {
			switch f {
			case "title":
				jf.Policies.Title = p
			case "subtitle":
				jf.Policies.Subtitle = p
			case "authors":
				jf.Policies.Authors = p
			case "narrators":
				jf.Policies.Narrators = p
			case "series":
				jf.Policies.Series = p
			case "description":
				jf.Policies.Description = p
			case "genres":
				jf.Policies.Genres = p
			case "year":
				jf.Policies.Year = p
			case "publisher":
				jf.Policies.Publisher = p
			case "language":
				jf.Policies.Language = p
			case "isbn":
				jf.Policies.ISBN = p
			}
		}
	}

	// Cover: the frozen selection's cover policy picks the engine policy.
	// write (the default behavior) stages the captured file when one exists
	// (for an operator cover edit, snap.CoverFile IS the override's asset —
	// applyMetadataOverride already layered it in), degrading to clear when
	// it does not; preserve skips all cover mutation and is honored only on
	// a single natively-copyable input, degrading to clear (with a log)
	// on any merge/transcode the engine would otherwise refuse; clear
	// removes the cover (the per-book editor's pin); write_url embeds the
	// operator's cover URL at run time (the per-book editor's pin — the
	// engine's own remote-embed path, the same surface catalog covers use).
	// The policy is honored whenever a selection is present, including a
	// pin-forced one with nil Fields.
	var stagedCover string
	coverPolicy := audio.WritePolicyValueWrite
	if sel != nil {
		coverPolicy = sel.Cover
	}
	// Upstream-only cover rule: the captured AudiobookDB cover is the
	// authoritative cover. When the snapshot carries one, the policy is
	// "write" so the existing write path embeds it (stageCoverUnderRoot)
	// — even when the saved field selection left cover unselected (the
	// freeze records "preserve", which would otherwise skip all cover
	// mutation); upstream-only means the upstream cover IS written. When
	// the snapshot carries no cover, the policy becomes "clear" (no cover
	// in the output) rather than relying on the missing-cover degrade
	// path. An operator pin's POLICY shape is untouched — a cleared cover
	// stays clear, a write_url pin stays write_url — but a present
	// captured cover is still staged and embedded by the engine's write
	// path: upstream-only makes the captured cover authoritative, and the
	// pin controls the policy, not the staging.
	if sel != nil && sel.UpstreamOnly != nil && *sel.UpstreamOnly {
		hasCover := snap.CoverFile != "" || (sel.CoverURL != "" && sel.Cover != audio.WritePolicyValueClear)
		switch {
		case hasCover && sel.Cover == audio.WritePolicyValuePreserve:
			coverPolicy = audio.WritePolicyValueWrite
		case !hasCover:
			coverPolicy = audio.WritePolicyValueClear
		}
	}
	switch coverPolicy {
	case audio.WritePolicyValuePreserve:
		// "preserve" promises the source's own embedded cover is carried
		// into the output unchanged, which the engine can only honor on a
		// single natively-copyable input: a merge (or a single transcode)
		// re-encodes the audio and carries no source cover, so the engine
		// rejects the job outright. A selection that leaves cover
		// unselected freezes "preserve", and so does a per-book pin, so
		// emitting it verbatim would fail every multi-file job under the
		// setting. Degrade to "clear" (no cover in the output) — the
		// honest form of "don't touch covers" when there is nothing to
		// carry — and say so in the log rather than hand the engine a
		// job it refuses.
		if args.sourceCopySingleInput() {
			jf.Cover = json.RawMessage(`"preserve"`)
		} else {
			log.Printf("book %d: cover policy \"preserve\" needs a single natively-copied input; this run has %d input(s) and merges/transcodes — sending \"clear\" (no cover in the output)", snap.BookID, len(args.SrcPaths))
			jf.Cover = json.RawMessage(`"clear"`)
		}
	case "write_url":
		// A URL the ENGINE fetches at run time is not a URL Bragi can
		// vouch for: long after the save-time guard, the engine re-resolves
		// the host over live DNS, and a name that passed then can rebind to
		// a private address by then. Bragi therefore never hands the engine
		// the URL: it fetches the cover through the pinned downloader
		// (public-HTTPS guard re-asserted on EVERY redirect hop, dialing
		// only the validated address) into a staged file under the output
		// root, and freezes the LOCAL file as a write cover — the same
		// surface snapshot covers use. A URL that no longer passes (or a
		// fetch that fails) degrades to "clear" with a log, the same way an
		// unreadable local cover degrades: the selection's naming and
		// chapters are the load-bearing parts. A missing URL (a pin with no
		// value, which save-time validation prevents) degrades to the bare
		// policy, which in supplied mode embeds nothing.
		if sel != nil && sel.CoverURL != "" {
			dest := filepath.Join(outputRoot, fmt.Sprintf(".bragi-cover-url-%d-%s.jpg", snap.BookID, jobID))
			dlCtx, dlCancel := context.WithTimeout(ctx, coverDownloadTimeout)
			// An explicit engine run-time cover fetch: the operator's
			// own cover URL, not an automatic Match-save fetch, so it
			// carries no catalog trust gate (public-HTTPS guard only).
			derr := downloadCoverFile(dlCtx, sel.CoverURL, dest, nil)
			dlCancel()
			if derr == nil {
				if raw, merr := json.Marshal(map[string]string{"write": dest}); merr == nil {
					jf.Cover = raw
					stagedCover = dest
				} else {
					log.Printf("encode cover policy for book %d: %v", snap.BookID, merr)
				}
			} else {
				log.Printf("book %d: run-time cover download failed for %s: %v (degrading to no cover)", snap.BookID, redactCoverURL(sel.CoverURL), derr)
				jf.Cover = json.RawMessage(`"clear"`)
			}
		} else {
			jf.Cover = json.RawMessage(`"write_url"`)
		}
	default:
		jf.Cover = json.RawMessage(`"clear"`)
		if snap.CoverFile != "" {
			if staged, cerr := stageCoverUnderRoot(snap.CoverFile, outputRoot, jobID, snap.BookID); cerr == nil && staged != "" {
				// The engine's object form for a local cover file.
				if raw, merr := json.Marshal(map[string]string{"write": staged}); merr == nil {
					jf.Cover = raw
				} else {
					log.Printf("encode cover policy for book %d: %v", snap.BookID, merr)
				}
				stagedCover = staged
			} else if cerr != nil {
				// No usable local cover: embed nothing rather than fetch at
				// run time (supplied mode is offline) or fail.
				log.Printf("stage cover %s for book %d: %v", snap.CoverFile, snap.BookID, cerr)
			}
		}
	}

	// Chapters: the frozen selection's chapter policy picks the engine
	// policy. write embeds the selected release's explicit chapter list when
	// the snapshot captured one (immutable chapter references — the selected
	// edition's chapters, not a re-derivation from input tracks); an empty
	// list is an explicit clear. preserve skips all chapter mutation — no
	// embedding, no sidecar — and is honored only on a single
	// natively-copyable input; any other run degrades it to clear (the
	// engine rejects preserve on a merge/transcode).
	// Chapters honor the frozen policy whenever a selection is present —
	// including the chapter-policy-only shape (nil Fields, non-default
	// chapters), which is exactly the independent-setting case.
	chapterPolicy := audio.ChaptersPolicyValueWrite
	if sel != nil {
		chapterPolicy = sel.Chapters
	}
	// Upstream-only chapters rule: the captured AudiobookDB chapter list
	// is authoritative. When the snapshot carries chapters, the policy is
	// "write" so the snapshot's chapter list is embedded — even when the
	// frozen selection left chapters unselected (the freeze records
	// "preserve", which would otherwise skip all chapter mutation and the
	// sidecar); upstream-only means the upstream chapters ARE written.
	// When the snapshot carries no chapter list, the policy becomes
	// "clear" (no chapters in the output, no sidecar) rather than relying
	// on the empty-list degrade path. An operator pin (write or clear)
	// still wins — a pin is never "preserve", so the condition below is
	// safe.
	if sel != nil && sel.UpstreamOnly != nil && *sel.UpstreamOnly && sel.Chapters != audio.WritePolicyValueClear {
		if len(snap.Chapters) > 0 {
			chapterPolicy = audio.ChaptersPolicyValueWrite
		} else {
			chapterPolicy = audio.WritePolicyValueClear
		}
	}
	switch {
	case chapterPolicy == audio.ChaptersPolicyValuePreserve:
		// "preserve" keeps the source's chapters untouched, which the
		// engine only honors on a single natively-copyable input: a merge
		// or transcode has no source chapters to carry and the engine
		// rejects the whole job. A none-selected selection freezes both
		// cover and chapters to preserve, so emitting it verbatim rejected
		// every multi-file job under that setting. Degrade to the explicit
		// clear (no chapters, no sidecar — never the snapshot's chapter
		// list), the same shape as the editor's chapter clear pin, and say
		// so in the log.
		if args.sourceCopySingleInput() {
			jf.Chapters = json.RawMessage(`"preserve"`)
		} else {
			log.Printf("book %d: chapter policy \"preserve\" needs a single natively-copied input; this run has %d input(s) and merges/transcodes — sending \"clear\" (no chapters, no sidecar)", snap.BookID, len(args.SrcPaths))
			jf.Chapters = json.RawMessage(`{"write":{"chapters":[]}}`)
		}
	case chapterPolicy == audio.WritePolicyValueClear:
		// The per-book editor's chapter clear pin: remove the chapters
		// (the engine's explicit-clear shape, same as an empty write list).
		jf.Chapters = json.RawMessage(`{"write":{"chapters":[]}}`)
	case len(snap.Chapters) > 0:
		list := make([]audio.JobChapter, 0, len(snap.Chapters))
		for _, c := range snap.Chapters {
			list = append(list, audio.JobChapter{
				Title: c.Title, StartMillis: c.StartMillis, DurationMillis: c.DurationMillis,
			})
		}
		enc, err := json.Marshal(list)
		if err != nil {
			return jf, stagedCover, fmt.Errorf("encode chapters: %w", err)
		}
		jf.Chapters = json.RawMessage(`{"write":{"chapters":` + string(enc) + `}}`)
	case snap.Chapters != nil:
		jf.Chapters = json.RawMessage(`{"write":{"chapters":[]}}`)
	default:
		jf.Chapters = nil
	}

	return jf, stagedCover, nil
}

// coversDirPath is the app's on-disk covers directory, set once at startup
// (it is derived from the database path and cannot change at runtime). The
// worker stages a book's captured cover from here into the engine's asset
// root at run time.
var coversDirPath string

// SetCoversDir records the covers directory for the worker's cover staging.
func SetCoversDir(dir string) { coversDirPath = dir }

// stageCoverUnderRoot copies the book's captured cover (by filename in the
// covers directory) into the output root under a job-owned hidden name and
// returns its absolute path. The name carries the job ID so two runs of the
// same book can never collide on the same staged file: the O_EXCL create is
// the race detector, and a collision means the file already belongs to
// another run's staging, not this one.
func stageCoverUnderRoot(coverFile, outputRoot, jobID string, bookID int64) (string, error) {
	if coversDirPath == "" {
		return "", errors.New("covers directory is not configured")
	}
	src := filepath.Join(coversDirPath, filepath.Base(coverFile))
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("cover file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("cover file is not a regular file")
	}
	dest := filepath.Join(outputRoot, fmt.Sprintf(".bragi-cover-%d-%s%s", bookID, jobID, filepath.Ext(coverFile)))
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dest)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(dest)
		return "", err
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		os.Remove(dest)
		return "", err
	}
	return abs, nil
}

// orderedNames returns the people's names in their stored (insert) order.
// The people table's rowid IS the operator's ordering because Match writes
// them in request order; preserving that order is what makes #479's
// singular/plural people deterministic.
func orderedNames(people []models.Person) []string {
	out := make([]string, 0, len(people))
	for _, p := range people {
		if strings.TrimSpace(p.Name) != "" {
			out = append(out, strings.TrimSpace(p.Name))
		}
	}
	return out
}

// seriesFromBook converts the selected AudiobookDB BOOK's series list (the
// authoritative series source; the release carries no series) into the
// stored snapshot form. The list order is the catalog order; each entry's
// name is trimmed and a blank name is dropped (a blank name is absent, so it
// is never canonical). An empty book-level series list stays empty: there is
// no backfill from the old scalar series columns (decision 10).
func seriesFromBook(book *audiobookdb.Book) []SnapshotSeriesEntry {
	if book == nil {
		return nil
	}
	out := make([]SnapshotSeriesEntry, 0, len(book.Series))
	for _, s := range book.Series {
		name := ""
		if s.Series != nil {
			name = strings.TrimSpace(s.Series.Title)
		}
		if name == "" {
			continue
		}
		out = append(out, SnapshotSeriesEntry{Name: name, Position: s.PositionString()})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseYear extracts a four-digit year from a date string (YYYY, YYYY-MM-DD,
// or a leading run of digits), or nil when none is present.
func parseYear(date string) *int {
	s := strings.TrimSpace(date)
	if len(s) < 4 {
		return nil
	}
	digits := s
	if i := strings.IndexAny(digits, "-/"); i > 0 {
		digits = digits[:i]
	}
	if len(digits) < 4 {
		return nil
	}
	n := 0
	for _, c := range digits[:4] {
		if c < '0' || c > '9' {
			return nil
		}
		n = n*10 + int(c-'0')
	}
	if n < 1000 || n > 9999 {
		return nil
	}
	return &n
}

// subtitleFromCatalog resolves the subtitle the snapshot captures, in the
// engine's documented precedence: the selected release's own subtitle when
// present, then the book's, then the book's disambiguation. A nil release
// (no release selected, or its detail fetch failed) applies the book-level
// fallbacks only.
func subtitleFromCatalog(book *audiobookdb.Book, rel *audiobookdb.Release) string {
	if rel != nil && strings.TrimSpace(rel.Subtitle) != "" {
		return strings.TrimSpace(rel.Subtitle)
	}
	if book != nil && book.Subtitle != nil && strings.TrimSpace(*book.Subtitle) != "" {
		return strings.TrimSpace(*book.Subtitle)
	}
	if book != nil && book.Disambiguation != nil && strings.TrimSpace(*book.Disambiguation) != "" {
		return strings.TrimSpace(*book.Disambiguation)
	}
	return ""
}

// genreTitles flattens ADB genre references to their display titles.
func genreTitles(genres []audiobookdb.IdTitle) []string {
	out := make([]string, 0, len(genres))
	for _, g := range genres {
		if t := strings.TrimSpace(g.Title); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// chaptersFromADB converts ADB chapter details to the stored
// integer-millisecond form the engine consumes. A NEGATIVE offset or
// duration (a catalog row with signed-int fields carrying a bad value) is
// discarded, not converted: a negative int cast to uint64 wraps to a huge
// value, which the engine would treat as a multi-year chapter. A chapter
// whose times are both non-negative is kept; one with a negative start or
// duration is dropped so a single bad row cannot poison the whole capture
// with a wrapped timestamp.
//
// The boolean distinguishes a real chapter list from UNAVAILABLE one: rows
// existed but every row was invalid means the catalog data is corrupt, not
// that the release has no chapters. An empty-but-valid detail (no rows) is
// a genuine empty list (ok=true, len 0); rows-existed-but-all-invalid
// reports ok=false so the caller keeps the previously captured chapters
// instead of freezing an explicit clear.
func chaptersFromADB(chs []audiobookdb.Chapter) ([]SnapshotChapter, bool) {
	out := make([]SnapshotChapter, 0, len(chs))
	for _, c := range chs {
		if c.StartOffsetMs < 0 || c.LengthMs < 0 {
			continue
		}
		out = append(out, SnapshotChapter{
			Title:          c.Title,
			StartMillis:    uint64(c.StartOffsetMs),
			DurationMillis: uint64(c.LengthMs),
		})
	}
	return out, len(out) > 0 || len(chs) == 0
}

// adbDerivativeSuffix matches an existing AudiobookDB derivative suffix on
// a cover URL (`/small.jpg`, `/medium.webp`, ...). It mirrors the frontend's
// ADB_COVER_RE, including its case-insensitive flag, so a stored derivative
// key can be reduced to its base key before a different derivative is
// appended.
var adbDerivativeSuffix = regexp.MustCompile(`(?i)/(small|medium|large|detail)\.(jpg|jpeg|png|webp)$`)

// adbBaseKeyMatches a content-addressed base key (a long hex run) so a bare
// key is recognized as derivative-ready before a suffix is appended. The
// match is case-insensitive like the frontend's helper, so a mixed-case key
// is recognized rather than treated as a foreign URL.
var adbBaseKey = regexp.MustCompile(`(?i)/[a-f0-9]{16,}$`)

// coverBaseKey reduces a cover URL to its content-addressed base key by
// stripping a trailing AudiobookDB derivative suffix (`/small.webp`,
// `/medium.jpg`, ...). A URL with no derivative suffix (a bare base key or a
// foreign URL) is returned unchanged. Normalizing BOTH sides of the
// selected-image lookup lets an already-sized catalog URL match the
// derivative Match persisted: Match rewrites the catalog URL to `/medium.jpg`
// before storing it, so a catalog image recorded as `/small.webp` would
// otherwise match neither the persisted Medium URL nor its stripped key.
func coverBaseKey(u string) string {
	return adbDerivativeSuffix.ReplaceAllString(u, "")
}

// coverTrustedOrigin reports whether a cover URL's origin is trusted for an
// automatic fetch: it must be absolute HTTPS, and its host must be one of the
// audiobookdb.org hosts the catalog base-URL validator accepts (the apex and
// its subdomains). A catalog base URL is the api.audiobookdb.org endpoint in
// production, and cover URLs on the apex origin are still catalog covers, so
// the gate accepts the host SET the base-URL validator accepts (finding: the
// apex cover URL failed under the api endpoint). A lookalike host such as
// audiobookdb.org.evil.example is NOT trusted (the suffix match is anchored
// at a dot boundary). An empty base URL (no catalog configured) trusts
// nothing.
func coverTrustedOrigin(raw, baseURL string) bool {
	if baseURL == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	return u.Scheme == "https" && catalogCoverHostAllowed(u.Hostname())
}

// catalogCoverHostAllowed reports whether a cover URL's hostname is one of the
// audiobookdb.org hosts the base-URL validator accepts: the apex domain and
// its subdomains. The suffix match is anchored at a dot boundary, so a
// lookalike host such as audiobookdb.org.evil.example stays refused.
func catalogCoverHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "audiobookdb.org" || strings.HasSuffix(host, ".audiobookdb.org")
}

// coverDerivativeURL returns the AudiobookDB derivative URL for the requested
// size. An empty size (or "original") returns the base key unchanged. A
// derivative-ready catalog key (a bare content-addressed key, an
// already-sized derivative, or an absolute URL whose host is one of the
// audiobookdb.org hosts the base-URL validator accepts AND whose path is a
// catalog key) gets the suffix swapped in; a foreign absolute URL passes
// through untouched (it is not an AudiobookDB key, so appending a suffix
// would produce a dead path or fetch a different image).
func coverDerivativeURL(baseKey, size, baseURL string) string {
	if baseKey == "" || size == "" || size == audio.CoverResolutionOriginal {
		return baseKey
	}
	// A relative path is a catalog key when its path is a bare base key or
	// already a derivative; anything else (a local asset, a non-key path)
	// passes through as-is.
	if u, err := url.Parse(baseKey); err == nil && u.Scheme != "" && u.Host != "" {
		// An absolute URL: swap only when the host is one of the catalog's
		// audiobookdb.org hosts AND the path carries a catalog key shape.
		// A trusted host alone is not enough: a direct image such as
		// https://audiobookdb.org/art/cover.png is not a key, and rewriting
		// it to .../cover.png/detail.jpg would lose usable artwork.
		if !coverTrustedOrigin(baseKey, baseURL) || !isCatalogCoverPath(u.Path) {
			return baseKey
		}
		// The eligibility check reads u.Path, so the rewrite must touch ONLY
		// the path and keep the query string: applying the suffix regex to
		// the raw URL would leave a query-terminated derivative like
		// .../medium.jpg?rev=2 unmatched (the $ anchors at the query), and
		// appending would corrupt the URL into .../medium.jpg?rev=2/detail.jpg
		// — the server then serves the Medium path with a changed query value.
		u.Path = adbDerivativeSuffix.ReplaceAllString(u.Path, "") + "/" + size + ".jpg"
		return u.String()
	} else {
		// A relative path: classify by its PATH, not the whole string. The
		// suffix and base-key regexes are end-anchored, so a query-terminated
		// relative key like /KEY/medium.jpg?rev=2 would fail a whole-string
		// match and pass through unchanged (the configured size never applied).
		u, err := url.Parse(baseKey)
		if err == nil && u.Path != "" && (adbBaseKey.MatchString(u.Path) || adbDerivativeSuffix.MatchString(u.Path)) {
			// A relative catalog key: the suffix is stripped from the path
			// portion only (the query string is kept), then the requested size
			// is appended.
			u.Path = adbDerivativeSuffix.ReplaceAllString(u.Path, "") + "/" + size + ".jpg"
			return u.String()
		}
		// A local asset or relative path that is not a catalog key: as-is.
		return baseKey
	}
}

// isCatalogCoverPath reports whether a URL path carries a catalog key shape:
// a trailing derivative suffix (`/small.webp`, `/medium.jpg`, ...) or a bare
// content-addressed base key (a long hex run). A direct image path (any other
// shape) is not an AudiobookDB key, so its derivative suffix is never swapped.
func isCatalogCoverPath(path string) bool {
	if path == "" {
		return false
	}
	if adbDerivativeSuffix.MatchString(path) {
		return true
	}
	// A bare key: the path itself is a long hex run (adbBaseKey anchors the
	// run at a "/" and the path end, so the full path is matched directly).
	return adbBaseKey.MatchString(path)
}

// coverImageMatchesPersisted reports whether a catalog image URL corresponds
// to the persisted selection. A persisted CATALOG KEY (a relative path or an
// absolute URL on one of the catalog's trusted hosts) may match the image's
// key under a DIFFERENT derivative suffix — the catalog record can carry the
// same image as /small.webp while Match persisted /medium.jpg. A persisted
// FOREIGN absolute URL is a direct URL: the comparison must not reduce it to
// a base key, or distinct direct URLs would conflate (finding: a foreign host
// serving /art/small.webp and /art/medium.jpg reduced both to /art, and the
// first image in the list won over the exact persisted selection).
func coverImageMatchesPersisted(imgURL, persistedURL string) bool {
	if imgURL == persistedURL {
		return true
	}
	if !coverIsCatalogKey(persistedURL) {
		// A foreign URL: exact comparison only.
		return false
	}
	return coverBaseKey(imgURL) == coverBaseKey(persistedURL)
}

// coverIsCatalogKey reports whether a cover URL is a catalog key rather than
// a direct URL: a relative path, or an absolute URL on one of the catalog's
// trusted hosts (audiobookdb.org and its subdomains). A foreign absolute URL
// is a direct URL and is never suffix-normalized.
func coverIsCatalogKey(u string) bool {
	if u == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		// A relative path is a catalog key (the derivative Match persisted
		// for a catalog image is stored as a bare key or relative path).
		return true
	}
	return coverTrustedOrigin(u, "https://audiobookdb.org")
}

// resolveSelectedImage resolves the image Match selected. The persisted
// derivative URL (what Match stored) is PRIMARY: when it can be reduced to
// a base key, the exact catalog image it names is used, so the displayed
// selection and the fetch source are the same image. Only when the persisted
// URL is empty or matches no catalog image do the release's and the book's
// images fall in (release artwork winning over book artwork). When no
// catalog image matches at all, the persisted URL is returned as-is (a
// direct or foreign URL passes through).
func resolveSelectedImage(book *audiobookdb.Book, release *audiobookdb.Release, persistedURL string) *audiobookdb.Image {
	pick := func(images []audiobookdb.Image) *audiobookdb.Image {
		if len(images) == 0 {
			return nil
		}
		// Largest image that isn't absurdly huge (<=1200px), else the first.
		sorted := make([]audiobookdb.Image, len(images))
		copy(sorted, images)
		slices.SortStableFunc(sorted, func(a, b audiobookdb.Image) int { return b.Width - a.Width })
		for _, img := range sorted {
			if img.Width <= 1200 {
				return &img
			}
		}
		return &sorted[0]
	}
	// The persisted URL is the operator's selection: match it back to a
	// catalog image first (release artwork, then book artwork), so the exact
	// image Match stored is used. When it matches NOTHING, the persisted URL
	// itself is the fetch source (a direct or foreign URL passes through) —
	// falling back to book-level images here would capture a different cover
	// than the operator saw at Match.
	//
	// The suffix normalization (coverBaseKey) applies to CATALOG keys only:
	// it groups an already-sized derivative with its bare base key, which is
	// correct for a content-addressed key, but a direct URL is its own key —
	// /art/small.webp and /art/medium.jpg are distinct images on a foreign
	// host, and reducing both to /art would conflate them (finding: the first
	// image in the list won even when the other URL was the exact persisted
	// selection). A direct URL is compared exactly.
	if persistedURL != "" {
		if release != nil {
			for _, img := range release.Images {
				if coverImageMatchesPersisted(img.URL, persistedURL) {
					return &img
				}
			}
		}
		if book != nil {
			for _, img := range book.Images {
				if coverImageMatchesPersisted(img.URL, persistedURL) {
					return &img
				}
			}
		}
		return nil
	}
	// No persisted URL: the selection falls back to the release's images,
	// then the book's.
	if release != nil {
		if img := pick(release.Images); img != nil {
			return img
		}
	}
	if book != nil {
		if img := pick(book.Images); img != nil {
			return img
		}
	}
	return nil
}

// catalogCoverTrustGate returns the automatic-fetch trust policy for one
// cover URL. The gate is catalog-origin-only: it refuses every hop whose host
// is not the catalog's own trusted origin (audiobookdb.org and its
// subdomains), regardless of the URL's initial host. The initial host does
// NOT decide whether the gate applies: a foreign catalog-derived URL (an
// operator-selected foreign cover, a catalog image whose img.URL is foreign)
// is still gated, so the automatic path never fetches a foreign host — only
// the catalog's own origin is trusted (finding: a foreign catalog image was
// fetched automatically under only the public-HTTPS policy). Every hop —
// including a redirect destination — must stay on the catalog's own trusted
// origin (finding: a trusted original cover could redirect to an unrelated
// public host).
//
// An EXPLICIT fetch — the cover preview, the engine run-time write cover, an
// operator's uploaded cover (covers.go) — passes nil and stays ungated: the
// operator's own selection is the operator's own risk. An empty URL carries
// no gate (there is nothing to fetch).
func (h *Handler) catalogCoverTrustGate(coverURL string) func(*url.URL) error {
	if coverURL == "" {
		return nil
	}
	return func(u *url.URL) error {
		if !catalogCoverHostAllowed(u.Hostname()) {
			return fmt.Errorf("automatic cover fetch refused: host %q is not a catalog origin", redactCoverHost(u))
		}
		return nil
	}
}

// redactCoverHost keeps only the host of a URL for a trust refusal: the
// path/query can carry credentials, and the host is what an operator needs.
func redactCoverHost(u *url.URL) string {
	return u.Hostname()
}

// storeCoverForBook downloads the selected book's cover at the configured
// resolution into the covers directory under a CAPTURE-SPECIFIC immutable
// filename and returns it. It returns false (and logs) when there is no
// cover or the download fails; a capture must never hard-fail on artwork.
//
// The name is unique per capture (<bookID>-<unixnano>.jpg): a later capture
// — success or failure — can never overwrite or delete the file the book's
// active (queued/running) job's snapshot references, which a shared
// "<bookID>-snapshot.jpg" name did (finding: a failed later download
// removed the file an earlier queued job's snapshot named). Failed
// captures only ever remove their own new, not-yet-referenced file.
// Covers superseded by a new capture are pruned opportunistively in
// upsertSnapshot (only files no queued/running job references).
//
// Every fetch on this path is an AUTOMATIC one (a Match save or a
// metadata re-save triggers it without an operator watching the result), so
// each download carries the catalog trust gate for its URL: every hop,
// including a redirect destination, must stay on the catalog's own trusted
// origin — a foreign catalog-derived URL is refused, not fetched as-is (the
// automatic path never contacts a foreign host; only an explicit operator
// fetch passes nil).
func (h *Handler) storeCoverForBook(ctx context.Context, bookID int64, s *BookSnapshot, coverURL string) (string, bool) {
	if coverURL == "" {
		return "", false
	}
	name := fmt.Sprintf("%d-%d.jpg", bookID, time.Now().UnixNano())
	dest := filepath.Join(h.svc.CoversDir, name)
	dlCtx, cancel := context.WithTimeout(ctx, coverDownloadTimeout)
	defer cancel()
	if err := downloadCoverFile(dlCtx, coverURL, dest, h.catalogCoverTrustGate(coverURL)); err != nil {
		log.Printf("snapshot %d: cover download: %v", bookID, err)
		os.Remove(dest) // only our own new file, never one a snapshot references
		return "", false
	}
	return name, true
}

// storeCoverForBookResolved resolves the SAME image Match selected (the
// persisted derivative key matched back to a catalog image, release artwork
// winning over book artwork) and downloads it at the configured cover
// resolution. It is the capture path's cover producer: the resolution comes
// from the live setting, so a re-Match or a metadata re-save re-produces the
// cover at the current resolution.
//
// Every automatic fetch on this path carries the catalog trust gate
// (catalogCoverTrustGate): every hop, including each redirect destination
// and a catalog-derived foreign URL, must stay on the catalog's own trusted
// origin, so a normal Match save cannot make the server contact an unrelated
// public service (finding: egress-identity disclosure; finding: a foreign
// catalog image was fetched automatically under only the public-HTTPS policy).
// The gate travels with the URL actually handed to the downloader, so the
// detail fallback, the no-image backfill branch, and the original fetch are
// all covered regardless of which branch produced the URL. An explicit
// operator fetch (the cover preview, the engine run-time write cover, an
// uploaded cover) never reaches this path; it passes nil and stays ungated.
func (h *Handler) storeCoverForBookResolved(ctx context.Context, bookID int64, s *BookSnapshot, book *audiobookdb.Book, release *audiobookdb.Release, persistedURL string) (string, bool) {
	resolution := audio.CoverResolutionOriginal
	if h.svc.Processor != nil {
		if r, rerr := audio.NormalizeCoverResolution(h.svc.Processor.CoverResolutionSetting()); rerr == nil {
			resolution = r
		}
	}
	baseURL := h.getAudiobookDBNilSafe().BaseURL()
	img := resolveSelectedImage(book, release, persistedURL)
	if img == nil {
		// No catalog image to resolve. The persisted URL is still the
		// operator's selection: when it is a derivative-ready catalog key
		// (a bare base key or an already-sized derivative), the requested
		// resolution is honored by swapping the derivative suffix, so a
		// cover-only backfill (no release images) still produces the chosen
		// size instead of fetching the persisted Medium derivative
		// unchanged (finding: a selected release cover absent from the
		// book's images always missed). At the "original" setting a
		// recognized catalog selection resolves its Detail derivative, so
		// the original setting does not store the persisted Medium
		// derivative unchanged either (finding: the cover-only backfill
		// skipped conversion at "original"); a foreign or local URL is not
		// a catalog key, so it keeps its passthrough behavior.
		if resolution != audio.CoverResolutionOriginal {
			if swapped := coverDerivativeURL(persistedURL, resolution, baseURL); swapped != persistedURL {
				if file, ok := h.storeCoverForBook(ctx, bookID, s, swapped); ok {
					return file, true
				}
			} else {
				log.Printf("snapshot %d: cover resolution %q applies to catalog keys only; fetching the persisted URL as-is", bookID, resolution)
			}
		} else if detail := coverOriginalFallbackURL(persistedURL, baseURL); detail != "" {
			if file, ok := h.storeCoverForBook(ctx, bookID, s, detail); ok {
				return file, true
			}
			// The Detail derivative failed too: the persisted selection
			// itself is the fallback of last resort.
		}
		return h.storeCoverForBook(ctx, bookID, s, persistedURL)
	}
	// The non-original sizes fetch a catalog derivative, which is always a
	// catalog key; the original prefers the image's sourceUrl.
	var sourceURL string
	if resolution == audio.CoverResolutionOriginal {
		// The full-resolution original: prefer the image's sourceUrl, but
		// only when it is on the catalog's own trusted origin. A sourceUrl
		// on an arbitrary host is skipped so the server never contacts it.
		if img.SourceURL != "" && coverTrustedOrigin(img.SourceURL, baseURL) {
			sourceURL = img.SourceURL
		}
	} else {
		sourceURL = coverDerivativeURL(img.URL, resolution, baseURL)
	}
	if sourceURL != "" {
		if file, ok := h.storeCoverForBook(ctx, bookID, s, sourceURL); ok {
			return file, true
		}
	}
	// The original is unavailable (no sourceUrl, or an untrusted one) or its
	// fetch failed (an oversized original, an unavailable source). The bare
	// base key returns 404 (the Image contract), so degrade directly to the
	// detail derivative (the largest) rather than fetching the base key and
	// embedding a 404; log the fallback.
	if resolution == audio.CoverResolutionOriginal {
		if detail := coverDerivativeURL(img.URL, audio.CoverResolutionDetail, baseURL); detail != "" {
			log.Printf("snapshot %d: original cover unavailable, degrading to the detail derivative", bookID)
			if file, ok := h.storeCoverForBook(ctx, bookID, s, detail); ok {
				return file, true
			}
		}
	}
	return "", false
}

// coverOriginalFallbackURL returns the URL to attempt when the cover
// resolution is "original" but no trusted original source is resolvable: the
// catalog's detail derivative of the given key, or "" when the key is not a
// recognized catalog selection (a foreign or local URL has no detail
// derivative). A cover-only backfill with a persisted derivative key must
// not store the Medium derivative unchanged at the "original" setting
// (finding: img nil + persisted /medium.jpg + original skipped the
// conversion); it resolves the key's Detail derivative instead.
func coverOriginalFallbackURL(baseKey, baseURL string) string {
	if baseKey == "" {
		return ""
	}
	detail := coverDerivativeURL(baseKey, audio.CoverResolutionDetail, baseURL)
	if detail == baseKey {
		// No swap: the key is not a recognized catalog selection (foreign,
		// local, or already a derivative of an untrusted host), so the
		// original fetch has no detail fallback.
		return ""
	}
	return detail
}

// coverDownloadTimeout bounds a snapshot cover fetch so a slow catalog does
// not stall a save.
const coverDownloadTimeout = 15 * time.Second

// coverMaxBytes caps a snapshot cover fetch at the PINNED engine's
// contract (m4b-merge v2.2.0 rejects local cover art over 5 MiB), so a
// fetched catalog cover that the engine would refuse is never staged. The
// upload path shares the same limit (maxOverrideCoverUploadBytes); a cover
// is a thumbnail, not a book, on both.
const coverMaxBytes = 5 << 20

// coverHop is one public, IP-pinned step of a cover fetch: the host was
// resolved, every address was checked as public, and the connection goes
// only to those addresses. Pinning the dial to the validated answers closes
// DNS-rebinding between the check and the connect: a name whose record
// flips to a private address after validation cannot reach it, and the
// original hostname is kept for Host/Authority and TLS (SNI, cert check).
type coverHop struct {
	url  *url.URL
	ip   string
	port string
}

// lookupCoverHost resolves host under the capture's context deadline, so a
// stuck DNS resolution dies on the same clock as the HTTP fetch instead of
// holding the metadata-save request past the intended cover timeout.
// Var-bound so tests may substitute a deterministic resolver (the override
// save-time URL guard resolves the host too, and a test must not depend on
// a live resolver answering for its fixture domain).
var lookupCoverHost = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

// recordCoverHopForTest observes every cover destination the fetch loop
// validates, with its full URL, in request order. It is nil in production;
// a test installs it to pin WHICH URL each cover fetch attempted (the
// production log redacts the path by design, so the requested path is only
// observable through this seam).
var recordCoverHopForTest func(u *url.URL)

// assertPublicCoverURL refuses a cover destination that is not a public
// HTTPS URL: private, loopback, link-local, multicast, unspecified, and
// carrier-grade NAT ranges are not public destinations, and a
// catalog-provided (or redirect-hopped) cover URL must never fetch from
// one. The scheme must be HTTPS, not merely http(s): the pinned engine
// (m4b-merge v2.2.0) fetches write_url covers itself and its contract is
// HTTPS-only, so an http:// URL that passes save-time validation would be
// frozen into a job and only fail at run time. The host is resolved and
// EVERY address checked, because a name resolving to mixed records must not
// pass on the public one. Returns the pinned hop (first validated address)
// the fetch must connect to.
func assertPublicCoverURL(ctx context.Context, u *url.URL) (coverHop, error) {
	if u == nil {
		return coverHop{}, errors.New("empty cover URL")
	}
	if recordCoverHopForTest != nil {
		recordCoverHopForTest(u)
	}
	if u.Scheme != "https" {
		return coverHop{}, fmt.Errorf("cover URL scheme %q is not https (the engine fetches covers over HTTPS only)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return coverHop{}, errors.New("cover URL has no host")
	}
	// Bound the lookup to the capture deadline: a stuck DNS resolution must
	// die on the same clock as the HTTP fetch, not hold the metadata-save
	// request past the intended cover timeout (finding: DNS not on deadline).
	addrs, err := lookupCoverHost(ctx, host)
	if err != nil {
		return coverHop{}, fmt.Errorf("resolve cover host: %w", err)
	}
	if len(addrs) == 0 {
		return coverHop{}, fmt.Errorf("cover host %s has no addresses", host)
	}
	pinned := ""
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil {
			return coverHop{}, fmt.Errorf("cover host %s resolves to an unparsable address %s", host, a)
		}
		if isNonPublicCoverAddress(ip) {
			return coverHop{}, fmt.Errorf("cover host %s resolves to a non-public address", host)
		}
		if pinned == "" {
			pinned = ip.String()
		}
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return coverHop{url: u, ip: pinned, port: port}, nil
}

// isNonPublicCoverAddress classifies an address as a non-public fetch
// destination: the standard private/loopback/link-local/multicast sets,
// unspecified (0.0.0.0, :: — locally routable on applicable systems), the
// 100.64.0.0/10 shared address space, and the remaining IANA
// special-purpose ranges (RFC 6890/1122/4291/8215: documentation,
// benchmarking, Teredo, NAT64/DNS64 well-known, local-use NAT64 — both the
// 100::/64 and the 64:ff9b:1::/48 prefix — IPv4-mapped, 6to4), none of
// which a cover fetch may reach. The 6to4 and NAT64/DNS64 well-known
// ranges carry an embedded IPv4, so the verdict runs on that 32-bit
// address: on an IPv6-only host, DNS64 synthesizes exactly those prefixes
// for public names, and a fetch that is public at the IPv4 level must
// stay fetchable. The local-use NAT64 prefixes are local translation
// prefixes, not assigned destinations, so they are rejected outright
// regardless of any embedded bytes.
func isNonPublicCoverAddress(ip net.IP) bool {
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4InCGNAT(ip) {
		return true
	}
	v4 := ip.To4()
	if v4 != nil {
		switch {
		// 192.0.0.0/24 IETF protocol assignments; 198.18.0.0/15 benchmarking;
		// 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24 documentation (RFC 5737).
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0,
			v4[0] == 198 && (v4[1] == 18 || v4[1] == 19),
			v4[0] == 192 && v4[1] == 0 && v4[2] == 2,
			v4[0] == 198 && v4[1] == 51 && v4[2] == 100,
			v4[0] == 203 && v4[1] == 0 && v4[2] == 113:
			return true
		// 255.255.255.255/32 limited broadcast.
		case v4[0] == 255 && v4[1] == 255 && v4[2] == 255 && v4[3] == 255:
			return true
		// 0.0.0.0/8 "this network" (RFC 1122): beyond the unspecified
		// address (IsUnspecified) these are locally routed, not a public
		// destination.
		case v4[0] == 0:
			return true
		// 240.0.0.0/4 reserved (RFC 9196) and beyond, 241.0.0.0/8: not
		// assigned to any public destination; 255.255.255.255/32 already
		// returned above, so the whole remaining 240/4 is local.
		case v4[0] >= 240:
			return true
		}
		return false
	}
	// IPv6 special-purpose: 2001:db8::/32 documentation, fc00::/7 unique-local
	// (IsPrivate covers fc00::/7 already, kept explicit for parity with the
	// IANA list), fe80::/10 link-local (IsLinkLocalUnicast), 64:ff9b::/96
	// NAT64/DNS64 well-known, ::ffff:0:0/96 IPv4-mapped (the mapped IPv4 is
	// re-checked through the v4 table above).
	if ip6 := ip.To16(); ip6 != nil {
		if ip6[0] == 0x20 && ip6[1] == 0x01 && ip6[2] == 0x0d && ip6[3] == 0xb8 {
			return true
		}
		// 2001::/32 Teredo (RFC 4380): tunnel traffic to an arbitrary
		// endpoint, never a plain public destination.
		if ip6[0] == 0x20 && ip6[1] == 0x01 && ip6[2] == 0x00 {
			return true
		}
		// 100::/64 local-use NAT64 (RFC 8215): a local translation prefix,
		// not an assigned destination. (First hextet 0x0100 → bytes 01 00.)
		if ip6[0] == 0x01 && ip6[1] == 0x00 && ip6[2] == 0x00 && ip6[3] == 0x00 &&
			ip6[4] == 0x00 && ip6[5] == 0x00 && ip6[6] == 0x00 && ip6[7] == 0x00 {
			return true
		}
		// 2002::/16 6to4 (RFC 3056): the embedded IPv4 (bytes 2-5) is the
		// destination the request really targets, so the verdict runs on
		// it — a 6to4 mapping of a private IPv4 is refused like any other
		// private address, a public one stays fetchable.
		if ip6[0] == 0x20 && ip6[1] == 0x02 {
			return isNonPublicCoverAddress(net.IP{ip6[2], ip6[3], ip6[4], ip6[5]})
		}
		// 64:ff9b::/96 NAT64/DNS64 well-known (RFC 6052): same unwrap —
		// DNS64 on an IPv6-only host synthesizes exactly this prefix for
		// public names, so the verdict belongs to the embedded IPv4
		// (bytes 12-15).
		if ip6[0] == 0x64 && ip6[1] == 0xff && ip6[2] == 0x9b {
			// 64:ff9b:1::/48 local-use NAT64 (RFC 8215) is a LOCAL
			// translation prefix, not an assigned destination: reject it
			// outright, before the well-known /96 unwrap would classify
			// it by its bytes 12-15 (e.g. 64:ff9b:1::808:808 → 8.8.8.8).
			if ip6[3] == 0x00 && ip6[4] == 0x00 && ip6[5] == 0x01 {
				return true
			}
			return isNonPublicCoverAddress(net.IP{ip6[12], ip6[13], ip6[14], ip6[15]})
		}
		// fec0::/10 site-local (RFC 3879): a local prefix, not an
		// assigned public destination. The first hextet is 0xfec0, so
		// byte 0 is 0xfe and byte 1's top two bits are 11 (the /10).
		// fc00::/7 unique-local is already rejected by IsPrivate above.
		if ip6[0] == 0xfe && ip6[1]&0xc0 == 0xc0 {
			return true
		}
		if ip6[0] == 0 && ip6[1] == 0 && ip6[2] == 0 && ip6[3] == 0 &&
			ip6[4] == 0 && ip6[5] == 0 && ip6[6] == 0 && ip6[7] == 0 &&
			ip6[8] == 0 && ip6[9] == 0 && ip6[10] == 0xff {
			return isNonPublicCoverAddress(net.IP(ip6[12:16]))
		}
	}
	return false
}

func ip4InCGNAT(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

// redactCoverURL keeps only the host of a cover URL for logs and wrapped
// errors: the operator-supplied path and query can carry credentials, and
// the host is what an operator needs to identify the failing destination.
func redactCoverURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<unparseable cover URL>"
	}
	return u.Scheme + "://" + u.Host
}

// downloadCoverFile fetches url into dest with the bounded client, writing
// to a temp file in the same directory and renaming into place so a partial
// download never leaves a truncated cover served.
//
// trustGate is the automatic-fetch trust policy: nil permits any public
// HTTPS URL (an explicit fetch — the cover preview, the engine run-time
// write cover, an operator's uploaded cover), while a non-nil gate refuses a
// destination whose host is not the catalog's own trusted origin. The gate
// is re-checked on EVERY hop, including each redirect destination, so an
// automatic fetch that starts on a trusted catalog host cannot be redirected
// into contacting an unrelated public service (finding: the redirect loop
// checked only the initial URL). The caller degrades when a gate refuses.
func downloadCoverFile(ctx context.Context, coverURL string, dest string, trustGate func(*url.URL) error) error {
	parsed, err := url.Parse(coverURL)
	if err != nil {
		// The parse error quotes the input URL; a fixed message keeps
		// the path/query (credentials live there) out of the log.
		return errors.New("parse cover URL: invalid URL")
	}
	// The loop below validates the initial URL itself (public + trust gate)
	// before dialing it; no separate pre-check runs, so every destination
	// is validated exactly once.
	current := parsed
	for hop := 0; hop < 4; hop++ {
		hp, err := assertCoverDestination(ctx, current, trustGate)
		if err != nil {
			return fmt.Errorf("fetch cover %s: %w", redactCoverURL(coverURL), err)
		}
		resp, err := doPinnedCoverGet(ctx, hp)
		if err != nil {
			return fmt.Errorf("fetch cover %s: %w", redactCoverURL(coverURL), err)
		}
		switch {
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			resp.Body.Close()
			loc, lerr := resp.Location()
			if lerr != nil || loc == nil {
				return fmt.Errorf("cover redirect %d has no location", resp.StatusCode)
			}
			current = current.ResolveReference(loc)
			continue
		case resp.StatusCode != http.StatusOK:
			resp.Body.Close()
			return fmt.Errorf("cover status %d", resp.StatusCode)
		}
		return writeCoverBody(ctx, resp, dest)
	}
	return errors.New("cover: too many redirects")
}

// assertCoverDestination validates one cover destination against the
// automatic-fetch trust policy. The trust gate runs FIRST: it only needs the
// hostname (u.Hostname()), not a resolved address, so an out-of-policy
// destination is refused before any network activity (finding: a redirect
// destination that the policy already rejects still got a DNS lookup before
// the gate refused it). The public-address guard then runs for destinations
// the gate allows: a destination must be public HTTPS before it is dialed.
func assertCoverDestination(ctx context.Context, u *url.URL, trustGate func(*url.URL) error) (coverHop, error) {
	if trustGate != nil {
		if err := trustGate(u); err != nil {
			return coverHop{}, err
		}
	}
	hop, err := assertPublicCoverURL(ctx, u)
	if err != nil {
		return coverHop{}, err
	}
	return hop, nil
}

// coverDialContext opens the pinned connection for one hop. Var-bound so a
// test can substitute a deterministic dial (the redaction regression test
// must not depend on a live address answering, or failing to).
var coverDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	d.Timeout = 5 * time.Second
	return d.DialContext(ctx, network, addr)
}

// doPinnedCoverGet fetches one hop, connecting only to the validated IP
// while keeping the hostname for routing, Host, and TLS.
func doPinnedCoverGet(ctx context.Context, hop coverHop) (*http.Response, error) {
	scheme := hop.url.Scheme
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return coverDialContext(ctx, network, net.JoinHostPort(hop.ip, hop.port))
		},
		TLSClientConfig:       &tls.Config{ServerName: hop.url.Hostname()},
		ForceAttemptHTTP2:     scheme == "https",
		IdleConnTimeout:       5 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	// Redirects are NOT followed by the client: the manual hop loop in
	// downloadCoverFile must see every 3xx so each destination is resolved,
	// validated as public, and pinned to its own addresses. A client-side
	// follow would dial the redirect target over this hop's pinned IP and
	// skip that destination's validation entirely.
	client := &http.Client{
		Timeout:       coverDownloadTimeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer transport.CloseIdleConnections()
	target := scheme + "://" + net.JoinHostPort(hop.url.Hostname(), hop.port)
	if p := hop.url.RequestURI(); p != "" {
		target += p
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		// The build error embeds the full target URL; a fixed message
		// keeps the path/query out of the log (the caller re-wraps with
		// the redacted form).
		return nil, errors.New("build cover request: unexpected URL error")
	}
	req.Host = hop.url.Host
	resp, err := client.Do(req)
	if err != nil {
		// The transport error embeds the full request URL (path + query)
		// in its message (a redirect-hop failure names the NEXT hop, not
		// this hop's target), so the raw string must not survive to the log
		// line: sanitizeTransportError drops a *url.Error's message whole
		// and returns a fixed diagnostic. The redacted host of this hop's
		// target is reported separately, which is what an operator needs to
		// identify the destination.
		return nil, fmt.Errorf("%s: %s", redactCoverURL(target), sanitizeTransportError(err))
	}
	return resp, nil
}

// sanitizeTransportError renders a transport error for a log line with a
// FIXED diagnostic: a *url.Error embeds the full request URL (path +
// query) in its message, and its nested message can name any hop's URL
// (a redirect failure names the DESTINATION, not the pinned target) —
// including a malformed/relative Location whose signed query is not an
// http(s) URL and survives any substring-scanning redaction. Recovering
// a safe substring from that raw string is unreliable (a ':' is legal
// inside a URI, and an escaped-quote scan misreads backslash parity), so
// the raw string is dropped whole: the caller already reports the
// redacted host of the failing request, which is what an operator needs
// to identify the destination. A non-URL error carries no request URL and
// passes through.
func sanitizeTransportError(err error) string {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err.Error()
	}
	return "cover request failed (URL details redacted)"
}

// writeCoverBody streams the response into dest atomically, capped. The
// body is staged in an exclusively created, unpredictable temp file in
// dest's directory (os.CreateTemp is O_EXCL, 0o600) and renamed into
// place: a predictably named dest+".tmp" with O_TRUNC would let an
// output-dir writer plant the name as a symlink before the write and
// redirect it to an arbitrary path.
func writeCoverBody(ctx context.Context, resp *http.Response, dest string) error {
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".bragi-cover-url-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, coverMaxBytes+1))
	if cl := tmp.Close(); err == nil {
		err = cl
	}
	if err != nil {
		os.Remove(tmpPath)
		return err
	}
	if n > coverMaxBytes {
		os.Remove(tmpPath)
		return fmt.Errorf("cover exceeds %d bytes", coverMaxBytes)
	}
	// A failed final rename must not leave the fully written temp file
	// behind: the caller knows only the destination name, so without this
	// the random temp path is unreachable. After a successful rename the
	// path no longer exists and the remove is a no-op.
	defer os.Remove(tmpPath)
	return os.Rename(tmpPath, dest)
}

// getOrderedPeopleByBookID is the snapshot's people read: id-ordered so the
// result is the operator's requested order, deterministically.
func (h *Handler) getOrderedPeopleByBookID(bookID int64) ([]models.Person, error) {
	rows, err := h.svc.DB.Query(
		"SELECT id, book_id, name, role, audiobookdb_person_id, created_at FROM people WHERE book_id = ? ORDER BY id",
		bookID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var people []models.Person
	for rows.Next() {
		var p models.Person
		var personID sql.NullString
		if err := rows.Scan(&p.ID, &p.BookID, &p.Name, &p.Role, &personID, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.AudiobookdbPersonID = personID
		people = append(people, p)
	}
	return people, rows.Err()
}
