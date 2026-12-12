package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/go-chi/chi/v5"
)

// JobFileForSuppliedTest is a minimal engine job for the wire-contract
// tests: the input_supplied payload is what under test, so every other
// field is inert.
func JobFileForSuppliedTest() audio.JobFile {
	return audio.JobFile{
		SchemaVersion: audio.JobSchemaVersion,
		Inputs:        []string{"/tmp/x/a.m4b"},
		OutputRoot:    "/tmp/unused",
		PathFormat:    "{author}/{title}",
	}
}

// doUpdateBook drives PUT /api/books/{id} with the given request and returns
// the recorded response.
func doUpdateBook(t *testing.T, h *Handler, bookID int64, req UpdateBookRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	id := strconv.FormatInt(bookID, 10)
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, id)
	r := httptest.NewRequest("PUT", "/api/books/"+id, bytes.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.UpdateBook(w, r)
	return w
}

// seedSnapshotBook inserts a catalog-linked book row, its ordered people,
// and a pre-existing capture row with known catalog content.
func seedSnapshotBook(t *testing.T, h *Handler, bookID int64, adbBookID, existingCover string) {
	t.Helper()
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (?, 'Seed Book', 'matched', ?, '5')",
		bookID, adbBookID,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		"INSERT INTO people (book_id, name, role) VALUES (?, 'First Author', 'author'), (?, 'Second Author', 'author'), (?, 'The Narrator', 'narrator')",
		bookID, bookID, bookID,
	); err != nil {
		t.Fatalf("seed people: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, genres, cover_file, chapters, captured_at)
		 VALUES (?, ?, '5', 'Seed Book', '["First Author","Second Author"]', '["The Narrator"]',
		   '["Mystery","Drama"]', ?, '[{"title":"Ch 1","start_millis":0,"duration_millis":60000}]', datetime("now"))`,
		bookID, adbBookID, existingCover,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}
}

// ptrStr is the tests' *string helper for optional request fields.
func ptrStr(s string) *string { return &s }

// mustFile reports whether path exists, with the error for the failure case.
func mustFile(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, err
	}
	return err == nil, err
}

// TestCaptureSnapshotCatalogDownRetainsCatalogContent pins the documented
// degradation: with the catalog unreachable, a metadata save still succeeds,
// the row is refreshed with the NEW local fields, and the previously captured
// catalog content (genres/chapters/cover) is retained, not silently lost.
func TestCaptureSnapshotCatalogDownRetainsCatalogContent(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // nothing listens here
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	seedSnapshotBook(t, h, 1, "42", "1-old.jpg")

	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != http.StatusOK {
		t.Fatalf("catalog-down save = %d; want 200 (degradation is not a failure)", w.Code)
	}

	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Title != "Edited Title" {
		t.Errorf("title = %q; want the refreshed local field", s.Title)
	}
	if len(s.Genres) != 2 || s.Genres[0] != "Mystery" {
		t.Errorf("genres = %v; want the previously captured catalog content retained", s.Genres)
	}
	if len(s.Chapters) != 1 || s.Chapters[0].Title != "Ch 1" {
		t.Errorf("chapters = %+v; want the previously captured catalog content retained", s.Chapters)
	}
	if s.CoverFile != "1-old.jpg" {
		t.Errorf("cover = %q; want the previously captured cover retained", s.CoverFile)
	}
}

// TestCaptureSnapshotCaptureSpecificCoverName pins the capture-specific
// immutable cover filename: a capture writes a NEW <bookID>-<nano>.jpg
// reference (never the previous capture's file, so a later capture cannot
// overwrite or delete what a queued job's snapshot names), and pruning
// retires only the legacy shared name, never the active capture's file.
func TestCaptureSnapshotCaptureSpecificCoverName(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down: no download
	h.svc.AudiobookDB = av
	covers := t.TempDir()
	h.svc.CoversDir = covers
	seedSnapshotBook(t, h, 1, "42", "1-111.jpg")
	for _, name := range []string{"1-111.jpg", "1-snapshot.jpg"} {
		if err := os.WriteFile(filepath.Join(covers, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed cover %s: %v", name, err)
		}
	}

	// The legacy shared name is pruned on an upsert for a book with no
	// active job; the active (capture-specific) file is never removed.
	h.pruneSupersededCovers(1, &BookSnapshot{BookID: 1, CoverFile: "1-111.jpg"})
	if ok, _ := mustFile(filepath.Join(covers, "1-111.jpg")); !ok {
		t.Fatalf("active cover file removed by pruning")
	}
	if ok, _ := mustFile(filepath.Join(covers, "1-snapshot.jpg")); ok {
		t.Fatalf("legacy shared cover file (1-snapshot.jpg) must be pruned once superseded")
	}

	// A degraded (catalog-down) re-capture must not touch the referenced
	// file at all: the row keeps it, the file survives.
	putCode, _ := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Again")}).Code, ""
	if putCode != http.StatusOK {
		t.Fatalf("catalog-down re-capture save = %d; want 200", putCode)
	}
	if ok, _ := mustFile(filepath.Join(covers, "1-111.jpg")); !ok {
		t.Fatalf("referenced cover file vanished after a capture")
	}

	// storeCoverForBook names captures uniquely: two captures of the same
	// book produce different filenames, so a later capture can never write
	// over (or delete on failure) an earlier capture's file. It takes the
	// SELECTED artwork's URL (the persisted cover_image_url), not a Book:
	// an empty URL is the no-cover case.
	n1, ok1 := h.storeCoverForBook(t.Context(), 1, &BookSnapshot{BookID: 1}, "") // no cover: fail path
	if ok1 || n1 != "" {
		t.Fatalf("no-cover store = (%q, %v); want (false, \"\")", n1, ok1)
	}
	// A failing download with a cover present must remove only its own new
	// file; the referenced one stays.
	if _, ok := h.storeCoverForBook(t.Context(), 1, &BookSnapshot{BookID: 1}, "http://127.0.0.1:1/x.jpg"); ok {
		t.Fatalf("loopback cover download must fail the capture, not write a file")
	}
	if ok, _ := mustFile(filepath.Join(covers, "1-111.jpg")); !ok {
		t.Fatalf("referenced cover file removed by a failed later capture")
	}
}

// TestCaptureSnapshotDegradedRetentionChangesRelease pins identity-scoped
// degraded retention: when the saved selection changes the RELEASE (same
// book) and the catalog is down, the old release's chapters must NOT survive
// (a re-match to a new release starts chapter-empty); the book-level genres
// and cover DO survive (same book).
func TestCaptureSnapshotDegradedRetentionChangesRelease(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	seedSnapshotBook(t, h, 1, "42", "1-old.jpg") // existing row: release '5'

	w := doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbReleaseID: ptrStr("9")})
	if w.Code != http.StatusOK {
		t.Fatalf("catalog-down release re-match = %d; want 200 (degradation is not a failure)", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ADBReleaseID != "9" {
		t.Fatalf("release = %q; want 9", s.ADBReleaseID)
	}
	if len(s.Chapters) != 0 {
		t.Errorf("chapters = %+v; want EMPTY (release changed, chapter details unavailable)", s.Chapters)
	}
	if len(s.Genres) != 2 || s.Genres[0] != "Mystery" {
		t.Errorf("genres = %v; want the book-level genres retained (same book)", s.Genres)
	}
	if s.CoverFile != "1-old.jpg" {
		t.Errorf("cover = %q; want the book-level cover retained (same book)", s.CoverFile)
	}
}

// TestCaptureSnapshotDegradedRetentionChangesBook pins the book-level scope:
// when the saved selection re-matches to a DIFFERENT AudiobookDB book (or
// unlinks) and the catalog is down, the previous book's genres, cover, and
// chapters must all start empty — none of it belongs to the new selection.
func TestCaptureSnapshotDegradedRetentionChangesBook(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	seedSnapshotBook(t, h, 1, "42", "1-old.jpg")

	// Re-match to a different book.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbBookID: ptrStr("43")})
	if w.Code != http.StatusOK {
		t.Fatalf("catalog-down book re-match = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ADBBookID != "43" {
		t.Fatalf("book id = %q; want 43", s.ADBBookID)
	}
	if len(s.Genres) != 0 {
		t.Errorf("genres = %v; want EMPTY (previous book's content must not leak into the new selection)", s.Genres)
	}
	if s.CoverFile != "" {
		t.Errorf("cover = %q; want EMPTY (previous book's artwork)", s.CoverFile)
	}
	if len(s.Chapters) != 0 {
		t.Errorf("chapters = %+v; want EMPTY (previous selection's chapters)", s.Chapters)
	}

	// Unlink to no catalog link: same rules, empty book id.
	w = doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbBookID: ptrStr(""), AudiobookdbReleaseID: ptrStr("")})
	if w.Code != http.StatusOK {
		t.Fatalf("catalog-down unlink = %d; want 200", w.Code)
	}
	s, err = h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ADBBookID != "" {
		t.Errorf("book id = %q; want empty after unlink", s.ADBBookID)
	}
	if len(s.Genres) != 0 || s.CoverFile != "" || len(s.Chapters) != 0 {
		t.Errorf("genres/cover/chapters = %v/%q/%+v; want all empty after unlink with catalog down", s.Genres, s.CoverFile, s.Chapters)
	}
}

// TestPruneSupersededCoversKeepsActiveJobReference pins the per-file pruning
// guard: a cover file that an ACTIVE (queued/running) job's queued snapshot
// names is kept even when the current snapshot has moved on to a new file,
// while an orphan file referenced by no live snapshot is pruned. This is
// what makes capture-vs-enqueue race-safe: by the time a job's row exists it
// is counted, so its named file can never be pruned out from under it.
func TestPruneSupersededCoversKeepsActiveJobReference(t *testing.T) {
	h := newTestHandler(t)
	covers := t.TempDir()
	h.svc.CoversDir = covers
	// The active job references 1-500.jpg; an orphan 1-200.jpg is left over
	// from an earlier capture and is referenced by nothing.
	for _, name := range []string{"1-500.jpg", "1-200.jpg"} {
		if err := os.WriteFile(filepath.Join(covers, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed cover %s: %v", name, err)
		}
	}
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status) VALUES (1, 'B', 'matched')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// A queued job whose snapshot names 1-500.jpg (jobArgs → snapshotJSON →
	// BookSnapshot.cover_file shape).
	jobArgs := `{"snapshot":{"snapshot":{"cover_file":"1-500.jpg"}}}`
	if _, err := h.svc.DB.Exec(
		"INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status) VALUES ('j1', 1, ?, 'queued')", jobArgs,
	); err != nil {
		t.Fatalf("seed active job: %v", err)
	}
	// Current snapshot has moved on to 1-999.jpg.
	h.pruneSupersededCovers(1, &BookSnapshot{BookID: 1, CoverFile: "1-999.jpg"})
	if ok, _ := mustFile(filepath.Join(covers, "1-500.jpg")); !ok {
		t.Fatalf("cover file referenced by an active job's snapshot was pruned")
	}
	if ok, _ := mustFile(filepath.Join(covers, "1-200.jpg")); ok {
		t.Fatalf("orphan cover file (no live reference) must be pruned")
	}
}

// TestPruneSupersededCoversOnlyThisBook pins that pruning is scoped to THIS
// book's snapshot-cover files: the covers directory is shared, so source
// covers ("<bookID>.jpg", attachSourceCover), other books' snapshot covers,
// and other books' source covers must all survive one book's prune — only
// that book's own unreferenced snapshot covers are removed.
func TestPruneSupersededCoversOnlyThisBook(t *testing.T) {
	h := newTestHandler(t)
	covers := t.TempDir()
	h.svc.CoversDir = covers
	// Book 1: current capture 1-999.jpg, an orphan capture 1-500.jpg, and a
	// legacy 1-snapshot.jpg. Also present: book 1's SOURCE cover 1.jpg, and
	// book 2's source cover 2.jpg and snapshot cover 2-777.jpg.
	for _, name := range []string{"1-999.jpg", "1-500.jpg", "1-snapshot.jpg", "1.jpg", "2.jpg", "2-777.jpg"} {
		if err := os.WriteFile(filepath.Join(covers, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	h.pruneSupersededCovers(1, &BookSnapshot{BookID: 1, CoverFile: "1-999.jpg"})
	for _, gone := range []string{"1-500.jpg", "1-snapshot.jpg"} {
		if ok, _ := mustFile(filepath.Join(covers, gone)); ok {
			t.Errorf("book 1's unreferenced snapshot cover %q must be pruned", gone)
		}
	}
	for _, kept := range []string{"1-999.jpg", "1.jpg", "2.jpg", "2-777.jpg"} {
		if ok, _ := mustFile(filepath.Join(covers, kept)); !ok {
			t.Errorf("cover %q must survive book 1's prune (it is not one of its snapshot covers)", kept)
		}
	}
}

// TestPruneSupersededCoversPrunesOrphanDespiteActiveJob pins that the active-
// job guard is per FILE, not a book-wide skip: a legacy orphan the active job's
// snapshot does not name is still pruned (the old "skip the whole book" guard
// would have left it forever).
func TestPruneSupersededCoversPrunesOrphanDespiteActiveJob(t *testing.T) {
	h := newTestHandler(t)
	covers := t.TempDir()
	h.svc.CoversDir = covers
	legacy := fmt.Sprintf("%d-snapshot.jpg", 1)
	if err := os.WriteFile(filepath.Join(covers, legacy), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed legacy cover: %v", err)
	}
	if _, err := h.svc.DB.Exec("INSERT INTO books (id, title, status) VALUES (1, 'B', 'matched')"); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// A queued job whose stored args carry NO snapshot (legacy shape, no cover
	// reference).
	if _, err := h.svc.DB.Exec(
		"INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status) VALUES ('j1', 1, '{}', 'queued')",
	); err != nil {
		t.Fatalf("seed active job: %v", err)
	}
	h.pruneSupersededCovers(1, &BookSnapshot{BookID: 1, CoverFile: "1-999.jpg"})
	if ok, _ := mustFile(filepath.Join(covers, legacy)); ok {
		t.Fatalf("legacy orphan cover must be pruned even while an active job exists (guard is per-file)")
	}
}

// TestCaptureSnapshotRetainsReleaseSubtitleOnReleaseFailure pins the
// degraded-capture contract for the subtitle: with an unchanged selection,
// the previously captured RELEASE subtitle is restored up front, so a
// GetBook-success/GetRelease-failure refresh must KEEP it — the book
// fallback only applies when no retained value belongs to that selection.
func TestCaptureSnapshotRetainsReleaseSubtitleOnReleaseFailure(t *testing.T) {
	h := newTestHandler(t)

	// Catalog: /books/42 succeeds with a book-level subtitle; /releases/5
	// FAILS, so the release-specific subtitle cannot be re-established.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/books/42":
			fmt.Fprint(w, `{"id":"42","title":"Seed Book","subtitle":"Book Sub"}`)
		case "/releases/5":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"release detail exploded"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	// Seed the catalog-linked book and a capture that already holds the
	// release-specific subtitle ("Release Sub") for the SAME selection
	// (book 42, release 5).
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, subtitle, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]', 'Release Sub', '[]', '', '[]', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	// Unchanged selection: the release id stays '5', so the retained
	// release subtitle belongs to this selection.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d; want 200", w.Code)
	}

	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Subtitle != "Release Sub" {
		t.Fatalf("subtitle = %q; want the retained release subtitle \"Release Sub\" (a release-detail failure must not replace it with the book fallback)", s.Subtitle)
	}
	if s.Title != "Edited Title" {
		t.Errorf("title = %q; want the refreshed local field", s.Title)
	}
}

// TestCaptureSnapshotRetainsReleaseSubtitleOnEmptyRelease pins the companion
// case: the release fetch SUCCEEDS but the release carries no subtitle of
// its own. The book-level subtitle must not then overwrite the retained
// release-specific subtitle — only the release's OWN subtitle (or nothing
// retained) reaches the book fallback.
func TestCaptureSnapshotRetainsReleaseSubtitleOnEmptyRelease(t *testing.T) {
	h := newTestHandler(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/books/42":
			fmt.Fprint(w, `{"id":"42","title":"Seed Book","subtitle":"Book Sub"}`)
		case "/releases/5":
			fmt.Fprint(w, `{"id":"5","title":"Seed Book"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, subtitle, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]', 'Release Sub', '[]', '', '[]', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d; want 200", w.Code)
	}

	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Subtitle != "Release Sub" {
		t.Fatalf("subtitle = %q; want the retained release subtitle \"Release Sub\" (a release that carries no subtitle of its own must not trigger the book fallback over a retained value)", s.Subtitle)
	}
}

