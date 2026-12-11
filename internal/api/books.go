package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/models"
)

// ListBooksResponse is the JSON shape returned by GET /api/books.
type ListBooksResponse struct {
	Books []models.BookWithPeople `json:"books"`
	Total int                     `json:"total"`
	Page  int                     `json:"page"`
	Limit int                     `json:"limit"`
}

// PersonUpdate is a single author or narrator supplied by the client.
type PersonUpdate struct {
	Name                string  `json:"name"`
	AudiobookdbPersonID *string `json:"audiobookdb_person_id,omitempty"`
}

// CreateBookEntry is a single source path to turn into a pending book.
// Output destinations are NOT per-book: saved output profiles (Settings)
// are selected once per queue request and snapshotted into the jobs.
type CreateBookEntry struct {
	SrcPath string `json:"src_path"`
	Title   string `json:"title,omitempty"`
}

// CreateBooksRequest is the JSON body accepted by POST /api/books.
type CreateBooksRequest struct {
	Books []CreateBookEntry `json:"books"`
}

// CreateBooksResponse is returned by POST /api/books.
type CreateBooksResponse struct {
	Books []models.BookWithPeople `json:"books"`
}

// UpdateBookRequest is the JSON body accepted by PUT /api/books/:id.
type UpdateBookRequest struct {
	Title                *string         `json:"title"`
	ASIN                 *string         `json:"asin"`
	AudiobookdbBookID    *string         `json:"audiobookdb_book_id"`
	AudiobookdbReleaseID *string         `json:"audiobookdb_release_id"`
	Description          *string         `json:"description"`
	ReleaseDate          *string         `json:"release_date"`
	Series               *string         `json:"series"`
	Publisher            *string         `json:"publisher"`
	Language             *string         `json:"language"`
	RuntimeLengthMinutes *int            `json:"runtime_length_minutes"`
	FormatType           *string         `json:"format_type"`
	SrcPath              *string         `json:"src_path"`
	DestPath             *string         `json:"dest_path"`
	Status               *string         `json:"status"`
	StatusMessage        *string         `json:"status_message"`
	CoverImageURL        *string         `json:"cover_image_url"`
	UpstreamOverride     json.RawMessage `json:"upstream_override"`
	// No omitempty: an empty list ([] = "clear this role") must survive
	// JSON round-trips as distinct from an absent field (nil = "leave this
	// role untouched"), which is the F11 replace-vs-keep contract.
	Authors   []PersonUpdate `json:"authors"`
	Narrators []PersonUpdate `json:"narrators"`
}

// booksColumns is the SELECT column list for the books table, shared by the
// list and count helpers so the scan column set stays in one place.
const booksColumns = "id, title, asin, audiobookdb_book_id, audiobookdb_release_id, description, release_date, series, publisher, language, runtime_length_minutes, format_type, src_path, dest_path, status, status_message, cover_image_url, created_at, updated_at, upstream_override"

// validBookStatus reports whether s is an accepted book status filter value.
func validBookStatus(s string) bool {
	switch s {
	case "done", "processing", "error", "pending", "matched":
		return true
	}
	return false
}