// TestLoadSnapshotGenrelessBookNormalizesNull pins the wire contract for a
// catalog book with NO genres: the capture stores the empty list as JSON
// null, and the load MUST normalize it to an empty (non-nil) slice so the
// snapshot's string[] contract holds — a null genres payload crashed the
// metadata editor (snap.genres.join) with a SvelteKit 500 for genreless
// books.
func TestLoadSnapshotGenrelessBookNormalizesNull(t *testing.T) {
	h := newTestHandler(t)

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// genres stored as the literal JSON null: a genreless catalog book.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '["First Author"]', '["The Narrator"]',
		   'null', '', 'null', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	// The shared load normalizes null to []: a nil slice would serialize
	// back to null and break the consumer contract.
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Genres == nil {
		t.Fatalf("genres = nil; want an empty (non-nil) slice for a genreless book")
	}
	if len(s.Genres) != 0 {
		t.Errorf("genres = %v; want empty", s.Genres)
	}

	// The editor endpoint must serve the same normalized shape: the
	// response's snapshot.genres is [] in the wire JSON, never null.
	state := getOverrideState(t, h, 1)
	if state.Snapshot == nil {
		t.Fatalf("snapshot = nil; want the captured snapshot")
	}
	if state.Snapshot.Genres == nil {
		t.Errorf("response snapshot.genres = null on the wire; want [] (the editor joins it)")
	}
	if state.Effective == nil {
		t.Fatalf("effective = nil; want the effective snapshot")
	}
	if state.Effective.Genres == nil {
		t.Errorf("response effective.genres = null on the wire; want []")
	}
	var wire struct {
		Snapshot struct {
			Genres []string `json:"genres"`
		} `json:"snapshot"`
		Effective struct {
			Genres []string `json:"genres"`
		} `json:"effective"`
	}
	req := routeReq(t, "GET", "/api/books/1/metadata", 1, nil)
	w := httptest.NewRecorder()
	h.GetBookMetadata(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET metadata = %d; want 200 — %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode wire: %v", err)
	}
	if wire.Snapshot.Genres == nil {
		t.Errorf("wire snapshot.genres = null; want []")
	}
	if wire.Effective.Genres == nil {
		t.Errorf("wire effective.genres = null; want []")
	}
}