// escapeLikeTerm escapes LIKE wildcards in a user-supplied substring so it is
// matched literally rather than as a pattern.
func escapeLikeTerm(term string) string {
	term = strings.ReplaceAll(term, `\`, `\\`)
	term = strings.ReplaceAll(term, `%`, `\%`)
	term = strings.ReplaceAll(term, `_`, `\_`)
	return term
}

// buildBooksFilter assembles the WHERE fragment (without leading WHERE) and
// bound args for the books list/count/ids queries from the optional status
// and text filters. Returns an empty fragment when no filter is present.
func buildBooksFilter(status, q string) (string, []any) {
	var conds []string
	var args []any
	if status != "" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	if q != "" {
		// SQLite LIKE is case-insensitive for ASCII, matching the contract.
		like := "%" + escapeLikeTerm(q) + "%"
		conds = append(conds, "(title LIKE ? ESCAPE '\\' OR series LIKE ? ESCAPE '\\')")
		args = append(args, like, like)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// ListBooks handles GET /api/books with optional status, text (q) and
// pagination filters. all_ids=1 switches the response to a capped ID list
// bulk selection.
func (h *Handler) ListBooks(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	q := r.URL.Query().Get("q")
	page := parseIntQueryParam(r, "page", 0)
	limit := parseIntQueryParam(r, "limit", 20)

	if limit < 1 {
		limit = 20
	}
	// Allow up to 500 per page (deep pages of large libraries); only clamp
	// values above that, so legitimate pagination of big collections works.
	if limit > 500 {
		limit = 500
	}
	if page < 0 {
		page = 0
	}

	if status != "" && !validBookStatus(status) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid status filter: %s", status))
		return
	}

	// all_ids mode: return the matching IDs (capped, with total/truncated)
	// for bulk select.
	if parseBoolQueryParam(r, "all_ids") {
		h.listBookIDs(w, status, q)
		return
	}

	offset := page * limit
	where, filterArgs := buildBooksFilter(status, q)

	queryArgs := append(append([]any{}, filterArgs...), limit, offset)
	rows, err := h.svc.DB.Query(
		"SELECT "+booksColumns+" FROM books"+where+" ORDER BY created_at DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query books: %v", err))
		return
	}
	defer rows.Close()
	books, err := scanBooks(rows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("scan books: %v", err))
		return
	}

	var totalCount int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books"+where, filterArgs...).Scan(&totalCount); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("count books: %v", err))
		return
	}

	booksWithPeople, err := h.enrichBooks(books)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("enrich books: %v", err))
		return
	}

	// The source-ASIN projection is a pending-queue aid only; other
	// statuses and all_ids mode omit it entirely.
	if status == "pending" {
		h.attachSourceProjections(booksWithPeople)
	}

	writeJSON(w, http.StatusOK, ListBooksResponse{
		Books: booksWithPeople,
		Total: totalCount,
		Page:  page,
		Limit: limit,
	})
}

// maxBookIDs caps the all_ids response so a bulk-select payload stays small.
const maxBookIDs = 1000

// listBookIDs writes {"ids":[...],"total":N,"truncated":bool} for the given
// filters, capped at maxBookIDs. total is the FULL match count (uncapped)
// and truncated is true when the cap cut the list — the client must not
// treat a capped response as the whole set (finding: F21).
func (h *Handler) listBookIDs(w http.ResponseWriter, status, q string) {
	where, filterArgs := buildBooksFilter(status, q)
	var total int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books"+where, filterArgs...).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("count books: %v", err))
		return
	}

	queryArgs := append(append([]any{}, filterArgs...), maxBookIDs)
	rows, err := h.svc.DB.Query(
		"SELECT id FROM books"+where+" ORDER BY created_at DESC LIMIT ?",
		queryArgs...,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query books: %v", err))
		return
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("scan book ids: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ids":       ids,
		"total":     total,
		"truncated": len(ids) < total,
	})
}

// BooksCountsResponse is the JSON shape returned by GET /api/books/counts.
type BooksCountsResponse struct {
	Counts map[string]int `json:"counts"`
}

// GetBooksCounts handles GET /api/books/counts, returning per-status book
// counts in a single grouped query (the dashboard previously made five
// separate limit=1 calls).
func (h *Handler) GetBooksCounts(w http.ResponseWriter, r *http.Request) {
	counts := map[string]int{
		"pending":    0,
		"matched":    0,
		"processing": 0,
		"done":       0,
		"error":      0,
	}
	rows, err := h.svc.DB.Query("SELECT status, COUNT(*) FROM books GROUP BY status")
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query book counts: %v", err))
		return
	}
	defer rows.Close()

	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			continue
		}
		if _, ok := counts[s]; ok {
			counts[s] = n
		}
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("scan book counts: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, BooksCountsResponse{Counts: counts})
}

// GetBook handles GET /api/books/:id, returning the book with authors and narrators.
func (h *Handler) GetBook(w http.ResponseWriter, r *http.Request) {
	id := chiURLParam(r, "id")
	bookID := parseInt64Param(id)
	if bookID == -1 {
		writeError(w, http.StatusBadRequest, "invalid book ID")
		return
	}

	book, err := h.getBook(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("get book: %v", err))
		return
	}
	if book == nil {
		writeError(w, http.StatusNotFound, "book not found")
		return
	}

	people, err := h.getPeopleByBookID(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("get people: %v", err))
		return
	}

	bookWithPeople := models.BookWithPeople{
		Book:      *book,
		Authors:   filterPeople(people, "author"),
		Narrators: filterPeople(people, "narrator"),
	}

	writeJSON(w, http.StatusOK, bookWithPeople)
}

// UpdateBook handles PUT /api/books/:id, updating the provided fields.
func (h *Handler) UpdateBook(w http.ResponseWriter, r *http.Request) {
	id := chiURLParam(r, "id")
	bookID := parseInt64Param(id)
	if bookID == -1 {
		writeError(w, http.StatusBadRequest, "invalid book ID")
		return
	}

	var req UpdateBookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// A cheap existence probe runs BEFORE the per-book lock so that a PUT
	// for an unknown id returns 404 without inserting a permanent
	// bookCoversMu entry (lockBookCoverDirect uses LoadOrStore and never
	// deletes). The probe is NOT authoritative: a book deleted between the
	// probe and the lock is caught by the selection read below (which
	// still returns 404). The probe only bounds the lock map.
	var exists int64
	if err := h.svc.DB.QueryRow("SELECT 1 FROM books WHERE id = ?", bookID).Scan(&exists); err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "book not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "book lookup: "+err.Error())
		return
	}

	// The per-book lock spans the current-selection read AND the
	// book+people writes AND the capture below: without it, an enqueue
	// landing in any of those windows freezes the PRE-update snapshot.
	// The read is load-bearing — it decides what the write clears
	// (selectionChanged drives the ASIN clear) — so it must run under the
	// same lock as the UPDATE it informs, not before it. The lock is
	// released explicitly BEFORE the response build (getBook,
	// getPeopleByBookID, RecordBookAction, writeJSON) — reads that do not
	// touch the snapshot must not hold the enqueue lock; the early-return
	// paths release it via the defer.
	var bookUnlock func()
	if h.svc.ProcessingSvc != nil {
		u := h.svc.ProcessingSvc.lockBookCover(bookID)
		bookUnlock = func() {
			if bookUnlock == nil {
				return
			}
			bookUnlock = nil
			u()
		}
		defer bookUnlock()
	}

	// A book with a queued or running processing job is refused with 409 for
	// the same reason the delete refuses it: the worker owns the book's row
	// until its job lands a terminal status, and a status write under that
	// job (e.g. the bulk re-match's flip to pending) would be overwritten
	// when the worker finishes. The per-book lock spans this check AND the
	// enqueue's snapshot read, so a job queued after the check must win the
	// lock and land with its own snapshot — never a frozen pre-update copy.
	if req.Status != nil {
		activeJobs, err := h.activeJobCount(bookID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("check active jobs: %v", err))
			return
		}
		if activeJobs > 0 {
			writeError(w, http.StatusConflict, busyBookMessage(bookID, activeJobs, "changing this book's status"))
			return
		}
	}

	// This ONE read (under the per-book lock) carries the current catalog
	// selection: the effective book/release ids (request value when
	// present, else the stored value) decide both the selectionChanged
	// flag and the ASIN capture semantics below (a selection change that
	// omits the ASIN must clear it, not let the previous one survive).
	// books.asin is deliberately NOT read here: the snapshot ASIN the
	// capture stores comes from the request (explicit), a selection-change
	// clear (""), or the existing snapshot row (preserve) — never
	// books.asin (explicit-capture rule, v22).
	var (
		currentADBBook, currentADBRelease sql.NullString
	)
	if err := h.svc.DB.QueryRow(
		"SELECT audiobookdb_book_id, audiobookdb_release_id FROM books WHERE id = ?", bookID,
	).Scan(&currentADBBook, &currentADBRelease); err == sql.ErrNoRows {
		// The book vanished between the probe and the lock.
		writeError(w, http.StatusNotFound, "book not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "book lookup: "+err.Error())
		return
	}
	effectiveADBBook := currentADBBook.String
	if req.AudiobookdbBookID != nil {
		effectiveADBBook = *req.AudiobookdbBookID
	}
	effectiveADBRelease := currentADBRelease.String
	if req.AudiobookdbReleaseID != nil {
		effectiveADBRelease = *req.AudiobookdbReleaseID
	}
	selectionChanged := effectiveADBBook != currentADBBook.String || effectiveADBRelease != currentADBRelease.String
	// snapshotASIN is the authoritative ASIN the capture below stores:
	// an explicit request value always wins (even "" clears); a selection
	// change without one CLEARS it (the old selection's ASIN must not
	// name the new output); anything else (an unrelated update) preserves
	// the existing snapshot's captured ASIN (nil). books.asin is never
	// read as a fallback here (explicit-capture rule, migration v22).
	var snapshotASIN *string
	if req.ASIN != nil {
		v := *req.ASIN
		snapshotASIN = &v
	} else if selectionChanged {
		empty := ""
		snapshotASIN = &empty
	}

	setters := []string{}
	args := []interface{}{}

	if req.Title != nil {
		setters = append(setters, "title = ?")
		args = append(args, *req.Title)
	}
	// The books.asin column mirrors the snapshot ASIN: the request value
	// when named (even "" clears), else a clear on a selection change so
	// the row never carries the previous selection's ASIN. An unrelated
	// update sets nothing.
	if req.ASIN != nil {
		setters = append(setters, "asin = ?")
		args = append(args, *req.ASIN)
	} else if selectionChanged {
		setters = append(setters, "asin = ''")
	}
	if req.AudiobookdbBookID != nil {
		setters = append(setters, "audiobookdb_book_id = ?")
		args = append(args, *req.AudiobookdbBookID)
	}
	// The release id belongs to the selected book: when the book id
	// changes and the request names no release, the old release is
	// cleared with it (a release id from the previous book would be
	// meaningless); an explicit release value always wins.
	if req.AudiobookdbReleaseID != nil {
		setters = append(setters, "audiobookdb_release_id = ?")
		args = append(args, *req.AudiobookdbReleaseID)
	} else if req.AudiobookdbBookID != nil && *req.AudiobookdbBookID != currentADBBook.String {
		setters = append(setters, "audiobookdb_release_id = ''")
	}
	if req.Description != nil {
		setters = append(setters, "description = ?")
		args = append(args, *req.Description)
	}
	if req.ReleaseDate != nil {
		setters = append(setters, "release_date = ?")
		args = append(args, *req.ReleaseDate)
	}
	if req.Series != nil {
		setters = append(setters, "series = ?")
		args = append(args, *req.Series)
	}
	if req.Publisher != nil {
		setters = append(setters, "publisher = ?")
		args = append(args, *req.Publisher)
	}
	if req.Language != nil {
		setters = append(setters, "language = ?")
		args = append(args, *req.Language)
	}
	if req.RuntimeLengthMinutes != nil {
		setters = append(setters, "runtime_length_minutes = ?")
		args = append(args, *req.RuntimeLengthMinutes)
	}
	if req.FormatType != nil {
		setters = append(setters, "format_type = ?")
		args = append(args, *req.FormatType)
	}
	if req.SrcPath != nil {
		setters = append(setters, "src_path = ?")
		args = append(args, *req.SrcPath)
	}
	if req.DestPath != nil {
		setters = append(setters, "dest_path = ?")
		args = append(args, *req.DestPath)
	}
	if req.Status != nil {
		setters = append(setters, "status = ?")
		args = append(args, *req.Status)
	}
	if req.StatusMessage != nil {
		setters = append(setters, "status_message = ?")
		args = append(args, *req.StatusMessage)
	}
	if req.CoverImageURL != nil {
		setters = append(setters, "cover_image_url = ?")
		args = append(args, *req.CoverImageURL)
	}
	if len(req.UpstreamOverride) > 0 {
		var upstreamOverride *bool
		if err := json.Unmarshal(req.UpstreamOverride, &upstreamOverride); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid upstream_override: %v", err))
			return
		}
		setters = append(setters, "upstream_override = ?")
		if upstreamOverride == nil {
			args = append(args, nil)
		} else if *upstreamOverride {
			args = append(args, 1)
		} else {
			args = append(args, 0)
		}
	}

	// People fields are valid update fields even when they are the ONLY
	// thing in the request: they have no SQL setter, so counting only the
	// scalar setters would 400 a request that updates just authors or
	// narrators (finding: F20).
	if len(setters) == 0 && req.Authors == nil && req.Narrators == nil {
		writeError(w, http.StatusBadRequest, "no fields to update")
		return
	}

	// F-07: the source-path probe is registered under the per-book cover
	// lock below but must NOT run while that lock is held — probeSource ->
	// attachSourceCover reacquires the same non-reentrant lockBookCover.
	// The probe target is stored here and the extraction runs AFTER the
	// critical section releases the lock (see below).
	var pendingProbe *probeTarget
	// R-06: track the waiter generation at the outer scope so error
	// returns after registration can close the waiter (otherwise a
	// failed replacePeople or captureSnapshotUnlocked leaves the waiter
	// open and a later CreateBooks blocks on it indefinitely).
	var registeredWaiterGen uint64

	if len(setters) > 0 {
		args = append(args, bookID)
		settersStr := strings.Join(setters, ", ")
		query := fmt.Sprintf("UPDATE books SET %s WHERE id = ?", settersStr)

		_, err := h.svc.DB.Exec(query, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("update book: %v", err))
			return
		}
		// A source-path rewrite names a DIFFERENT file, so the row's
		// stored source snapshot (ASIN, authors, embedded title) belongs
		// to the OLD path: Match reads book_source_metadata by book_id
		// alone, so the stale evidence would surface under the new path.
		// Delete it with the rewrite under the same per-book lock, and
		// re-probe the new source so the row gains evidence for the file
		// it now names (finding: a stored snapshot must not be shown for
		// a book whose src_path no longer names the file that was probed).
		// F-07: the source-path probe must NOT run while the per-book cover
		// lock is held. probeSource -> attachSourceCover reacquires the
		// SAME non-reentrant lockBookCover(bookID) to publish its result,
		// so calling it here would deadlock the PUT and every later
		// operation on the book. The probe is REGISTERED under the lock
		// (the waiter must exist before the lock releases so a re-add
		// finds it), but the extraction itself runs AFTER the critical
		// section releases the lock. The guarded publication path in
		// attachSourceCover re-checks the row's current src_path under its
		// own lock before publishing, so the deferred probe still publishes
		// only when the row's source path is unchanged.
		if req.SrcPath != nil {
			if _, derr := h.svc.DB.Exec("DELETE FROM book_source_metadata WHERE book_id = ?", bookID); derr != nil {
				log.Printf("update book %d: src_path rewritten — invalidate source metadata: %v", bookID, derr)
			}
			// Capture the cover selection BEFORE the registration becomes
			// visible to a concurrent cover-only PUT (findings #1/#2):
			// registration closes any prior waiter and publishes the new
			// one, so a cover-only PUT that lands after this point must be
			// seen by the probe's baseline. Capturing first keeps the
			// baseline the cover the operator had at the moment the probe
			// was committed to. The per-book cover lock is held across the
			// whole UpdateBook critical section, so this capture and the
			// registration below run atomically with respect to a cover-
			// only PUT (which takes the same lock).
			var coverAtStart string
			if err := h.svc.DB.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = ?", bookID).Scan(&coverAtStart); err != nil {
				log.Printf("update book %d: capture cover selection for probe: %v", bookID, err)
			}
			waiterGen := h.svc.registerProbeWaiter(bookID)
			registeredWaiterGen = waiterGen
			stalePath := resolveSymlinkedDir(*req.SrcPath)
			probedPath := stalePath
			if resolved, rerr := filepath.EvalSymlinks(stalePath); rerr == nil {
				probedPath = resolved
			}
			pendingProbe = &probeTarget{id: bookID, srcPath: stalePath, probedPath: probedPath, waiterGen: waiterGen, coverAtStart: coverAtStart}
		}
	}

	if req.Authors != nil || req.Narrators != nil {
		if err := replacePeople(h.svc.DB, bookID, req.Authors, req.Narrators); err != nil {
			// The scalar UPDATE above has ALREADY committed: a failed
			// people replace leaves the book's row and its people
			// disagreeing with the saved selection, and the existing
			// snapshot is stale with respect to both. Fail closed on the
			// early return path the same way a hard capture failure does:
			// invalidate the snapshot under the per-book lock (held since
			// the writes) so the book can never run on the stale row.
			// R-06 / finding #6/#26: end the waiter registered for the
			// source-path probe WITHOUT running the probe. The source
			// metadata was already deleted, so closing the waiter as if the
			// probe had completed would let a concurrent re-add return 201
			// with no source metadata. failProbeWaiter removes the entry and
			// releases the waiter (liveness only — no persistent failure
			// state); the re-add's 201 is gated at the response boundary,
			// which reads this book's book_source_metadata row and reports
			// an explicit error when the probe never ran.
			if registeredWaiterGen != 0 {
				h.svc.failProbeWaiter(bookID, registeredWaiterGen)
			}
			if derr := h.invalidateBookSnapshotLocked(bookID); derr != nil {
				log.Printf("update book %d: replace people failed (%v) AND invalidation failed: %v", bookID, err, derr)
				writeError(w, http.StatusInternalServerError, fmt.Sprintf(
					"people update failed (%v) and the old snapshot could not be invalidated (%v): the book's metadata is in an unknown state — do not process it until a fresh save/re-preview succeeds", err, derr))
				return
			}
			log.Printf("update book %d: replace people failed (%v) — invalidated snapshot row", bookID, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf(
				"people update failed: %v — the old snapshot was invalidated; re-preview the book to restore it", err))
			return
		}
	}

	// Re-capture the authoritative snapshot now that the book row and its
	// people are the operator's current selection. A catalog-linked book is
	// what a processing job will run on, so its capture must track this
	// save; for a non-catalog book the capture still records the local
	// fields (title, people, series, year) that the job will name from.
	// The catalog round trip is skipped for pipeline-only updates.
	//
	// On a hard capture failure (a DB error, not a catalog one) the book
	// update above has ALREADY committed, so the save cannot be undone:
	// the row is invalidated (deleted) and the save reports 500, leaving
	// the book with no authoritative snapshot. A book with no snapshot row
	// is refused at queue time with an explicit re-match and re-preview
	// message — it can never run on stale data.
	//
	// On catalog unavailability the capture degrades: the row is refreshed
	// with the new local fields while retaining the previously captured
	// catalog content (genres/chapters/cover), and the save succeeds.
	if _, cerr := h.captureSnapshotUnlocked(r.Context(), bookID, snapshotRelevantChanged(&req), snapshotASIN); cerr != nil {
		// Fail closed: the stale row MUST be invalidated so the book can never
		// later run on it. If the invalidation itself fails, do NOT report a
		// clean 503 — the book's state is now unknown (a row that may be
		// stale and loadable), so report 500 and say the snapshot is in an
		// unknown state, never "re-preview to restore it" (finding: ignored
		// invalidation DELETE). The per-book lock is held, so the delete
		// and the capture above ran under it: an enqueue that wanted the
		// snapshot waited for the whole section, so the queued copy is
		// either the new snapshot (capture succeeded) or none at all
		// (invalidated below) — never the pre-update one.
		// R-06 / finding #6/#26: end the waiter registered for the source-path
		// probe WITHOUT running the probe (the snapshot capture failed, so no
		// source metadata exists). failProbeWaiter removes the entry and
		// releases the waiter (liveness only — no persistent failure state);
		// the re-add's 201 is gated at the response boundary, which reads this
		// book's book_source_metadata row and reports an explicit error when
		// the probe never ran.
		if registeredWaiterGen != 0 {
			h.svc.failProbeWaiter(bookID, registeredWaiterGen)
		}
		if derr := h.invalidateBookSnapshotLocked(bookID); derr != nil {
			log.Printf("capture snapshot for book %d: %v — AND invalidation failed: %v", bookID, cerr, derr)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf(
				"book saved, but its processing snapshot capture failed (%v) and the old snapshot could not be invalidated (%v): the book's metadata is in an unknown state — do not process it until a fresh save/re-preview succeeds", cerr, derr))
			return
		}
		log.Printf("capture snapshot for book %d: %v — invalidated snapshot row", bookID, cerr)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf(
			"book saved, but its processing snapshot capture failed: %v — re-preview the book to restore it", cerr))
		return
	}
	// Critical section over: the book row, people, and snapshot are all
	// settled. Release the per-book lock before the response build so a
	// concurrent enqueue does not wait on these reads.
	if bookUnlock != nil {
		bookUnlock()
	}

	// F-07: run the source-path probe AFTER the per-book cover lock is
	// released. probeSource -> attachSourceCover reacquires the same
	// non-reentrant lockBookCover(bookID) to publish its result; running
	// the probe while the lock was held would deadlock the PUT. The
	// guarded publication path re-checks the row's current src_path under
	// attachSourceCover's own lock, so a later rewrite still discards the
	// stale probe results.
	if pendingProbe != nil {
		h.probeSource(r.Context(), *pendingProbe, time.Now().Add(maxSourceMetadataBatchBudget))
	}

	book, err := h.getBook(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("get updated book: %v", err))
		return
	}
	if book == nil {
		// The UPDATE above matched no rows (unknown id): report 404, not a
		// 500 with a successful-looking response.
		writeError(w, http.StatusNotFound, "book not found")
		return
	}

	// Only genuine metadata edits are history-worthy: re-matching a book
	// resets {status: 'pending'} and a lifecycle touch (status, dest paths,
	// format) would otherwise flood the record timeline with indistinguishable
	// 'metadata update' rows. Only Authors/Narrators + catalog fields count as
	// metadata; provenance IDs, src/dest paths, format, status and
	// status_message are excluded pipeline bookkeeping.
	if req.Title != nil || req.ASIN != nil || req.Description != nil ||
		req.ReleaseDate != nil || req.Series != nil || req.Publisher != nil ||
		req.Language != nil || req.RuntimeLengthMinutes != nil || req.CoverImageURL != nil ||
		req.Authors != nil || req.Narrators != nil {
		h.svc.ProcessingSvc.RecordBookAction(bookID, "metadata_update", book.Title)
	}

	people, err := h.getPeopleByBookID(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("get people: %v", err))
		return
	}

	bookWithPeople := models.BookWithPeople{
		Book:      *book,
		Authors:   filterPeople(people, "author"),
		Narrators: filterPeople(people, "narrator"),
	}

	writeJSON(w, http.StatusOK, bookWithPeople)
}

// invalidateBookSnapshotLocked deletes the book's snapshot row. The
// caller MUST already hold the per-book cover lock — the same lock
// QueueJob holds across its snapshot read→insert and captureSnapshot
// holds across the whole capture (UpdateBook holds it across the writes
// and the capture). Deleting without it could remove the very file a
// concurrent enqueue already read and is about to name in the job's
// frozen args; and because the per-book lock is a non-reentrant
// sync.Mutex, calling this from inside the critical section is the only
// safe form — an auto-locking variant there would deadlock.
func (h *Handler) invalidateBookSnapshotLocked(bookID int64) error {
	_, err := h.svc.DB.Exec("DELETE FROM book_snapshots WHERE book_id = ?", bookID)
	return err
}

// CreateBooks handles POST /api/books, creating a batch of pending books from source paths.
func (h *Handler) CreateBooks(w http.ResponseWriter, r *http.Request) {
	var req CreateBooksRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.Books) == 0 {
		writeError(w, http.StatusBadRequest, "at least one book is required")
		return
	}

	// Prevalidate the whole batch BEFORE any write: a batch whose second
	// entry is blank must return 400 with nothing committed, so an invalid
	// request never leaves a partial import (the first entry inserted,
	// probed, and audit-recorded with its ID unreturned).
	for _, entry := range req.Books {
		if strings.TrimSpace(entry.SrcPath) == "" {
			writeError(w, http.StatusBadRequest, "src_path is required")
			return
		}
	}

	// The same source file must not become a second queue item: a re-add
	// of an already-imported path reuses its existing book instead of
	// inserting a duplicate row. The lookup compares the incoming path's
	// CANONICAL spelling (cleaned with symlinked directory components
	// resolved) against the stored path under the same canonical key, so a
	// historical row stored with an uncleaned or symlinked spelling still
	// matches. The lookup and the insert are atomic per source path: two
	// overlapping POST /api/books requests for the same path must not both
	// miss the lookup and insert duplicates, so the intake mutex (the same
	// idiom the settings persistence uses) serializes the find-and-insert
	// phase ONLY — the slow source probes (cover + metadata) run AFTER
	// the unlock, so a slow batch cannot hold every unrelated import
	// (even one that only reuses a previously imported row) behind it.
	h.svc.intakeMu.Lock()

	// The response is built from FINALIZED rows: the IDs are recorded in
	// request order, then read back AFTER the probes (or the insert-error
	// drain below). Two consequences the append shape lost:
	//   - reused and fresh entries come back in request order, so
	//     [new A, existing B] returns [A, B], never [B, A]; and
	//   - a batch that lists the same path twice captures ONE row
	//     (reused), so one ID can never appear with two different
	//     cover_image_url values (a pre-probe copy and a post-probe copy).
	var responseIDs []int64
	// The intake critical section resolves the path deduplication and the
	// response ids ONLY (finding #8 — books.go:947). The probe registration
	// (cover-lock + cover capture + probe-waiter registration) is collected
	// here and runs AFTER the unlock, so a PUT that holds a book's cover lock
	// during its catalog calls cannot make a re-add wait for the cover lock
	// while holding intakeMu — which would block every unrelated import, even
	// one that only reuses an already-probed book.
	registrations := make([]intakeRegistration, 0, len(req.Books))
	// The metadata pass is best-effort: cap its wall clock per request so
	// a large batch on slow storage cannot hold intake open for hours.
	// Books after the deadline get a degraded row (the row contract holds).
	metadataDeadline := time.Now().Add(maxSourceMetadataBatchBudget)
	// runProbes registers each resolved entry's probe OUTSIDE the intake lock
	// and runs the resulting probes. It is the shared probe entry point for
	// the success path AND the insert-failure drain: the rows committed
	// BEFORE a failure finish their probes + audits (the pre-refactor shape
	// probed each row right after its insert, so the 500 must not strand
	// them). The registrations and the probes stay OUTSIDE the intake lock.
	runProbes := func() {
		pendingProbes := make([]probeTarget, 0, len(registrations))
		for _, reg := range registrations {
			if pb := h.registerIntakeProbe(reg); pb != nil {
				pendingProbes = append(pendingProbes, *pb)
			}
		}
		for _, pb := range pendingProbes {
			h.probeSource(r.Context(), pb, metadataDeadline)
		}
	}
	// runInsertFailure is the shared 500 path for EVERY intake-phase error
	// (index load, getBook, insert, LastInsertId, survivor lookup): the
	// rows committed BEFORE the failure finish their probes + audits, then
	// the error is reported. Probes stay OUTSIDE the intake lock.
	runInsertFailure := func(status int, format string, args ...any) {
		h.svc.intakeHooks.Wait()
		h.svc.intakeMu.Unlock()
		runProbes()
		writeError(w, status, fmt.Sprintf(format, args...))
	}

	// One historical-path mapping for the whole request (instead of one
	// full-table scan per entry): a multi-file batch against a large
	// library reads the books table once, and each insert keeps the map
	// current so a later entry in the same batch still reuses the row.
	var pathIndex *srcPathIndex
	if h.svc.indexOverride != nil {
		// A test-injected snapshot (the stale index the F3 scenario's
		// race produces); production never sets it.
		pathIndex = h.svc.indexOverride
	} else {
		var err error
		pathIndex, err = h.loadSrcPathIndex()
		if err != nil {
			runInsertFailure(http.StatusInternalServerError, "index book paths: %v", err)
			return
		}
	}
	// The find-and-insert loop: every entry resolves to its response ID
	// (reused or fresh) in REQUEST order; the response rows themselves are
	// read back AFTER the probes.
	for _, entry := range req.Books {
		title := entry.Title
		if title == "" {
			title = deriveTitle(entry.SrcPath)
		}

		srcPath := filepath.Clean(entry.SrcPath)
		// The path the intake DEDUPES and STORES: the cleaned spelling
		// with every symlinked directory component resolved (finding R3).
		// filepath.Clean collapses ".." BEFORE the symlinked components
		// are seen, so a path through a symlink can resolve to a different
		// file; the resolved form is the canonical spelling under which
		// the row is stored, and the form a historical row is compared
		// against. A symlinked FILENAME stays lexical (the basename is the
		// entry's own name).
		intakeSrcPath := resolveIntakeSrcPath(srcPath)
		existingID, found := pathIndex.lookup(intakeSrcPath)
		if found {
			book, err := h.getBook(existingID)
			if err != nil {
				runInsertFailure(http.StatusInternalServerError, "get existing book: %v", err)
				return
			}
			stale := book != nil && !sameSrcPath(book.SrcPath, intakeSrcPath)
			if book == nil || stale || book.Status != bookStatusPending {
				// The row vanished between the lookup and the read (a
				// concurrent delete), or its stored src_path was REWRITTEN
				// since the index loaded (a concurrent UpdateBook), or the
				// row COMPLETED or FAILED since the index loaded: the row
				// no longer serves this entry's path (or no longer serves
				// it as the pending source it was imported for), so it must
				// not be reused. Drop the stale mapping and fall through
				// to the fresh insert, which re-checks surviving duplicates
				// — the completed/failed row stays behind as history and
				// only its path spelling is claimed (finding R4).
				pathIndex.remove(intakeSrcPath)
				found = false
				// A SURVIVING duplicate may still exist: the vanished
				// row's removal dropped the mapping, but another row with
				// the same src_path may share the spelling. The in-index
				// re-check cannot see it — remove() dropped the byClean
				// key, and under the intake lock only THIS request's own
				// add() can repopulate it — so query the DB, the source of
				// truth for surviving rows, and reuse the LOWEST surviving
				// id instead of inserting a second duplicate. Compare both
				// spellings the same way the index lookup does.
				if survivor, ok, err := h.lookupSurvivingBook(intakeSrcPath); err != nil {
					runInsertFailure(http.StatusInternalServerError, "find surviving book: %v", err)
					return
				} else if ok {
					responseIDs = append(responseIDs, survivor.ID)
					// F-47: a fallback survivor (lookupSurvivingBook) is a
					// LEGACY row that may carry no book_source_metadata and no
					// in-flight waiter. Collect a probe registration for that
					// row so the import does not open Match with no source ASIN
					// or author evidence. Rows WITH a snapshot and rows whose
					// probe is already in flight keep the immediate-reuse
					// behavior (same rule as the reuse branch above). The
					// registration (cover coordination + probe-waiter install)
					// runs AFTER the intake lock releases (finding #8): the
					// snapshot check stays here (it is a path-dedup decision),
					// but the cover lock is NOT taken while intakeMu is held.
					var hasSnapshot int
					if err := h.svc.DB.QueryRow(
						"SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?", survivor.ID,
					).Scan(&hasSnapshot); err != nil {
						runInsertFailure(http.StatusInternalServerError, "count source metadata: %v", err)
						return
					}
					// A LEGACY survivor with no snapshot gets a probe
					// registration. tryRegisterProbeWaiter (in
					// registerIntakeProbe) returns 0 when a waiter already
					// exists, so no concurrent request can interleave between
					// the check and the registration (finding: the
					// check-then-register race).
					if hasSnapshot == 0 {
						survivorPath := intakeSrcPath
						survivorProbed := survivorPath
						if resolved, rerr := filepath.EvalSymlinks(survivorPath); rerr == nil {
							survivorProbed = resolved
						}
						registrations = append(registrations, intakeRegistration{id: survivor.ID, srcPath: survivorPath, probedPath: survivorProbed, fresh: false})
					}
					// Restore the index mapping: a LATER entry of the same
					// batch (or a retry) must find the survivor through
					// the index instead of missing the dropped key and
					// inserting a duplicate — the validated row IS the
					// mapping's source of truth.
					pathIndex.add(intakeSrcPath, survivor.ID)
					continue
				}
			} else {
				// A REUSED pending row (the index still maps it, its
				// stored path is unchanged, and it is still pending). A
				// MIGRATED row can carry no book_source_metadata and no
				// in-flight waiter: re-adding it would return the row's
				// ID without probing it, and the import would open Match
				// with no source ASIN or author evidence. Register one
				// probe for that row before releasing the intake lock
				// (finding: probe reused pending books with no snapshot);
				// rows WITH a snapshot and rows whose probe is already in
				// flight keep the immediate-reuse behavior.
				var hasSnapshot int
				if err := h.svc.DB.QueryRow(
					"SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?", book.ID,
				).Scan(&hasSnapshot); err != nil {
					runInsertFailure(http.StatusInternalServerError, "count source metadata: %v", err)
					return
				}
				// A LEGACY reused pending row with no snapshot gets a probe
				// registration. tryRegisterProbeWaiter (in
				// registerIntakeProbe) returns 0 when a waiter already
				// exists, so no concurrent request can interleave between
				// the check and the registration (finding: the
				// check-then-register race). The registration (cover
				// coordination + probe-waiter install) runs AFTER the
				// intake lock releases (finding #8): the cover lock is NOT
				// taken while intakeMu is held.
				if hasSnapshot == 0 {
					reusePath := intakeSrcPath
					reuseProbed := reusePath
					if resolved, rerr := filepath.EvalSymlinks(reusePath); rerr == nil {
						reuseProbed = resolved
					}
					registrations = append(registrations, intakeRegistration{id: book.ID, srcPath: reusePath, probedPath: reuseProbed, fresh: false})
				}
				responseIDs = append(responseIDs, book.ID)
				continue
			}
		}

		if h.svc.IntakeLookupPause != nil {
			// F-15 / R2: the pause runs INLINE — it blocks the first
			// request's OWN goroutine inside the intake critical section
			// BEFORE the insert, so the window between the lookup (already
			// missed) and the insert is genuinely held while the hook is
			// open. The previous shape ran the hook in a fire-and-forget
			// goroutine, so the INSERT proceeded immediately and the
			// lookup→insert window was never actually held: a competing
			// request was observed against a closed window, and the dedupe
			// race the test claims to pin was not exercised. Running the
			// hook inline matches its documented contract ("a blocking hook
			// then holds the critical section open across the lookup→insert
			// window") and makes the window observable.
			h.svc.IntakeLookupPause()
		}
		res, err := h.svc.DB.Exec(
			`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
			 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
			title, intakeSrcPath,
		)
		if err != nil {
			runInsertFailure(http.StatusInternalServerError, "create book: %v", err)
			return
		}
		id, err := res.LastInsertId()
		if err != nil {
			runInsertFailure(http.StatusInternalServerError, "last insert id: %v", err)
			return
		}
		pathIndex.add(intakeSrcPath, id)
		if h.svc.IntakePersistHook != nil {
			h.svc.intakeHooks.Add(1)
			go func() {
				defer h.svc.intakeHooks.Done()
				if h.svc.IntakePersistDelay != nil {
					h.svc.IntakePersistDelay()
				}
				h.svc.IntakePersistHook()
			}()
		}
		// The probe waiter is registered AFTER the intake lock releases
		// (finding #8 — books.go:947): the cover coordination (cover lock +
		// cover capture + registerProbeWaiter) runs in registerIntakeProbe,
		// OUTSIDE the critical section, so a PUT holding a book's cover lock
		// during its catalog calls cannot make a re-add wait for the cover
		// lock while holding intakeMu. The registration is still installed
		// BEFORE the response is built (runProbes runs before probeWaitersFor
		// and the boundary check), so a re-add that reuses the fresh row
		// finds its waiter and the response waits for the probe (finding R10).
		// The path the extraction reads: the probe resolves the stored
		// spelling's symlinks (finding R3's probe side), so the publish
		// guards compare the row's current src_path against THIS resolved
		// form (finding R5).
		probedPath := intakeSrcPath
		if resolved, err := filepath.EvalSymlinks(intakeSrcPath); err == nil {
			probedPath = resolved
		}
		registrations = append(registrations, intakeRegistration{id: id, srcPath: intakeSrcPath, probedPath: probedPath, fresh: true})
		responseIDs = append(responseIDs, id)
	}
	// The find-and-insert phase is complete: the persist hook goroutines
	// finish and the lock releases BEFORE the slow source probes run, so
	// a slow batch never holds every unrelated import behind it.
	h.svc.intakeHooks.Wait()
	h.svc.intakeMu.Unlock()

	// Probes run outside the critical section. The in-request pathIndex is
	// per-request (not shared), so the batch's own later entries already
	// saw its updates; concurrent intakes re-serialize only on their own
	// find/insert. runProbes installs each resolved entry's probe
	// registration (cover coordination + probe-waiter install) OUTSIDE the
	// intake lock (finding #8) and then runs the probes. The bounded wait
	// below pins each reused book's in-flight source pass OUTSIDE the lock,
	// so a same-path re-add does not return 201 (and the client does not
	// read the Match page) before the book's source metadata (ASIN, authors)
	// is readable.
	runProbes()
	probeWaiters := h.svc.probeWaitersFor(responseIDs)
	for _, waiter := range probeWaiters {
		// A captured channel can wake for THREE reasons: its own probe
		// finished (the normal case), a REPLACEMENT probe re-registered this
		// book and closed the captured channel (finding #7), or the
		// registration ended WITHOUT running the probe (a failed people-
		// replace or snapshot capture called failProbeWaiter, finding #6/#26).
		// In the replacement and failure cases the source metadata is NOT
		// ready, so returning now would hand the client a book with no source
		// metadata.
		//
		// The wake loop stops ONLY on a completion: the CURRENT registration
		// is the captured one and waitProbeDone removed it (a completed probe
		// always removes its entry). A newer generation is followed (finding
		// #7); a wake on a removed entry re-checks for a successor before
		// assuming completion (finding #26's !ok miss). The loop carries NO
		// failure state of its own: whether the wake means "metadata ready"
		// is decided ONCE, at the response boundary, by
		// sourceMetadataMissing — a real book_source_metadata row read from
		// the database. The registry holds no failure bit, so there is no
		// shared state for concurrent requests to consume, clear, or miss.
		//
		// Schedules, enumerated and verified against the shape below:
		//
		//  1. Normal completion — the captured probe finished and its
		//     waitProbeDone removed the entry. The wake sees no registration
		//     → stop. The probe ran and its row was persisted, so the
		//     boundary check passes → 201 with the probe's metadata.
		//  2. Newer replacement still running — the captured channel woke
		//     because registerProbeWaiter replaced it. The current entry is a
		//     NEWER generation → keep waiting on it. When it completes, its
		//     completion is schedule 1 → 201 with the replacement's metadata.
		//  3. Terminal failure, no successor — failProbeWaiter closed the
		//     channel and removed the entry; no probe ran (markProbeRan was
		//     never called), so no row was persisted. The wake sees no
		//     registration; the loop re-checks for a successor (none),
		//     stops, and the boundary check finds no row AND probeRan is
		//     false → 409, never 201.
		//  4. Failure then replacement — the failed wake sees a NEWER
		//     generation still registered → keep waiting on it; its completion
		//     is schedule 1 → 201 with the replacement's metadata.
		//  5. Replacement registering AFTER the wake — the captured wake
		//     observed !ok, and before the loop's successor re-check a
		//     successor registers. The re-check sees the registration → keep
		//     waiting on it; its completion is schedule 1 → 201 with
		//     metadata. (A successor that registers after the re-check is
		//     followed by the boundary check instead: the boundary check runs
		//     AFTER the wake loop, so it reads the successor's persisted row
		//     when the successor's probe completed, or reports the error when
		//     it did not.)
		//  6. Chained replacements — every replacement wakes the previous
		//     waiter through registerProbeWaiter's close; each wake follows
		//     the newest generation until one completes → 201 with metadata.
		//  7. Request cancellation — both receives observe r.Context(): the
		//     handler returns without applying the response, matching the
		//     existing cancellation paths (no 201, no 409).
		//  8. Two concurrent requests on the same waiter — both capture the
		//     same channel and both wake on it. Each runs its own wake loop
		//     and its own boundary check; there is no shared bit for the two
		//     to consume or clear (finding #30's single-consumption race is
		//     gone by construction).
		//  9. No waiter captured at all — a reused book whose source pass is
		//     NOT registered (an UpdateBook-rewritten row, or a row whose
		//     probe ended without registering a successor) skips the wake
		//     loop entirely. The boundary check applies to EVERY returned
		//     id regardless of waiter capture (finding A), so the absent-row
		//     case is still reported as an error.
		for {
			select {
			case <-waiter.ch:
			case <-r.Context().Done():
				return
			}
			current, ok := h.svc.currentProbeWaiter(waiter.id)
			if ok && current.gen > waiter.gen {
				// A NEWER generation than the captured one is registered: it
				// has not completed (a completion would have removed it), so
				// keep waiting on it — failed OR still running.
				waiter = current
				continue
			}
			// The captured registration is the newest: waitProbeDone ran for
			// it (a completion removes the entry) or it ended terminally
			// with no successor (failProbeWaiter removed it). Re-check the
			// registry ONCE for a successor before assuming completion
			// (finding #26's !ok miss): a successor that registered after
			// this wake is a NEWER generation — follow it instead of stopping.
			if current, ok := h.svc.currentProbeWaiter(waiter.id); ok && current.gen > waiter.gen {
				waiter = current
				continue
			}
			break
		}
	}

	// The response is built from the FINALIZED rows, in request order:
	// reused entries and fresh inserts both appear once, post-probe. A
	// fresh row a concurrent DeleteBook removed between its insert and
	// this read is simply absent — the response lists what survived, not
	// a phantom entry.
	finalized := make([]models.Book, 0, len(responseIDs))
	for _, id := range responseIDs {
		book, err := h.getBook(id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("get created book: %v", err))
			return
		}
		if book != nil {
			finalized = append(finalized, *book)
		}
	}

	// The response boundary (user-approved contract): before the 201,
	// verify each RETURNED book's source metadata ACTUALLY exists — a real
	// book_source_metadata row. This ONE check, with no shared mutable
	// failure state, covers every returned id: fresh inserts, reuses,
	// survivors, and ids whose waiter was never captured (finding A). A
	// probe that RAN and persisted a row passes. A probe that NEVER RAN
	// (the save path failed before running it — a failed people-replace or
	// snapshot capture ended its registration through failProbeWaiter, or
	// its registration ended without producing a row) has no row and is
	// reported as an explicit error, never a 201 that claims source
	// readiness (finding #6).
	//
	// The probe-ran discriminator (Services.probeRan) preserves the
	// legitimate 201 cases: a probe that RAN and produced no row for a
	// legitimate reason (its src_path moved to another source, or the
	// metadata insert failed) keeps the 201 — the probe ran, the response
	// reports the surviving rows, which is the established intake contract.
	// The distinction this check enforces: a probe that RAN (even if it
	// produced no row for a legitimate reason) vs a probe that NEVER RAN
	// because the save path failed before running it. The discriminator is
	// READ-ONLY at the boundary (never consumed or cleared), so no
	// double-consumption, missed-check, or clear-race exists.
	//
	// A book DELETED between its insert and this read is NOT returned (the
	// response lists only surviving rows), so it never reaches this check.
	returnedIDs := make([]int64, 0, len(finalized))
	for _, book := range finalized {
		returnedIDs = append(returnedIDs, book.ID)
	}
	// The readiness check distinguishes the cases sourceMetadataMissing now
	// reports (finding #40/#7):
	//
	//  1. A CONFIRMED PRESENT row (count >= 1, query succeeded): the row
	//     exists, so the id is ready.
	//  2. A CONFIRMED MISSING row (count == 0, query succeeded): a fact about
	//     the metadata table — the probe ended without producing a row. This
	//     is the case the probe-ran discriminator (Services.probeRan) may
	//     exempt: an id whose probe COMPLETED (the mark is set by probeSource's
	//     LAST action, after the row is persisted or the degraded-row path
	//     completes) keeps the approved-contract 201 even though its row is
	//     absent — the probe ran and legitimately produced no row (its
	//     src_path moved, or the metadata INSERT failed). Every OTHER
	//     confirmed-missing id (probe never ran or never completed) is reported
	//     with a 409.
	//  3. A QUERY FAILURE (the COUNT(*) statement itself failed): an UNKNOWN
	//     readiness state. An id whose row was ALREADY confirmed present is an
	//     INDEPENDENT read failure (finding #7 — a probe that successfully
	//     wrote its row but whose later readiness read failed independently
	//     must NOT return 201 claiming source readiness), so the boundary fails
	//     closed for it. An id whose row was NOT confirmed present keeps the
	//     approved-contract probe-ran exemption (the probe ran and legitimately
	//     produced no row, so the read failure is a consequence of that dropped
	//     row, not an independent unknown).
	missing, present, readErr := h.sourceMetadataMissing(returnedIDs)
	if readErr != nil {
		// A readiness read failed: fail closed for any id whose row was NOT
		// already confirmed present. An id whose row WAS confirmed present is
		// an independent read failure (finding #7) and also fails closed. The
		// approved-contract probe-ran exemption applies ONLY to an id whose row
		// was not confirmed present (the probe ran and legitimately produced
		// no row, so the read failure is a consequence of that dropped row).
		presentSet := make(map[int64]bool, len(present))
		for _, id := range present {
			presentSet[id] = true
		}
		ids := make([]string, 0, len(returnedIDs))
		for _, id := range returnedIDs {
			if presentSet[id] {
				// Confirmed present: the row exists, but a later read failed
				// independently — an independent read failure (finding #7).
				// Fail closed for it.
				ids = append(ids, fmt.Sprint(id))
				continue
			}
			if h.svc.probeHasRan(id) {
				// The probe ran and legitimately produced no row; the read
				// failure is a consequence of that dropped row, not an
				// independent unknown. Keep the approved-contract 201.
				continue
			}
			ids = append(ids, fmt.Sprint(id))
		}
		if len(ids) > 0 {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf(
				"book %s: the source-metadata readiness check failed and could not confirm source metadata; re-save the book to probe its current source (%v)",
				strings.Join(ids, ", "), readErr))
			return
		}
	}
	if len(missing) > 0 {
		ids := make([]string, 0, len(missing))
		for _, id := range missing {
			if !h.svc.probeHasRan(id) {
				ids = append(ids, fmt.Sprint(id))
			}
		}
		if len(ids) > 0 {
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"book %s: the source-metadata probe ended without producing source metadata (its source path changed or its snapshot capture failed); re-save the book to probe its current source",
				strings.Join(ids, ", ")))
			return
		}
	}

	enriched, err := h.enrichBooks(finalized)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("enrich books: %v", err))
		return
	}

	writeJSON(w, http.StatusCreated, CreateBooksResponse{Books: enriched})
}

// probeTarget is one freshly inserted book's slow source pass: the id and
// the stored src_path (the cleaned spelling) the cover + metadata
// extraction reads, plus the resolved probedPath the extraction ACTUALLY
// reads. CreateBooks collects these under the intake lock and probes them
// AFTER the unlock. probedPath exists for the publish guard: the cover
// extraction resolves the stored path's symlinks, and the published
// results belong to the RESOLVED path — if an UpdateBook rewrites the
// stored src_path before the publish, the stored spelling no longer names
// the probed file and the results are discarded (finding R5).
type probeTarget struct {
	id         int64
	srcPath    string
	probedPath string
	// waiterGen is the generation token of the probe-waiter registration
	// this target's probe must close on completion (finding F-13). A
	// probe that registered its own waiter before this target was built
	// carries that registration's generation; an overlapping re-register
	// installs a newer generation, so this probe's completion must not
	// close the newer probe's channel.
	waiterGen uint64
	// coverAtStart is the row's cover_image_url captured when the probe
	// was registered, BEFORE the probe slot wait and source extraction
	// begin. The publish guard in attachSourceCover compares the row's
	// current cover_image_url against this captured value: a cover-only
	// PUT that lands after registration but before the extraction
	// completes would otherwise be overwritten by the stale probe (finding
	// #17 — the capture must happen before the asynchronous probe wait).
	coverAtStart string
}