// TestCaptureAndEnqueueSerializePerBook pins the CF-10 per-book lock: an
// enqueue (the snapshot read→insert in QueueJob) must not interleave with a
// capture (snapshot write + prune) for the same book. The test holds the
// capture's lock across the whole critical section and asserts the
// concurrent enqueue for the same book stays blocked until the capture
// releases it. A regression that removes or narrows the lock lets the
// enqueue read the snapshot in the gap, so the "blocked while held"
// assertion fails.
func TestCaptureAndEnqueueSerializePerBook(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status) VALUES (1, 'Lock Book', 'matched')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, h.svc.DB, 1)
	h.svc.CoversDir = t.TempDir()

	// The hook takes the real per-book lock, then holds it past the
	// capture's upsert+prune: lockAcquired fires once the capture owns the
	// lock, and release lets the capture's deferred unlock proceed. While
	// the capture holds the lock, an enqueue for the same book must block.
	// Only the FIRST lock caller (the capture) gets a blocking unlock; the
	// enqueue's unlock is a pass-through, so it can never dead-lock on
	// release.
	lockAcquired := make(chan struct{})
	release := make(chan struct{})
	var n atomic.Int32
	svc.bookCoverLockFn = func(bookID int64) func() {
		unlock := svc.lockBookCoverDirect(bookID)
		first := n.Add(1) == 1
		if first {
			close(lockAcquired)
		}
		return func() {
			if first {
				<-release
			}
			unlock()
		}
	}
	t.Cleanup(func() { svc.bookCoverLockFn = nil })

	// Start the capture; it takes the lock, runs the snapshot write+prune,
	// then blocks on release before unlocking.
	capDone := make(chan struct{})
	go func() {
		defer close(capDone)
		_, _ = h.captureSnapshot(context.Background(), 1, false)
	}()
	select {
	case <-lockAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not take the per-book lock within 2s")
	}

	enqDone := make(chan struct{})
	var enqErr error
	go func() {
		defer close(enqDone)
		_, enqErr = svc.QueueJob(context.Background(), 1, []string{"/x/a.m4b"}, queueDestination{}, "")
	}()

	// The enqueue must NOT complete while the capture holds the lock.
	select {
	case <-enqDone:
		t.Fatal("enqueue completed while the capture held the per-book lock; the lock does not serialize capture and enqueue")
	case <-time.After(300 * time.Millisecond):
	}

	// Release the capture's lock; the enqueue must then complete.
	close(release)
	<-capDone
	select {
	case <-enqDone:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue did not complete after the capture released the lock")
	}
	if enqErr != nil {
		t.Fatalf("enqueue after capture = %v; want success", enqErr)
	}
}