// intakeRegistration is one resolved intake entry whose probe registration
// (cover-lock + cover capture + probe-waiter registration) runs AFTER the
// intake lock releases (finding #8 — books.go:947). The intake critical
// section resolves the entry's path deduplication and its response id ONLY;
// the cover coordination is deliberately OUT of that section so a PUT that
// holds a book's cover lock during its catalog calls cannot make a re-add
// wait for the cover lock while holding intakeMu (which would block every
// unrelated import, even one that only reuses an already-probed book).
//
// id is the resolved book id; srcPath is the canonical intake spelling the
// dedupe keyed and stored under; probedPath is the symlink-resolved spelling
// the extraction reads; fresh selects registerProbeWaiter (a freshly inserted
// row, finding R10) over tryRegisterProbeWaiter (a reused/survivor row whose
// in-flight probe must not be replaced).
type intakeRegistration struct {
	id         int64
	srcPath    string
	probedPath string
	fresh      bool
}

// registerIntakeProbe runs ONE resolved entry's cover coordination + probe
// registration OUTSIDE the intake lock (finding #8). It returns the probe
// target to run, or nil when no registration was installed (a reused/survivor
// row that already has a snapshot or an in-flight probe — the immediate-reuse
// behavior).
//
// The cover selection is captured under the per-book cover lock TOGETHER with
// the registration (findings #1/#2): the capture and the registration run
// atomically with respect to a cover-only PUT (which takes the same lock), so
// the captured baseline is the cover the operator had at the moment the probe
// was committed to. The cover lock is NEVER held while intakeMu is held: this
// runs after the intake lock releases, so a PUT holding a book's cover lock
// during its catalog calls does not block unrelated imports.
func (h *Handler) registerIntakeProbe(reg intakeRegistration) *probeTarget {
	var coverAtStart string
	var coverUnlock func()
	if h.svc.ProcessingSvc != nil {
		coverUnlock = h.svc.ProcessingSvc.lockBookCover(reg.id)
	}
	if err := h.svc.DB.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = ?", reg.id).Scan(&coverAtStart); err != nil {
		log.Printf("create books: capture cover selection for %d: %v", reg.id, err)
	}
	var waiterGen uint64
	if reg.fresh {
		waiterGen = h.svc.registerProbeWaiter(reg.id)
	} else {
		waiterGen = h.svc.tryRegisterProbeWaiter(reg.id)
	}
	if coverUnlock != nil {
		coverUnlock()
	}
	if waiterGen == 0 {
		return nil
	}
	return &probeTarget{id: reg.id, srcPath: reg.srcPath, probedPath: reg.probedPath, waiterGen: waiterGen, coverAtStart: coverAtStart}
}

// resolveIntakeSrcPath returns the canonical intake spelling the dedupe keys
// and stores under (finding R3): the cleaned path with every symlinked
// directory component resolved.
func resolveIntakeSrcPath(srcPath string) string {
	return resolveSymlinkedDir(filepath.Clean(srcPath))
}

// acquireProbeSlot takes one unit of the shared probe semaphore, creating
// it on first use: a test-built Services (no NewHandler) still gets the
// bound, and the creation happens once under the lock. The wait honors the
// ctx: a request whose batch deadline has expired (or whose client
// canceled) must not occupy a slot the moment one opens — a backlog of
// expired probes would otherwise keep every slot busy with rows whose
// extraction was never going to run (finding R13).
// acquireProbeSlot takes one unit of the shared probe semaphore, creating
// it on first use. It reports whether it TOOK the token: a canceled wait
// (client disconnect, expired request) takes nothing, so the caller must
// not release one it never acquired (finding R13).
func (s *Services) acquireProbeSlot(ctx context.Context) bool {
	s.probeMu.Lock()
	if s.probeSem == nil {
		s.probeSem = make(chan struct{}, intakeProbeConcurrency)
	}
	sem := s.probeSem
	s.probeMu.Unlock()
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// releaseProbeSlot returns one unit to the shared probe semaphore.
func (s *Services) releaseProbeSlot() {
	s.probeMu.Lock()
	sem := s.probeSem
	s.probeMu.Unlock()
	if sem != nil {
		<-sem
	}
}

// probeSlotsFor returns the probe semaphore's capacity: 0 when no probe
// has run yet (the semaphore is created on first acquisition).
func (s *Services) probeSlotsFor() int {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeSem == nil {
		return 0
	}
	return cap(s.probeSem)
}

// probeWaiter is one captured in-flight source pass: the channel the
// request waits on and the registration generation that installed it. The
// generation lets the wait loop detect a REPLACEMENT probe that landed
// after the capture: a captured channel that wakes because a newer
// registration replaced it must keep waiting on the newer probe instead of
// returning before the metadata exists (finding #7).
//
// There is NO "failed" field here: the registry carries NO failure state
// at all. Whether a wake means "metadata ready" is decided at the response
// boundary, where CreateBooks verifies each returned book's
// book_source_metadata row and reports an explicit error for a book whose
// probe never ran.
type probeWaiter struct {
	id  int64
	gen uint64
	ch  chan struct{}
}

// probeWaitersFor returns the wait channels of the given book IDs whose
// source pass is still in flight. A book with no registered waiter (an
// inserted row whose waiter was already closed, or a reused book whose
// probe finished or never ran) is skipped: the 201 must wait for the
// metadata pass, not for a book that is already readable. Each captured
// waiter carries its registration generation so the wait loop can re-check
// the current registration when the channel wakes.
func (s *Services) probeWaitersFor(ids []int64) []probeWaiter {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeWaiters == nil {
		return nil
	}
	waiters := make([]probeWaiter, 0, len(ids))
	for _, id := range ids {
		entry, ok := s.probeWaiters[id]
		if !ok {
			continue
		}
		waiters = append(waiters, probeWaiter{id: id, gen: entry.gen, ch: entry.ch})
	}
	return waiters
}

// currentProbeWaiter returns the CURRENT in-flight registration for a book
// (a replacement probe installed after a capture), or false when the book
// has no live registration (its probe finished, was never registered, or
// failed terminally — failProbeWaiter removes the entry). The wait loop
// uses this to decide whether a captured channel that woke because a
// REPLACEMENT replaced it must keep waiting on the newer probe (finding
// #7): a newer registration means the metadata pass is still in flight,
// so the request must not return before it completes.
func (s *Services) currentProbeWaiter(id int64) (probeWaiter, bool) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	entry, ok := s.probeWaiters[id]
	if !ok {
		return probeWaiter{}, false
	}
	return probeWaiter{id: id, gen: entry.gen, ch: entry.ch}, true
}

// registerProbeWaiter installs a fresh wait channel for an inserted book
// BEFORE the intake lock releases: a re-add that reuses the row always
// finds its waiter, not only one installed when the probe goroutine
// reaches its registration (finding R10 — a batch re-add of B could
// otherwise return 201 before B's source metadata existed). The entry
// carries a fresh generation token (probeWaiterGen + 1) so the probe that
// registered it can close ITS OWN channel and remove the entry only while
// the entry still belongs to it (finding F-13): an overlapping
// re-register for the same book installs a new channel and a new
// generation, and the older probe's completion must not close the newer
// probe's channel or delete its entry. The entry being replaced is
// CLOSED BEFORE the assignment (finding RG-01): a request that captured
// the old channel from probeWaitersFor still waits on it — if the
// replacement merely dropped it, the old channel would never close and
// its waiter would block forever. Closing releases those waiters and
// wakes them; the generation token still keeps the older probe's
// waitProbeDone from touching the NEW entry. The woken waiter re-checks
// the current registration (currentProbeWaiter) and keeps waiting on the
// replacement when one is in flight, so it never returns before the
// replacement's metadata exists (finding #7).
func (s *Services) registerProbeWaiter(id int64) uint64 {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeWaiters == nil {
		s.probeWaiters = make(map[int64]probeWaiterEntry)
	}
	// Close the entry being replaced ONLY when its channel is still open
	// (finding #19): a failed registration already closed its channel in
	// failProbeWaiter, and closing it again here would panic. The entry is
	// still replaced unconditionally — a failed terminal registration must
	// not block a later re-register — but the close is guarded.
	if old, ok := s.probeWaiters[id]; ok && !old.closed {
		old.closed = true
		close(old.ch)
	}
	s.probeWaiterGen++
	s.probeWaiters[id] = probeWaiterEntry{gen: s.probeWaiterGen, ch: make(chan struct{})}
	// A fresh registration is a NEW in-flight probe (finding #6): a probe
	// that already ran for this book no longer counts. Marked here so a
	// registration that ends WITHOUT running its probe (failProbeWaiter)
	// cannot be mistaken for a completed probe by the response boundary.
	delete(s.probeRan, id)
	return s.probeWaiterGen
}

// tryRegisterProbeWaiter atomically checks whether a book has an in-flight
// probe waiter and registers a fresh one ONLY when no waiter exists. The
// check and the registration run under a single probeMu hold, so a
// concurrent request cannot register a probe between the check and the
// registration (finding: the check-then-register race in UpdateBook and
// the fallback-survivor branch). Returns the generation token of the
// installed waiter, or 0 when a waiter already exists (the caller must
// then NOT register a second probe).
func (s *Services) tryRegisterProbeWaiter(id int64) uint64 {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeWaiters == nil {
		s.probeWaiters = make(map[int64]probeWaiterEntry)
	}
	// A book has an ACTIVE waiter only when its entry's channel is still
	// open (finding #19): a failed registration (failProbeWaiter closed the
	// channel, terminal failure) and a completed registration (waitProbeDone
	// closed the channel) are BOTH terminal, so a replacement probe must be
	// able to register. Treating a closed entry as an active waiter would
	// refuse the replacement forever after a probe failure.
	if entry, exists := s.probeWaiters[id]; exists && !entry.closed {
		return 0
	}
	s.probeWaiterGen++
	s.probeWaiters[id] = probeWaiterEntry{gen: s.probeWaiterGen, ch: make(chan struct{})}
	// A fresh registration is a NEW in-flight probe (finding #6): see
	// registerProbeWaiter.
	delete(s.probeRan, id)
	return s.probeWaiterGen
}

// waitProbeDone closes a book's wait channel once its probe completes.
// The probe closes ONLY the channel it registered (identified by the
// entry's generation): an overlapping re-register for the same book
// installed a new channel under a new generation AND closed the entry
// it replaced (finding RG-01 — a captured channel must always close),
// so the older probe leaving the registry entry alone keeps the newer
// probe's waiters asleep (finding F-13). The entry is removed only
// while it still carries the probe's generation, so a newer registration
// is never deleted by an older probe's completion.
func (s *Services) waitProbeDone(id int64, gen uint64) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	entry, ok := s.probeWaiters[id]
	if !ok || entry.gen != gen {
		return
	}
	if !entry.closed {
		entry.closed = true
		close(entry.ch)
	}
	if s.probeWaiters[id].gen == gen {
		delete(s.probeWaiters, id)
	}
}

// markProbeRan records that the book's CURRENT registration's probe has
// COMPLETED (finding #6). The response boundary uses this to distinguish a
// probe that RAN to completion (even if it produced no row for a legitimate
// reason — the src_path moved, or the insert failed) from a probe that
// NEVER RAN or never completed: the boundary reports the latter as an
// explicit error. Marked by probeSource as its LAST action, after the
// metadata row has been written or the degraded-row path completed, so a
// probe that STARTED but has not finished cannot satisfy the readiness
// check: a registration ended without running its probe (failProbeWaiter)
// leaves the book unmarked and the boundary reports the error, and a probe
// that started but whose response reached the boundary before its row was
// persisted is likewise unmarked.
//
// The mark requires the book's CURRENT registration to EXIST AND MATCH gen
// (finding #39): gen is the registration's generation token.
//
//   - a newer generation is registered (an UpdateBook rewrite installed
//     one): the mark is REJECTED — this probe's registration is no longer
//     current, and marking the book as ran would let the boundary treat the
//     current (newer) registration as a probe that ran and return 201 with
//     no metadata;
//   - the registration is ABSENT: the mark is REJECTED. The normal
//     completion path does NOT hit this case — waitProbeDone is DEFERRED in
//     probeSource, so it removes the entry only AFTER probeSource's body
//     (including this mark) has run, leaving the entry present at mark time
//     on completion. An ABSENT entry here means the registration ended
//     WITHOUT completing (failProbeWaiter removed it after a failed
//     registration): the probe never ran, and if the book's source path
//     changed the old probe's guarded metadata write can leave no row, so
//     the boundary would otherwise see probeHasRan=true and return 201.
//
// NOT a failure bit: it is never consumed or cleared by a waiter, and a
// fresh registration clears it (registerProbeWaiter / tryRegisterProbeWaiter).
// Guarded by probeMu.
func (s *Services) markProbeRan(id int64, gen uint64) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	entry, ok := s.probeWaiters[id]
	if !ok || entry.gen != gen {
		// The registration is absent (failProbeWaiter removed it after a
		// failed registration) or a newer generation is registered (an
		// UpdateBook rewrite installed it): this probe's registration is no
		// longer current, so its probe must not be marked as ran for the
		// book's CURRENT registration — the response boundary would treat
		// the current (failed or newer) registration as a probe that ran and
		// return 201 with no metadata.
		return
	}
	if s.probeRan == nil {
		s.probeRan = make(map[int64]bool)
	}
	s.probeRan[id] = true
}

// probeRan reports whether the book's CURRENT registration's probe has
// COMPLETED (finding #6). Read-only: the response boundary consults it
// WITHOUT clearing it, so a concurrent request can never consume or miss
// the signal (the removed terminalProbeFailures bit's three races). Guarded
// by probeMu.
func (s *Services) probeHasRan(id int64) bool {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.probeRan[id]
}

// probeRegistrationCurrent reports whether gen is still the book's CURRENT
// probe-waiter registration (finding #9). A source-path PUT replaces the
// running probe's registration and deletes the metadata; if the PUT then
// fails (a failed people-replace or snapshot capture) it ends the new
// registration WITHOUT probing, but the OLDER probe may still be running and
// reach its metadata write. The write checks only the path (bookStillAtProbedPath),
// so the superseded probe's row would land and intake would accept it even
// though the current registration never produced metadata. markProbeRan
// already rejects a superseded probe's completion MARK on this same
// generation check; this helper lets the metadata WRITE itself reject the
// superseded probe's write BEFORE it lands, so a superseded probe's row is
// never persisted.
//
// The check is: an entry exists for the book AND its generation equals gen.
// A SUPERSEDED probe (a newer generation registered) is rejected; an ABSENT
// entry (failProbeWaiter removed it after a failed registration) is also
// rejected — the current registration ended without probing, so no metadata
// may be written for it. Guarded by probeMu.
func (s *Services) probeRegistrationCurrent(id int64, gen uint64) bool {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	entry, ok := s.probeWaiters[id]
	return ok && entry.gen == gen
}

// failProbeWaiter ends a book's probe waiter WITHOUT running the
// extraction (finding #6/#26). It is the counterpart of waitProbeDone for
// the source-path error paths: the source metadata was deleted before the
// probe ran, and a failed people-replace or snapshot capture (or a probe
// that never completed) ends the waiter WITHOUT producing source metadata.
// Its ONLY job is LIVENESS: release any waiter that captured this entry so
// no handler blocks forever. It records NO persistent failure state — the
// shared terminalProbeFailures bit was removed (finding #30): its consume-
// and-clear shape produced double-consumption, missed checks, and
// non-atomic decision points by construction. Whether the ended registration
// means "metadata ready" is decided ONCE at the response boundary, where
// CreateBooks verifies each returned book's book_source_metadata row and
// reports an explicit error for a book whose probe never ran. The channel is
// closed ONLY while the entry still carries the caller's generation, so a
// newer registration's waiters are never woken by an older failure (finding
// F-13); a replacement registering later still finds the registry empty and
// installs a fresh entry (tryRegisterProbeWaiter treats a removed entry as
// replaceable).
func (s *Services) failProbeWaiter(id int64, gen uint64) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	entry, ok := s.probeWaiters[id]
	if !ok || entry.gen != gen {
		return
	}
	if !entry.closed {
		entry.closed = true
		close(entry.ch)
	}
	if s.probeWaiters[id].gen == gen {
		delete(s.probeWaiters, id)
	}
}

// probeSource runs one inserted book's slow source pass (cover extraction +
// metadata snapshot) OUTSIDE the intake critical section, so a slow batch
// never holds every unrelated import behind the service-wide lock. The
// deadline is the batch wall-clock cap, not just a start gate: an
// extraction begun just before it must not run its full per-book budget
// past it, so the context is bound to it and the probe pass is canceled
// when it expires. Books after the deadline get a degraded row (the row
// contract holds).
func (h *Handler) probeSource(ctx context.Context, target probeTarget, metadataDeadline time.Time) {
	// The book's waiter was registered at INSERT time (registerProbeWaiter),
	// so a re-add that reuses this row always finds it before the intake
	// lock releases (finding R10). Close ONLY this probe's own registered
	// channel when the pass ends: an overlapping re-register for the same
	// book installs a new channel under a newer generation, so closing
	// only target.waiterGen's channel keeps the newer probe's waiters
	// asleep and never deletes its entry (finding F-13).
	defer h.svc.waitProbeDone(target.id, target.waiterGen)
	// The service-wide bound the intake lock once gave every subprocess:
	// concurrent imports with distinct paths must not each start a cover/
	// metadata pass at once. The slot wait honors the ctx (finding R13):
	// a backlog of expired probes must not occupy a slot whose extraction
	// was never going to run — an expired batch (or a canceled request)
	// writes its degraded row and its audit record WITHOUT taking a slot,
	// so a backlog cannot keep every slot busy with dead rows.
	//
	// The wait is bounded by the batch deadline itself (finding: the
	// deadline must apply while waiting): a probe that joins the wait just
	// before the deadline must not occupy a slot past it and start a fresh
	// 30-second extraction. A canceled or deadline-exhausted wait takes
	// nothing, so the degraded path runs WITHOUT releasing a token it
	// never acquired.
	slotCtx, stopSlot := context.WithDeadline(ctx, metadataDeadline)
	acquired := h.svc.acquireProbeSlot(slotCtx)
	stopSlot()
	if acquired {
		defer h.svc.releaseProbeSlot()
	}
	if h.svc.ProbeStarted != nil {
		h.svc.ProbeStarted(target.id)
	}
	if h.svc.ProbeHold != nil {
		<-h.svc.ProbeHold(target.id)
	}
	if !acquired || !time.Now().Before(metadataDeadline) {
		log.Printf("source metadata for book %d: batch budget exhausted, extraction skipped", target.id)
		h.persistSourceMetadata(target.id, audio.DegradedSourceMetadata("batch wall-clock budget exhausted; extraction not run"), target.probedPath, target.waiterGen)
		h.svc.ProcessingSvc.RecordBookAction(target.id, "import", target.srcPath)
		// The probe COMPLETED (finding #6/#39): the degraded-row path wrote
		// its row (or legitimately produced none — the src_path moved), so
		// the response boundary can distinguish a probe that ran (even if it
		// produced no row) from a probe that never ran. The mark is gated on
		// the target's registration generation and requires the registration
		// to still exist: a paused probe resuming after a newer generation
		// was installed does not mark the failed newer registration as ran,
		// and a removed registration (failProbeWaiter) is never marked.
		h.svc.markProbeRan(target.id, target.waiterGen)
		return
	}
	// Intake is the only moment the source is known to exist untouched:
	// read its own art now so Match can show the original cover beside
	// catalog candidates instead of an empty placeholder. The stored and
	// probed path are the SAME spelling (finding 12): a path whose
	// cleaned form differs lexically from its raw form (a symlink before
	// a "..") would otherwise have intake snapshot one file while the
	// stored path identifies another. The publish guard below re-checks
	// the row's CURRENT src_path against the probed spelling (finding
	// R5): a rewrite landing before the publish invalidates the results.
	h.attachSourceCover(ctx, target.id, target.srcPath, target.probedPath, target.coverAtStart)
	extractCtx, cancel := context.WithDeadline(ctx, metadataDeadline)
	snap := h.attachSourceMetadata(extractCtx, target.id, target.srcPath, target.probedPath, target.waiterGen)
	cancel()
	// Re-publish under the row's stored spelling: the guarded statement
	// above binds the probed spelling, and an unchanged symlink
	// (link.m4b → real.m4b) validates the pre-check (EvalSymlinks agrees)
	// yet misses the statement's exact-match WHERE — zero rows land and
	// Match has no source ASIN or author evidence. Re-read the row's
	// current src_path and bind THAT to the same guarded write: the
	// pre-check already proved the stored spelling names the source that
	// was read, and a later rewrite still fails the WHERE.
	h.publishSnapshotUnderStoredPath(target.id, snap, target.probedPath, target.waiterGen)
	h.svc.ProcessingSvc.RecordBookAction(target.id, "import", target.srcPath)
	// The probe COMPLETED (finding #6/#39): the metadata row has been
	// written (or legitimately produced none — the src_path moved, or the
	// insert failed), so the response boundary can distinguish a probe that
	// ran to completion from a probe that never ran or never completed. A
	// probe that started but has not finished (still running, or ended
	// through failProbeWaiter) does NOT satisfy the readiness check. The
	// mark is gated on the target's registration generation and requires the
	// registration to still exist: a paused probe resuming after a newer
	// generation was installed does not mark the failed newer registration
	// as ran, and a removed registration (failProbeWaiter) is never marked.
	h.svc.markProbeRan(target.id, target.waiterGen)
}

// sourceMetadataMissing reports the ids of the given books whose source
// metadata does NOT exist (a confirmed ABSENT book_source_metadata row,
// finding #6) and whether the readiness check could be completed at all.
//
// The result distinguishes THREE cases (finding #40/#7):
//
//   - a CONFIRMED MISSING row (the query succeeded and the count is 0) is a
//     fact about the metadata table: the probe ended without producing a row.
//     This is the case the probe-ran discriminator (Services.probeRan) may
//     exempt at the boundary (an approved-contract 201 when the probe ran and
//     legitimately produced no row — its src_path moved, or the metadata
//     INSERT failed).
//   - a CONFIRMED PRESENT row (the query succeeded and the count is >= 1) is
//     recorded in present: the row exists, so the id is ready.
//   - a QUERY FAILURE (the COUNT(*) statement itself failed) is an UNKNOWN
//     readiness state, NOT a confirmed absence. It says nothing about whether
//     a row exists. The first failure's underlying error is returned so the
//     boundary can decide: an id whose row was ALREADY confirmed present is
//     an INDEPENDENT read failure (finding #7 — a probe that successfully
//     wrote its row but whose later readiness read failed independently must
//     NOT return 201 claiming source readiness), and the boundary fails closed
//     for it; an id whose row was NOT confirmed present keeps the approved-
//     contract probe-ran exemption (the probe ran and legitimately produced no
//     row, so the read failure is a consequence of that dropped row, not an
//     independent unknown).
//
// ONE read-only check with NO shared mutable state: no consume-and-clear bit,
// no consumption race, no ordering dependence on when waiters wake.
func (h *Handler) sourceMetadataMissing(ids []int64) (missing []int64, present []int64, readErr error) {
	for _, id := range ids {
		var count int
		if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?", id).Scan(&count); err != nil {
			log.Printf("source-metadata boundary check for book %d: %v", id, err)
			if readErr == nil {
				readErr = err
			}
			continue
		}
		if count == 0 {
			missing = append(missing, id)
		} else {
			present = append(present, id)
		}
	}
	return missing, present, readErr
}

// bookStillAtProbedPath reports whether the book's CURRENT src_path still
// names the path the probe read: the stored spelling matches the probed
// spelling (raw or cleaned), OR it resolves to the same file through its
// symlinks (an UpdateBook rewrite to a symlinked equivalent names the
// same source). A rewrite to ANOTHER file invalidates the probe results
// (finding R5): the cover and metadata belong to the OLD path. The read
// is a separate statement from the cover/metadata publish, so the two are
// guarded SEPARATELY: attachSourceCover checks under the cover lock (the
// sweep it races is the sweep), and persistSourceMetadata re-validates
// through the atomic statement below (finding R14).
func (h *Handler) bookStillAtProbedPath(bookID int64, probedPath string) bool {
	var current string
	if err := h.svc.DB.QueryRow("SELECT src_path FROM books WHERE id = ?", bookID).Scan(&current); err != nil {
		return false
	}
	return stillAtProbedPath(current, probedPath)
}