// TestUpdateBookHoldsLockAcrossWriteAndCapture pins the UpdateBook lock
// contract the capture-and-enqueue test covers for captureSnapshot alone:
// the per-book lock must span the book+people writes AND the re-capture,
// so a concurrent QueueJob (snapshot read→insert) for the same book cannot
// observe the pre-update row. The test drives the REAL UpdateBook handler
// (not captureSnapshot directly): a regression that narrows the lock to
// just the write, or releases it before the capture, lets the enqueue read
// the snapshot in the gap, so the "blocked while held" assertion fails.
func TestUpdateBookHoldsLockAcrossWriteAndCapture(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status) VALUES (1, 'Pre-Update Book', 'matched')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, h.svc.DB, 1)
	h.svc.CoversDir = t.TempDir()

	// The hook takes the real per-book lock, then holds it past the
	// update's write+capture: lockAcquired fires once the update owns the
	// lock, and release lets its unlock proceed. While the update holds
	// the lock, an enqueue for the same book must block (so it cannot
	// read the pre-update snapshot).
	lockAcquired := make(chan struct{})
	release := make(chan struct{})
	var n atomic.Int32
	svc.bookCoverLockFn = func(bookID int64) func() {
		unlock := svc.lockBookCoverDirect(bookID)
		first := n.Add(1) == 1
		if first {
			close(lockAcquired)
		}
		return func() {
			if first {
				<-release
			}
			unlock()
		}
	}
	t.Cleanup(func() { svc.bookCoverLockFn = nil })

	// Start the update; it takes the lock, runs the book write + capture,
	// then blocks on release before unlocking.
	updDone := make(chan struct{})
	var updCode int
	go func() {
		defer close(updDone)
		updCode = doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Post-Update Book")}).Code
	}()
	select {
	case <-lockAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("UpdateBook did not take the per-book lock within 2s")
	}

	enqDone := make(chan struct{})
	var enqErr error
	go func() {
		defer close(enqDone)
		_, enqErr = svc.QueueJob(context.Background(), 1, []string{"/x/a.m4b"}, queueDestination{}, "")
	}()

	// The enqueue must NOT complete while the update holds the lock.
	select {
	case <-enqDone:
		t.Fatal("enqueue completed while UpdateBook held the per-book lock; the lock does not span the write and the capture")
	case <-time.After(300 * time.Millisecond):
	}

	// Release the update's lock; both must then complete.
	close(release)
	<-updDone
	if updCode != http.StatusOK {
		t.Fatalf("UpdateBook = %d; want 200", updCode)
	}
	select {
	case <-enqDone:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue did not complete after UpdateBook released the lock")
	}
	if enqErr != nil {
		t.Fatalf("enqueue after update = %v; want success", enqErr)
	}
	// The re-capture ran under the lock: the snapshot row the enqueue
	// reads is the POST-update one, never the pre-update row.
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s == nil || s.Title != "Post-Update Book" {
		t.Fatalf("snapshot title = %q; want the post-update value (the capture must run under the lock)", s.Title)
	}
}