// stillAtProbedPath is the path comparison bookStillAtProbedPath runs
// against a loaded src_path: the stored spelling matches the probed
// spelling (raw or cleaned), OR both resolve to the same file through
// their symlinks. persistSourceMetadata's guarded statement re-checks
// the probed spelling EXACTLY, so the symlink branch never decides
// there (a symlinked-equivalent rewrite misses the statement's WHERE);
// the branch serves the symlink-aware comparisons instead — the pre-check
// and cover guard (via bookStillAtProbedPath) and the persist's
// belt-and-braces post-write re-check.
func stillAtProbedPath(current, probedPath string) bool {
	if current == probedPath || filepath.Clean(current) == probedPath {
		return true
	}
	currentResolved, err := filepath.EvalSymlinks(current)
	if err != nil {
		return false
	}
	probedResolved, err := filepath.EvalSymlinks(probedPath)
	if err != nil {
		return false
	}
	return currentResolved == probedResolved
}

// sourceCoverTimeout bounds the ffmpeg run per ingested book: cover art is
// cosmetic and must not hold the intake request open on a slow mount.
const sourceCoverTimeout = 30 * time.Second

// maxSourceMetadataBatchBudget bounds the total wall clock of source
// metadata extraction per intake request: the per-book probe pass is up to
// 60s each, so a large batch on slow storage must not hold intake open.
// Tests may shrink it.
var maxSourceMetadataBatchBudget = 10 * time.Minute

// attachSourceCover extracts the art the source already carries into the
// covers directory and records its served URL on the book. Best-effort:
// sources without art keep the empty placeholder, and an extraction failure
// never fails intake. The publish is guarded: the row's CURRENT src_path
// must still name the probed spelling (or a symlinked equivalent) — an
// UpdateBook rewrite landing before the publish moves the book to another
// source and the art belongs to the OLD path (finding R5). The row's
// CURRENT cover_image_url must ALSO still match the selection captured
// when the probe started: a cover-only PUT (changing cover_image_url but
// not src_path) passes the src_path check, and publishing without this
// guard would overwrite the operator's newer cover (finding #17).
func (h *Handler) attachSourceCover(ctx context.Context, bookID int64, srcPath, probedPath, coverAtStart string) {
	if h.svc.CoverStarted != nil {
		h.svc.CoverStarted(bookID)
	}
	if h.svc.CoversDir == "" || h.svc.FFmpeg == "" {
		return
	}
	name := strconv.FormatInt(bookID, 10) + ".jpg"
	dest := filepath.Join(h.svc.CoversDir, name)
	// Ensure the cover directory EXISTS before staging (finding #11): the
	// configured directory can be removed after startup, and os.CreateTemp
	// below fails when its parent is gone — BEFORE audio.ExtractCover could
	// recreate it (ExtractCover MkdirAll's the destination's parent). Once
	// the directory is gone, every subsequent import would skip covers until
	// an operator recreated it. Recreate it here so staging and extraction
	// always have a writable directory; a creation failure is logged and the
	// cover extraction skipped (best-effort, same as a staging failure).
	if err := os.MkdirAll(h.svc.CoversDir, 0o755); err != nil {
		log.Printf("record source cover for book %d: create cover directory: %v", bookID, err)
		return
	}
	// Stage the extraction in a PRIVATE per-run directory instead of the
	// shared <bookID>.jpg name (F-17): the source-path update and the intake
	// probe can overlap for the same book, and both used to extract directly
	// to the shared name BEFORE taking the cover lock — a stale or failed
	// probe removes that shared filename, so an older probe could overwrite
	// or remove a newer probe's valid cover even though the path check
	// rejects its database write. The extraction writes to a unique staged
	// file; the staged file is published to the shared name ONLY after the
	// source check succeeds, under the cover lock. A failed or stale probe
	// removes its OWN staged file and never touches the shared name.
	staged, err := os.CreateTemp(h.svc.CoversDir, fmt.Sprintf(".%d-source-cover-", bookID))
	if err != nil {
		log.Printf("record source cover for book %d: stage cover: %v", bookID, err)
		return
	}
	stagedPath := staged.Name()
	staged.Close()
	defer os.Remove(stagedPath)
	extractCtx, cancel := context.WithTimeout(ctx, sourceCoverTimeout)
	defer cancel()
	// Read the CAPTURED TARGET (probedPath), not the mutable name: a
	// rewrite of the name to a different target mid-extraction would
	// otherwise open the wrong file while the publish guards compare the
	// captured spelling.
	if err := audio.ExtractCover(extractCtx, h.svc.FFmpeg, probedPath, stagedPath); err != nil {
		if !errors.Is(err, audio.ErrNoCover) {
			log.Printf("extract source cover for book %d: %v", bookID, err)
		}
		return
	}
	// Publish under the per-book cover lock: DeleteBook sweeps the book's
	// cover files while holding the SAME lock, so an UPDATE that ran after
	// the sweep could resurrect the URL of a row the delete just
	// invalidated. The lock serializes the publish against the sweep, and
	// the row's existence AND current src_path are checked UNDER the lock:
	// a row deleted before the lock was acquired publishes nothing, and a
	// row whose src_path was rewritten to another source publishes
	// nothing — both leave the file they just wrote removed.
	var coverUnlock func()
	if h.svc.ProcessingSvc != nil {
		coverUnlock = h.svc.ProcessingSvc.lockBookCover(bookID)
	}
	defer func() {
		if coverUnlock != nil {
			coverUnlock()
		}
	}()
	var exists int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = ?", bookID).Scan(&exists); err != nil {
		log.Printf("record source cover for book %d: check row: %v", bookID, err)
		return
	}
	if exists == 0 {
		return
	}
	if !h.bookStillAtProbedPath(bookID, probedPath) {
		log.Printf("record source cover for book %d: src_path moved before publish; cover kept for the old path only", bookID)
		return
	}
	// The source check succeeded. Now verify the cover selection has NOT
	// changed since the probe started: a cover-only PUT (changing
	// cover_image_url but not src_path) passes the src_path check above,
	// and publishing without this guard would overwrite the operator's
	// newer cover (finding #17). The read runs under the cover lock, so a
	// concurrent PUT cannot interleave between the check and the publish.
	var currentCover string
	if err := h.svc.DB.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = ?", bookID).Scan(&currentCover); err != nil {
		log.Printf("record source cover for book %d: re-check cover selection: %v", bookID, err)
		return
	}
	if currentCover != coverAtStart {
		log.Printf("record source cover for book %d: cover_image_url changed before publish; probe cover discarded", bookID)
		return
	}
	// The source and cover checks succeeded: publish the staged cover to the
	// shared name. The rename is bound to the cover lock, so a concurrent
	// sweep or another probe cannot interleave between the check and the
	// publish.
	if err := os.Rename(stagedPath, dest); err != nil {
		log.Printf("record source cover for book %d: publish cover: %v", bookID, err)
		return
	}
	if _, err := h.svc.DB.Exec(
		"UPDATE books SET cover_image_url = ?, updated_at = datetime('now') WHERE id = ?",
		"/covers/"+name, bookID,
	); err != nil {
		log.Printf("record source cover for book %d: %v", bookID, err)
		os.Remove(dest)
	}
}

// attachSourceMetadata reads the source's own tags, IDs, and durations and
// persists an independent per-book snapshot. Every outcome writes a row
// (including ffprobe-missing hosts, which persist a degraded row with
// explicit error states); an INSERT failure never fails intake. The
// persist is guarded: the row's CURRENT src_path must still name the
// probed spelling (or a symlinked equivalent) — an UpdateBook rewrite
// landing before the persist moves the book to another source and the
// snapshot belongs to the OLD path (finding R5).
//
// It returns the snapshot it produced (nil only when nothing was read),
// so the caller can re-publish the SAME snapshot under the row's stored
// spelling when the guarded statement's exact-match WHERE rejects the
// probed spelling — an unchanged symlink link.m4b → real.m4b validates
// the pre-check (EvalSymlinks agrees) yet misses the WHERE and would
// otherwise leave Match with no source ASIN or author evidence (finding:
// unchanged symlink sources persist their metadata).
func (h *Handler) attachSourceMetadata(ctx context.Context, bookID int64, srcPath, probedPath string, probeGen uint64) *audio.SourceMetadata {
	// Fast path: an indexed folder's snapshot is already stored in the
	// source index — reuse it and skip the ffprobe pass entirely. Gated on
	// the LIVE flag: after a toggle-off the rows survive, so the live
	// probe runs until the index is re-enabled. Best effort: any
	// lookup/decode/staleness failure falls through to the live probe.
	if h.svc.IndexSvc != nil && h.svc.IndexSvc.Enabled() {
		if snap := h.storedIndexMetadata(srcPath); snap != nil {
			log.Printf("attach source metadata for book %d: reusing indexed snapshot for %s", bookID, srcPath)
			h.persistSourceMetadata(bookID, snap, probedPath, probeGen)
			return snap
		}
	}
	var snap *audio.SourceMetadata
	var err error
	if h.svc.FFprobe == "" {
		snap = audio.DegradedSourceMetadata("ffprobe binary unavailable; extraction not run")
	} else {
		// Read the CAPTURED TARGET (probedPath), not the mutable name:
		// intake recorded probedPath as the spelling the guards validate,
		// and a rewrite of the name to a different target mid-extraction
		// would otherwise read the wrong file while the publish guards
		// compare the captured spelling. srcName stays the source's
		// identity (the ASIN filename fallback and naming evidence).
		snap, err = audio.ExtractSourceMetadata(ctx, h.svc.FFprobe, srcPath, probedPath, "unknown", nil, nil)
		if err != nil || snap == nil {
			log.Printf("extract source metadata for book %d: %v", bookID, err)
			snap = audio.DegradedSourceMetadata(fmt.Sprintf("extraction failed: %v", err))
		}
	}
	h.persistSourceMetadata(bookID, snap, probedPath, probeGen)
	return snap
}

// storedIndexMetadata returns the index's stored snapshot for srcPath when
// one exists, is a complete extraction (the only kind intake may claim
// fields from), and is FRESH: the row's size/modtime change signals match
// a current os.Stat of the source. For a directory the gate ALSO requires
// every stored child row below it to still match a live stat: a dir's own
// mtime moves only on entry add/remove directly under it, so a child
// rewritten in place (same name, same entry set) is invisible to the dir's
// own signals and the unchanged-folder fast path would otherwise claim
// pre-rewrite title/author/ASIN/duration. It ALSO requires every file named
// in the stored folder snapshot's Files list to have a stored row under the
// directory: a walk truncated by the depth or entry cap records no rows for
// the omitted entries, so a complete-looking payload written by an earlier
// untruncated scan can name files the index never stored, and a rewrite of
// such a file advances neither the dir's own signals nor any stored child
// row. Nil — and thus a live probe — on any miss, decode failure,
// incomplete (degraded) snapshot, a payload-named file lacking a stored
// row, or a source that changed (in-place rewrite, mtime bump, child
// rewrite, child deletion) since the last scan. The lookup key is
// canonicalized the same way the index stores paths so non-canonical
// caller paths (trailing separators, ./ segments, relative forms) still
// hit the row.
func (h *Handler) storedIndexMetadata(srcPath string) *audio.SourceMetadata {
	// Index rows are stored under the SYMLINK-RESOLVED root (the scan
	// resolves the configured input dir, and every walked path hangs off
	// the resolved form). An intake path under a symlinked root is LEXICAL,
	// so a direct lookup by canonicalRoot misses every row for such a root
	// and every intake falls through to a live ffprobe. Rebase the lookup
	// (and the descendant freshness queries below) onto the resolved root
	// the same way listIndexedChildren does; when the root is not a symlink
	// the two forms are equal and the rebase is a no-op.
	stored := canonicalRoot(srcPath)
	// The resolved root comes from the index service (it owns the scan-root
	// resolution); the lexical root from the config. Without either there is
	// no resolved root to rebase onto and the canonical form is the lookup.
	if h.svc.IndexSvc != nil && h.svc.Config != nil {
		if root := h.svc.IndexSvc.CurrentRoot(); root != "" {
			if lexicalRoot := canonicalRoot(h.svc.Config.Config().Directories.InputDir); lexicalRoot != "" && lexicalRoot != root {
				switch {
				case stored == lexicalRoot:
					stored = root
				case strings.HasPrefix(stored, indexChildPrefix(lexicalRoot)):
					stored = rebaseUnder(stored, lexicalRoot, root)
				}
			}
		}
	}
	var payload, modtime, rowType string
	var size int64
	if err := h.svc.DB.QueryRow(`SELECT payload, size, modtime, type FROM source_index WHERE path = ?`,
		stored).Scan(&payload, &size, &modtime, &rowType); err != nil {
		return nil
	}
	info, err := os.Stat(srcPath)
	if err != nil || info.Size() != size ||
		info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z") != modtime {
		return nil // source missing, or changed since the last scan
	}
	// Type is part of freshness: a directory replaced in place by a file of
	// the SAME size and mtime (or the reverse) matches the two signals
	// above, and the current info.IsDir() checks would then classify the
	// STORED folder snapshot as a file snapshot (or keep a folder snapshot
	// for a file). Compare the stored entry's type with the current one and
	// force a re-probe on a mismatch.
	storedDir := rowType == "dir"
	if storedDir != info.IsDir() {
		return nil // the source's kind changed since the last scan
	}
	if info.IsDir() && !h.indexedChildrenFresh(stored) {
		return nil // a stored descendant changed in place; the dir's own signals can't see it
	}
	var snap audio.SourceMetadata
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		log.Printf("stored index metadata for %s: decode: %v", srcPath, err)
		return nil
	}
	if info.IsDir() && !h.folderPayloadFilesStored(stored, snap.Files) {
		return nil // a payload-named file has no stored row: its scan was cap-truncated
	}
	if !sourceMetadataComplete(&snap) {
		return nil
	}
	return &snap
}

// indexedChildrenFresh mirrors classify's dirDirty pass for the intake
// gate: it reports whether every stored index row BELOW dirPath (the
// directory's full descendant set, since a dir's own mtime moves only on
// entry add/remove directly under it) still matches a current os.Stat.
// Any missing child, size/modtime mismatch, or lookup failure returns
// false — the caller then falls through to the live probe. The file path
// never consults this gate: a file row's own signals are the source of
// truth for a file source.
func (h *Handler) indexedChildrenFresh(dirPath string) bool {
	rows, err := h.svc.DB.Query(`SELECT path, size, modtime, type FROM source_index WHERE path LIKE ? ESCAPE '\'`,
		likeEscape(indexChildPrefix(dirPath))+"%")
	if err != nil {
		log.Printf("stored index metadata children for %s: query: %v", dirPath, err)
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var childPath, childModtime, childType string
		var childSize int64
		if err := rows.Scan(&childPath, &childSize, &childModtime, &childType); err != nil {
			log.Printf("stored index metadata children for %s: scan: %v", childPath, err)
			return false
		}
		info, err := os.Stat(childPath)
		if err != nil {
			return false // child missing
		}
		// The type is part of the freshness signal: a same-size/mtime
		// file-to-dir (or dir-to-file) replacement would otherwise reuse
		// the stale metadata.
		if (childType == "dir") != info.IsDir() || info.Size() != childSize ||
			info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z") != childModtime {
			return false // child re-typed, rewritten in place, or mtime-bumped
		}
	}
	return rows.Err() == nil
}