// TestUpdateBookSelectionReadRunsUnderLock pins the load-bearing half of the
// UpdateBook lock contract the write/capture test cannot see on its own: the
// current-selection read (the book/release/asin query that computes
// selectionChanged and decides what the ASIN write clears) must run UNDER the
// per-book lock, not before it.
//
// The test distinguishes the two orders directly. It holds the per-book lock
// from the test side FIRST, so a handler that reads-under-lock must block
// before it can read the row, while a handler that reads-before-lock would
// read the SEED row and only then block. While the handler is provably
// blocked (its lock acquisition is pending), the test commits a "writer that
// ran just before the update acquired the lock": it changes the release and
// asin. After the lock is released:
//   - the fixed order reads the CHANGED row (release 9 vs requested 5) →
//     selectionChanged → clears the ASIN; the snapshot and books.asin end
//     empty and the stored release is the requested 5.
//   - the old order read the SEED row (release 5 == requested 5) → no
//     selection change → the ASIN is preserved (B0STALE), so the assertion
//     below fails.
func TestUpdateBookSelectionReadRunsUnderLock(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, asin, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', 'B0OLD', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, h.svc.DB, 1)
	h.svc.CoversDir = t.TempDir()
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av

	// Hold the per-book lock from the test side so the handler's
	// lockBookCover blocks. bookCoverLockFn signals the moment the handler
	// REACHES the lock — BEFORE the mutex call blocks — so the test can
	// commit the row change while the handler is guaranteed to be parked at
	// the lock (not before it has even gotten there). The handler's read
	// only runs after the test releases its lock, i.e. strictly after the
	// change.
	var atLock atomic.Bool
	svc.bookCoverLockFn = func(bookID int64) func() {
		atLock.Store(true) // the handler is about to block on the mutex
		unlock := svc.lockBookCoverDirect(bookID)
		return unlock
	}
	t.Cleanup(func() { svc.bookCoverLockFn = nil })

	// The test owns the lock first; release it exactly once (the deferred
	// guard makes a t.Fatal on the way down a no-op second unlock).
	rawTestUnlock := svc.lockBookCoverDirect(1)
	var testReleased atomic.Bool
	testUnlock := func() {
		if testReleased.CompareAndSwap(false, true) {
			rawTestUnlock()
		}
	}
	defer testUnlock()

	// Request release "5" (the SEED value) with no ASIN. A read-before-lock
	// handler sees release 5 == requested 5 → no selection change → preserves
	// the asin. A read-under-lock handler sees the row the test writes below.
	updDone := make(chan struct{})
	var updCode int
	go func() {
		defer close(updDone)
		updCode = doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbReleaseID: ptrStr("5")}).Code
	}()
	// Wait until the handler is provably at the lock (not a fixed sleep:
	// the hook fires the instant the handler enters lock acquisition, before
	// the mutex call blocks).
	deadline := time.Now().Add(2 * time.Second)
	for !atLock.Load() {
		if time.Now().After(deadline) {
			t.Fatal("UpdateBook did not reach the per-book lock within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A committed writer that ran just before the update acquired the lock:
	// change the release and asin while the handler is blocked.
	if _, err := h.svc.DB.Exec(
		"UPDATE books SET audiobookdb_release_id = '9', asin = 'B0STALE' WHERE id = 1",
	); err != nil {
		t.Fatalf("writer update: %v", err)
	}

	// Release the test's lock; the handler proceeds and (fixed order) reads
	// the changed row.
	testUnlock()
	<-updDone
	if updCode != http.StatusOK {
		t.Fatalf("UpdateBook = %d; want 200", updCode)
	}

	// The fixed read saw release 9 vs requested 5 → selectionChanged → it
	// cleared the ASIN and wrote release 5. The old read (release 5 == 5)
	// would have preserved B0STALE.
	var asin, release string
	if err := h.svc.DB.QueryRow(
		"SELECT asin, audiobookdb_release_id FROM books WHERE id = 1",
	).Scan(&asin, &release); err != nil {
		t.Fatalf("read book: %v", err)
	}
	if asin != "" {
		t.Errorf("books.asin = %q; want '' (the read under the lock saw the selection change and cleared it)", asin)
	}
	if release != "5" {
		t.Errorf("books.audiobookdb_release_id = %q; want 5 (the requested value)", release)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ASIN != "" {
		t.Errorf("snapshot asin = %q; want '' (the read under the lock saw the selection change and cleared it)", s.ASIN)
	}
}

// TestSnapshotASINExplicitStore pins the explicit-capture rule: a Match
// save (or update) that names an ASIN stores it in the snapshot, and the
// books.asin column is never a backfill source.
func TestSnapshotASINExplicitStore(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	// A book with a books.asin already set (the tempting backfill source),
	// and a historical snapshot row with an EMPTY asin (pre-v22 shape).
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (id, title, status, asin, audiobookdb_book_id, audiobookdb_release_id)
		 VALUES (1, 'Seed Book', 'matched', 'B0LEGACY123', '42', '5')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title, authors, narrators)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]')`,
	); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	// An UNRELATED update (title only) must PRESERVE the existing snapshot
	// ASIN (empty here) — it must not read books.asin to backfill.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited")})
	if w.Code != http.StatusOK {
		t.Fatalf("unrelated save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ASIN != "" {
		t.Errorf("unrelated update: snapshot asin = %q; want '' (no backfill from books.asin)", s.ASIN)
	}

	// An explicit ASIN update stores the value (even a non-legacy one).
	w = doUpdateBook(t, h, 1, UpdateBookRequest{ASIN: ptrStr("B0EXPLICIT99")})
	if w.Code != http.StatusOK {
		t.Fatalf("explicit asin save = %d; want 200", w.Code)
	}
	s, err = h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ASIN != "B0EXPLICIT99" {
		t.Errorf("explicit update: snapshot asin = %q; want B0EXPLICIT99", s.ASIN)
	}
}

// TestSnapshotASINSelectionChangeClears pins the load-bearing rule: when
// the catalog selection changes and the update does NOT name an ASIN, the
// previous selection's ASIN must be CLEARED (the old ASIN must not name
// the new output). An explicit ASIN on the same update wins.
func TestSnapshotASINSelectionChangeClears(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	seedSnapshotBook(t, h, 1, "42", "") // existing row: book '42', release '5'
	// Give the existing snapshot a captured ASIN (a prior Match save set it).
	if _, err := h.svc.DB.Exec(`UPDATE book_snapshots SET asin = 'B0OLDASIN1' WHERE book_id = 1`); err != nil {
		t.Fatalf("set snapshot asin: %v", err)
	}

	// A release change WITHOUT an ASIN must clear the old selection's ASIN.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbReleaseID: ptrStr("9")})
	if w.Code != http.StatusOK {
		t.Fatalf("release re-match = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ASIN != "" {
		t.Errorf("release change without asin: snapshot asin = %q; want '' (old selection's asin must not survive)", s.ASIN)
	}

	// A book change WITHOUT a release must clear BOTH the old release id
	// and the (already empty) asin, and start the new selection empty.
	w = doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbBookID: ptrStr("77")})
	if w.Code != http.StatusOK {
		t.Fatalf("book re-match = %d; want 200", w.Code)
	}
	s, err = h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ADBBookID != "77" {
		t.Fatalf("book id = %q; want 77", s.ADBBookID)
	}
	if s.ADBReleaseID != "" {
		t.Errorf("book change without release: snapshot release = %q; want '' (old release belongs to the old book)", s.ADBReleaseID)
	}
	if s.ASIN != "" {
		t.Errorf("book change without asin: snapshot asin = %q; want ''", s.ASIN)
	}
}

// TestSnapshotASINPreservedOnUnrelatedUpdate pins the third branch: a
// pipeline-only or unrelated metadata update (no ASIN, no selection
// change) must PRESERVE the existing snapshot ASIN.
func TestSnapshotASINPreservedOnUnrelatedUpdate(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	seedSnapshotBook(t, h, 1, "42", "")
	if _, err := h.svc.DB.Exec(`UPDATE book_snapshots SET asin = 'B0PRESERVED1' WHERE book_id = 1`); err != nil {
		t.Fatalf("set snapshot asin: %v", err)
	}

	// A description-only update: no ASIN, no selection change → preserve.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Description: ptrStr("A new description")})
	if w.Code != http.StatusOK {
		t.Fatalf("description save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ASIN != "B0PRESERVED1" {
		t.Errorf("unrelated update: snapshot asin = %q; want B0PRESERVED1 (preserved)", s.ASIN)
	}
}

// TestSnapshotASINHistoricalFirstCaptureNoBackfill pins the overrides
// endpoint's first-capture path: a historical book (no snapshot row) whose
// books.asin is set gets a first capture that does NOT read books.asin —
// the new row's asin is empty until a Match save names one.
func TestSnapshotASINHistoricalFirstCaptureNoBackfill(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	// A catalog-linked book with a books.asin, but NO snapshot row.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (id, title, status, asin, audiobookdb_book_id, audiobookdb_release_id)
		 VALUES (1, 'Seed Book', 'matched', 'B0HIST1234', '42', '5')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO people (book_id, name, role) VALUES (1, 'The Author', 'author')`,
	); err != nil {
		t.Fatalf("seed people: %v", err)
	}

	// The overrides endpoint's first-capture path (captureSnapshot with
	// snapshotASIN=nil) must not promote books.asin into the snapshot.
	if _, err := h.captureSnapshot(context.Background(), 1, false); err != nil {
		t.Fatalf("first capture: %v", err)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s == nil {
		t.Fatal("first capture produced no snapshot row")
	}
	if s.ASIN != "" {
		t.Errorf("historical first capture: snapshot asin = %q; want '' (no backfill from books.asin)", s.ASIN)
	}
}

// TestToSuppliedMapsASINAndReleaseID pins the wire mapping: toSupplied
// forwards a non-empty snapshot ASIN and release id as trimmed pointers,
// and omits (nil) a blank value so the job JSON carries no segment.
func TestToSuppliedMapsASINAndReleaseID(t *testing.T) {
	// Present values: trimmed pointers, forwarded.
	s := &BookSnapshot{Title: "T", Authors: []string{}, ASIN: "  B0XYZ12345  ", ADBReleaseID: " rel123abc456 "}
	m := s.toSupplied()
	if m.ASIN == nil || *m.ASIN != "B0XYZ12345" {
		t.Errorf("toSupplied asin = %v; want trimmed B0XYZ12345", m.ASIN)
	}
	if m.ReleaseID == nil || *m.ReleaseID != "rel123abc456" {
		t.Errorf("toSupplied release_id = %v; want trimmed rel123abc456", m.ReleaseID)
	}

	// Blank values: omitted (nil), not sent as "".
	s2 := &BookSnapshot{Title: "T", Authors: []string{}, ASIN: "   ", ADBReleaseID: ""}
	m2 := s2.toSupplied()
	if m2.ASIN != nil {
		t.Errorf("blank asin: toSupplied asin = %v; want nil (omitted)", m2.ASIN)
	}
	if m2.ReleaseID != nil {
		t.Errorf("blank release_id: toSupplied release_id = %v; want nil (omitted)", m2.ReleaseID)
	}
}

// TestToSuppliedMapsMetadataID pins the {metadata_id} wire mapping: the
// captured canonical ADB id feeds both book_id and metadata_id, and a
// snapshot without one omits the key from the job JSON (the engine treats a
// blank value as absent and drops the segment).
func TestToSuppliedMapsMetadataID(t *testing.T) {
	s := &BookSnapshot{Title: "T", Authors: []string{}, ADBBookID: "aB3dE5gH7jK9"}
	m := s.toSupplied()
	if m.BookID == nil || *m.BookID != "aB3dE5gH7jK9" {
		t.Fatalf("toSupplied book_id = %v; want aB3dE5gH7jK9", m.BookID)
	}
	if m.MetadataID == nil || *m.MetadataID != "aB3dE5gH7jK9" {
		t.Fatalf("toSupplied metadata_id = %v; want the same canonical id as book_id", m.MetadataID)
	}

	jf := JobFileForSuppliedTest()
	jf.InputSupplied = (&BookSnapshot{Title: "T", Authors: []string{"A"}}).toSupplied()
	b, err := audio.JobFileJSON(jf)
	if err != nil {
		t.Fatalf("JobFileJSON: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	supplied, ok := doc["input_supplied"].(map[string]any)
	if !ok {
		t.Fatalf("job has no input_supplied object: %s", b)
	}
	if v, present := supplied["metadata_id"]; present {
		t.Errorf("no ADB id: metadata_id = %v (present); want the key absent", v)
	}
}

// TestJobJSONContainsASINReleaseIDOnlyWhenPresent pins the job-file wire
// contract: input_supplied carries asin/release_id keys only when the
// snapshot has a non-blank value (the engine is deny_unknown_fields and
// treats blank as absent, so an empty string must not be serialized).
func TestJobJSONContainsASINReleaseIDOnlyWhenPresent(t *testing.T) {
	jf := JobFileForSuppliedTest()
	jf.InputSupplied = (&BookSnapshot{Title: "T", Authors: []string{"A"}, ASIN: "B0XYZ12345", ADBReleaseID: "rel123"}).toSupplied()
	b, err := audio.JobFileJSON(jf)
	if err != nil {
		t.Fatalf("JobFileJSON: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	supplied, ok := doc["input_supplied"].(map[string]any)
	if !ok {
		t.Fatalf("job has no input_supplied object: %s", b)
	}
	if asin, present := supplied["asin"]; !present || asin != "B0XYZ12345" {
		t.Errorf("present asin = %v (present=%v); want B0XYZ12345", asin, present)
	}
	if rid, present := supplied["release_id"]; !present || rid != "rel123" {
		t.Errorf("present release_id = %v (present=%v); want rel123", rid, present)
	}

	// Blank values: the keys must be ABSENT from the JSON, not "".
	jf2 := JobFileForSuppliedTest()
	jf2.InputSupplied = (&BookSnapshot{Title: "T", Authors: []string{"A"}, ASIN: "", ADBReleaseID: "   "}).toSupplied()
	b2, err := audio.JobFileJSON(jf2)
	if err != nil {
		t.Fatalf("JobFileJSON: %v", err)
	}
	var doc2 map[string]any
	if err := json.Unmarshal(b2, &doc2); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	supplied2, ok := doc2["input_supplied"].(map[string]any)
	if !ok {
		t.Fatalf("job has no input_supplied object: %s", b2)
	}
	if _, present := supplied2["asin"]; present {
		t.Errorf("blank asin serialized into job JSON: %s (want the key absent)", b2)
	}
	if _, present := supplied2["release_id"]; present {
		t.Errorf("blank release_id serialized into job JSON: %s (want the key absent)", b2)
	}
}

// TestJobJSONWireSchema2AndPortableFields pins the engine wire contract for
// job schema 2: the serialized job carries schema_version 2, the series LIST
// (not the retired scalar series_name/series_position), and the language/isbn
// keys, with the flat per-field policies (including language/isbn) present.
// The engine is deny_unknown_fields, so a stray scalar series key or a
// missing policy would be a wire break.
func TestJobJSONWireSchema2AndPortableFields(t *testing.T) {
	jf := JobFileForSuppliedTest()
	jf.Policies = audio.UpstreamOnlyPolicies((&BookSnapshot{
		Title: "T", Authors: []string{"A"},
		Series:   []SnapshotSeriesEntry{{Name: "The Series", Position: "2"}},
		Language: "English", ISBN: "9781234567890",
	}).toSupplied())
	jf.InputSupplied = (&BookSnapshot{
		Title: "T", Authors: []string{"A"},
		Series:   []SnapshotSeriesEntry{{Name: "The Series", Position: "2"}},
		Language: "English", ISBN: "9781234567890",
	}).toSupplied()
	b, err := audio.JobFileJSON(jf)
	if err != nil {
		t.Fatalf("JobFileJSON: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	if v, present := doc["schema_version"]; !present || v != float64(audio.JobSchemaVersion) {
		t.Errorf("schema_version = %v (present=%v); want %d", v, present, audio.JobSchemaVersion)
	}
	supplied, ok := doc["input_supplied"].(map[string]any)
	if !ok {
		t.Fatalf("job has no input_supplied object: %s", b)
	}
	// The series LIST, not the retired scalars.
	series, present := supplied["series"]
	if !present {
		t.Fatalf("input_supplied has no series list: %s", b)
	}
	list, ok := series.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("series = %v; want a one-entry list", series)
	}
	entry, ok := list[0].(map[string]any)
	if !ok || entry["name"] != "The Series" || entry["position"] != "2" {
		t.Errorf("series[0] = %v; want {name: The Series, position: 2}", list[0])
	}
	if _, scalar := supplied["series_name"]; scalar {
		t.Errorf("retired scalar series_name serialized into job JSON: %s", b)
	}
	if _, scalar := supplied["series_position"]; scalar {
		t.Errorf("retired scalar series_position serialized into job JSON: %s", b)
	}
	if lang, present := supplied["language"]; !present || lang != "English" {
		t.Errorf("language = %v (present=%v); want English", lang, present)
	}
	if isbn, present := supplied["isbn"]; !present || isbn != "9781234567890" {
		t.Errorf("isbn = %v (present=%v); want 9781234567890", isbn, present)
	}
	// The flat per-field policies carry language/isbn (upstream-only writes
	// them because the snapshot carries values).
	if lang, present := doc["language"]; !present || lang != "write" {
		t.Errorf("language policy = %v (present=%v); want write", lang, present)
	}
	if isbn, present := doc["isbn"]; !present || isbn != "write" {
		t.Errorf("isbn policy = %v (present=%v); want write", isbn, present)
	}
	if s, present := doc["series"]; !present || s != "write" {
		t.Errorf("series policy = %v (present=%v); want write", s, present)
	}
}

// TestUpdateBookUnknownIDDoesNotLeakLock pins the existence probe: a PUT for
// an unknown id returns 404 BEFORE acquiring the per-book lock, so no
// permanent bookCoversMu entry is inserted (lockBookCoverDirect uses
// LoadOrStore and never deletes). Without the probe, every unknown-id PUT
// would leak a mutex into the map forever.
func TestUpdateBookUnknownIDDoesNotLeakLock(t *testing.T) {
	h, svc := newTestJobsHandler(t)

	// No books seeded: id 999 is unknown.
	w := doUpdateBook(t, h, 999, UpdateBookRequest{Title: ptrStr("Ghost")})
	if w.Code != http.StatusNotFound {
		t.Fatalf("PUT unknown id = %d; want 404", w.Code)
	}

	// Count bookCoversMu entries: the unknown-id PUT must not have added one.
	count := 0
	svc.bookCoversMu.Range(func(_, _ any) bool {
		count++
		return true
	})
	if count != 0 {
		t.Errorf("bookCoversMu entries after unknown-id PUT = %d; want 0 (no lock acquired)", count)
	}
}

// TestCaptureSnapshotPublisherNoReleaseNoFallback pins the publisher
// capture rule: the book row's publisher column is the fallback ONLY when
// a release is selected. A selection whose release is gone (empty release
// id) has no publisher, so the snapshot stays empty — an upstream-only
// job then clears ©pub instead of writing a stale publisher the operator
// never selected. The catalog-degraded case (release id present,
// GetRelease failed) keeps the fallback: the book row holds the
// Match-written publisher.
func TestCaptureSnapshotPublisherNoReleaseNoFallback(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	// (a) No selected release: the book row's publisher must NOT fall
	// into the snapshot. The row already carries a publisher (the
	// tempting backfill source), and the save is catalog-relevant so the
	// capture runs.
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id, publisher) VALUES (1, 'Seed Book', 'matched', '42', '', 'Old Press')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	w := doUpdateBook(t, h, 1, UpdateBookRequest{AudiobookdbReleaseID: ptrStr("")})
	if w.Code != 200 {
		t.Fatalf("no-release save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Publisher != "" {
		t.Errorf("no-release snapshot publisher = %q; want '' (the selection has no release, so no publisher)", s.Publisher)
	}

	// (b) Catalog-degraded: release id present but the catalog is down —
	// the book row's Match-written publisher is the fallback. Case (a)'s
	// save already created the snapshot row (the book row's publisher is
	// carried on it), so no second seed is needed.
	if _, err := h.svc.DB.Exec(
		"UPDATE books SET audiobookdb_release_id = '5', publisher = 'Old Press' WHERE id = 1",
	); err != nil {
		t.Fatalf("set degraded release: %v", err)
	}
	w = doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != 200 {
		t.Fatalf("degraded save = %d; want 200", w.Code)
	}
	s, err = h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Publisher != "Old Press" {
		t.Errorf("degraded snapshot publisher = %q; want 'Old Press' (the Match-written book-row fallback serves the degraded case)", s.Publisher)
	}
}

// TestCaptureSnapshotCapturesSeriesLanguageISBN pins the portable-metadata
// capture: the book-level series list (from Book.Series, NOT the release and
// NOT the books.series display string), the release-level ISBN, and the
// language all land in the snapshot and persist through a load. The series
// include list must carry "series" — an allowlist without it omits the
// relation and every capture would write an empty list (P0). The release
// include list must carry "language" — an allowlist without it leaves
// rel.Language.Name empty in production, so the capture would never see the
// release's language (finding F2).
func TestCaptureSnapshotCapturesSeriesLanguageISBN(t *testing.T) {
	h := newTestHandler(t)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/books/42":
			// The include list is an allowlist: the stub asserts "series" is
			// requested, and returns the book-level series relation.
			if r.URL.Query().Get("include") == "" || !containsToken(r.URL.Query().Get("include"), "series") {
				t.Errorf("GetBook include = %q; want it to carry the series relation", r.URL.Query().Get("include"))
			}
			fmt.Fprint(w, `{"id":"42","title":"Seed Book","series":[{"seriesId":"s1","series":{"id":"s1","title":"The Series"},"position":2}]}`)
		case "/releases/5":
			// The release endpoint is called twice: once for the publisher
			// credits (include "publishers") and once for the enrichment
			// (include "chapterDetail,images,language"). The enrichment call
			// is the one that must carry "language" — an allowlist without it
			// leaves rel.Language.Name empty in production, so the capture
			// would never see the release's language (finding F2). The stub
			// asserts the language relation ONLY on the enrichment call and
			// returns the language ONLY when it is requested, mirroring how
			// the /books/42 stub gates the series relation.
			include := r.URL.Query().Get("include")
			if containsToken(include, "chapterDetail") {
				if !containsToken(include, "language") {
					t.Errorf("GetRelease enrichment include = %q; want it to carry the language relation", include)
				}
				if containsToken(include, "language") {
					fmt.Fprint(w, `{"id":"5","title":"Seed Book","isbn":"9781234567890","language":{"name":"English"}}`)
				} else {
					fmt.Fprint(w, `{"id":"5","title":"Seed Book","isbn":"9781234567890"}`)
				}
			} else {
				fmt.Fprint(w, `{"id":"5","title":"Seed Book","isbn":"9781234567890"}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}

	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Seed Book")})
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if len(s.Series) != 1 || s.Series[0].Name != "The Series" || s.Series[0].Position != "2" {
		t.Fatalf("series = %+v; want one entry {The Series, 2} captured from the book-level relation", s.Series)
	}
	if s.ISBN != "9781234567890" {
		t.Errorf("isbn = %q; want the release's isbn", s.ISBN)
	}
	if s.Language != "English" {
		t.Errorf("language = %q; want the release's language name", s.Language)
	}

	// The series list persists as a JSON array column and reloads intact.
	var seriesCol string
	if err := h.svc.DB.QueryRow(`SELECT series FROM book_snapshots WHERE book_id = 1`).Scan(&seriesCol); err != nil {
		t.Fatalf("read series column: %v", err)
	}
	if seriesCol != `[{"name":"The Series","position":"2"}]` {
		t.Errorf("series column = %q; want the JSON array form", seriesCol)
	}
}