// folderPayloadFilesStored reports whether every file named in a stored
// folder snapshot's Files list has a stored source_index row under dirPath.
// A depth-cap or entry-cap walk truncation stores no rows for the entries
// it skipped, so a complete-looking payload can outlive its own scan's
// coverage: a rewrite of a payload-named file without a stored row advances
// neither the directory's own signals nor any stored child row (the
// child check above has nothing to compare), and the unchanged-folder fast
// path would claim stale title/author/ASIN/duration. The check is bounded
// to the payload's file list — it never walks the filesystem: a file that
// EXISTS without a row (depth-cap omission) is the hazard, a file that is
// gone is caught by the directory's own mtime signal. The match is against
// the EXACT indexed child paths (dirPath + basename), not basenames: the
// payload's discovery is immediate (one directory level), and a nested file
// with the same basename as a direct child the walk omitted at its entry
// cap must not satisfy the omitted child (a basename match made the omitted
// file look stored). A folder snapshot from a truncated pass is incomplete
// (Truncated/Degraded) and is rejected by sourceMetadataComplete, so this
// check only ever sees a complete payload: there is no completeness marker
// to gate on separately — if a truncated payload reached here, the
// completeness check would also reject it. Any query/scan failure returns
// false: the live probe.
func (h *Handler) folderPayloadFilesStored(dirPath string, files []audio.SourceFile) bool {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.File != "" {
			paths = append(paths, indexChildPrefix(dirPath)+f.File)
		}
	}
	if len(paths) == 0 {
		return true
	}
	rows, err := h.svc.DB.Query(`SELECT path FROM source_index WHERE path IN (`+placeholders(len(paths))+`)`,
		toArgs(paths)...)
	if err != nil {
		log.Printf("stored index metadata payload files for %s: query: %v", dirPath, err)
		return false
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			log.Printf("stored index metadata payload files for %s: scan: %v", dirPath, err)
			return false
		}
		found++
	}
	return found == len(paths) && rows.Err() == nil
}

// persistSourceMetadata writes one book's snapshot row; failures are
// log-only so the row never fails intake. The write is guarded by
// probedPath: the row's src_path must still name the probed spelling
// (or a symlinked equivalent) — a rewrite landing before the persist
// moves the book to another source and the snapshot belongs to the OLD
// path (finding R5). The check is ATOMIC with the publish (finding R14):
// the guarded write is one statement —
//
//	INSERT ... SELECT ... WHERE id = ? AND src_path = ? ... DO UPDATE
//
// — so a rewrite landing between the row's last load and this write is
// re-read by SQLite and the snapshot publishes only under the still
// stored path. The pre-check (bookStillAtProbedPath) keeps the common
// moved case off the write; the statement's own guard is the atomicity.
// probedPath "" writes unguarded.
//
// probeGen is the generation token of the probe-waiter registration this
// write belongs to (finding #9). A source-path PUT replaces the running
// probe's registration and deletes the metadata; if the PUT then fails it
// ends the new registration WITHOUT probing, but the OLDER probe may still
// be running and reach this write. The path guard alone does not reject the
// superseded probe's write (the row's src_path may still name the probed
// spelling), so the write checks the generation: when probeGen is non-zero
// and the book's CURRENT registration is no longer probeGen (a newer
// generation registered, or the registration was removed), the write is
// REJECTED before it lands — a superseded probe's row is never persisted and
// intake cannot accept it. probeGen 0 means "no registration evidence"
// (a non-probe caller) and skips the check.
func (h *Handler) persistSourceMetadata(bookID int64, snap *audio.SourceMetadata, probedPath string, probeGen uint64) {
	if probeGen != 0 && !h.svc.probeRegistrationCurrent(bookID, probeGen) {
		log.Printf("persist source metadata for book %d: probe registration %d superseded or ended; snapshot rejected", bookID, probeGen)
		return
	}
	unguarded := probedPath == ""
	if !unguarded && !h.bookStillAtProbedPath(bookID, probedPath) {
		log.Printf("persist source metadata for book %d: src_path moved before persist; snapshot kept for the old path only", bookID)
		return
	}
	payload, marshalErr := json.Marshal(snap)
	if marshalErr != nil {
		log.Printf("marshal source metadata for book %d: %v", bookID, marshalErr)
		return
	}
	if unguarded {
		if _, insertErr := h.svc.DB.Exec(
			"INSERT INTO book_source_metadata (book_id, payload) VALUES (?, ?)",
			bookID, payload,
		); insertErr != nil {
			log.Printf("persist source metadata for book %d: %v", bookID, insertErr)
		}
		return
	}
	// The guarded statement re-checks the row's CURRENT src_path inside
	// the write: the INSERT..SELECT's WHERE (id = ? AND src_path = the
	// probed spelling) admits only a row that still names the probed
	// spelling EXACTLY. A row whose src_path changed to ANOTHER path (or
	// was deleted) fails the WHERE: the upsert is a no-op and the
	// snapshot never lands under the moved book.
	const guardedQuery = `INSERT INTO book_source_metadata (book_id, payload)
		SELECT ?, ?
		WHERE EXISTS (SELECT 1 FROM books WHERE id = ? AND src_path = ?)
		ON CONFLICT(book_id) DO UPDATE SET payload = excluded.payload`
	if _, err := h.svc.DB.Exec(guardedQuery, bookID, payload, bookID, probedPath); err != nil {
		log.Printf("persist source metadata for book %d: %v", bookID, err)
		return
	}
	// belt-and-braces: the guarded statement above admits the PROBED
	// spelling EXACTLY, so it lands only for a row whose src_path MATCHES
	// probedPath — a row rewritten to a SYMLINKED equivalent (EvalSymlinks
	// agrees it names the same file) misses the statement's WHERE and
	// keeps the old-path snapshot unpersisted. This re-check re-runs the
	// symlink-aware comparison the pre-check ran against the row the
	// statement left behind: it re-reads and re-validates, but it cannot
	// un-write the statement (a landed snapshot stays landed, a rejected
	// one was never written), so it is a guard against a regression in
	// the statement's WHERE, not a second decider.
	var current string
	if err := h.svc.DB.QueryRow("SELECT src_path FROM books WHERE id = ?", bookID).Scan(&current); err != nil {
		log.Printf("persist source metadata for book %d: verify current path: %v", bookID, err)
		return
	}
	if !stillAtProbedPath(current, probedPath) {
		log.Printf("persist source metadata for book %d: src_path moved before persist; snapshot kept for the old path only", bookID)
		return
	}
}

// publishSnapshotUnderStoredPath re-publishes an extraction's snapshot
// under the row's CURRENT stored spelling (finding: unchanged symlink
// sources). persistSourceMetadata's guarded statement binds the PROBED
// spelling, and an unchanged symlink row (link.m4b → real.m4b) validates
// the pre-check (EvalSymlinks agrees) yet misses the statement's
// exact-match WHERE — zero rows land and Match has no source ASIN or
// author evidence. This variant re-reads the row's current src_path and
// binds THAT to the same guarded write: the pre-check already proved the
// stored spelling names the source that was read, and a later rewrite
// still fails the WHERE.
func (h *Handler) publishSnapshotUnderStoredPath(bookID int64, snap *audio.SourceMetadata, probedPath string, probeGen uint64) {
	if snap == nil {
		return
	}
	var current string
	if err := h.svc.DB.QueryRow("SELECT src_path FROM books WHERE id = ?", bookID).Scan(&current); err != nil {
		log.Printf("persist source metadata for book %d: read stored path: %v", bookID, err)
		return
	}
	if current == "" || current == probedPath {
		return // the row vanished, or the guarded statement already landed it
	}
	// The stored spelling must still name the source that was read. The
	// symlink-aware comparison decides; a rewrite to ANOTHER file leaves
	// the snapshot unpersisted (the old-path result).
	if !stillAtProbedPath(current, probedPath) {
		log.Printf("persist source metadata for book %d: src_path moved before persist; snapshot kept for the old path only", bookID)
		return
	}
	h.persistSourceMetadata(bookID, snap, current, probeGen)
}

// audioExtensions are the containers a single-file source may use. Only these
// suffixes are stripped when deriving a title: a period anywhere else in a
// name (author initials like "Ursula K. Le Guin", "Vol. 2", "Dr.") is part of
// the title, not an extension.
var audioExtensions = map[string]bool{
	".mp3":  true,
	".m4a":  true,
	".m4b":  true,
	".mp4":  true,
	".aac":  true,
	".ogg":  true,
	".oga":  true,
	".opus": true,
	".flac": true,
	".wav":  true,
	".wma":  true,
	".mka":  true,
}

// trailingASINBracket matches an Audible ASIN in a trailing bracket pair,
// e.g. "Warlock [B0FSN4SLRG]" or "Warlock {B0FSN4SLRG}". It is applied to the
// raw basename, before separator normalization, so it only drops a token that
// audio.findASINs also extracts from that same raw name: the derived title
// never discards an identifier the snapshot did not capture.
var trailingASINBracket = regexp.MustCompile(`(?i)\s*(?:\[\s*B[A-Z0-9]{9}\s*\]|\{\s*B[A-Z0-9]{9}\s*\})\s*$`)

func deriveTitle(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); audioExtensions[strings.ToLower(ext)] {
		base = strings.TrimSuffix(base, ext)
	}
	// Strip the ASIN bracket before separators are normalized: replacing "_"
	// or "-" first could turn a token findASINs rejects into one this pattern
	// accepts, dropping an identifier the snapshot never stored. Trailing
	// padding is trimmed first so a valid bracket stays end-anchored when only
	// characters that normalization discards follow it
	// ("Warlock [B0FSN4SLRG]_").
	base = strings.TrimRightFunc(base, func(r rune) bool {
		return r == '_' || r == '.' || r == '-' || unicode.IsSpace(r)
	})
	base = trailingASINBracket.ReplaceAllString(base, "")
	name := strings.ReplaceAll(base, "_", " ")
	name = strings.ReplaceAll(name, ".", " ")
	name = strings.ReplaceAll(name, "-", " ")
	// Collapse the whitespace left behind by those separators.
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = "Untitled"
	}
	return titleCase(name)
}

// titleCase uppercases the first letter of each whitespace-separated word and
// leaves the rest of the word untouched. strings.Title is deprecated and also
// capitalizes after apostrophes ("Kane's" -> "Kane'S"), which mangles
// contractions in source filenames.
func titleCase(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	startOfWord := true
	for _, r := range name {
		if startOfWord {
			r = unicode.ToUpper(r)
		}
		b.WriteRune(r)
		startOfWord = unicode.IsSpace(r)
	}
	return b.String()
}

// replacePeople replaces the people for the roles PRESENT in the request.
// A nil list means "not provided" and leaves that role's existing rows
// untouched: the old delete-both-roles-then-insert shape wiped narrators
// whenever a metadata update supplied only authors (finding: F11).
// Delete + insert run in one transaction so a partial write cannot leave
// the book with a half-replaced role.
func replacePeople(db *sql.DB, bookID int64, authors, narrators []PersonUpdate) error {
	replaceRoles := make([]string, 0, 2)
	if authors != nil {
		replaceRoles = append(replaceRoles, "author")
	}
	if narrators != nil {
		replaceRoles = append(replaceRoles, "narrator")
	}
	if len(replaceRoles) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin people transaction: %w", err)
	}
	defer tx.Rollback() // safe to call after Commit

	// Delete only the roles being replaced; the other role's rows survive.
	placeholders := strings.Repeat("?,", len(replaceRoles))
	placeholders = strings.TrimSuffix(placeholders, ",")
	delArgs := make([]any, 0, len(replaceRoles)+1)
	delArgs = append(delArgs, bookID)
	for _, role := range replaceRoles {
		delArgs = append(delArgs, role)
	}
	if _, err := tx.Exec(
		"DELETE FROM people WHERE book_id = ? AND role IN ("+placeholders+")",
		delArgs...,
	); err != nil {
		return fmt.Errorf("delete people: %w", err)
	}

	insert, err := tx.Prepare(
		"INSERT INTO people (book_id, name, role, audiobookdb_person_id, created_at) VALUES (?, ?, ?, ?, datetime('now'))",
	)
	if err != nil {
		return fmt.Errorf("prepare people insert: %w", err)
	}
	defer insert.Close()

	add := func(role string, list []PersonUpdate) error {
		for _, p := range list {
			if strings.TrimSpace(p.Name) == "" {
				continue
			}
			var adbID sql.NullString
			if p.AudiobookdbPersonID != nil {
				adbID = sql.NullString{String: *p.AudiobookdbPersonID, Valid: true}
			}
			if _, err := insert.Exec(bookID, p.Name, role, adbID); err != nil {
				return err
			}
		}
		return nil
	}
	if authors != nil {
		if err := add("author", authors); err != nil {
			return fmt.Errorf("insert authors: %w", err)
		}
	}
	if narrators != nil {
		if err := add("narrator", narrators); err != nil {
			return fmt.Errorf("insert narrators: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit people transaction: %w", err)
	}
	return nil
}

// DeleteBook handles DELETE /api/books/:id, deleting the book and cascading people.
// A book with a queued or running processing job is refused with 409: the
// worker holds the book's row only loosely (processing_jobs.book_id is ON
// DELETE SET NULL), so deleting it would leave the job running against a
// record that no longer exists.
func (h *Handler) DeleteBook(w http.ResponseWriter, r *http.Request) {
	id := chiURLParam(r, "id")
	bookID := parseInt64Param(id)
	if bookID == -1 {
		writeError(w, http.StatusBadRequest, "invalid book ID")
		return
	}

	// Verify the book exists before deleting
	_, err := h.getBook(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("get book: %v", err))
		return
	}

	// Count rather than list: the refusal only needs to state that the book
	// is busy, and a table-read failure must fail closed (never delete a
	// book whose job state could not be established).
	activeJobs, err := h.activeJobCount(bookID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("check active jobs: %v", err))
		return
	}
	if activeJobs > 0 {
		writeError(w, http.StatusConflict, busyBookMessage(bookID, activeJobs, "deleting"))
		return
	}

	// The delete and the cover sweep run under the SAME per-book lock a
	// capture's write+prune and the enqueue's snapshot read hold
	// (lockBookCover). Without it, an in-flight capture can be waiting on
	// its catalog request while the row is deleted and the sweep runs; when
	// the capture resumes it writes a NEW cover for the now-deleted book
	// and then fails to store its snapshot, leaving exactly the orphan this
	// sweep is meant to prevent. Holding the lock across delete+sweep makes
	// a capture either finish (its cover is swept) or start after (it finds
	// no row and stores nothing).
	unlock := h.svc.ProcessingSvc.lockBookCover(bookID)
	defer unlock()

	// The delete repeats the job check inside the statement: a job queued
	// between the count above and this Exec must not be orphaned either.
	res, err := h.svc.DB.Exec(
		"DELETE FROM books WHERE id = ? AND NOT EXISTS (SELECT 1 FROM processing_jobs WHERE book_id = ? AND status IN (?, ?))",
		bookID, bookID, jobStatusQueued, jobStatusRunning,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("delete book: %v", err))
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Either the job appeared in the race window or the book vanished.
		// Re-count so the caller gets the actionable refusal rather than a
		// silent 204. The re-check is authoritative: a failed count fails
		// closed, because reporting success for a row that may still exist
		// would make the caller prune a book it did not delete.
		remaining, err := h.activeJobCount(bookID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("check active jobs after delete: %v", err))
			return
		}
		if remaining > 0 {
			writeError(w, http.StatusConflict, busyBookMessage(bookID, remaining, "deleting"))
			return
		}
		// No active job blocks it, so a surviving row means the book still
		// exists (a job went terminal between the guard and the DELETE).
		// Never answer 204 for a book that was not deleted.
		var exists int
		if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = ?", bookID).Scan(&exists); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("confirm book deletion: %v", err))
			return
		}
		if exists > 0 {
			// The row survived while no job blocked it: a job reached the
			// queue between the re-count and the statement. Report the
			// conflict rather than deleting without knowing who owns it.
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"book %d was not deleted; a processing job was queued concurrently — retry once it is visible", bookID))
			return
		}
	}

	// Every cover class the book owns is keyed by book ID; leaving any
	// behind would leak an orphan (the per-book sweeps — override prune,
	// snapshot prune — are unreachable once the book row is gone, so the
	// deletion is the only thing that reclaims them).
	if h.svc.CoversDir != "" {
		h.removeBookOwnedCovers(bookID)
	}

	w.WriteHeader(http.StatusNoContent)
}

// removeBookOwnedCovers best-effort removes every cover file this book's id
// owns: the legacy extracted cover (<id>.jpg), the override assets
// (ovr-<id>-*.jpg), and the snapshot captures (<id>-<unixnano>.jpg plus the
// legacy <id>-snapshot.jpg). Runs only after the active-job guard, so no
// queued/running job can still reference a file being removed.
func (h *Handler) removeBookOwnedCovers(bookID int64) {
	id := strconv.FormatInt(bookID, 10)
	legacy := id + ".jpg"
	legacySnapshot := id + "-snapshot.jpg"
	overridePrefix := "ovr-" + id + "-"
	entries, err := os.ReadDir(h.svc.CoversDir)
	if err != nil {
		log.Printf("delete book %d: read covers dir: %v (skipping cover cleanup)", bookID, err)
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// The snapshot class is <id>-<digits>.jpg; require the dot and all
		// digits after it so a sibling book's <idX>-... files never match.
		isSnapshot := name == legacySnapshot ||
			(strings.HasPrefix(name, id+"-") && strings.HasSuffix(name, ".jpg") && name != legacy)
		if !isSnapshot && name != legacy && !strings.HasPrefix(name, overridePrefix) {
			continue
		}
		if isSnapshot && name != legacySnapshot {
			suffix := name[len(id)+1 : len(name)-len(".jpg")]
			if !allDigitsLen(suffix) {
				continue
			}
		}
		if err := os.Remove(filepath.Join(h.svc.CoversDir, name)); err != nil && !os.IsNotExist(err) {
			log.Printf("delete book %d: remove cover %s: %v", bookID, name, err)
		}
	}
}

// activeJobCount returns the number of queued or running processing jobs
// for a book.
func (h *Handler) activeJobCount(bookID int64) (int, error) {
	var activeJobs int
	err := h.svc.DB.QueryRow(
		"SELECT COUNT(*) FROM processing_jobs WHERE book_id = ? AND status IN (?, ?)",
		bookID, jobStatusQueued, jobStatusRunning,
	).Scan(&activeJobs)
	return activeJobs, err
}

// busyBookMessage is the refusal's operator-facing text: it names the
// remedy, since the client cannot cancel the job from the current flow.
func busyBookMessage(bookID int64, activeJobs int, operation string) string {
	return fmt.Sprintf(
		"book %d has %d queued or running processing job(s); cancel them before %s",
		bookID, activeJobs, operation)
}

// getBook returns a single book by ID, or nil if not found.
func (h *Handler) getBook(id int64) (*models.Book, error) {
	rows, err := h.svc.DB.Query(
		"SELECT id, title, asin, audiobookdb_book_id, audiobookdb_release_id, description, release_date, series, publisher, language, runtime_length_minutes, format_type, src_path, dest_path, status, status_message, cover_image_url, created_at, updated_at, upstream_override FROM books WHERE id = ?",
		id,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	books, err := scanBooks(rows)
	if err != nil {
		return nil, err
	}
	if len(books) == 0 {
		return nil, nil
	}
	return &books[0], nil
}

// getPeopleByBookID returns all people associated with a book.
func (h *Handler) getPeopleByBookID(bookID int64) ([]models.Person, error) {
	rows, err := h.svc.DB.Query(
		"SELECT id, book_id, name, role, audiobookdb_person_id, created_at FROM people WHERE book_id = ?",
		bookID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var people []models.Person
	for rows.Next() {
		var p models.Person
		var audiobookdbPersonID sql.NullString
		err := rows.Scan(&p.ID, &p.BookID, &p.Name, &p.Role, &audiobookdbPersonID, &p.CreatedAt)
		if err != nil {
			return nil, err
		}
		p.AudiobookdbPersonID = audiobookdbPersonID
		people = append(people, p)
	}
	return people, rows.Err()
}

// srcPathIndex is the per-request historical-path mapping the queue dedupe
// reads: one load of (id, src_path) for the whole batch, updated as entries
// are inserted so a later entry in the same batch still reuses the row.
// The index stores every row under its CANONICAL path spelling (findSrcKey:
// cleaned with symlinked directory components resolved), and the lookup
// matches the incoming entry's canonical spelling against it — a historical
// row saved with an uncleaned or symlinked spelling still matches a re-add
// that sends the cleaned (or symlinked) form. The comparison is done in Go
// because the SQL driver has no filepath function. found is false when no
// row matches. The FIRST matching row wins (the map keeps the lowest id,
// the order the rows load in), so a pre-existing duplicate is never
// replaced by a newer one.
type srcPathIndex struct {
	// byKey maps a canonical path spelling to its first (lowest) id.
	byKey map[string]int64
}

// loadSrcPathIndex builds the index from the current books rows.
func (h *Handler) loadSrcPathIndex() (*srcPathIndex, error) {
	rows, err := h.svc.DB.Query("SELECT id, src_path FROM books ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := &srcPathIndex{byKey: map[string]int64{}}
	for rows.Next() {
		var id int64
		// F-18: the schema allows SQL NULL in books.src_path (a legacy
		// column the schema's DEFAULT does not make NOT NULL). Scanning
		// into a plain string would fail the whole scan on one unrelated
		// NULL row and return 500 for every import. Scan into a nullable
		// value and SKIP NULL rows: they carry no source path to dedupe
		// against, and no supported write path produces one (the schema
		// default is '' and every INSERT supplies a value), so skipping is
		// the safe, reachable behavior.
		var stored sql.NullString
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, err
		}
		if !stored.Valid {
			continue
		}
		key := findSrcKey(stored.String)
		if _, exists := index.byKey[key]; !exists {
			index.byKey[key] = id
		}
	}
	return index, rows.Err()
}

// lookup returns the existing book id for the incoming entry's canonical
// path spelling, or false when no row matches.
func (ix *srcPathIndex) lookup(canonicalSrc string) (int64, bool) {
	if id, ok := ix.byKey[canonicalSrc]; ok {
		return id, true
	}
	return 0, false
}

// add records an inserted book so a later entry in the same batch (or a
// later request reusing the index) matches the fresh row.
func (ix *srcPathIndex) add(canonicalSrc string, id int64) {
	if _, exists := ix.byKey[canonicalSrc]; !exists {
		ix.byKey[canonicalSrc] = id
	}
}

// remove drops a vanished row so a fresh insert is not shadowed by its
// stale id.
func (ix *srcPathIndex) remove(canonicalSrc string) {
	delete(ix.byKey, canonicalSrc)
}

// resolveSymlinkedDir returns the cleaned path with every SYMLINKED
// DIRECTORY component resolved: Clean first (so ".." components collapse
// lexically), then the longest existing ancestor directory of the result
// is EvalSymlinks'd and the remaining components are appended. Clean
// collapses ".." BEFORE the symlinked components are seen, so a path whose
// ".." crosses a symlinked directory ("real/other/../book.m4b") resolves to
// a different file than the lexical spelling; resolving the directory
// portion makes the two spellings agree on the canonical file. The
// basename is NEVER resolved (a symlinked filename stays the entry's own
// name). An unresolvable ancestor leaves the path unchanged.
func resolveSymlinkedDir(clean string) string {
	dir := filepath.Dir(clean)
	if dir == "." || dir == clean {
		// No directory component (or a root): nothing to resolve.
		return clean
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
		return filepath.Join(resolved, filepath.Base(clean))
	}
	return clean
}

// findSrcKey is the canonical path spelling the dedupe keys and stores
// under: filepath.Clean then the symlinked-directory resolution above.
func findSrcKey(p string) string {
	return resolveSymlinkedDir(filepath.Clean(p))
}

// sameSrcPath reports whether a stored src_path still names the incoming
// entry's canonical path. An UpdateBook rewrite of the row's src_path
// between the index load and the lookup makes the snapshot stale; this
// revalidation keeps the dedupe from reusing the moved row for the entry's
// path.
func sameSrcPath(stored, canonicalSrc string) bool {
	return findSrcKey(stored) == canonicalSrc
}

// bookStatusPending is the only status an existing row at the entry's
// path is REUSED for: a completed or failed row keeps its history, and a
// re-add of the same path starts a fresh pending row (finding R4).
const bookStatusPending = "pending"

// lookupSurvivingBook queries the books table for the LOWEST surviving row
// whose src_path matches the entry's canonical path AND is still a pending
// source (a completed/failed duplicate at the same path is history, not a
// reuse — finding R4) and returns the row IT checked. The selection and
// the returned row are ONE database snapshot: the cursor's own row values
// (id, src_path, status) are the version checked AND the version returned
// — no second query. A separate full-row re-read by getBook would race a
// concurrent UpdateBook rewrite: it hand-backs a LATER row version whose
// path is revalidated, while the checked version's status could have gone
// completed/failed in between without a path change — the caller would
// reuse the finished history row instead of finding another pending match
// or inserting one (finding R15). The revalidation below re-checks the
// row's path against the cursor's OWN selection (finding R11), so the
// rewrite shape the hook simulates still skips the moved row. The DB is
// the source of truth for surviving rows, so a duplicate row that outlives
// the index mapping is still found. The caller consumes the survivor's ID
// only; nothing else in the request needs the full row.
func (h *Handler) lookupSurvivingBook(canonicalSrc string) (*models.Book, bool, error) {
	if h.svc.SurvivorRewriteHook != nil {
		// The hook simulates the WAL rewrite landing between the cursor's
		// selection and the revalidation; it runs BEFORE the cursor opens
		// (a shared-cache DB cannot write while a read cursor is open), so
		// the cursor's read sees the REWRITTEN row — the version the
		// fallback compares and returns.
		h.svc.SurvivorRewriteHook(canonicalSrc)
	}
	rows, err := h.svc.DB.Query("SELECT id, src_path, status FROM books ORDER BY id")
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var status string
		// F-18: the same NULL-safety rule as loadSrcPathIndex — the schema
		// allows SQL NULL in books.src_path, so scan into a nullable value
		// and skip NULL rows (they carry no source path to compare).
		var stored sql.NullString
		if err := rows.Scan(&id, &stored, &status); err != nil {
			return nil, false, err
		}
		if !stored.Valid || status != bookStatusPending || !sameSrcPath(stored.String, canonicalSrc) {
			continue
		}
		// The RETURNED row IS the cursor's own checked row (finding R15):
		// a worker that finished the book between the selection and this
		// return never touched its path, and the pre-fix second query
		// would have returned the COMPLETED row as a live survivor. The
		// path was compared against the entry's canonical spelling ABOVE,
		// so a rewrite landing before the cursor's read makes the moved
		// row fail sameSrcPath and skip here (finding R11 — the
		// pre-fix shape revalidated the row's path in a SECOND query).
		return &models.Book{ID: id, SrcPath: stored.String, Status: status}, true, nil
	}
	return nil, false, rows.Err()
}

// scanBooks reads rows from a book query and returns a slice of books.
func scanBooks(rows *sql.Rows) ([]models.Book, error) {
	var books []models.Book
	for rows.Next() {
		var b models.Book
		var asin, audiobookdbBookID, audiobookdbReleaseID sql.NullString
		var upstreamOverride sql.NullInt64
		err := rows.Scan(
			&b.ID, &b.Title, &asin, &audiobookdbBookID, &audiobookdbReleaseID,
			&b.Description, &b.ReleaseDate, &b.Series, &b.Publisher, &b.Language,
			&b.RuntimeLengthMinutes, &b.FormatType, &b.SrcPath, &b.DestPath,
			&b.Status, &b.StatusMessage, &b.CoverImageURL, &b.CreatedAt, &b.UpdatedAt,
			&upstreamOverride,
		)
		if err != nil {
			return nil, err
		}
		b.ASIN = asin
		b.AudiobookdbBookID = audiobookdbBookID
		b.AudiobookdbReleaseID = audiobookdbReleaseID
		if upstreamOverride.Valid {
			value := upstreamOverride.Int64 != 0
			b.UpstreamOverride = &value
		}
		books = append(books, b)
	}
	return books, rows.Err()
}

// enrichBooks attaches authors and narrators to each book in the list.
func (h *Handler) enrichBooks(books []models.Book) ([]models.BookWithPeople, error) {
	if len(books) == 0 {
		return []models.BookWithPeople{}, nil
	}

	// One placeholder per book, bound with the IDs: the same idiom the
	// source-ASIN projection uses.
	placeholders := make([]string, len(books))
	args := make([]any, len(books))
	for i, b := range books {
		placeholders[i] = "?"
		args[i] = b.ID
	}
	query := "SELECT id, book_id, name, role, audiobookdb_person_id, created_at FROM people WHERE book_id IN (" +
		strings.Join(placeholders, ",") + ")"

	rows, err := h.svc.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Group people by book ID
	peopleByBook := make(map[int64][]models.Person)
	for rows.Next() {
		var p models.Person
		var audiobookdbPersonID sql.NullString
		err := rows.Scan(&p.ID, &p.BookID, &p.Name, &p.Role, &audiobookdbPersonID, &p.CreatedAt)
		if err != nil {
			return nil, err
		}
		p.AudiobookdbPersonID = audiobookdbPersonID
		peopleByBook[p.BookID] = append(peopleByBook[p.BookID], p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Build enriched books
	result := make([]models.BookWithPeople, 0, len(books))
	for _, b := range books {
		people := peopleByBook[b.ID]
		result = append(result, models.BookWithPeople{
			Book:      b,
			Authors:   filterPeople(people, "author"),
			Narrators: filterPeople(people, "narrator"),
		})
	}
	return result, nil
}

// filterPeople returns the subset of people matching the given role.
func filterPeople(people []models.Person, role string) []models.Person {
	result := make([]models.Person, 0)
	for _, p := range people {
		if p.Role == role {
			result = append(result, p)
		}
	}
	return result
}

// parseInt64Param converts a string to int64, returning -1 on error. The
// ENTIRE segment must be a base-10 integer: fmt.Sscanf would accept an
// integer prefix ("17oops" -> 17) and delete the wrong book, so a strict
// parse rejects any trailing non-numeric content.
func parseInt64Param(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return -1
	}
	return n
}