// TestCaptureSnapshotRetainsSeriesAndISBN pins the P1 retention fix: a
// routine status flip (a catalog-relevant save with the catalog down) must
// NOT erase the book-level series list or the release-level ISBN. Both are
// retained like genres/cover/chapters/subtitle.
func TestCaptureSnapshotRetainsSeriesAndISBN(t *testing.T) {
	h := newTestHandler(t)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", "http://127.0.0.1:1")) // catalog down
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, series, isbn, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]',
		   '[{"name":"The Series","position":"2"}]', '9781234567890', '[]', '', '[]', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	// A catalog-relevant save with the catalog down: enrichment is skipped,
	// so the series and ISBN must be retained from the existing row.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != http.StatusOK {
		t.Fatalf("catalog-down save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if len(s.Series) != 1 || s.Series[0].Name != "The Series" || s.Series[0].Position != "2" {
		t.Errorf("series = %+v; want the retained book-level series list (a routine status flip must not erase it)", s.Series)
	}
	if s.ISBN != "9781234567890" {
		t.Errorf("isbn = %q; want the retained release-level ISBN", s.ISBN)
	}
}

// TestCaptureSnapshotClearsRemovedISBN pins the F3 fix: on a SUCCESSFUL
// release lookup, the release's ISBN always wins — including a blank/nil one.
// A catalog that REMOVED the ISBN (or never carried one) must clear the
// snapshot's ISBN, so a re-capture after the removal does not keep writing
// the stale value. The previous same-release ISBN is retained ONLY when the
// enrichment is skipped or fails (the catalog-down case above).
func TestCaptureSnapshotClearsRemovedISBN(t *testing.T) {
	h := newTestHandler(t)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/books/42":
			fmt.Fprint(w, `{"id":"42","title":"Seed Book"}`)
		case "/releases/5":
			// The release no longer carries an ISBN (removed from the
			// catalog): the response has no isbn key at all.
			fmt.Fprint(w, `{"id":"5","title":"Seed Book"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// A pre-existing snapshot carrying the now-removed ISBN.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, isbn, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]', '9781234567890', '[]', '', '[]', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	// A catalog-relevant save with the catalog UP: the release lookup
	// succeeds but carries no ISBN, so the snapshot's ISBN must be cleared.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title")})
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.ISBN != "" {
		t.Errorf("isbn = %q; want '' (the catalog removed the ISBN, so the re-capture must clear it)", s.ISBN)
	}
}

// TestCaptureSnapshotClearsRemovedLanguage pins the F4 language fix: a
// successful re-save of the SAME release after AudiobookDB removes its
// language must CLEAR the snapshot language, not restore the previously
// captured value. The book-row language is the fallback even when it is
// empty (Match's buildUpdate sends ” to clear a stale row); the retained
// same-release snapshot value survives only a skipped or failed enrichment.
func TestCaptureSnapshotClearsRemovedLanguage(t *testing.T) {
	h := newTestHandler(t)
	t.Setenv("BRAGIBOOKS_ALLOW_LOCAL_ADB", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/books/42":
			fmt.Fprint(w, `{"id":"42","title":"Seed Book"}`)
		case "/releases/5":
			// The release no longer carries a language (removed from the
			// catalog): the response has no language key at all.
			fmt.Fprint(w, `{"id":"5","title":"Seed Book"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	av := &atomic.Value{}
	av.Store(audiobookdb.NewClient("k", srv.URL))
	h.svc.AudiobookDB = av
	h.svc.CoversDir = t.TempDir()

	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, audiobookdb_book_id, audiobookdb_release_id) VALUES (1, 'Seed Book', 'matched', '42', '5')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// A pre-existing snapshot carrying the now-removed language.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO book_snapshots (book_id, audiobookdb_book_id, audiobookdb_release_id, title,
			authors, narrators, language, genres, cover_file, chapters, captured_at)
		 VALUES (1, '42', '5', 'Seed Book', '[]', '[]', 'English', '[]', '', '[]', datetime("now"))`,
	); err != nil {
		t.Fatalf("seed snapshot row: %v", err)
	}

	// A catalog-relevant save with the catalog UP: the release lookup
	// succeeds but carries no language, and the book row's language is
	// empty (Match cleared it), so the snapshot's language must be cleared.
	w := doUpdateBook(t, h, 1, UpdateBookRequest{Title: ptrStr("Edited Title"), Language: ptrStr("")})
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d; want 200", w.Code)
	}
	s, err := h.loadSnapshot(1)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if s.Language != "" {
		t.Errorf("language = %q; want '' (the catalog removed the language, so the re-capture must clear it, not restore the retained value)", s.Language)
	}
}

// TestToSuppliedMapsSeriesLanguageISBN pins the toSupplied wire mapping: the
// captured series list crosses to the engine as a list (each entry {name,
// position?}, a blank position omitted), and language/ISBN are forwarded as
// pointers. ReleaseDate is deliberately NOT carried.
func TestToSuppliedMapsSeriesLanguageISBN(t *testing.T) {
	s := &BookSnapshot{
		Title:    "T",
		Authors:  []string{},
		Series:   []SnapshotSeriesEntry{{Name: "The Series", Position: "2"}, {Name: "No Position"}},
		Language: "English",
		ISBN:     "9781234567890",
	}
	m := s.toSupplied()
	if len(m.Series) != 2 {
		t.Fatalf("toSupplied series = %+v; want two entries", m.Series)
	}
	if m.Series[0].Name != "The Series" || m.Series[0].Position == nil || *m.Series[0].Position != "2" {
		t.Errorf("series[0] = %+v; want {The Series, 2}", m.Series[0])
	}
	if m.Series[1].Name != "No Position" || m.Series[1].Position != nil {
		t.Errorf("series[1] = %+v; want {No Position, nil} (blank position omitted)", m.Series[1])
	}
	if m.Language == nil || *m.Language != "English" {
		t.Errorf("toSupplied language = %v; want English", m.Language)
	}
	if m.ISBN == nil || *m.ISBN != "9781234567890" {
		t.Errorf("toSupplied isbn = %v; want 9781234567890", m.ISBN)
	}

	// Blank/absent values are omitted (nil), never sent as "".
	s2 := &BookSnapshot{Title: "T", Authors: []string{}, Language: "  ", ISBN: ""}
	m2 := s2.toSupplied()
	if m2.Language != nil {
		t.Errorf("blank language: toSupplied language = %v; want nil (omitted)", m2.Language)
	}
	if m2.ISBN != nil {
		t.Errorf("blank isbn: toSupplied isbn = %v; want nil (omitted)", m2.ISBN)
	}
	if len(m2.Series) != 0 {
		t.Errorf("no series: toSupplied series = %+v; want empty", m2.Series)
	}
}

// containsToken reports whether a comma-separated include list carries a
// token, for the capture test's allowlist assertion.
func containsToken(list, token string) bool {
	for _, part := range strings.Split(list, ",") {
		if strings.TrimSpace(part) == token {
			return true
		}
	}
	return false
}
