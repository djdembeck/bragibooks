package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	_ "modernc.org/sqlite"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

// schemaSQL creates the tables required for the books API tests.
const schemaSQL = `
CREATE TABLE books (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    title TEXT NOT NULL,
    asin TEXT,
    audiobookdb_book_id TEXT,
    audiobookdb_release_id TEXT,
    description TEXT DEFAULT '',
    release_date TEXT DEFAULT '',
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

CREATE TABLE people (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    book_id INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    role TEXT NOT NULL CHECK(role IN ('author', 'narrator')),
	audiobookdb_person_id TEXT,
    created_at TEXT DEFAULT (datetime('now'))
);

CREATE TABLE output_profiles (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL COLLATE NOCASE UNIQUE,
    output_dir TEXT NOT NULL DEFAULT '',
    output_scheme TEXT NOT NULL DEFAULT '',
    created_at TEXT DEFAULT (datetime('now')),
    updated_at TEXT DEFAULT (datetime('now'))
);

CREATE TABLE book_source_metadata (
    book_id INTEGER PRIMARY KEY REFERENCES books(id) ON DELETE CASCADE,
    payload TEXT NOT NULL,
    extracted_at TEXT NOT NULL DEFAULT (datetime('now'))
);
` + processingSchemaSQL

// newTestDB opens an in-memory SQLite database and creates the schema.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(schemaSQL); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	return db
}

// newTestHandler returns a Handler backed by an in-memory SQLite DB.
func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	return &Handler{svc: &Services{DB: newTestDB(t)}}
}

func TestUpdateBookMultiFieldSQLConstruction(t *testing.T) {
	h := newTestHandler(t)

	// Seed a book so the UPDATE has a target.
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Original Title', 'pending')`)

	newTitle := "New Title"
	newStatus := "done"
	reqBody, err := json.Marshal(UpdateBookRequest{
		Title:  &newTitle,
		Status: &newStatus,
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
	req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))

	w := httptest.NewRecorder()
	h.UpdateBook(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d — body: %s", http.StatusOK, w.Code, w.Body.String())
	}

	// Verify the book was actually updated (the broken SQL would error out).
	var title, status string
	err = h.svc.DB.QueryRow("SELECT title, status FROM books WHERE id = ?", 1).Scan(&title, &status)
	if err != nil {
		t.Fatalf("query updated book: %v", err)
	}
	if title != newTitle {
		t.Errorf("title = %q; want %q", title, newTitle)
	}
	if status != newStatus {
		t.Errorf("status = %q; want %q", status, newStatus)
	}
}

func TestUpdateBookMissingReturns404(t *testing.T) {
	h := newTestHandler(t)

	newTitle := "Ghost Title"
	reqBody, err := json.Marshal(UpdateBookRequest{Title: &newTitle})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, "9999")
	req := httptest.NewRequest("PUT", "/api/books/9999", bytes.NewReader(reqBody))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))

	w := httptest.NewRecorder()
	h.UpdateBook(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("update missing book status = %d, want 404 — body: %s", w.Code, w.Body.String())
	}
}

// TestUpdateBookStatusRefusesInFlightJob pins the bulk re-match guard: a
// status PUT under a queued or running processing job is refused with 409 —
// the same refusal the delete uses. Without it, a status flip (pending for a
// re-match) would be overwritten when the worker lands its terminal status.
// A status-omitting update (the metadata editor's path) is untouched.
func TestUpdateBookStatusRefusesInFlightJob(t *testing.T) {
	for _, status := range []string{jobStatusQueued, jobStatusRunning} {
		t.Run(status, func(t *testing.T) {
			h := newTestHandlerWithJobs(t)
			if _, err := h.svc.DB.Exec(
				`INSERT INTO books (id, title, status) VALUES (1, 'Busy Book', 'done')`,
			); err != nil {
				t.Fatalf("seed book: %v", err)
			}
			if _, err := h.svc.DB.Exec(
				`INSERT INTO processing_jobs (id, book_id, status) VALUES ('job-1', 1, ?)`, status,
			); err != nil {
				t.Fatalf("seed job: %v", err)
			}

			newStatus := "pending"
			ctx := chi.NewRouteContext()
			ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
			ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
			reqBody, err := json.Marshal(UpdateBookRequest{Status: &newStatus})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
			w := httptest.NewRecorder()
			h.UpdateBook(w, req)
			if w.Code != http.StatusConflict {
				t.Fatalf("update status = %d; want 409 — body: %s", w.Code, w.Body.String())
			}

			// The refusal must leave the book untouched.
			var current string
			if err := h.svc.DB.QueryRow("SELECT status FROM books WHERE id = 1").Scan(&current); err != nil {
				t.Fatalf("query book: %v", err)
			}
			if current != "done" {
				t.Errorf("status = %q; want %q (the refused update must not land)", current, "done")
			}
		})
	}
}

// TestUpdateBookStatusWithoutJobSucceeds pins the flip side: a status PUT with
// no active job (the common re-match case) applies normally.
func TestUpdateBookStatusWithoutJobSucceeds(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (id, title, status) VALUES (1, 'Idle Book', 'done')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}

	newStatus := "pending"
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
	reqBody, err := json.Marshal(UpdateBookRequest{Status: &newStatus})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.UpdateBook(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}

	var current string
	if err := h.svc.DB.QueryRow("SELECT status FROM books WHERE id = 1").Scan(&current); err != nil {
		t.Fatalf("query book: %v", err)
	}
	if current != "pending" {
		t.Errorf("status = %q; want %q", current, "pending")
	}
}

func TestUpdateBookUpstreamOverrideTriState(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Book', 'matched')`); err != nil {
		t.Fatal(err)
	}
	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		ctx := chi.NewRouteContext()
		ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
		ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
		req := httptest.NewRequest("PUT", "/api/books/1", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
		rec := httptest.NewRecorder()
		h.UpdateBook(rec, req)
		return rec
	}
	check := func(want *bool) {
		t.Helper()
		book, err := h.getBook(1)
		if err != nil {
			t.Fatalf("getBook: %v", err)
		}
		if book == nil {
			t.Fatal("getBook returned nil")
		}
		if want == nil {
			if book.UpstreamOverride != nil {
				t.Fatalf("upstream_override = %v, want nil", *book.UpstreamOverride)
			}
			return
		}
		if book.UpstreamOverride == nil || *book.UpstreamOverride != *want {
			t.Fatalf("upstream_override = %v, want %v", book.UpstreamOverride, *want)
		}
	}

	check(nil)
	for _, tc := range []struct {
		body string
		want *bool
	}{
		{body: `{"upstream_override":false}`, want: func() *bool { v := false; return &v }()},
		{body: `{"upstream_override":true}`, want: func() *bool { v := true; return &v }()},
		{body: `{"upstream_override":null}`, want: nil},
	} {
		rec := put(tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d: %s", tc.body, rec.Code, rec.Body.String())
		}
		check(tc.want)
	}
	if rec := put(`{"upstream_override":"false"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "upstream_override") {
		t.Fatalf("invalid override status/body = %d %q, want field-named 400", rec.Code, rec.Body.String())
	}
	if rec := put(`{"title":"Updated"}`); rec.Code != http.StatusOK {
		t.Fatalf("unrelated PUT = %d: %s", rec.Code, rec.Body.String())
	}
	check(nil)
}

func TestListBooksLimitClamp(t *testing.T) {
	h := newTestHandler(t)
	for i := range 3 {
		if _, err := h.svc.DB.Exec("INSERT INTO books (title) VALUES (?)", fmt.Sprintf("Title %d", i)); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// 500 is the new maximum and must be honored, not reset.
	req := httptest.NewRequest("GET", "/api/books?limit=500", nil)
	w := httptest.NewRecorder()
	h.ListBooks(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Limit != 500 {
		t.Errorf("limit=500 -> resp limit %d; want 500", resp.Limit)
	}

	// Above 500 is clamped down, not reset to the default.
	req = httptest.NewRequest("GET", "/api/books?limit=5000", nil)
	w = httptest.NewRecorder()
	h.ListBooks(w, req)
	var resp2 ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp2.Limit != 500 {
		t.Errorf("limit=5000 -> resp limit %d; want 500", resp2.Limit)
	}
}

func TestCreateBookWithNULLReleaseDate(t *testing.T) {
	h := newTestHandler(t)

	srcPath := "/some/path/Author_Book_Title.m4b"
	reqBody, err := json.Marshal(CreateBooksRequest{
		Books: []CreateBookEntry{
			{SrcPath: srcPath},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d — body: %s", http.StatusCreated, w.Code, w.Body.String())
	}

	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Books) != 1 {
		t.Fatalf("expected 1 book in response, got %d", len(resp.Books))
	}

	book := resp.Books[0]

	// The title should be derived from the src_path since none was provided.
	expectedTitle := "Author Book Title"
	if book.Title != expectedTitle {
		t.Errorf("title = %q; want %q", book.Title, expectedTitle)
	}

	// The book should have been persisted with status "pending".
	var dbStatus string
	err = h.svc.DB.QueryRow("SELECT status FROM books WHERE id = ?", book.ID).Scan(&dbStatus)
	if err != nil {
		t.Fatalf("query book status: %v", err)
	}
	if dbStatus != "pending" {
		t.Errorf("db status = %q; want %q", dbStatus, "pending")
	}
}

// stubFFmpegForCovers returns a fake ffmpeg that records its argv and
// writes deterministic bytes to the final argument (the output path).
func stubFFmpegForCovers(t *testing.T, argsFile string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\nfor last; do :; done\nprintf 'fake-jpeg' > \"$last\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub ffmpeg: %v", err)
	}
	return path
}

// stubFFprobeForMetadata returns a fake ffprobe plus the directory holding
// its per-file responses. The script derives the input basename from its
// last argv and cats <respDir>/<basename>.json; a missing sidecar makes it
// fail, so per-file failures are expressible.
func stubFFprobeForMetadata(t *testing.T) (string, string) {
	t.Helper()
	respDir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
for last; do :; done
base=$(basename "$last")
if [ -f "` + respDir + `/${base}.json" ]; then
  cat "` + respDir + `/${base}.json"
else
  echo "probe: no such file" >&2
  exit 1
fi
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub ffprobe: %v", err)
	}
	return bin, respDir
}

func writeProbeSidecar(t *testing.T, respDir, name, doc string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(respDir, name+".json"), []byte(doc), 0o644); err != nil {
		t.Fatalf("write probe sidecar %s: %v", name, err)
	}
}

// metadataPayloadFor fetches and decodes the book's source-metadata row.
func metadataPayloadFor(t *testing.T, db *sql.DB, bookID int64) map[string]any {
	t.Helper()
	var payload string
	if err := db.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = ?", bookID).Scan(&payload); err != nil {
		t.Fatalf("fetch source metadata row: %v", err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		t.Fatalf("decode source metadata payload: %v", err)
	}
	return snap
}

// postBook drives CreateBooks directly and decodes the created book.
func postBook(t *testing.T, h *Handler, srcPath string) models.BookWithPeople {
	t.Helper()
	book, err := postBookErr(t, h, srcPath)
	if err != nil {
		t.Fatal(err)
	}
	return book
}

// postBookErr drives CreateBooks directly and returns the created book.
// Unlike postBook it never fails from a helper goroutine: a goroutine
// caller (postBookGoroutine) reads the result from the returned channel
// and reports the failure itself, so the test goroutine's t.Fatal cannot
// race the result send — and a failure inside a held probe still releases
// the test instead of blocking on the channel forever (finding R1).
func postBookErr(t *testing.T, h *Handler, srcPath string) (models.BookWithPeople, error) {
	t.Helper()
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: srcPath}}})
	if err != nil {
		return models.BookWithPeople{}, fmt.Errorf("marshal request: %w", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		return models.BookWithPeople{}, fmt.Errorf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		return models.BookWithPeople{}, fmt.Errorf("decode response: %w", err)
	}
	if len(resp.Books) != 1 {
		return models.BookWithPeople{}, fmt.Errorf("created %d books; want 1", len(resp.Books))
	}
	return resp.Books[0], nil
}

// postBookGoroutine runs postBookErr on the caller's goroutine (a
// goroutine that must not fail the test) and returns a channel carrying
// the book or its error.
func postBookGoroutine(t *testing.T, h *Handler, srcPath string) <-chan models.BookWithPeople {
	t.Helper()
	out := make(chan models.BookWithPeople, 1)
	go func() {
		book, err := postBookErr(t, h, srcPath)
		if err != nil {
			t.Error(err)
			close(out)
			return
		}
		out <- book
	}()
	return out
}

// postBookGoroutineTimeout is the receive bound for a goroutine postBook:
// a regression that leaves a worker blocked (the lock held across a probe,
// a probe never released) must fail with a timeout, not block the test
// forever (finding R1).
const postBookGoroutineTimeout = 2 * time.Second

func TestCreateBooksAttachesSourceCover(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "cover.jpg"), []byte("source-art"), 0o644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	coversDir := t.TempDir()
	h := &Handler{svc: &Services{
		DB:        newTestDB(t),
		CoversDir: coversDir,
		FFmpeg:    stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
	}}

	book := postBook(t, h, srcDir)
	if book.CoverImageURL != "/covers/1.jpg" {
		t.Fatalf("cover_image_url = %q; want /covers/1.jpg", book.CoverImageURL)
	}

	// The served URL must resolve to the file the extractor wrote.
	got, err := os.ReadFile(filepath.Join(coversDir, "1.jpg"))
	if err != nil {
		t.Fatalf("read extracted cover: %v", err)
	}
	if string(got) != "fake-jpeg" {
		t.Errorf("extracted cover = %q; want the ffmpeg output", got)
	}
}

// TestCreateBooksCoverAfterDelete pins the coderabbit F11 addendum: the
// source-cover publish happens UNDER the per-book cover lock, so a
// concurrent DeleteBook sweep cannot be raced — when the row is deleted
// before the publish takes the lock, the cover file is removed and no URL
// is published for the vanished row.
func TestCreateBooksCoverAfterDelete(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "cover.jpg"), []byte("source-art"), 0o644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// The book is deleted BEFORE its probe publishes the cover: the
	// extractor runs (the file lands on disk), then the publish takes the
	// per-book lock, finds the row gone, and removes the file it wrote.
	// The delete runs in the probe-hold goroutine, before the publish.
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			ctx := chi.NewRouteContext()
			ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
			ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
			req := httptest.NewRequest("DELETE", "/api/books/1", nil)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
			w := httptest.NewRecorder()
			h.DeleteBook(w, req)
			close(ch)
		}()
		return ch
	}

	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: srcDir}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// The deleted row is absent from the response (the finalized read
	// drops it).
	if len(resp.Books) != 0 {
		t.Fatalf("created %d books; want 0 (the deleted row must be absent) — body: %v", len(resp.Books), resp.Books)
	}
	// And the cover file the extractor wrote was swept: no orphan left
	// behind for a book that no longer exists.
	if _, err := os.Stat(filepath.Join(coversDir, "1.jpg")); !os.IsNotExist(err) {
		t.Errorf("cover file left behind after the delete: %v", err)
	}
}

func TestCreateBooksWithoutSourceArtKeepsPlaceholder(t *testing.T) {
	coversDir := t.TempDir()
	h := &Handler{svc: &Services{
		DB:        newTestDB(t),
		CoversDir: coversDir,
		FFmpeg:    stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
	}}

	// An empty folder carries neither a sidecar image nor audio.
	book := postBook(t, h, t.TempDir())
	if book.CoverImageURL != "" {
		t.Fatalf("cover_image_url = %q; want empty for an art-less source", book.CoverImageURL)
	}
	entries, err := os.ReadDir(coversDir)
	if err != nil {
		t.Fatalf("read covers dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("covers dir has %d files; want none", len(entries))
	}
}

func TestDeleteBookRemovesExtractedCover(t *testing.T) {
	coversDir := t.TempDir()
	db := newTestDB(t)
	// DeleteBook sweeps the cover under the per-book lock (lockBookCover),
	// so the handler needs a ProcessingSvc sharing the same DB, like
	// newTestHandlerWithJobs.
	h := &Handler{svc: &Services{DB: db, CoversDir: coversDir, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}

	res, err := h.svc.DB.Exec("INSERT INTO books (title, status) VALUES ('Delete Me', 'pending')")
	if err != nil {
		t.Fatalf("seed book: %v", err)
	}
	bookID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("book id: %v", err)
	}
	coverPath := filepath.Join(coversDir, fmt.Sprintf("%d.jpg", bookID))
	if err := os.WriteFile(coverPath, []byte("art"), 0o644); err != nil {
		t.Fatalf("seed cover: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, fmt.Sprint(bookID))
	req := httptest.NewRequest("DELETE", fmt.Sprintf("/api/books/%d", bookID), nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))

	w := httptest.NewRecorder()
	h.DeleteBook(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d; want 204 — body: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(coverPath); !os.IsNotExist(err) {
		t.Errorf("cover file still present after delete: %v", err)
	}
}

// TestCreateBooksReusesExistingSource pins the queue dedupe: re-adding a
// source path already imported returns its existing book instead of
// inserting a second row (the "same input added twice" report).
func TestCreateBooksReusesExistingSource(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	first := postBook(t, h, srcPath)
	second := postBook(t, h, srcPath)

	if second.ID != first.ID {
		t.Fatalf("re-add created book %d; want existing book %d", second.ID, first.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (re-add must not duplicate)", count)
	}
}

// TestCreateBooksMatchesHistoricalUncleanedPath pins the reviewer's
// historical-path finding: a row stored with an uncleaned spelling (e.g.
// "/library/series/../book.m4b") still matches a re-add that sends the
// cleaned form, so the duplicate guard does not miss it.
func TestCreateBooksMatchesHistoricalUncleanedPath(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	clean := "/library/book.m4b"
	uncleaned := "/library/series/../book.m4b"

	// Seed a historical row with the uncleaned spelling directly.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
		 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
		"Old Book", uncleaned,
	); err != nil {
		t.Fatalf("seed historical book: %v", err)
	}

	book := postBook(t, h, clean)
	if book.ID != 1 {
		t.Fatalf("re-add created book %d; want the existing book 1", book.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (cleaned re-add must match the uncleaned row)", count)
	}
}

// TestCreateBooksRejectsEmptySrcPath pins the reviewer's empty-path
// finding: an empty src_path is rejected with 400 instead of being stored
// as the working directory.
func TestCreateBooksRejectsEmptySrcPath(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: ""}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty src_path status = %d; want 400 — body: %s", w.Code, w.Body.String())
	}
}

// TestCreateBooksDedupesWithinOneRequest pins the same guard inside a
// single batch: a request that lists the same path twice yields one row.
func TestCreateBooksRawUSACRejectionAllowsDirectories(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	for _, suffix := range []string{".usac", ".xhe"} {
		t.Run("directory "+suffix, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "folder"+suffix)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			book := postBook(t, h, dir)
			if book.ID == 0 {
				t.Fatal("USAC-suffixed directory was not accepted")
			}
		})
		t.Run("raw file "+suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "book"+suffix)
			if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := postBookErr(t, h, path); err == nil || !strings.Contains(err.Error(), "raw .usac/.xhe") {
				t.Fatalf("raw USAC error = %v, want the existing unsupported-input diagnosis", err)
			}
		})
	}
}

func TestCreateBooksDedupesWithinOneRequest(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"
	reqBody, err := json.Marshal(CreateBooksRequest{
		Books: []CreateBookEntry{{SrcPath: srcPath}, {SrcPath: srcPath}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (duplicate path in one batch)", count)
	}
}

// TestCreateBooksPartialBatchRejected pins the prevalidation fix: a batch
// whose SECOND entry is blank returns 400 with NOTHING committed — the
// first entry's insert, probe, and audit record must not survive a
// rejected batch (the partial-import bug).
func TestCreateBooksPartialBatchRejected(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	reqBody, err := json.Marshal(CreateBooksRequest{
		Books: []CreateBookEntry{{SrcPath: "/some/path/Book.m4b"}, {SrcPath: "  "}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("partial batch status = %d; want 400 — body: %s", w.Code, w.Body.String())
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 0 {
		t.Errorf("books = %d; want 0 (a rejected batch must not leave a partial import)", count)
	}
}

// TestCreateBooksConcurrentRequestsReuse pins the atomic dedupe fix: two
// overlapping POST /api/books requests for the same new path must both
// reuse one row — the lookup and the insert are atomic per source path,
// so the second request never inserts a duplicate. The persist hook holds
// the first request INSIDE its intake critical section after its insert
// (the pre-fix window); the second request starts there and its lookup
// still finds the row the first inserted.
//
// The race is pinned at the WINDOW between the first request's lookup and
// its insert (finding R2): IntakeLookupPause holds the first request
// INSIDE the critical section with its lookup already MISSED and its
// insert NOT yet run, so the second request's find-and-insert is fully
// exercised against the window. Without the intake mutex the second
// request also misses its lookup and inserts a second row; with it, the
// second request waits, finds the first's row, and both responses carry
// ONE ID with the table holding ONE row.
func TestCreateBooksConcurrentRequestsReuse(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"
	// lookupMissed fires when the FIRST request's lookup missed (before
	// its insert); releaseInsert unblocks the pause so the first request
	// inserts. The second request starts while the pause holds the
	// critical section open.
	lookupMissed := make(chan struct{})
	releaseInsert := make(chan struct{})
	h.svc.IntakeLookupPause = func() {
		close(lookupMissed)
		<-releaseInsert
	}
	firstResults := postBookGoroutine(t, h, srcPath)
	// Wait for the first request's lookup to miss, then start the second
	// request while the first is still paused INSIDE the critical section.
	<-lookupMissed
	// The second request runs as a goroutine: the first still holds the
	// intake lock (the pause holds the section open), so the second blocks
	// on the mutex until the pause releases it.
	secondResults := postBookGoroutine(t, h, srcPath)
	var firstBook models.BookWithPeople
	select {
	case firstBook = <-firstResults:
		t.Fatal("first request completed while the pause held the insert window")
	case <-time.After(150 * time.Millisecond):
	}
	// The first request is still paused INSIDE the critical section (the
	// lock has not been released): release the pause so it inserts and
	// both requests complete.
	close(releaseInsert)
	select {
	case firstBook = <-firstResults:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("first request did not complete after the insert release")
	}
	var secondBook models.BookWithPeople
	select {
	case secondBook = <-secondResults:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("second request did not complete after the insert release")
	}
	if firstBook.ID != secondBook.ID {
		t.Fatalf("concurrent re-add created book %d; want existing book %d", secondBook.ID, firstBook.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (concurrent re-add must not duplicate)", count)
	}
}

// TestCreateBooksReleasesLockBeforeProbes pins the F1 remedy: the intake
// lock covers the find-and-insert phase ONLY. The hook goroutines finish
// (intakeHooks.Wait) and the lock releases BEFORE the slow source probes
// (cover + metadata) run, so a slow batch cannot hold every unrelated
// import behind the service-wide lock. The hook blocks until released, so
// a second request reaching the intake lock BEFORE the release proves the
// lock was still held during the hook (the persist phase), and the probe
// completes only after the release.
func TestCreateBooksReleasesLockBeforeProbes(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	// hookStarted fires when the FIRST request's hook goroutine runs;
	// releaseHook unblocks it (IntakePersistDelay holds the critical
	// section open until then).
	hookStarted := make(chan struct{})
	releaseHook := make(chan struct{})
	h.svc.IntakePersistHook = func() {
		close(hookStarted)
		<-releaseHook
	}
	h.svc.IntakePersistDelay = func() {}

	firstResults := postBookGoroutine(t, h, srcPath)

	// The hook goroutine is inside the critical section.
	<-hookStarted
	// The FIRST request is still inside its critical section (the hook
	// has not been released): a second request for the same path must
	// block on intakeMu — its lookup has not run yet.
	secondResults := postBookGoroutine(t, h, srcPath)
	select {
	case <-secondResults:
		t.Fatal("second request completed while the first held the intake lock")
	case <-time.After(150 * time.Millisecond):
	}

	// Release the hook: the first request's hooks finish, the lock
	// releases, and both requests complete.
	close(releaseHook)
	var firstBook models.BookWithPeople
	select {
	case firstBook = <-firstResults:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("first request did not complete after the lock release")
	}
	var secondBook models.BookWithPeople
	select {
	case secondBook = <-secondResults:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("second request did not complete after the lock release")
	}
	if firstBook.ID != secondBook.ID {
		t.Fatalf("concurrent re-add created book %d; want existing book %d", secondBook.ID, firstBook.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (re-add must not duplicate)", count)
	}
}

// TestCreateBooksStaleSnapshotRevalidated pins the F2 remedy: a row whose
// stored src_path was rewritten since the index loaded is NOT reused for
// the entry's path (the stale snapshot is revalidated at lookup time), the
// fresh insert proceeds, and the moved seed row is never claimed by the
// response.
//
// The stale branch is deterministic: the indexOverride injects the
// PRE-rewrite snapshot directly, so no hook or goroutine timing is needed
// (the hook variant closed hookStarted on every call — a second insert's
// hook panicked on the second close).
func TestCreateBooksStaleSnapshotRevalidated(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	// Seed the row at the pre-rewrite path; the injected index maps
	// entry 2's path to it.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
		 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
		"Seed B", "/lib/b.m4b",
	); err != nil {
		t.Fatalf("seed book B: %v", err)
	}
	stale := &srcPathIndex{byKey: map[string]int64{"/lib/b.m4b": 1}}
	h.svc.indexOverride = stale

	// Rewrite the row to a different path BEFORE the request: the entry's
	// lookup finds the stale mapping and the revalidation rejects the
	// moved row, so the fresh insert proceeds.
	if _, err := h.svc.DB.Exec(`UPDATE books SET src_path = ? WHERE title = 'Seed B'`, "/lib/renamed.m4b"); err != nil {
		t.Fatalf("rewrite src_path: %v", err)
	}

	// Batch: entry 1 = /lib/a.m4b (fresh insert), entry 2 = /lib/b.m4b
	// (would reuse the seed row — but it has moved by then).
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: "/lib/a.m4b"},
		{SrcPath: "/lib/b.m4b"},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	h.svc.indexOverride = nil
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	// Distinct rows for A and B, in request order: A fresh (id 2) and B
	// fresh (id 3); the moved seed row (id 1, /lib/renamed.m4b) is NOT in
	// the response.
	if len(resp.Books) != 2 {
		t.Fatalf("created %d books; want 2 — body: %v", len(resp.Books), resp.Books)
	}
	if resp.Books[0].ID != 2 || resp.Books[1].ID != 3 {
		t.Errorf("created ids = [%d %d]; want [2 3] (A and B fresh, request order)", resp.Books[0].ID, resp.Books[1].ID)
	}
	ids := map[int64]bool{}
	for _, b := range resp.Books {
		ids[b.ID] = true
	}
	if ids[1] {
		t.Errorf("response contains the moved seed row (id 1); want A and B only")
	}

	// Exactly three rows: seed B (moved) + A + B.
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 3 {
		t.Errorf("books = %d; want 3 (moved seed B + A + B)", count)
	}
}

// TestCreateBooksSurvivingDuplicateReused pins the F3 remedy in the
// coderabbit scenario: rows 1 and 2 are HISTORICAL duplicates sharing one
// src_path, and row 1 is deleted between the index load and the getBook.
// The index maps the path to the LOWEST id (row 1); once row 1 is gone the
// entry's lookup finds a vanished row, and the in-index re-check cannot see
// row 2 (the removal dropped the byKey entry, and only this request's own
// add() can repopulate it). The re-check must query the DB — the source of
// truth for surviving rows — reuse the LOWEST surviving id (row 2), and
// keep the table count at 2 (row 2 + the uncleaned historical row 3).
//
// The second half pins the historical-spelling branch: the surviving
// UNCLEANED row ("/some/path/../some/path/Author_Book_Title.m4b") carries
// a spelling the old two-spelling SQL filter (src_path = raw OR src_path =
// cleaned) matches NEITHER form of, so an exact-match lookup would miss it
// and the post would insert a second duplicate; the Go-side cleaned
// comparison finds it and REUSES the row.
//
// The injected snapshot maps the VANISHED row 1 in both halves, so the
// entry's lookup MISSES and the survivor re-check is the path exercised —
// a reloaded snapshot would map a surviving row and the post would run a
// direct reuse instead (finding R9).
func TestCreateBooksSurvivingDuplicateReused(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	// The input directory is a SYMLINK: the intake stores the RESOLVED
	// spelling (finding R3), so a historical row saved with the LEXICAL
	// (symlink) spelling still matches a re-add that sends the same
	// lexical spelling — the exact-SQL-spelling filter matches neither
	// form, and only the Go-side canonical comparison finds the row.
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "books")
	linkDir := filepath.Join(tmp, "link")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Symlink(targetDir, linkDir); err != nil {
		t.Fatalf("symlink link: %v", err)
	}
	lexPath := filepath.Join(linkDir, "Author_Book_Title.m4b")
	canonicalPath := filepath.Join(targetDir, "Author_Book_Title.m4b")

	// Seed THREE rows sharing one path (a historical duplicate set):
	// rows 1 and 2 use the CANONICAL (resolved) spelling, row 3 the
	// LEXICAL (symlink) spelling. The index maps the path to the LOWEST
	// id (1).
	for _, row := range []struct {
		title string
		path  string
	}{
		{"Dup A", canonicalPath},
		{"Dup B", canonicalPath},
		{"Lexical B", lexPath},
	} {
		if _, err := h.svc.DB.Exec(
			`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
			 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
			row.title, row.path,
		); err != nil {
			t.Fatalf("seed duplicate: %v", err)
		}
	}

	// Load the snapshot the request uses, THEN delete the indexed row (id
	// 1) — the coderabbit race: the delete lands between the index load
	// and the getBook, so the entry's lookup finds the vanished row 1 and
	// the survivor was never mapped.
	pathIndex, err := h.loadSrcPathIndex()
	if err != nil {
		t.Fatalf("load path index: %v", err)
	}
	if _, ok := pathIndex.lookup(canonicalPath); !ok {
		t.Fatalf("snapshot does not map the path; want the indexed row 1")
	}
	if _, err := h.svc.DB.Exec(`DELETE FROM books WHERE id = 1`); err != nil {
		t.Fatalf("delete indexed row: %v", err)
	}

	// The re-check itself (a DB lookup that sees ALL surviving rows under
	// the cleaned-path comparison, not just the exact-SQL-spelling rows)
	// must return the LOWEST surviving id 2. Assert it directly so
	// reverting the real lookup to the dead in-index re-check fails here,
	// independent of the post that follows.
	surviving, ok, err := h.lookupSurvivingBook(canonicalPath)
	if err != nil {
		t.Fatalf("lookup surviving book: %v", err)
	}
	if !ok {
		t.Fatalf("re-check found no surviving book; want the surviving duplicate id 2")
	}
	if surviving.ID != 2 {
		t.Fatalf("re-check found book %d; want the surviving duplicate id 2", surviving.ID)
	}

	// The post must ALSO reuse the survivor through the handler path.
	// The post loads its own snapshot from the live table, so a plain
	// postBook would miss the vanished row and the re-check would never
	// run; the stale snapshot above (which maps row 1) is injected
	// instead, so the entry's lookup finds the vanished row 1, the
	// re-check finds row 2, and the response must be IT — not a fresh
	// insert, not a duplicate. The snapshot is NOT reloaded after the
	// deletes: its mapping (row 1) is exactly the shape the race produces,
	// and the re-check is what must find the survivor (finding R9 — a
	// reloaded snapshot would map a SURVIVING row and the post would
	// exercise a direct reuse, not the survivor re-check).
	h.svc.indexOverride = pathIndex
	book := postBook(t, h, lexPath)
	h.svc.indexOverride = nil
	if book.ID != 2 {
		t.Fatalf("re-add created/returned book %d; want the surviving book 2 (reuse, not a fresh insert)", book.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 2 {
		t.Errorf("books = %d; want 2 (surviving book 2 + the lexical historical row 3)", count)
	}

	// The second half pins the historical-spelling branch: the
	// exact-spelling rows (ids 1, 2) are gone, so only the LEXICAL row 3
	// survives. The injected snapshot maps the vanished row 1, so the
	// entry's lookup misses and the re-check must find the LEXICAL row 3 —
	// the old two-spelling SQL filter (src_path = raw OR src_path =
	// cleaned) matches NEITHER form of it, so an exact-match lookup would
	// miss it and the post would insert a fresh duplicate; the Go-side
	// canonical comparison finds it and REUSES row 3 (no insert).
	if _, err := h.svc.DB.Exec(`DELETE FROM books WHERE id IN (1, 2)`); err != nil {
		t.Fatalf("delete exact-spelling rows: %v", err)
	}
	h.svc.indexOverride = pathIndex
	book = postBook(t, h, lexPath)
	h.svc.indexOverride = nil
	if book.ID != 3 {
		t.Fatalf("lexical-row re-add created/returned book %d; want the lexical surviving book 3", book.ID)
	}
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (the lexical survivor must be reused, not duplicated)", count)
	}
}

// TestCreateBooksSurvivorRestoresPathIndex pins the F6 remedy: when the
// indexed row is deleted mid-batch and the re-check finds a surviving
// duplicate, the validated survivor is restored to the request's path
// index. Without the restore the SECOND entry of the same batch misses
// the dropped key and inserts a duplicate — the survivor's index mapping
// must survive its own reuse.
func TestCreateBooksSurvivorRestoresPathIndex(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	// Seed TWO rows sharing one path (a historical duplicate set); the
	// index maps the path to the LOWEST id (1).
	for _, title := range []string{"Dup A", "Dup B"} {
		if _, err := h.svc.DB.Exec(
			`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
			 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
			title, srcPath,
		); err != nil {
			t.Fatalf("seed duplicate: %v", err)
		}
	}
	// The race the request runs under: entry 1's lookup finds the indexed
	// row, the row is deleted between the index load and the read, and
	// entry 1's re-check finds the survivor (id 2) — which must be
	// restored to the index so entry 2 (same path, later in the SAME
	// request) reuses it instead of inserting a third row.
	pathIndex, err := h.loadSrcPathIndex()
	if err != nil {
		t.Fatalf("load path index: %v", err)
	}
	if _, err := h.svc.DB.Exec(`DELETE FROM books WHERE id = 1`); err != nil {
		t.Fatalf("delete indexed row: %v", err)
	}
	h.svc.indexOverride = pathIndex

	// A batch that lists the same path TWICE: both entries hit the
	// vanished-row branch and must reuse the survivor.
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: srcPath},
		{SrcPath: srcPath},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	h.svc.indexOverride = nil
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// Both entries resolve to the SAME survivor row (id 2), once each.
	if len(resp.Books) != 2 {
		t.Fatalf("created %d books; want 2 — body: %v", len(resp.Books), resp.Books)
	}
	for _, b := range resp.Books {
		if b.ID != 2 {
			t.Fatalf("entry resolved to book %d; want the survivor book 2", b.ID)
		}
	}
	// Exactly one row in the table: no third row from the index-miss
	// branch, and the deleted id 1 stays gone.
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 1 {
		t.Errorf("books = %d; want 1 (the survivor must be restored to the index, not re-inserted)", count)
	}
}

// TestCreateBooksStrandedRowsProbed pins the F5 remedy: when a later
// entry's insert fails, the rows that already committed still finish their
// source pass (cover + metadata) and their audit rows — the 500 must not
// strand them unprobed and unaudited (the pre-refactor shape probed each
// row right after its insert). The insert error is simulated by a unique
// index violation on src_path: the batch lists the same path twice, so the
// second INSERT collides with the first row while the first row is still
// awaiting its probe.
func TestCreateBooksStrandedRowsProbed(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	// The INSERT error is simulated with a BEFORE-insert trigger that
	// fails every INSERT whose src_path is NOT the committed first row's:
	// the batch lists the first row's path once (it inserts and commits)
	// plus a second entry at another path (the trigger errors) — the
	// shape the finding describes (entry A commits, entry B fails). A
	// UNIQUE index or a same-path duplicate would not work: the second
	// entry's pathIndex lookup reuses the committed row before the INSERT.
	if _, err := db.Exec(`CREATE TRIGGER fail_second_insert BEFORE INSERT ON books
		WHEN NEW.src_path <> '` + strings.ReplaceAll(src, "'", "''") + `'
		BEGIN
			SELECT RAISE(FAIL, 'second insert fails');
		END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: src},
		{SrcPath: "/lib/b.m4b"}, // the trigger fails this second INSERT after the first row committed
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500 — body: %s", w.Code, w.Body.String())
	}

	// The committed first row finished its cover pass: the extractor ran
	// and its file is on disk (the pre-refactor shape ran the probe right
	// after the insert; the stranded-row bug dropped it).
	entries, err := os.ReadDir(coversDir)
	if err != nil {
		t.Fatalf("read covers dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "1.jpg" {
		t.Errorf("covers dir = %v; want exactly the first book's extracted cover", entries)
	}
	// And its audit row exists (the probe's RecordBookAction ran).
	var audit int
	if err := db.QueryRow(`SELECT COUNT(*) FROM processing_jobs WHERE book_id = 1 AND action = 'import'`).Scan(&audit); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if audit != 1 {
		t.Errorf("audit rows = %d; want 1 (the committed row's probe must not be stranded)", audit)
	}
}

// TestCreateBooksResponseOrder pins the F4 remedy: the response lists
// rows in REQUEST order — a batch of [new A, existing B] returns [A, B],
// never [B, A]. A second batch that lists the same path twice captures
// ONE copy of the row (the reused entry), so the same ID never appears
// with two different cover_image_url values (a pre-probe copy and a
// post-probe copy).
func TestCreateBooksResponseOrder(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	// Seed the existing book B (id 1).
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
		 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
		"Existing B", "/lib/b.m4b",
	); err != nil {
		t.Fatalf("seed book B: %v", err)
	}

	// Batch [new A, existing B]: request order [fresh, reused].
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: "/lib/a.m4b"},
		{SrcPath: "/lib/b.m4b"},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Books) != 2 {
		t.Fatalf("created %d books; want 2 — body: %v", len(resp.Books), resp.Books)
	}
	if resp.Books[0].ID != 2 || resp.Books[1].ID != 1 {
		t.Errorf("response order = [%d %d]; want [2 1] (request order: new A then existing B)", resp.Books[0].ID, resp.Books[1].ID)
	}

	// Batch [B, B]: both entries reuse the seeded row — ONE copy, one ID,
	// no duplicate rows.
	reqBody, err = json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: "/lib/b.m4b"},
		{SrcPath: "/lib/b.m4b"},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req = httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w = httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var dupResp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&dupResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(dupResp.Books) != 2 {
		t.Fatalf("duplicate batch created %d books; want 2 — body: %v", len(dupResp.Books), dupResp.Books)
	}
	if dupResp.Books[0].ID != 1 || dupResp.Books[1].ID != 1 {
		t.Errorf("duplicate batch ids = [%d %d]; want [1 1]", dupResp.Books[0].ID, dupResp.Books[1].ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 2 {
		t.Errorf("books = %d; want 2 (A + B; the duplicate batch must not insert)", count)
	}
}

// TestCreateBooksDeletedRowDuringProbe pins the F11 remedy: a fresh row a
// concurrent DeleteBook removes between its insert and the response read
// is not dereferenced into a phantom — the response omits it (the
// remaining rows still come back) instead of panicking on the nil book.
func TestCreateBooksDeletedRowDuringProbe(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	// Batch [A, B]: both insert fresh. A's probe deletes B's row (the
	// concurrent-delete race: DeleteBook lands between B's insert and
	// B's finalized read, so that read must not dereference the vanished
	// row). B's probe runs while A's delete is in flight: the hook blocks
	// B's probe until the delete's goroutine signals completion (the
	// delete runs in its own goroutine, so the hook never deadlocks),
	// then B's read sees the row gone.
	deleteDone := make(chan struct{})
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		if bookID == 1 {
			go func() {
				ctx := chi.NewRouteContext()
				ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
				ctx.URLParams.Values = append(ctx.URLParams.Values, "2")
				req := httptest.NewRequest("DELETE", "/api/books/2", nil)
				req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
				w := httptest.NewRecorder()
				h.DeleteBook(w, req)
				close(deleteDone)
				close(ch)
			}()
		} else if bookID == 2 {
			go func() {
				<-deleteDone
				close(ch)
			}()
		} else {
			close(ch)
		}
		return ch
	}

	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: "/lib/a.m4b"},
		{SrcPath: "/lib/b.m4b"},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// The deleted row (B, id 2) is absent; the surviving row (A, id 1) is
	// present. A phantom copy of the deleted row would make the length 2.
	if len(resp.Books) != 1 {
		t.Fatalf("created %d books; want 1 (the deleted row must be omitted, not phantomed) — body: %v", len(resp.Books), resp.Books)
	}
	if resp.Books[0].ID != 1 {
		t.Fatalf("remaining book = %d; want the surviving book 1", resp.Books[0].ID)
	}
}

// TestCreateBooksConcurrentProbesBounded pins the F13 remedy: the source
// probes run OUTSIDE the intake lock, so the service-wide concurrency
// bound must come from the shared probe semaphore. The stub ffmpeg blocks
// while the first probe holds a slot, so the second request's probe can
// only finish after the first releases — with the unbounded shape (or a
// lock held across the probes) both would complete independently and the
// overlap assertion would be vacuous.
func TestCreateBooksConcurrentProbesBounded(t *testing.T) {
	srcDir := t.TempDir()
	for _, name := range []string{"a.m4b", "b.m4b"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("not really audio"), 0o644); err != nil {
			t.Fatalf("write source %s: %v", name, err)
		}
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	// The test pins the shared semaphore's bound: shrink it to ONE slot
	// so the second request's probe MUST wait for the first to release.
	// (The capacity itself is pinned by TestCreateBooksProbeSemaphoreShared.)
	h.svc.probeSem = make(chan struct{}, 1)

	// The first probe (a.m4b) is held; the second (b.m4b) can only start
	// after the first releases its probe slot. secondStarted fires when
	// the second probe reaches its hold — the moment the shared semaphore
	// handed it the slot — so releasing the first probe AFTER that signal
	// is the proof the semaphore serialized them (an unbounded shape would
	// have the second probe running concurrently, not waiting).
	holdA := make(chan struct{})
	releaseA := make(chan struct{})
	secondStarted := make(chan struct{})
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		if bookID == 1 {
			go func() {
				<-releaseA
				close(ch)
			}()
		} else if bookID == 2 {
			go func() {
				close(secondStarted)
				close(ch)
			}()
		}
		return ch
	}
	h.svc.ProbeStarted = func(bookID int64) {
		if bookID == 1 {
			close(holdA)
		}
	}

	firstResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: filepath.Join(srcDir, "a.m4b")}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		firstResults <- resp
	}()
	<-holdA

	secondResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: filepath.Join(srcDir, "b.m4b")}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		secondResults <- resp
	}()

	// While the first probe is held, the second request's probe CANNOT
	// run (the single shared slot is taken): the second response must not
	// be built until the first releases. The release fires only when the
	// SECOND probe reaches the hold — the semaphore proof — so the
	// assertion never passes by releasing early.
	select {
	case <-secondResults:
		t.Fatal("second request completed while the single probe slot was held")
	case <-time.After(150 * time.Millisecond):
	}
	// The second probe must NOT have reached its hold: the single slot is
	// still taken by the first probe.
	select {
	case <-secondStarted:
		t.Fatal("second probe started while the first held the single probe slot")
	default:
	}
	// Release the first probe; the second waits for its slot, then runs.
	close(releaseA)
	<-secondStarted
	if first := <-firstResults; len(first.Books) != 1 {
		t.Fatalf("first response = %d books; want 1", len(first.Books))
	}
	if second := <-secondResults; len(second.Books) != 1 {
		t.Fatalf("second response = %d books; want 1", len(second.Books))
	}
}

// TestCreateBooksProbeSemaphoreShared pins the F13 remedy's bound itself:
// the shared probe semaphore must exist and be shared across requests —
// the probes run OUTSIDE the intake lock, so without it every concurrent
// import with distinct paths could start a subprocess.
func TestCreateBooksProbeSemaphoreShared(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	// The semaphore is created on the first probe acquisition: run one
	// import, then the bound must be the shared intake limit.
	postBook(t, h, "/some/path/Author_Book_Title.m4b")
	if slots := h.svc.probeSlotsFor(); slots != intakeProbeConcurrency {
		t.Fatalf("probe semaphore capacity = %d; want %d (a shared bound on the intake probes)", slots, intakeProbeConcurrency)
	}
}

// TestCreateBooksReAddWaitsForProbe pins the F12 remedy: a re-add that
// reuses a book whose source pass is still in flight does not return 201
// until that pass completes — the client (Match) reads the book's source
// ASIN and authors once, so the 201 must not beat the metadata write.
// The first request's probe is held; the second request (same path) must
// be blocked on the in-flight probe and finish only after the release.
func TestCreateBooksReAddWaitsForProbe(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "a.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	h.svc.ProbeStarted = func(bookID int64) {
		close(probeEntered)
	}
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			<-releaseProbe
			close(ch)
		}()
		return ch
	}

	firstResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: src}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		firstResults <- resp
	}()
	<-probeEntered

	// The re-add (same path) must NOT return 201 while the first request's
	// probe is held: the row is reused, but its in-flight source pass
	// gates the response.
	secondResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: src}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		secondResults <- resp
	}()
	select {
	case <-secondResults:
		t.Fatal("re-add returned 201 while the first request's probe was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseProbe)
	first := <-firstResults
	second := <-secondResults
	if len(first.Books) != 1 || len(second.Books) != 1 {
		t.Fatalf("responses = [%d %d] books; want [1 1]", len(first.Books), len(second.Books))
	}
	if first.Books[0].ID != second.Books[0].ID {
		t.Fatalf("re-add returned book %d; want the same book %d", second.Books[0].ID, first.Books[0].ID)
	}
}

// TestCreateBooksSupersededProbeCannotRestoreMetadata pins the handoff
// between a captured intake waiter and a replacement probe: a PUT that
// re-probes the same source path supersedes the held intake probe, the
// superseded probe must not publish its snapshot, and the intake request
// must keep waiting for the REPLACEMENT (not return when the old channel
// closes). The PUT keeps src_path unchanged, so the path guard alone
// accepts the old probe's write; only the registration generation rejects
// it.
func TestCreateBooksSupersededProbeCannotRestoreMetadata(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// The intake request is the only probe that can reach the first hold
	// before the PUT is issued; the PUT's probe is the second. Both
	// signal from INSIDE their hold, so a bounded wait proves WHICH probe
	// is blocked. Cleanup releases both channels, so a failed setup or
	// assertion cannot strand a probe goroutine.
	intakeHeld := make(chan struct{})
	replacementHeld := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseReplacement := make(chan struct{})
	var releaseFirstOnce, releaseReplacementOnce sync.Once
	release := func(once *sync.Once, ch chan struct{}) {
		once.Do(func() { close(ch) })
	}
	t.Cleanup(func() {
		release(&releaseFirstOnce, releaseFirst)
		release(&releaseReplacementOnce, releaseReplacement)
	})
	waitClosed := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(postBookGoroutineTimeout):
			t.Fatalf("%s did not happen in time", what)
		}
	}
	var calls atomic.Int32
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		switch calls.Add(1) {
		case 1:
			close(intakeHeld)
			go func() {
				<-releaseFirst
				close(ch)
			}()
		case 2:
			close(replacementHeld)
			go func() {
				<-releaseReplacement
				close(ch)
			}()
		default:
			close(ch)
		}
		return ch
	}

	firstDone := postBookGoroutine(t, h, src)
	waitClosed(intakeHeld, "the intake probe reaching its hold")

	// The newer save probes the same source path: it deletes the old
	// snapshot and installs a fresh registration. The PUT waits for its
	// own probe, so it runs on its own goroutine.
	type putResult struct {
		w   *httptest.ResponseRecorder
		err error
	}
	putDone := make(chan putResult, 1)
	go func() {
		reqBody, err := json.Marshal(UpdateBookRequest{SrcPath: &src})
		if err != nil {
			putDone <- putResult{err: err}
			return
		}
		ctx := chi.NewRouteContext()
		ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
		ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
		req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
		w := httptest.NewRecorder()
		h.UpdateBook(w, req)
		putDone <- putResult{w: w}
	}()
	waitClosed(replacementHeld, "the replacement probe reaching its hold")

	// Stand in for the newer save's authoritative snapshot. The stale
	// intake probe overwrites it if its publication is not rejected.
	const sentinel = `{"sentinel":"newer save"}`
	if _, err := db.Exec(`INSERT INTO book_source_metadata (book_id, payload) VALUES (1, ?)
		ON CONFLICT(book_id) DO UPDATE SET payload = excluded.payload`, sentinel); err != nil {
		t.Fatalf("seed newer snapshot: %v", err)
	}

	release(&releaseFirstOnce, releaseFirst)
	// The intake request must NOT return when the displaced channel
	// closes: its newest registration (the PUT's probe) is still running.
	select {
	case <-firstDone:
		t.Fatal("intake returned while the replacement probe was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	var payload string
	if err := db.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = 1").Scan(&payload); err != nil {
		t.Fatalf("read metadata row: %v", err)
	}
	if payload != sentinel {
		t.Errorf("source metadata = %s; want the newer save's row %s (a superseded intake probe must not publish)", payload, sentinel)
	}

	release(&releaseReplacementOnce, releaseReplacement)
	select {
	case book, ok := <-firstDone:
		if !ok {
			t.Fatal("intake failed")
		}
		if book.ID != 1 {
			t.Fatalf("intake returned book %d; want 1", book.ID)
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("intake did not complete after the replacement probe was released")
	}
	select {
	case res := <-putDone:
		if res.err != nil {
			t.Fatalf("update request: %v", res.err)
		}
		if res.w.Code != http.StatusOK {
			t.Fatalf("update status = %d; want 200 — body: %s", res.w.Code, res.w.Body.String())
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("update did not complete after the replacement probe was released")
	}
	var rows int
	if err := db.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1").Scan(&rows); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("metadata rows = %d; want 1 (the replacement probe's snapshot)", rows)
	}
}

// TestCreateBooksRegistrationOrderedAgainstSourcePut pins the intake
// insert→register window: the row is visible before intake registers, so a
// source-path PUT can install its generation in that gap. Intake's late
// registration is NON-DISPLACING: it must skip its own probe instead of
// taking ownership from the live PUT generation, which would make both
// writes fail and leave the rewritten row without metadata.
func TestCreateBooksRegistrationOrderedAgainstSourcePut(t *testing.T) {
	srcDir := t.TempDir()
	srcA := filepath.Join(srcDir, "a.m4b")
	srcB := filepath.Join(srcDir, "b.m4b")
	for _, src := range []string{srcA, srcB} {
		if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
			t.Fatalf("write source %s: %v", src, err)
		}
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	entered := make(chan struct{})
	release := make(chan struct{})
	var releasePauseOnce sync.Once
	releasePause := func() { releasePauseOnce.Do(func() { close(release) }) }
	t.Cleanup(releasePause)
	h.svc.IntakeRegisterPause = func() {
		close(entered)
		<-release
	}

	// The PUT's probe is held so intake's registration runs while the
	// PUT's generation is LIVE. A displacing intake registration would
	// close that generation and reject the PUT's snapshot.
	putProbeHeld := make(chan struct{})
	releasePutProbe := make(chan struct{})
	var releasePutOnce sync.Once
	releasePut := func() { releasePutOnce.Do(func() { close(releasePutProbe) }) }
	t.Cleanup(releasePut)
	var heldOnce sync.Once
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		heldOnce.Do(func() { close(putProbeHeld) })
		go func() {
			<-releasePutProbe
			close(ch)
		}()
		return ch
	}

	createDone := postBookGoroutine(t, h, srcA)
	<-entered

	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reqBody, _ := json.Marshal(UpdateBookRequest{SrcPath: &srcB})
		ctx := chi.NewRouteContext()
		ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
		ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
		req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
		w := httptest.NewRecorder()
		h.UpdateBook(w, req)
		putDone <- w
	}()
	select {
	case <-putProbeHeld:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("the PUT did not reach its probe hold")
	}

	// Release the intake pause while the PUT's generation is live: intake
	// must skip its own probe and then wait on the PUT's.
	releasePause()
	select {
	case <-putDone:
		t.Fatal("source-path PUT returned while its probe was held")
	case <-time.After(150 * time.Millisecond):
	}

	releasePut()
	select {
	case book, ok := <-createDone:
		if !ok {
			t.Fatal("intake failed")
		}
		if book.ID != 1 {
			t.Fatalf("intake returned book %d; want 1", book.ID)
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("intake did not complete after the PUT's probe was released")
	}
	select {
	case w := <-putDone:
		if w.Code != http.StatusOK {
			t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("source-path PUT did not complete after its probe was released")
	}

	var srcPath string
	if err := db.QueryRow("SELECT src_path FROM books WHERE id = 1").Scan(&srcPath); err != nil {
		t.Fatalf("read src_path: %v", err)
	}
	if srcPath != srcB {
		t.Errorf("src_path = %q; want the PUT's path %q", srcPath, srcB)
	}
	var metadata int
	if err := db.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1").Scan(&metadata); err != nil {
		t.Fatalf("count source metadata: %v", err)
	}
	if metadata != 1 {
		t.Errorf("source metadata rows = %d; want 1 (the PUT's source revision stays authoritative)", metadata)
	}
}

// TestCreateBooksRegistrationSurvivesRequestCancellation pins the
// post-insert contract: the row is already committed when registration
// runs, so a client disconnect at that moment must not skip the book's
// source pass (degraded row) and import history.
func TestCreateBooksRegistrationSurvivesRequestCancellation(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.svc.IntakeRegisterPause = func() { cancel() }

	body, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: src}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(body)).WithContext(ctx)
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)

	var metadata int
	if err := db.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1").Scan(&metadata); err != nil {
		t.Fatalf("count metadata: %v", err)
	}
	if metadata != 1 {
		t.Errorf("metadata rows = %d; want 1 (the committed book still gets its source pass)", metadata)
	}
	var audit int
	if err := db.QueryRow(`SELECT COUNT(*) FROM processing_jobs WHERE book_id = 1 AND action = 'import'`).Scan(&audit); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if audit != 1 {
		t.Errorf("import audit rows = %d; want 1", audit)
	}
}

// TestCreateBooksReportsAbandonedProbe pins the terminal-outcome split: a
// source-path PUT that fails AFTER invalidating the snapshot ends its
// registration without probing. A concurrent re-add waiting on that
// registration must not report 201 (no snapshot exists); it gets an
// explicit retryable conflict.
func TestCreateBooksReportsAbandonedProbe(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	// The rewrite's snapshot capture fails: its table is gone.
	if _, err := db.Exec("DROP TABLE book_snapshots"); err != nil {
		t.Fatalf("drop snapshot table: %v", err)
	}

	intakeHeld := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseIntake := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseIntake)
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		close(intakeHeld)
		go func() {
			<-release
			close(ch)
		}()
		return ch
	}

	postDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: src}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		postDone <- w
	}()
	select {
	case <-intakeHeld:
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("intake probe did not reach its hold")
	}

	// The PUT invalidates the snapshot and registers a replacement, then
	// fails its snapshot capture — its probe never runs.
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reqBody, _ := json.Marshal(UpdateBookRequest{SrcPath: &src})
		ctx := chi.NewRouteContext()
		ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
		ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
		req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
		w := httptest.NewRecorder()
		h.UpdateBook(w, req)
		putDone <- w
	}()
	select {
	case w := <-putDone:
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("update status = %d; want 500 — body: %s", w.Code, w.Body.String())
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("update did not complete")
	}

	releaseIntake()
	select {
	case w := <-postDone:
		if w.Code != http.StatusConflict {
			t.Fatalf("intake status = %d; want 409 for an abandoned probe — body: %s", w.Code, w.Body.String())
		}
	case <-time.After(postBookGoroutineTimeout):
		t.Fatal("intake did not complete after the abandoned probe was released")
	}
}

// TestUpdateBookSourceRewriteClearsStaleSourceCover pins the cover
// invalidation on a source rewrite: the previous file's /covers/<id>.jpg
// must not keep serving when the new source has no art, while an override
// or explicitly supplied cover URL is preserved.
func TestUpdateBookSourceRewriteClearsStaleSourceCover(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     t.TempDir(),
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	seed := func(id int64, src, cover string) {
		t.Helper()
		if _, err := db.Exec(
			`INSERT INTO books (id, title, src_path, status, cover_image_url) VALUES (?, 'B', ?, 'pending', ?)`,
			id, src, cover,
		); err != nil {
			t.Fatalf("seed book %d: %v", id, err)
		}
	}
	coverOf := func(id int64) string {
		t.Helper()
		var cover string
		if err := db.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = ?", id).Scan(&cover); err != nil {
			t.Fatalf("read cover %d: %v", id, err)
		}
		return cover
	}

	newPath := "/new/b.m4b"
	explicit := "https://example.test/cover.jpg"

	// A source-derived cover is cleared.
	seed(1, "/old/a.m4b", "/covers/1.jpg")
	putBook(t, h, 1, UpdateBookRequest{SrcPath: &newPath})
	if got := coverOf(1); got != "" {
		t.Errorf("cover after source rewrite = %q; want empty (stale source art)", got)
	}

	// A non-source-derived cover is preserved.
	seed(2, "/old/a.m4b", "/covers/ovr-2-art.jpg")
	putBook(t, h, 2, UpdateBookRequest{SrcPath: &newPath})
	if got := coverOf(2); got != "/covers/ovr-2-art.jpg" {
		t.Errorf("override cover after source rewrite = %q; want it preserved", got)
	}

	// An explicitly supplied cover wins.
	seed(3, "/old/a.m4b", "/covers/3.jpg")
	putBook(t, h, 3, UpdateBookRequest{SrcPath: &newPath, CoverImageURL: &explicit})
	if got := coverOf(3); got != explicit {
		t.Errorf("explicit cover after source rewrite = %q; want %q", got, explicit)
	}
}

// TestCreateBooksSupersededProbeKeepsPublishedCover pins the staged cover
// publish: a probe whose generation is superseded must discard its own
// staged file without touching (or deleting) the cover the replacement
// probe already installed at the shared name.
func TestCreateBooksSupersededProbeKeepsPublishedCover(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	coversDir := t.TempDir()
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	intakeHeld := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		if calls.Add(1) == 1 {
			close(intakeHeld)
			go func() {
				<-releaseFirst
				close(ch)
			}()
		} else {
			close(ch)
		}
		return ch
	}

	firstDone := postBookGoroutine(t, h, src)
	<-intakeHeld

	// The newer save publishes the shared cover while the intake probe is
	// still held.
	putBook(t, h, 1, UpdateBookRequest{SrcPath: &src})
	dest := filepath.Join(coversDir, "1.jpg")
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("cover not published by the newer save: %v", err)
	}

	close(releaseFirst)
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("intake did not complete after the held probe was released")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("superseded probe removed the published cover: %v", err)
	}
	var cover string
	if err := db.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = 1").Scan(&cover); err != nil {
		t.Fatalf("read cover: %v", err)
	}
	if cover != "/covers/1.jpg" {
		t.Errorf("cover_image_url = %q; want /covers/1.jpg", cover)
	}
}

// TestCreateBooksWaitBoundedByBatchDeadline pins the replacement-wait bound:
// an in-flight probe that never completes must not hold a re-add past the
// request's metadata deadline. The request reports an explicit conflict
// instead of waiting forever.
func TestCreateBooksWaitBoundedByBatchDeadline(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{DB: db, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}
	if _, err := db.Exec(
		`INSERT INTO books (id, title, src_path, status) VALUES (1, 'B', '/lib/a.m4b', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// A live registration with no probe behind it: only the deadline can
	// end the wait.
	gen := h.svc.registerProbeWaiter(1)
	defer h.svc.waitProbeDone(1, gen)

	oldBudget := maxSourceMetadataBatchBudget
	maxSourceMetadataBatchBudget = -time.Second
	t.Cleanup(func() { maxSourceMetadataBatchBudget = oldBudget })

	body, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: "/lib/a.m4b"}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d; want 409 — body: %s", w.Code, w.Body.String())
	}
}

// TestUpdateBookSourceRewriteRollsBackWhenInvalidationFails pins the
// transactional source rewrite: the path UPDATE and the snapshot DELETE
// commit together, so a failed invalidation must leave the old path and
// its evidence intact instead of reporting a successful rewrite.
func TestUpdateBookSourceRewriteRollsBackWhenInvalidationFails(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{DB: db, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}
	if _, err := db.Exec(
		`INSERT INTO books (id, title, src_path, status) VALUES (1, 'B', '/old/a.m4b', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec("ALTER TABLE book_source_metadata RENAME TO book_source_metadata_unavailable"); err != nil {
		t.Fatalf("hide metadata table: %v", err)
	}

	newPath := "/new/b.m4b"
	reqBody, err := json.Marshal(UpdateBookRequest{SrcPath: &newPath})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
	req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.UpdateBook(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("update status = %d; want 500 — body: %s", w.Code, w.Body.String())
	}

	var srcPath string
	if err := db.QueryRow("SELECT src_path FROM books WHERE id = 1").Scan(&srcPath); err != nil {
		t.Fatalf("read src_path: %v", err)
	}
	if srcPath != "/old/a.m4b" {
		t.Errorf("src_path = %q; want the pre-rewrite path (failed invalidation must roll back)", srcPath)
	}
}

// TestUpdateBookSourcePathProbePublishesCover pins the lock ordering
// between UpdateBook and the source pass: the PUT registers its probe
// under the per-book lock but runs it AFTER that lock is released, so the
// cover publish (which takes the same non-reentrant lock) completes. The
// test configures both covers dir and ffmpeg, the production shape that
// made the old in-lock probe deadlock.
func TestUpdateBookSourcePathProbePublishesCover(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     t.TempDir(),
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	if _, err := db.Exec(
		`INSERT INTO books (id, title, src_path, status) VALUES (1, 'B', '', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		reqBody, _ := json.Marshal(UpdateBookRequest{SrcPath: &src})
		ctx := chi.NewRouteContext()
		ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
		ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
		req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
		w := httptest.NewRecorder()
		h.UpdateBook(w, req)
		done <- w
	}()
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source-path PUT deadlocked with cover extraction enabled")
	}

	var cover string
	if err := db.QueryRow("SELECT COALESCE(cover_image_url, '') FROM books WHERE id = 1").Scan(&cover); err != nil {
		t.Fatalf("read cover: %v", err)
	}
	if cover != "/covers/1.jpg" {
		t.Errorf("cover_image_url = %q; want /covers/1.jpg", cover)
	}
}

// TestCreateBooksUnrelatedImportDuringProbe pins the F14 remedy: a request
// for a DIFFERENT path completes while the first request's source probe is
// blocked. The old hook blocked the persistence phase, not a probe, so it
// passed even when the intake lock was held through extraction; this test
// blocks INSIDE the first request's probe and asserts the unrelated import
// finishes before the probe releases.
func TestCreateBooksUnrelatedImportDuringProbe(t *testing.T) {
	srcDir := t.TempDir()
	for _, name := range []string{"a.m4b", "b.m4b"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("not really audio"), 0o644); err != nil {
			t.Fatalf("write source %s: %v", name, err)
		}
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	probeEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	h.svc.ProbeStarted = func(bookID int64) {
		if bookID == 1 {
			close(probeEntered)
		}
	}
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		if bookID == 1 {
			go func() {
				<-releaseProbe
				close(ch)
			}()
		} else if bookID == 2 {
			go func() {
				close(secondEntered)
				close(ch)
			}()
		}
		return ch
	}

	firstResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: filepath.Join(srcDir, "a.m4b")}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		firstResults <- resp
	}()
	<-probeEntered

	// The unrelated import (a different path) completes while the first
	// request's probe is blocked: its probe enters (the second request is
	// no longer held by the first request's persistence), and its 201 is
	// returned — all before the first probe releases.
	secondResults := make(chan CreateBooksResponse, 1)
	go func() {
		reqBody, _ := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: filepath.Join(srcDir, "b.m4b")}}})
		req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
		w := httptest.NewRecorder()
		h.CreateBooks(w, req)
		var resp CreateBooksResponse
		_ = json.NewDecoder(w.Body).Decode(&resp)
		secondResults <- resp
	}()
	// The second request's probe must reach its hold WITHIN the timeout:
	// a regression that holds the intake lock across the first probe would
	// leave the second request blocked on the lock, and the receive below
	// would block forever (finding R1).
	select {
	case <-secondEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated import probe never started while the first request's probe was blocked")
	}
	select {
	case second := <-secondResults:
		if len(second.Books) != 1 || second.Books[0].SrcPath != filepath.Join(srcDir, "b.m4b") {
			t.Fatalf("unrelated import response = %v; want the b.m4b book", second.Books)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated import did not complete while the first request's probe was blocked")
	}
	close(releaseProbe)
	if first := <-firstResults; len(first.Books) != 1 {
		t.Fatalf("first response = %d books; want 1", len(first.Books))
	}
}

// TestCreateBooksCompletedRowNotReused pins the R4 remedy: a COMPLETED or
// FAILED row at the entry's src_path is not reused for the entry — it
// keeps its history, and the re-add starts a fresh pending row for the
// same source (a repeated add of the SAME pending source still returns
// the existing row; the completed/failed row is a different case).
func TestCreateBooksCompletedRowNotReused(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	// Seed a COMPLETED row at the path (the source was already processed).
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
		 VALUES (?, ?, '', 'done', datetime('now'), datetime('now'))`,
		"Done Book", srcPath,
	); err != nil {
		t.Fatalf("seed completed book: %v", err)
	}

	book := postBook(t, h, srcPath)
	if book.ID != 2 {
		t.Fatalf("re-add created/returned book %d; want a fresh pending book 2 (the completed row is history)", book.ID)
	}
	if book.Status != bookStatusPending {
		t.Errorf("re-add status = %q; want %q (the fresh row is pending)", book.Status, bookStatusPending)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 2 {
		t.Errorf("books = %d; want 2 (the completed row stays as history + the fresh pending row)", count)
	}
	var status string
	if err := h.svc.DB.QueryRow("SELECT status FROM books WHERE id = 1").Scan(&status); err != nil {
		t.Fatalf("read completed row status: %v", err)
	}
	if status != "done" {
		t.Errorf("completed row status = %q; want done (history kept)", status)
	}
}

// TestCreateBooksLookupFailureDrainsCommitted pins the R12 remedy: when a
// LATER entry's lookup fails (getBook on a malformed row), the rows that
// ALREADY committed finish their probes + audits — the 500 must not strand
// them (the committed-rows drain runs on the lookup-phase error paths too,
// not just the insert-phase ones).
func TestCreateBooksLookupFailureDrainsCommitted(t *testing.T) {
	h := newTestHandlerWithJobs(t)

	// A malformed historical row: release_date NULL fails the full-row
	// scan (scanBooks scans release_date into a string), so the entry's
	// getBook(existingID) errors.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (id, title, src_path, release_date, status, created_at, updated_at)
		 VALUES (1, 'Bad Row', '/lib/b.m4b', NULL, 'pending', datetime('now'), datetime('now'))`,
	); err != nil {
		t.Fatalf("seed bad row: %v", err)
	}

	// Batch [a, b]: a commits (its probe is pending), then b's lookup
	// finds the malformed row 1 and getBook fails — the drain must run.
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: "/lib/a.m4b"},
		{SrcPath: "/lib/b.m4b"},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500 — body: %s", w.Code, w.Body.String())
	}
	// The committed row (a, id 2) finished its probe: its audit row exists
	// (RecordBookAction ran — the pre-fix shape skipped the drain and
	// left the row unaudited).
	var audit int
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM processing_jobs WHERE book_id = 2 AND action = 'import'`).Scan(&audit); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if audit != 1 {
		t.Errorf("audit rows = %d; want 1 (the committed row's probe must not be stranded)", audit)
	}
}

// TestCreateBooksProbeResultsDiscardedOnRewrite pins the R5 remedy: a
// probe reads the source path, then an UpdateBook rewrite moves the row's
// src_path BEFORE the publish — the cover and metadata belong to the OLD
// path and are discarded (no cover URL, no metadata row), while an
// unchanged row publishes both.
func TestCreateBooksProbeResultsDiscardedOnRewrite(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// Rewrite the row's src_path while its probe holds (before the
	// publish): the probe's cover/metadata results are for the OLD path.
	rewriteDone := make(chan struct{})
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			if _, err := db.Exec(`UPDATE books SET src_path = '/lib/moved.m4b' WHERE id = 1`); err != nil {
				t.Errorf("rewrite src_path: %v", err)
			}
			close(rewriteDone)
			close(ch)
		}()
		return ch
	}

	book := postBook(t, h, src)
	<-rewriteDone
	// The moved row published NOTHING: no cover URL, and no metadata row
	// (the persist guard rejected the old-path snapshot).
	if book.CoverImageURL != "" {
		t.Errorf("cover_image_url = %q; want empty (the probe read the OLD path)", book.CoverImageURL)
	}
	var meta int
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1`).Scan(&meta); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if meta != 0 {
		t.Errorf("metadata rows = %d; want 0 (the snapshot belongs to the old path)", meta)
	}
	if _, err := os.Stat(filepath.Join(coversDir, "1.jpg")); !os.IsNotExist(err) {
		t.Errorf("cover file left behind after the rewrite: %v", err)
	}
}

// TestCreateBooksProbeResultsDiscardedWhenRewrittenAfterPrecheck pins the
// R14 remedy: the persist's path check is ATOMIC with the publish — a
// rewrite landing AFTER the pre-check but BEFORE the INSERT must still
// leave the snapshot unpersisted. The pre-fix shape checked the path in
// one statement and INSERTed in the next; the rewrite between them
// published the old-path snapshot under the moved book's ID.
func TestCreateBooksProbeResultsDiscardedWhenRewrittenAfterPrecheck(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// The rewrite lands WHILE the cover pass is held: CoverStarted fires
	// when the probe reaches the cover pass (the row exists by then) and
	// performs the rewrite on the request's own goroutine — a goroutine
	// spawned from INSIDE the hook would run AFTER the hook returns, so
	// the release would close before the rewrite landed. When the cover's
	// publish guard runs (after the hold) the row is MOVED, and the
	// persist's pre-check rejects the old-path snapshot under the new
	// statement.
	releaseCover := make(chan struct{})
	h.svc.CoverStarted = func(bookID int64) {
		if _, err := db.Exec(`UPDATE books SET src_path = '/lib/moved.m4b' WHERE id = 1`); err != nil {
			t.Errorf("rewrite src_path: %v", err)
		}
		<-releaseCover
	}
	go func() {
		// The release runs only after the rewrite has landed: the cover
		// hook performs it synchronously before blocking on this channel.
		time.Sleep(100 * time.Millisecond)
		close(releaseCover)
	}()
	book := postBook(t, h, src)
	if book.CoverImageURL != "" {
		t.Errorf("cover_image_url = %q; want empty (the probe read the OLD path)", book.CoverImageURL)
	}
	var meta int
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1`).Scan(&meta); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if meta != 0 {
		t.Errorf("metadata rows = %d; want 0 (the snapshot belongs to the old path)", meta)
	}
	if _, err := os.Stat(filepath.Join(coversDir, "1.jpg")); !os.IsNotExist(err) {
		t.Errorf("cover file left behind after the rewrite: %v", err)
	}
}

// TestCreateBooksProbeResultsRewrittenToSymlink pins the P2 remedy's
// contract: a rewrite to a SYMLINKED equivalent of the probed path
// (EvalSymlinks resolves both to the same file) passes the pre-check.
// The guarded statement's exact-match WHERE rejects the probed spelling
// for the symlinked row, but the stored-path re-publish (finding:
// unchanged symlink sources persist their metadata) lands the snapshot
// under the row's CURRENT stored spelling instead: the same source was
// read, so the evidence must not be lost to a spelling mismatch.
func TestCreateBooksProbeResultsRewrittenToSymlink(t *testing.T) {
	tmp := t.TempDir()
	real := filepath.Join(tmp, "book.m4b")
	if err := os.WriteFile(real, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	lnk := filepath.Join(tmp, "link.m4b")
	if err := os.Symlink(real, lnk); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// The probe is held at the cover pass; the row's src_path is rewritten
	// to the symlinked equivalent of the source it read. EvalSymlinks
	// resolves both to the same file, so the pre-check's bookStillAtProbedPath
	// accepts the rewrite and the persist proceeds — but the guarded
	// statement's exact-match WHERE (id = ? AND src_path = probedPath)
	// compares spellings, not resolved paths, so the symlinked row misses
	// it and the snapshot never lands under it. The post-statement
	// re-check re-reads the symlinked row, re-runs the comparison, and
	// agrees the source is the same file: it is a belt-and-braces guard,
	// not the decider.
	releaseCover := make(chan struct{})
	h.svc.CoverStarted = func(bookID int64) {
		if _, err := db.Exec(`UPDATE books SET src_path = ? WHERE id = 1`, lnk); err != nil {
			t.Errorf("rewrite src_path to symlink: %v", err)
		}
		<-releaseCover
	}
	go func() {
		// The release runs only after the rewrite has landed: the cover
		// hook performs it synchronously before blocking on this channel.
		time.Sleep(100 * time.Millisecond)
		close(releaseCover)
	}()
	book := postBook(t, h, lnk)
	if book.CoverImageURL != "/covers/1.jpg" {
		t.Errorf("cover_image_url = %q; want /covers/1.jpg (the symlinked equivalent is the same source)", book.CoverImageURL)
	}
	var meta int
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1`).Scan(&meta); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if meta != 1 {
		t.Errorf("metadata rows = %d; want 1 (the stored-path re-publish lands the snapshot under the symlink spelling)", meta)
	}
}

// TestCreateBooksProbeResultsPublishedWhenUnchanged pins the R5 remedy's
// positive side: an unchanged row publishes its probe results (the cover
// URL and the metadata row both land).
func TestCreateBooksProbeResultsPublishedWhenUnchanged(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	coversDir := t.TempDir()
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		CoversDir:     coversDir,
		FFmpeg:        stubFFmpegForCovers(t, filepath.Join(t.TempDir(), "args")),
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	book := postBook(t, h, src)
	if book.CoverImageURL != "/covers/1.jpg" {
		t.Fatalf("cover_image_url = %q; want /covers/1.jpg", book.CoverImageURL)
	}
	var meta int
	if err := db.QueryRow(`SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1`).Scan(&meta); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if meta != 1 {
		t.Errorf("metadata rows = %d; want 1 (the unchanged row publishes its snapshot)", meta)
	}
}

// TestCreateBooksBatchReAddWaitsForInsertedProbe pins the R10 remedy: a
// fresh row becomes reusable when the intake lock releases, but its wait
// channel must already be registered (at INSERT time) — a re-add inside
// the SAME batch that lists the row twice must wait for the in-flight
// probe, not return 201 before the source metadata exists.
func TestCreateBooksBatchReAddWaitsForInsertedProbe(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}

	// A's probe holds; B's re-add (the second entry, same path) must wait
	// for it. The hold fires only when the re-add's waiter is found, so a
	// missing registration (the pre-fix shape) would let the batch
	// complete WITHOUT the probe ever holding.
	holdEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	h.svc.ProbeHold = func(bookID int64) <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			if bookID == 1 {
				close(holdEntered)
				<-releaseProbe
			}
			close(ch)
		}()
		return ch
	}

	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{
		{SrcPath: src},
		{SrcPath: src},
	}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	// The batch must NOT complete while A's probe holds: the re-add's
	// waiter was registered at insert time, so the response waits for it.
	done := make(chan struct{})
	go func() {
		h.CreateBooks(w, req)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("batch completed while the inserted row's probe was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseProbe)
	<-done
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	var resp CreateBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Books) != 2 {
		t.Fatalf("created %d books; want 2 (the re-add returns the same row twice)", len(resp.Books))
	}
	if resp.Books[0].ID != resp.Books[1].ID {
		t.Errorf("ids = [%d %d]; want the same row twice", resp.Books[0].ID, resp.Books[1].ID)
	}
	<-holdEntered
}

// TestCreateBooksSurvivorRevalidatedAgainstRewrittenRow pins the R11
// remedy: the survivor re-check reads the row inside the SAME cursor, and
// an UpdateBook rewrite landing between the cursor's selection and the
// revalidation makes the fallback SKIP the moved book instead of
// returning it for the old path (the old two-query shape returned the
// moved book).
func TestCreateBooksSurvivorRevalidatedAgainstRewrittenRow(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	// Seed TWO rows at the entry's path: the index maps the LOWEST id, and
	// the re-check runs on the vanished row — the cursor reads the SURVIVING
	// row and the hook moves it before the revalidation, so the fallback
	// must SKIP the moved row and insert fresh instead of returning it.
	for _, title := range []string{"Dup A", "Dup B"} {
		if _, err := h.svc.DB.Exec(
			`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
			 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
			title, srcPath,
		); err != nil {
			t.Fatalf("seed duplicate: %v", err)
		}
	}
	// The index maps the path to the LOWEST id (row 1); row 1 is deleted
	// so the re-check runs on the survivor — the coderabbit race shape.
	pathIndex, err := h.loadSrcPathIndex()
	if err != nil {
		t.Fatalf("load path index: %v", err)
	}
	if _, ok := pathIndex.lookup(srcPath); !ok {
		t.Fatalf("snapshot does not map the path; want the indexed row 1")
	}
	if _, err := h.svc.DB.Exec(`DELETE FROM books WHERE id = 1`); err != nil {
		t.Fatalf("delete indexed row: %v", err)
	}

	// The rewrite hook fires BEFORE the cursor opens: the survivor moves
	// to another path, so the fallback must SKIP the moved row (the old
	// two-query shape returned it for the old path).
	h.svc.SurvivorRewriteHook = func(canonicalSrc string) {
		if _, err := h.svc.DB.Exec(`UPDATE books SET src_path = '/lib/moved.m4b' WHERE id = 2`); err != nil {
			t.Errorf("rewrite survivor: %v", err)
		}
	}
	book, ok, err := h.lookupSurvivingBook(srcPath)
	if err != nil {
		t.Fatalf("lookup surviving book: %v", err)
	}
	if ok {
		t.Fatalf("survivor re-check returned book %d; want the moved row skipped (fresh insert)", book.ID)
	}
}

// TestCreateBooksSurvivorCompletedDuringProbe pins the R15 remedy: the
// survivor is the row the cursor CHECKED — a worker that completed the
// indexed book between the index load and the survivor lookup (the path
// never changes) leaves the completed row as history, so the re-add must
// NOT reuse it; with another pending survivor the re-check finds THAT
// row, and with no survivor it inserts a fresh row. The pre-fix shape
// reloaded the row by id and returned the full row; the re-check now
// returns the cursor's OWN checked row — a PARTIAL model carrying the
// cursor's id/src_path/status and nothing else (finding R15).
func TestCreateBooksSurvivorCompletedDuringProbe(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"

	// Seed THREE rows sharing one path (a historical duplicate set): the
	// index maps the path to the LOWEST id (1).
	for _, title := range []string{"Dup A", "Dup B", "Dup C"} {
		if _, err := h.svc.DB.Exec(
			`INSERT INTO books (title, src_path, release_date, status, created_at, updated_at)
			 VALUES (?, ?, '', 'pending', datetime('now'), datetime('now'))`,
			title, srcPath,
		); err != nil {
			t.Fatalf("seed duplicate: %v", err)
		}
	}
	pathIndex, err := h.loadSrcPathIndex()
	if err != nil {
		t.Fatalf("load path index: %v", err)
	}
	if _, ok := pathIndex.lookup(srcPath); !ok {
		t.Fatalf("snapshot does not map the path; want the indexed row 1")
	}

	// The provenance pin (finding R15): the returned survivor IS the row
	// the cursor checked — a PARTIAL model carrying the cursor's own
	// id/src_path/status and NOTHING else. The pre-fix shape reloaded the
	// full row through getBook; a full re-read is the race itself (it
	// hands back a LATER row version whose status may have gone
	// completed/failed without a path change). A title-only re-read would
	// surface here: the partial model leaves Title empty.
	surviving, ok, err := h.lookupSurvivingBook(srcPath)
	if err != nil {
		t.Fatalf("lookup surviving book: %v", err)
	}
	if !ok {
		t.Fatalf("re-check found no survivor; want book 1")
	}
	if surviving.ID != 1 || surviving.SrcPath != srcPath || surviving.Status != bookStatusPending {
		t.Fatalf("survivor = %d %q %q; want the cursor's own row 1 %q %q",
			surviving.ID, surviving.SrcPath, surviving.Status, srcPath, bookStatusPending)
	}
	if surviving.Title != "" {
		t.Errorf("survivor title = %q; want empty — the returned row is the cursor's partial row, not a full re-read", surviving.Title)
	}

	// The race shape: row 1 (the LOWEST row, the one the cursor checks)
	// completes WITHOUT its path changing (a worker finished the book),
	// the index mapping is dropped, and the entry's lookup misses.
	if _, err := h.svc.DB.Exec(`UPDATE books SET status = 'done' WHERE id = 1`); err != nil {
		t.Fatalf("complete indexed row: %v", err)
	}
	pathIndex.remove(srcPath)
	h.svc.indexOverride = pathIndex

	// The completed row 1 must NOT be the returned survivor: the cursor
	// skips it (its status is history) and the pending survivor 2 is
	// returned with ITS checked values.
	surviving, ok, err = h.lookupSurvivingBook(srcPath)
	if err != nil {
		t.Fatalf("lookup surviving book: %v", err)
	}
	if !ok {
		t.Fatalf("re-check found no survivor; want the pending book 2")
	}
	if surviving.ID != 2 || surviving.Status != bookStatusPending {
		t.Fatalf("re-check found book %d status %q; want the pending survivor book 2 %q", surviving.ID, surviving.Status, bookStatusPending)
	}

	// The post must reuse the pending survivor through the handler path:
	// the mapping is restored (the shape a survivor reuse leaves behind),
	// and the completed history row 1 is not reused.
	pathIndex.add(srcPath, surviving.ID)
	reused := postBook(t, h, srcPath)
	h.svc.indexOverride = nil
	if reused.ID != 2 {
		t.Fatalf("re-add created/returned book %d; want the pending survivor book 2", reused.ID)
	}

	// The negative half: row 2 completes too, so NO pending row survives.
	// The re-add must insert a fresh row instead of reusing the completed
	// history.
	if _, err := h.svc.DB.Exec(`UPDATE books SET status = 'done' WHERE id = 2`); err != nil {
		t.Fatalf("complete survivor: %v", err)
	}
	pathIndex.remove(srcPath)
	h.svc.indexOverride = pathIndex
	created := postBook(t, h, srcPath)
	h.svc.indexOverride = nil
	if created.ID <= 2 {
		t.Fatalf("re-add reused the completed history (book %d); want a fresh row", created.ID)
	}
	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books").Scan(&count); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if count != 4 {
		t.Errorf("books = %d; want 4 (2 completed history rows + 1 fresh row + the untouched row 3)", count)
	}
}

// TestCreateBooksExpiredProbeSkipsSlot pins the R13 remedy: an EXPIRED
// batch's probes do not occupy the shared semaphore — the backlog writes
// its degraded rows and audit records without a slot, so a single-slot
// probe semaphore never deadlocks behind expired rows.
func TestCreateBooksExpiredProbeSkipsSlot(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(src, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	db := newTestDB(t)
	h := &Handler{svc: &Services{
		DB:            db,
		FFprobe:       "ffprobe-missing",
		ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1),
	}}
	// A single-slot semaphore, permanently occupied: an expired probe
	// must still complete (the slot wait is skipped), while a NON-expired
	// probe would block on the slot.
	h.svc.probeSem = make(chan struct{}, 1)
	h.svc.probeSem <- struct{}{}

	oldBudget := maxSourceMetadataBatchBudget
	t.Cleanup(func() { maxSourceMetadataBatchBudget = oldBudget })
	maxSourceMetadataBatchBudget = -time.Second

	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: src}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}
	// The expired probe finished without a slot: its degraded row and
	// audit record exist.
	var payload string
	if err := db.QueryRow(`SELECT payload FROM book_source_metadata WHERE book_id = 1`).Scan(&payload); err != nil {
		t.Fatalf("fetch source metadata row: %v", err)
	}
	var audit int
	if err := db.QueryRow(`SELECT COUNT(*) FROM processing_jobs WHERE book_id = 1 AND action = 'import'`).Scan(&audit); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if audit != 1 {
		t.Errorf("audit rows = %d; want 1 (the expired probe still audits)", audit)
	}
}

// TestResolveSymlinkedDir pins the R3 remedy: a path whose directory is
// symlinked resolves to the target form (Clean collapses ".." before the
// symlinked components are seen), and a symlinked FILENAME stays lexical
// (the basename is the entry's own name).
func TestResolveSymlinkedDir(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "target")
	link := filepath.Join(tmp, "link")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// The directory itself is a symlink: the resolved form wins.
	if got := resolveSymlinkedDir(filepath.Join(link, "a.m4b")); got != filepath.Join(target, "a.m4b") {
		t.Errorf("resolveSymlinkedDir(%s) = %s; want %s", filepath.Join(link, "a.m4b"), got, filepath.Join(target, "a.m4b"))
	}
	// The ".." crosses the symlink: Clean collapses it BEFORE the symlink
	// components are seen, so the raw spellings differ and the resolved
	// form makes them agree.
	crossing := filepath.Join(link, "..", "link", "a.m4b")
	if got, want := resolveSymlinkedDir(crossing), resolveSymlinkedDir(filepath.Join(link, "a.m4b")); got != want {
		t.Errorf("crossing spelling %s resolved to %s; want %s", crossing, got, want)
	}
	// The FILE is a symlink under the symlinked directory: the function
	// resolves the DIRECTORY (EvalSymlinks(dir)) and keeps the file
	// basename — the symlinked file name itself is NOT resolved.
	fileLink := filepath.Join(link, "f.m4b")
	if err := os.Symlink(filepath.Join(target, "real.m4b"), fileLink); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if got, want := resolveSymlinkedDir(fileLink), filepath.Join(target, "f.m4b"); got != want {
		t.Errorf("resolveSymlinkedDir(%s) = %s; want %s", fileLink, got, want)
	}
}

// TestBookStillAtProbedPath pins the R5 publish guard: the row's current
// src_path must still name the probed spelling (or a symlinked equivalent)
// — a rewrite to ANOTHER file invalidates the probe results.
func TestBookStillAtProbedPath(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{DB: db}}
	if _, err := db.Exec(
		`INSERT INTO books (title, src_path, status) VALUES ('B', '/lib/a.m4b', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}

	if !h.bookStillAtProbedPath(1, "/lib/a.m4b") {
		t.Error("unchanged src_path rejected; want the probe still valid")
	}
	if _, err := db.Exec(`UPDATE books SET src_path = '/lib/renamed.m4b' WHERE id = 1`); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if h.bookStillAtProbedPath(1, "/lib/a.m4b") {
		t.Error("moved src_path accepted; want the probe results discarded")
	}
	// A rewrite to a symlinked equivalent of the probed path is the SAME
	// source and stays valid.
	if err := os.MkdirAll(filepath.Join(t.TempDir(), "x"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tmp := t.TempDir()
	real := filepath.Join(tmp, "real.m4b")
	lnk := filepath.Join(tmp, "link.m4b")
	if err := os.WriteFile(real, []byte("x"), 0o644); err != nil {
		t.Fatalf("write real: %v", err)
	}
	if err := os.Symlink(real, lnk); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := db.Exec(`UPDATE books SET src_path = ? WHERE id = 1`, lnk); err != nil {
		t.Fatalf("rewrite to link: %v", err)
	}
	if !h.bookStillAtProbedPath(1, real) {
		t.Error("symlinked equivalent rejected; want the same source accepted")
	}
	if h.bookStillAtProbedPath(1, filepath.Join(tmp, "other.m4b")) {
		t.Error("unrelated path accepted; want the probe results discarded")
	}
}

// TestPublishSnapshotWritesWhenPathStillMatches pins the fallback's
// outcome contract: a matching stored path is NOT proof that the earlier
// guarded write landed. With no row present, the fallback must perform the
// idempotent write and report stored instead of assuming success.
func TestPublishSnapshotWritesWhenPathStillMatches(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{DB: db}}
	if _, err := db.Exec(
		`INSERT INTO books (title, src_path, status) VALUES ('B', '/lib/a.m4b', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	gen := h.svc.registerProbeWaiter(1)
	defer h.svc.waitProbeDone(1, gen)

	if got := h.publishSnapshotUnderStoredPath(1, audio.DegradedSourceMetadata("retry"), "/lib/a.m4b", gen); got != probePublishStored {
		t.Fatalf("fallback outcome = %v; want stored", got)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = 1").Scan(&count); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if count != 1 {
		t.Errorf("metadata rows = %d; want 1 (a matching path alone must not skip the guarded write)", count)
	}
}

// TestProbeWaiterGenerationOwnership pins the registry contract: only the
// registration that owns an entry may close it or remove it, a displaced
// registration's captured channel is woken, and a registration is not
// installed over a live one.
func TestProbeWaiterGenerationOwnership(t *testing.T) {
	s := &Services{}

	first := s.registerProbeWaiter(7)
	firstWaiter, ok := s.currentProbeWaiter(7)
	if !ok || firstWaiter.gen != first {
		t.Fatalf("current waiter = %+v (ok=%v); want generation %d", firstWaiter, ok, first)
	}
	second := s.registerProbeWaiter(7)
	select {
	case <-firstWaiter.ch:
	default:
		t.Fatal("displaced registration's channel was not closed; a captured waiter would block forever")
	}

	// The superseded probe's completion must not touch the newer entry.
	s.waitProbeDone(7, first)
	if current, ok := s.currentProbeWaiter(7); !ok || current.gen != second {
		t.Fatalf("completion of superseded probe left registration %+v (ok=%v); want generation %d", current, ok, second)
	}

	// The owning probe's completion removes the entry and wakes waiters.
	current, _ := s.currentProbeWaiter(7)
	s.waitProbeDone(7, second)
	select {
	case <-current.ch:
	default:
		t.Fatal("owning probe's completion did not close its channel")
	}
	if _, ok := s.currentProbeWaiter(7); ok {
		t.Fatal("owning probe's completion left the registration in place")
	}
}

// TestProbeRegistryConcurrentAccess overlaps the registry's operations;
// the race detector is the assertion. Every writer (registration,
// completion, abandon) and every reader (waiter snapshot, current lookup,
// abandoned check) touches the service-wide map.
func TestProbeRegistryConcurrentAccess(t *testing.T) {
	s := &Services{}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := int64(i % 4)
			switch i % 4 {
			case 0:
				gen := s.registerProbeWaiter(id)
				s.waitProbeDone(id, gen)
			case 1:
				s.tryRegisterProbeWaiter(id)
			case 2:
				s.probeWaitersFor([]int64{id})
				s.currentProbeWaiter(id)
			default:
				s.failProbeWaiter(id, 1)
				s.probeAbandoned(id)
			}
		}(i)
	}
	wg.Wait()
}

// TestPersistSourceMetadataOutcomes pins the three-way publish decision:
// the current generation stores, a superseded generation is discarded
// without touching the stored row, and a failed readiness query reports
// unknown state instead of being collapsed into either outcome.
func TestPersistSourceMetadataOutcomes(t *testing.T) {
	db := newTestDB(t)
	h := &Handler{svc: &Services{DB: db}}
	if _, err := db.Exec(`INSERT INTO books (title, src_path, status) VALUES ('B', '/lib/a.m4b', 'pending')`); err != nil {
		t.Fatalf("seed book: %v", err)
	}

	gen := h.tryRegisterReuseProbe(context.Background(), 1)
	if gen == 0 {
		t.Fatal("reuse registration skipped a book with no snapshot and no probe")
	}
	// The check and the registration share the per-book lock, so a live
	// probe is never displaced by a delayed reuse registration.
	if again := h.tryRegisterReuseProbe(context.Background(), 1); again != 0 {
		t.Fatalf("reuse registration over a live probe = %d; want 0", again)
	}
	if got := h.persistSourceMetadata(1, audio.DegradedSourceMetadata("current"), "/lib/a.m4b", gen); got != probePublishStored {
		t.Fatalf("current generation outcome = %v; want stored", got)
	}
	const sentinel = `{"sentinel":"newer revision"}`
	if _, err := db.Exec(`UPDATE book_source_metadata SET payload = ? WHERE book_id = 1`, sentinel); err != nil {
		t.Fatalf("seed newer payload: %v", err)
	}

	superseding := h.svc.registerProbeWaiter(1)
	h.svc.waitProbeDone(1, superseding)
	// A stored row alone now blocks a reuse registration: the count is
	// rechecked under the same lock, not trusted from the intake scan.
	if got := h.tryRegisterReuseProbe(context.Background(), 1); got != 0 {
		t.Fatalf("reuse registration over a stored snapshot = %d; want 0", got)
	}
	superseding = h.svc.registerProbeWaiter(1)
	if got := h.persistSourceMetadata(1, audio.DegradedSourceMetadata("stale"), "/lib/a.m4b", gen); got != probePublishSuperseded {
		t.Fatalf("superseded generation outcome = %v; want superseded", got)
	}
	var payload string
	if err := db.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = 1").Scan(&payload); err != nil {
		t.Fatalf("read stored payload: %v", err)
	}
	if payload != sentinel {
		t.Errorf("superseded probe published: payload = %s; want the newer revision %s", payload, sentinel)
	}

	if got := h.persistSourceMetadata(1, audio.DegradedSourceMetadata("fresh"), "/lib/a.m4b", superseding); got != probePublishStored {
		t.Fatalf("current generation after supersession = %v; want stored", got)
	}

	// A readiness read that cannot run is unknown state: the publish must
	// fail closed instead of reporting stored or superseded.
	if _, err := db.Exec("ALTER TABLE books RENAME TO books_unavailable"); err != nil {
		t.Fatalf("hide books table: %v", err)
	}
	if got := h.persistSourceMetadata(1, audio.DegradedSourceMetadata("unknown"), "/lib/a.m4b", superseding); got != probePublishReadinessFailed {
		t.Fatalf("failed readiness query = %v; want readinessFailed", got)
	}
}

func TestDeriveTitleStripsExtensionsAndASINBrackets(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "author initial before title",
			path: "/library/Ursula K. Le Guin - The Left Hand of Darkness",
			want: "Ursula K Le Guin The Left Hand Of Darkness",
		},
		{
			name: "author initial with audio extension",
			path: "/library/Ursula K. Le Guin - The Left Hand of Darkness.m4b",
			want: "Ursula K Le Guin The Left Hand Of Darkness",
		},
		{
			name: "volume number",
			path: "/library/Book Vol. 2",
			want: "Book Vol 2",
		},
		{
			name: "single audio file",
			path: "/some/path/Author_Book_Title.m4b",
			want: "Author Book Title",
		},
		{
			name: "apostrophe contraction",
			path: "/library/01 Kane's Fate.mp3",
			want: "01 Kane's Fate",
		},
		{
			name: "typographic apostrophe contraction",
			path: "/library/Charlotte’s Web.m4b",
			want: "Charlotte’s Web",
		},
		{
			// The author-credit separator is REPLACED by a space (not
			// kept): the match page's author guard must recognize the
			// credit at the whitespace boundary, since the stored title
			// carries no separator.
			name: "author credit separator becomes a space",
			path: "/library/Micky Carre - Love the Bombshells 2.m4b",
			want: "Micky Carre Love The Bombshells 2",
		},
		{
			name: "trailing ASIN bracket with audio extension",
			path: "/library/Warlock [B0FSN4SLRG].m4b",
			want: "Warlock",
		},
		{
			name: "trailing ASIN bracket on long title",
			path: "/library/Harem University, the Complete Series [B0FRV58T4Z].m4b",
			want: "Harem University, The Complete Series",
		},
		{
			name: "trailing ASIN brace without audio extension",
			path: "/library/Warlock {B0FSN4SLRG}",
			want: "Warlock",
		},
		{
			name: "trailing lowercase ASIN bracket",
			path: "/library/Warlock [b0fsn4slrg].m4b",
			want: "Warlock",
		},
		{
			name: "ASIN bracket alone",
			path: "/library/[B0FSN4SLRG].m4b",
			want: "Untitled",
		},
		{
			name: "non-ASIN bracket kept",
			path: "/library/Warlock [Special Edition].m4b",
			want: "Warlock [Special Edition]",
		},
		{
			name: "non-trailing ASIN bracket kept",
			path: "/library/Warlock [B0FSN4SLRG] Book Three.m4b",
			want: "Warlock [B0FSN4SLRG] Book Three",
		},
		{
			name: "ASIN bracket with surrounding whitespace",
			path: "/library/Warlock [ B0FSN4SLRG ].m4b",
			want: "Warlock",
		},
		{
			name: "underscore separator before ASIN bracket",
			path: "/library/Warlock_[B0FSN4SLRG].m4b",
			want: "Warlock",
		},
		{
			name: "ASIN token findASINs rejects is kept",
			path: "/library/Warlock [B0FSN4SLRG_].m4b",
			want: "Warlock [B0FSN4SLRG ]",
		},
		{
			name: "mismatched square-open bracket kept",
			path: "/library/Warlock [B0FSN4SLRG}.m4b",
			want: "Warlock [B0FSN4SLRG}",
		},
		{
			name: "mismatched brace-open bracket kept",
			path: "/library/Warlock {B0FSN4SLRG].m4b",
			want: "Warlock {B0FSN4SLRG]",
		},
		{
			name: "underscore padding after ASIN bracket",
			path: "/library/Warlock [B0FSN4SLRG]_.m4b",
			want: "Warlock",
		},
		{
			name: "non-breaking space after ASIN bracket",
			path: "/library/Warlock [B0FSN4SLRG]\u00a0.m4b",
			want: "Warlock",
		},
		{
			name: "dash padding after ASIN brace",
			path: "/library/Warlock {B0FSN4SLRG}-.m4b",
			want: "Warlock",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveTitle(tc.path); got != tc.want {
				t.Errorf("deriveTitle(%q) = %q; want %q", tc.path, got, tc.want)
			}
		})
	}
}

// newTestHandlerWithJobs returns a handler whose ProcessingService is real,
// so RecordBookAction writes (and tests can assert) terminal audit rows.
func newTestHandlerWithJobs(t *testing.T) *Handler {
	t.Helper()
	db := newTestDB(t)
	return &Handler{svc: &Services{DB: db, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}
}

func TestCreateBooksRecordsImportAuditRow(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	srcPath := "/some/path/Author_Book_Title.m4b"
	reqBody, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: srcPath}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}

	var count int
	if err = h.svc.DB.QueryRow("SELECT COUNT(*) FROM processing_jobs").Scan(&count); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if count != 1 {
		t.Fatalf("processing_jobs rows = %d; want exactly 1", count)
	}
	var dbStatus, dbAction, dbDetail string
	var dbBookID int64
	err = h.svc.DB.QueryRow("SELECT status, action, book_id, detail FROM processing_jobs").Scan(&dbStatus, &dbAction, &dbBookID, &dbDetail)
	if err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if dbStatus != "done" {
		t.Errorf("status = %q; want done", dbStatus)
	}
	if dbAction != "import" {
		t.Errorf("action = %q; want import", dbAction)
	}
	if dbBookID != 1 {
		t.Errorf("book_id = %d; want 1", dbBookID)
	}
	if dbDetail != srcPath {
		t.Errorf("detail = %q; want the source path %q", dbDetail, srcPath)
	}
}

func TestUpdateBookRecordsMetadataAuditRow(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Original Title', 'pending')`)

	newTitle := "Changed Title"
	reqBody, err := json.Marshal(UpdateBookRequest{Title: &newTitle})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Keys = append(rctx.URLParams.Keys, "id")
	rctx.URLParams.Values = append(rctx.URLParams.Values, "1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	w := httptest.NewRecorder()
	h.UpdateBook(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}

	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM processing_jobs").Scan(&count); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if count != 1 {
		t.Fatalf("processing_jobs rows = %d; want exactly 1", count)
	}
	var dbStatus, dbAction, dbDetail string
	var dbBookID int64
	if err := h.svc.DB.QueryRow("SELECT status, action, book_id, detail FROM processing_jobs").Scan(&dbStatus, &dbAction, &dbBookID, &dbDetail); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if dbStatus != "done" {
		t.Errorf("status = %q; want done", dbStatus)
	}
	if dbAction != "metadata_update" {
		t.Errorf("action = %q; want metadata_update", dbAction)
	}
	if dbBookID != 1 {
		t.Errorf("book_id = %d; want 1", dbBookID)
	}
	if dbDetail != "Changed Title" {
		t.Errorf("detail = %q; want the book title", dbDetail)
	}
}

func TestUpdateBookLifecycleOnlyWritesNoAuditRow(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'My Book', 'matched')`)

	// The book page's re-match action: a bare status flip, plus the other
	// lifecycle fields (status message, dest path, format). None of these is
	// catalog metadata, so the record timeline must stay quiet.
	newStatus := "pending"
	newStatusMessage := "re-matching"
	newDestPath := "/out/My_Book.m4b"
	formatType := "m4b"
	reqBody, err := json.Marshal(UpdateBookRequest{
		Status:        &newStatus,
		StatusMessage: &newStatusMessage,
		DestPath:      &newDestPath,
		FormatType:    &formatType,
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("PUT", "/api/books/1", bytes.NewReader(reqBody))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Keys = append(rctx.URLParams.Keys, "id")
	rctx.URLParams.Values = append(rctx.URLParams.Values, "1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	w := httptest.NewRecorder()
	h.UpdateBook(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}

	// The lifecycle fields still landed (the gate must not swallow the update)
	// — it only skips history for them.
	var status, dest, format string
	if err := h.svc.DB.QueryRow("SELECT status, dest_path, format_type FROM books WHERE id = 1").
		Scan(&status, &dest, &format); err != nil {
		t.Fatalf("read book: %v", err)
	}
	if status != newStatus || dest != newDestPath || format != formatType {
		t.Errorf("book update lost: (%q, %q, %q)", status, dest, format)
	}

	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM processing_jobs").Scan(&count); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if count != 0 {
		t.Errorf("processing_jobs rows = %d; want 0 (lifecycle-only update recorded no audit row)", count)
	}
}

func putBook(t *testing.T, h *Handler, bookID int64, body UpdateBookRequest) {
	t.Helper()
	reqBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, fmt.Sprint(bookID))
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/books/%d", bookID), bytes.NewReader(reqBody))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.UpdateBook(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
}

func sourceMetadataFields(t *testing.T, snap map[string]any) map[string]map[string]any {
	t.Helper()
	raw, ok := snap["fields"].(map[string]any)
	if !ok {
		t.Fatalf("payload fields = %T, want object", snap["fields"])
	}
	out := make(map[string]map[string]any, len(raw))
	for key, value := range raw {
		field, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("payload fields[%s] = %T, want object", key, value)
		}
		out[key] = field
	}
	return out
}

func wantAllFieldStatuses(t *testing.T, snap map[string]any, status string) {
	t.Helper()
	fields := sourceMetadataFields(t, snap)
	if len(fields) != 11 {
		t.Errorf("payload carries %d fields, want 11", len(fields))
	}
	for key, field := range fields {
		if field["status"] != status {
			t.Errorf("field %s status = %v, want %s", key, field["status"], status)
		}
	}
}

func TestCreateBooksPersistsSourceMetadata(t *testing.T) {
	srcDir := t.TempDir()
	for _, name := range []string{"1.mp3", "2.mp3"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	ffprobe, respDir := stubFFprobeForMetadata(t)
	writeProbeSidecar(t, respDir, "1.mp3",
		`{"format": {"duration": "300.0", "tags": {"title": "Stub Title", "album_artist": "Stub Author", "audible_asin": "B0STUBSTUB"}}, "streams": []}`)
	writeProbeSidecar(t, respDir, "2.mp3",
		`{"format": {"duration": "400.0", "tags": {"title": "Stub Title"}}, "streams": []}`)

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: ffprobe}}
	book := postBook(t, h, srcDir)

	snap := metadataPayloadFor(t, h.svc.DB, book.ID)
	// New snapshots must carry the current schema: the pending-list
	// projection treats anything older as incomplete evidence, so a
	// producer that forgot the bump would silently disable prefilling.
	if snap["schema"] != float64(audio.SourceMetadataSchema) {
		t.Errorf("schema = %v, want %d", snap["schema"], audio.SourceMetadataSchema)
	}
	if snap["source_kind"] != "folder" {
		t.Errorf("source_kind = %v, want folder", snap["source_kind"])
	}
	if snap["files_total"] != float64(2) || snap["files_probed"] != float64(2) {
		t.Errorf("files_total/files_probed = %v/%v, want 2/2", snap["files_total"], snap["files_probed"])
	}
	if snap["duration_seconds"] != float64(700) {
		t.Errorf("duration_seconds = %v, want 700", snap["duration_seconds"])
	}
	fields := sourceMetadataFields(t, snap)
	if title, ok := fields["title"]; !ok || title["status"] != "present" {
		t.Fatalf("title field = %v, want present", title)
	}
	titleValues, _ := fields["title"]["values"].([]any)
	if len(titleValues) != 1 || titleValues[0] != "Stub Title" {
		t.Errorf("title values = %v, want [Stub Title]", titleValues)
	}
	if asin := fields["asin"]; asin["status"] != "present" || asin["source"] != "embedded" {
		t.Errorf("asin field = %v, want present/embedded", asin)
	}
}

func TestCreateBooksPersistsDegradedMetadataWithoutFFprobe(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	h := newTestHandler(t)
	book := postBook(t, h, srcDir)

	snap := metadataPayloadFor(t, h.svc.DB, book.ID)
	if snap["source_kind"] != "unknown" {
		t.Errorf("source_kind = %v, want unknown", snap["source_kind"])
	}
	wantAllFieldStatuses(t, snap, "error")
}

func TestCreateBooksIntakeSurvivesProbeFailure(t *testing.T) {
	srcDir := t.TempDir()
	for _, name := range []string{"1.mp3", "2.mp3"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	// No sidecars: the stub exits 1 on every file.
	ffprobe, _ := stubFFprobeForMetadata(t)

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: ffprobe}}
	book := postBook(t, h, srcDir)

	snap := metadataPayloadFor(t, h.svc.DB, book.ID)
	wantAllFieldStatuses(t, snap, "error")
	files, ok := snap["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("files = %v, want 2 per-file entries", snap["files"])
	}
	first, _ := files[0].(map[string]any)
	if first["error"] == nil || first["error"] == "" {
		t.Errorf("files[0].error empty, want the probe failure")
	}
}

// TestCreateBooksBatchBudgetSkipsLateMetadata checks that once the
// per-request metadata budget is exhausted the remaining books still get a
// row, but a degraded one with the budget-exceeded cause.
func TestCreateBooksBatchBudgetSkipsLateMetadata(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ffprobe, respDir := stubFFprobeForMetadata(t)
	writeProbeSidecar(t, respDir, "1.mp3",
		`{"format": {"duration": "300.0", "tags": {"title": "Stub Title"}}, "streams": []}`)

	oldBudget := maxSourceMetadataBatchBudget
	t.Cleanup(func() { maxSourceMetadataBatchBudget = oldBudget })
	// An already-passed deadline: the first book's attachment is skipped
	// too, which isolates the budget path from extraction.
	maxSourceMetadataBatchBudget = -time.Second

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: ffprobe}}
	body, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: srcDir}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.CreateBooks(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}

	var payload string
	if err := h.svc.DB.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = 1").Scan(&payload); err != nil {
		t.Fatalf("fetch source metadata row: %v", err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		t.Fatalf("decode source metadata payload: %v", err)
	}
	wantAllFieldStatuses(t, snap, "error")
	if !strings.Contains(snap["fields"].(map[string]any)["title"].(map[string]any)["error"].(string), "budget exhausted") {
		t.Errorf("title error = %v, want the budget-exceeded cause", snap["fields"])
	}
}

// TestCreateBooksBatchDeadlineCancelsInFlightExtraction checks that an
// extraction started just before the batch deadline is bounded by it: the
// probe pass is canceled when the budget expires, the book still gets a
// (degraded) row, and intake returns long before the probe would finish.
func TestCreateBooksBatchDeadlineCancelsInFlightExtraction(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// A slow ffprobe stand-in: sleeps 30s (detached from the pipe so the
	// kill does not leave a blocked writer) before emitting a successful
	// probe. If the deadline never canceled it, the row would say present.
	respDir := t.TempDir()
	writeProbeSidecar(t, respDir, "1.mp3",
		`{"format": {"duration": "300.0", "tags": {"title": "Stub Title"}}, "streams": []}`)
	bin := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
for last; do :; done
# The sleeper's stdio goes to /dev/null, not the inherited probe pipe:
# when the deadline SIGKILLs the shell, the orphan must not hold the
# write end open and block the probe reader for the full sleep.
sleep 30 >/dev/null 2>&1 &
wait
base=$(basename "$last")
cat "` + respDir + `/${base}.json"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub ffprobe: %v", err)
	}

	oldBudget := maxSourceMetadataBatchBudget
	t.Cleanup(func() { maxSourceMetadataBatchBudget = oldBudget })
	maxSourceMetadataBatchBudget = 300 * time.Millisecond

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: bin}}
	body, err := json.Marshal(CreateBooksRequest{Books: []CreateBookEntry{{SrcPath: srcDir}}})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/books", bytes.NewReader(body))
	w := httptest.NewRecorder()
	start := time.Now()
	h.CreateBooks(w, req)
	elapsed := time.Since(start)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d; want 201 — body: %s", w.Code, w.Body.String())
	}

	// The probe was killed at the deadline, not run to success.
	snap := metadataPayloadFor(t, h.svc.DB, 1)
	wantAllFieldStatuses(t, snap, "error")
	fields := sourceMetadataFields(t, snap)
	if !strings.Contains(fields["title"]["error"].(string), "all 1 probed files failed") {
		t.Errorf("title error = %v, want the all-failed message", fields["title"])
	}
	files, ok := snap["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("files = %v, want one per-file entry", snap["files"])
	}
	first, _ := files[0].(map[string]any)
	if first["error"] == nil || first["error"] == "" {
		t.Errorf("files[0].error empty, want the canceled-probe failure")
	}
	if elapsed > 5*time.Second {
		t.Errorf("intake took %v, want the probe canceled at the ~300ms deadline", elapsed)
	}
}

func TestUpdateBookLeavesSourceMetadataUntouched(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ffprobe, respDir := stubFFprobeForMetadata(t)
	writeProbeSidecar(t, respDir, "1.mp3",
		`{"format": {"duration": "300.0", "tags": {"title": "Stub Title"}}, "streams": []}`)

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: ffprobe}}
	book := postBook(t, h, srcDir)

	var before string
	if err := h.svc.DB.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = ?", book.ID).Scan(&before); err != nil {
		t.Fatalf("read payload before: %v", err)
	}

	newTitle := "Catalog Title"
	newASIN := "B0ZZZZZZZZ"
	newRuntime := 60
	putBook(t, h, book.ID, UpdateBookRequest{Title: &newTitle, ASIN: &newASIN, RuntimeLengthMinutes: &newRuntime})

	var title, asin string
	var runtime int
	if err := h.svc.DB.QueryRow("SELECT title, asin, runtime_length_minutes FROM books WHERE id = ?", book.ID).
		Scan(&title, &asin, &runtime); err != nil {
		t.Fatalf("query updated book: %v", err)
	}
	if title != newTitle || asin != newASIN || runtime != newRuntime {
		t.Errorf("book = %q/%q/%d, want %q/%q/%d", title, asin, runtime, newTitle, newASIN, newRuntime)
	}

	var after string
	if err := h.svc.DB.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = ?", book.ID).Scan(&after); err != nil {
		t.Fatalf("read payload after: %v", err)
	}
	if after != before {
		t.Errorf("source metadata payload changed on Save-match:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestDeleteBookCascadesSourceMetadata(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ffprobe, respDir := stubFFprobeForMetadata(t)
	writeProbeSidecar(t, respDir, "1.mp3",
		`{"format": {"duration": "300.0", "tags": {"title": "Stub Title"}}, "streams": []}`)

	db := newTestDB(t)
	// DeleteBook sweeps under the per-book lock, so the handler needs a
	// ProcessingSvc sharing the DB (the delete reaches the lock, not an
	// early 409/500).
	h := &Handler{svc: &Services{DB: db, FFprobe: ffprobe, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}
	book := postBook(t, h, srcDir)
	if _, err := h.svc.DB.Exec("SELECT 1 FROM book_source_metadata WHERE book_id = ?", book.ID); err != nil {
		t.Fatalf("row missing before delete: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, fmt.Sprint(book.ID))
	req := httptest.NewRequest("DELETE", fmt.Sprintf("/api/books/%d", book.ID), nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.DeleteBook(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d; want 204 — body: %s", w.Code, w.Body.String())
	}

	var count int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM book_source_metadata WHERE book_id = ?", book.ID).Scan(&count); err != nil {
		t.Fatalf("count metadata rows: %v", err)
	}
	if count != 0 {
		t.Errorf("book_source_metadata rows = %d; want 0 (cascade)", count)
	}
}

// TestDeleteBookRefusesInFlightJob pins the F3 server guard: a book whose
// processing job is queued or running must not be deletable. Deleting it
// would leave the worker running against a book row the job no longer
// references (processing_jobs.book_id is ON DELETE SET NULL).
func TestDeleteBookRefusesInFlightJob(t *testing.T) {
	for _, status := range []string{jobStatusQueued, jobStatusRunning} {
		t.Run(status, func(t *testing.T) {
			h := newTestHandlerWithJobs(t)
			if _, err := h.svc.DB.Exec(
				`INSERT INTO books (id, title, status) VALUES (1, 'Busy Book', 'processing')`,
			); err != nil {
				t.Fatalf("seed book: %v", err)
			}
			if _, err := h.svc.DB.Exec(
				`INSERT INTO processing_jobs (id, book_id, status) VALUES ('job-1', 1, ?)`, status,
			); err != nil {
				t.Fatalf("seed job: %v", err)
			}

			ctx := chi.NewRouteContext()
			ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
			ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
			req := httptest.NewRequest("DELETE", "/api/books/1", nil)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
			w := httptest.NewRecorder()
			h.DeleteBook(w, req)
			if w.Code != http.StatusConflict {
				t.Fatalf("delete status = %d; want 409 — body: %s", w.Code, w.Body.String())
			}
			if body := w.Body.String(); !strings.Contains(body, "cancel") {
				t.Errorf("refusal body = %q; want the cancel remedy", body)
			}

			var books int
			if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = 1").Scan(&books); err != nil {
				t.Fatalf("count books: %v", err)
			}
			if books != 1 {
				t.Errorf("books = %d; want the book preserved while its job is in flight", books)
			}
		})
	}
}

// TestDeleteBookAllowsTerminalJobs is the guard's complement: a finished,
// failed, or cancelled job no longer blocks deletion.
func TestDeleteBookAllowsTerminalJobs(t *testing.T) {
	for _, status := range []string{"done", "error", jobStatusCancelled} {
		t.Run(status, func(t *testing.T) {
			h := newTestHandlerWithJobs(t)
			if _, err := h.svc.DB.Exec(
				`INSERT INTO books (id, title, status) VALUES (1, 'Free Book', 'done')`,
			); err != nil {
				t.Fatalf("seed book: %v", err)
			}
			if _, err := h.svc.DB.Exec(
				`INSERT INTO processing_jobs (id, book_id, status) VALUES ('job-1', 1, ?)`, status,
			); err != nil {
				t.Fatalf("seed job: %v", err)
			}

			ctx := chi.NewRouteContext()
			ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
			ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
			req := httptest.NewRequest("DELETE", "/api/books/1", nil)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
			w := httptest.NewRecorder()
			h.DeleteBook(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("delete status = %d; want 204 — body: %s", w.Code, w.Body.String())
			}
			// A 204 alone does not prove the delete ran: the handler also
			// answers 204 after a zero-row DELETE, so assert the row is gone
			// or a predicate that blocks terminal jobs would pass this test.
			var books int
			if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = 1").Scan(&books); err != nil {
				t.Fatalf("count books: %v", err)
			}
			if books != 0 {
				t.Errorf("books = %d; want 0 (a terminal job must not block the delete)", books)
			}
		})
	}
}

// TestDeleteBookFailsClosedWhenJobStateUnreadable pins the guard's
// fail-closed contract: a table-read failure (here: the jobs table is
// absent) must answer 500, never a 204, and the book row must survive —
// a book whose job state could not be established is never deleted.
func TestDeleteBookFailsClosedWhenJobStateUnreadable(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	if _, err := h.svc.DB.Exec(
		`INSERT INTO books (id, title, status) VALUES (1, 'Unreadable State', 'pending')`,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	// Dropping the table makes ONLY the job-state read fail deterministically
	// ("no such table: processing_jobs"); the books table stays readable for
	// the post-call assertion.
	if _, err := h.svc.DB.Exec("DROP TABLE processing_jobs"); err != nil {
		t.Fatalf("drop processing_jobs: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, "1")
	req := httptest.NewRequest("DELETE", "/api/books/1", nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.DeleteBook(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete status = %d; want 500 — body: %s", w.Code, w.Body.String())
	}
	var books int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = 1").Scan(&books); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if books != 1 {
		t.Errorf("books = %d; want the book preserved when its job state is unreadable", books)
	}
}

// TestDeleteBookNeverSeededIDIsNoOp pins the guarded DELETE's zero-rows
// fallthrough: an id that was never in the books table makes the guarded
// statement match 0 rows, the re-count is 0, the exists check confirms 0,
// and the handler answers 204 (idempotent) — not 409/500. A cover file for
// that id is cleaned in the same pass: a rowless id with a stray cover is
// an orphan by definition, so the idempotent delete removes it too.
func TestDeleteBookNeverSeededIDIsNoOp(t *testing.T) {
	coversDir := t.TempDir()
	coverID := int64(99)
	db := newTestDB(t)
	// The no-op delete still runs the cover sweep under the per-book lock,
	// so the handler needs a ProcessingSvc sharing the DB.
	h := &Handler{svc: &Services{DB: db, CoversDir: coversDir, ProcessingSvc: NewProcessingService(db, &audio.Processor{}, 1)}}
	coverPath := filepath.Join(coversDir, fmt.Sprintf("%d.jpg", coverID))
	if err := os.WriteFile(coverPath, []byte("art"), 0o644); err != nil {
		t.Fatalf("seed cover: %v", err)
	}

	ctx := chi.NewRouteContext()
	ctx.URLParams.Keys = append(ctx.URLParams.Keys, "id")
	ctx.URLParams.Values = append(ctx.URLParams.Values, fmt.Sprint(coverID))
	req := httptest.NewRequest("DELETE", fmt.Sprintf("/api/books/%d", coverID), nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, ctx))
	w := httptest.NewRecorder()
	h.DeleteBook(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d; want 204 — body: %s", w.Code, w.Body.String())
	}
	var books int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = ?", coverID).Scan(&books); err != nil {
		t.Fatalf("count books: %v", err)
	}
	if books != 0 {
		t.Errorf("books = %d; want 0 (the fallthrough must not create a row)", books)
	}
	if _, err := os.Stat(coverPath); !os.IsNotExist(err) {
		t.Errorf("stray cover for a rowless id must be cleaned by the idempotent delete: %v", err)
	}
}

// TestCreateBookSurvivesMetadataInsertFailure pins the log-only contract
// of persistSourceMetadata: when the book_source_metadata INSERT fails
// (here: the table is absent) intake must still return 201 and the book
// row must exist.
func TestCreateBookSurvivesMetadataInsertFailure(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	db := newTestDB(t)
	if _, err := db.Exec("DROP TABLE book_source_metadata"); err != nil {
		t.Fatalf("drop metadata table: %v", err)
	}

	h := &Handler{svc: &Services{DB: db}}
	book := postBook(t, h, srcDir)

	var status string
	if err := h.svc.DB.QueryRow("SELECT status FROM books WHERE id = ?", book.ID).Scan(&status); err != nil {
		t.Fatalf("query created book: %v", err)
	}
	if status != "pending" {
		t.Errorf("book status = %q; want pending", status)
	}
}

// TestUpdateBookAuthorsOnlyKeepsNarrators pins the F11 contract: a request
// that supplies ONLY authors replaces the author rows and leaves the
// narrator rows untouched — the old delete-everything-then-insert shape
// wiped narrators on any authors-only metadata update.
func TestUpdateBookAuthorsOnlyKeepsNarrators(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'My Book', 'matched')`)
	h.svc.DB.Exec(`INSERT INTO people (book_id, name, role) VALUES
		(1, 'Jane Author', 'author'),
		(1, 'Old Narrator', 'narrator')`)

	putBook(t, h, 1, UpdateBookRequest{
		Authors: []PersonUpdate{{Name: "New Author"}},
	})

	var authorCount, narratorCount int
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM people WHERE book_id = 1 AND role = 'author'`).Scan(&authorCount); err != nil {
		t.Fatalf("count authors: %v", err)
	}
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM people WHERE book_id = 1 AND role = 'narrator'`).Scan(&narratorCount); err != nil {
		t.Fatalf("count narrators: %v", err)
	}
	if authorCount != 1 {
		t.Errorf("author rows = %d; want 1 (the replacement)", authorCount)
	}
	if narratorCount != 1 {
		t.Errorf("narrator rows = %d; want 1 (must survive an authors-only update)", narratorCount)
	}

	var authorName string
	if err := h.svc.DB.QueryRow(`SELECT name FROM people WHERE book_id = 1 AND role = 'author'`).Scan(&authorName); err != nil {
		t.Fatalf("read author name: %v", err)
	}
	if authorName != "New Author" {
		t.Errorf("author name = %q; want New Author", authorName)
	}
}

// TestUpdateBookEmptyAuthorsListClearsAuthors pins the F11 distinction
// between "role absent" (nil — leave untouched) and "role present but
// empty" (empty slice — replace with nothing).
func TestUpdateBookEmptyAuthorsListClearsAuthors(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'My Book', 'matched')`)
	h.svc.DB.Exec(`INSERT INTO people (book_id, name, role) VALUES
		(1, 'Jane Author', 'author'),
		(1, 'Sam Narrator', 'narrator')`)

	putBook(t, h, 1, UpdateBookRequest{
		Authors: []PersonUpdate{},
	})

	var authorCount, narratorCount int
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM people WHERE book_id = 1 AND role = 'author'`).Scan(&authorCount); err != nil {
		t.Fatalf("count authors: %v", err)
	}
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM people WHERE book_id = 1 AND role = 'narrator'`).Scan(&narratorCount); err != nil {
		t.Fatalf("count narrators: %v", err)
	}
	if authorCount != 0 {
		t.Errorf("author rows = %d; want 0 (empty list clears)", authorCount)
	}
	if narratorCount != 1 {
		t.Errorf("narrator rows = %d; want 1 (must survive)", narratorCount)
	}
}

// TestUpdateBookPeopleOnlySucceeds pins the F20 contract: a request that
// carries ONLY people fields is a valid update (no 400 "no fields to
// update") and writes no books-column change.
func TestUpdateBookPeopleOnlySucceeds(t *testing.T) {
	h := newTestHandlerWithJobs(t)
	h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'My Book', 'matched')`)
	h.svc.DB.Exec(`INSERT INTO people (book_id, name, role) VALUES (1, 'Old Author', 'author')`)

	putBook(t, h, 1, UpdateBookRequest{
		Authors: []PersonUpdate{{Name: "Solo Author"}},
	})

	var authorCount int
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM people WHERE book_id = 1 AND role = 'author'`).Scan(&authorCount); err != nil {
		t.Fatalf("count authors: %v", err)
	}
	if authorCount != 1 {
		t.Errorf("author rows = %d; want 1", authorCount)
	}
}

// TestListBooksAllIDsReportsTotalAndTruncation pins the F21 contract: the
// all_ids response carries the FULL match count (total) and a truncated
// flag, so a client never mistakes a capped ID list for the whole matching
// set. The over-cap case is TestListBooksAllIDSCapTruncates.
func TestListBooksAllIDsReportsTotalAndTruncation(t *testing.T) {
	h := newTestHandler(t)
	for i := range 5 {
		h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (?, 'Book ' || ?, 'pending')`, i+1, i+1)
	}
	for i := range 2 {
		h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (?, 'Other ' || ?, 'done')`, 100+i, i+1)
	}

	// Under the cap: total = matches, truncated false.
	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?all_ids=1&status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d — body: %s", w.Code, w.Body.String())
	}
	var under struct {
		Total     int     `json:"total"`
		Truncated bool    `json:"truncated"`
		IDs       []int64 `json:"ids"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &under); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if under.Total != 5 || len(under.IDs) != 5 || under.Truncated {
		t.Errorf("uncapped: total=%d ids=%d truncated=%v; want 5/5/false", under.Total, len(under.IDs), under.Truncated)
	}
}

// TestListBooksAllIDSCapTruncates seeds more books than maxBookIDs and pins
// that the response cuts at the cap while total/truncated report the rest.
func TestListBooksAllIDSCapTruncates(t *testing.T) {
	h := newTestHandler(t)
	const extra = 10
	// Seed one row per id, 1..maxBookIDs+extra, via a recursive CTE
	// (modernc sqlite has no generate_series table function).
	stmt := `INSERT INTO books (id, title, status)
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < ` + fmt.Sprint(maxBookIDs+extra) + `)
		SELECT n, 'Book ' || n, 'pending' FROM seq`
	if _, err := h.svc.DB.Exec(stmt); err != nil {
		t.Fatalf("seed books: %v", err)
	}

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?all_ids=1&status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d — body: %s", w.Code, w.Body.String())
	}
	var res struct {
		Total     int     `json:"total"`
		Truncated bool    `json:"truncated"`
		IDs       []int64 `json:"ids"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	wantTotal := maxBookIDs + extra
	if res.Total != wantTotal {
		t.Errorf("total = %d; want %d (the full match count)", res.Total, wantTotal)
	}
	if !res.Truncated {
		t.Error("truncated = false; want true (payload cut at the cap)")
	}
	if len(res.IDs) != maxBookIDs {
		t.Errorf("ids = %d; want the cap %d", len(res.IDs), maxBookIDs)
	}
}

// TestStoredIndexMetadataFreshness pins the stored-snapshot freshness gate:
// an in-place source rewrite (same path, changed size or mtime) must NOT
// reuse the stored index snapshot — the live probe runs instead.
func TestStoredIndexMetadataFreshness(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.svc.DB.Exec(`
		CREATE TABLE source_index (
			path TEXT PRIMARY KEY,
			name TEXT, type TEXT, size INTEGER, modtime TEXT, payload TEXT,
			indexed_at TEXT, seen_at TEXT
		)`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mp3")
	body := []byte("0123456789")
	if err := os.WriteFile(src, body, 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(src)
	modtime := info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z")
	complete := `{"schema":3,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"duration_seconds":5,"files":[{"file":"a.mp3","duration_seconds":5}],"fields":{}}`

	t.Run("fresh source reuses snapshot", func(t *testing.T) {
		if _, err := h.svc.DB.Exec(
			`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
			 VALUES (?, 'a.mp3', 'file', ?, ?, ?, datetime('now'), datetime('now'))`,
			canonicalRoot(src), info.Size(), modtime, complete); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(src); snap == nil {
			t.Fatal("fresh stored snapshot not reused")
		}
	})

	t.Run("size changed falls to live probe", func(t *testing.T) {
		if _, err := h.svc.DB.Exec(`UPDATE source_index SET size = ? WHERE path = ?`,
			999, canonicalRoot(src)); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(src); snap != nil {
			t.Fatal("stale (size-mismatched) snapshot was reused")
		}
	})

	t.Run("mtime changed falls to live probe", func(t *testing.T) {
		if _, err := h.svc.DB.Exec(`UPDATE source_index SET size = ? WHERE path = ?`,
			info.Size(), canonicalRoot(src)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.DB.Exec(`UPDATE source_index SET modtime = ? WHERE path = ?`,
			"2020-01-01T00:00:00.000000000Z", canonicalRoot(src)); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(src); snap != nil {
			t.Fatal("stale (mtime-mismatched) snapshot was reused")
		}
	})

	// Folder half: the rows are seeded through the REAL index worker's
	// write path (walk → upsertAll), so the stored signals are whatever
	// the walk recorded for the directory and its child — not hand-typed
	// constants. The gate must accept the unchanged folder, reject an
	// in-place child rewrite (which advances neither the dir's mtime nor
	// its size), and reject an entry-add mtime bump.
	bookDir := filepath.Join(dir, "book")
	if err := os.MkdirAll(bookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// An audio child in the folder: its stored row is the signal the gate
	// must consult for in-place child rewrites.
	bookChild := filepath.Join(bookDir, "child.mp3")
	if err := os.WriteFile(bookChild, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ := newIndexTestService(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("scan = %s (detail %q), want done", st.Status, st.Detail)
	}
	// Copy the worker-written directory and child rows into the handler's
	// DB so the stored signals match the walk's records.
	var dirRowName, dirRowType, dirRowModtime, childRowName, childRowType, childRowModtime string
	var dirRowSize, childRowSize int64
	if err := svc.db.QueryRow(`SELECT name, type, size, modtime FROM source_index WHERE path = ?`,
		canonicalRoot(bookDir)).Scan(&dirRowName, &dirRowType, &dirRowSize, &dirRowModtime); err != nil {
		t.Fatal(err)
	}
	if err := svc.db.QueryRow(`SELECT name, type, size, modtime FROM source_index WHERE path = ?`,
		canonicalRoot(bookChild)).Scan(&childRowName, &childRowType, &childRowSize, &childRowModtime); err != nil {
		t.Fatal(err)
	}
	// A complete folder snapshot referencing the child — the payload
	// sourceMetadataComplete accepts for this fixture.
	completeFolder := `{"schema":3,"source_kind":"folder","files_total":1,"files_probed":1,"degraded":false,"duration_seconds":5,"files":[{"file":"child.mp3","duration_seconds":5}],"fields":{"asin":{"values":["B0FOLDER01"],"source":"embedded","status":"present"}}}`
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(bookDir), dirRowName, dirRowType, dirRowSize, dirRowModtime, completeFolder); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(bookChild), childRowName, childRowType, childRowSize, childRowModtime, completeFolder); err != nil {
		t.Fatal(err)
	}

	t.Run("unchanged folder reuses snapshot", func(t *testing.T) {
		if snap := h.storedIndexMetadata(bookDir); snap == nil {
			t.Fatal("fresh folder snapshot not reused (dir row signals do not match the live stat)")
		}
	})

	t.Run("in-place child rewrite falls to live probe", func(t *testing.T) {
		// Rewriting the child in place (same name, same entry set)
		// advances neither the directory's mtime nor its size — the hole
		// the child-signal gate plugs.
		if err := os.WriteFile(bookChild, []byte("rewritten-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(bookDir); snap != nil {
			t.Fatal("stale (child-rewritten) folder snapshot was reused")
		}
	})

	t.Run("bumped-mtime folder falls to live probe", func(t *testing.T) {
		// Adding an entry moves the directory's own mtime — the signal the
		// index relies on for folders.
		if err := os.WriteFile(filepath.Join(bookDir, "new.mp3"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(bookDir); snap != nil {
			t.Fatal("stale (mtime-bumped) folder snapshot was reused")
		}
	})

	// Depth-limit shape: the stored state is hand-crafted (not
	// worker-seeded) to mirror a walk truncated by the depth or entry cap:
	// the complete folder payload names two files, but the index holds a
	// row for only one — the omitted entry was never walked, so a rewrite
	// of it advances neither the dir's own mtime nor any stored child row.
	// The gate must reject on the payload's completeness, not find a
	// signal to compare against.
	omittedDir := filepath.Join(dir, "omitted")
	if err := os.MkdirAll(omittedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keptChild := filepath.Join(omittedDir, "kept.mp3")
	omittedChild := filepath.Join(omittedDir, "omitted.mp3")
	for _, p := range []string{keptChild, omittedChild} {
		if err := os.WriteFile(p, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dirInfo, _ := os.Stat(omittedDir)
	keptInfo, _ := os.Stat(keptChild)
	omittedFolder := `{"schema":3,"source_kind":"folder","files_total":2,"files_probed":2,"degraded":false,"duration_seconds":10,"files":[{"file":"kept.mp3","duration_seconds":5},{"file":"omitted.mp3","duration_seconds":5}],"fields":{"asin":{"values":["B0FOLDER02"],"source":"embedded","status":"present"}}}`
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, 'omitted', 'dir', ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(omittedDir), dirInfo.Size(), dirInfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"), omittedFolder); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, 'kept.mp3', 'file', ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(keptChild), keptInfo.Size(), keptInfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"), omittedFolder); err != nil {
		t.Fatal(err)
	}
	// No row for omitted.mp3: the cap-truncated walk never stored it.

	t.Run("payload file without a stored row falls to live probe", func(t *testing.T) {
		// Rewrite the omitted file in place: same name, same entry set, so
		// neither the dir's mtime nor any stored child row moves.
		if err := os.WriteFile(omittedChild, []byte("rewritten-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(omittedDir); snap != nil {
			t.Fatal("stale (omitted-file-rewritten) folder snapshot was reused")
		}
	})

	// Duplicate-basename shape: the omitted direct child's basename is
	// shadowed by a NESTED file that HAS a stored row (the differing
	// basename case above cannot be fooled this way). The gate matches the
	// EXACT indexed child path (dirPath + basename), so the nested row must
	// not satisfy the omitted child — the folder is not fresh.
	dupDir := filepath.Join(dir, "dup")
	dupNested := filepath.Join(dupDir, "nested")
	if err := os.MkdirAll(dupNested, 0o755); err != nil {
		t.Fatal(err)
	}
	dupChild := filepath.Join(dupDir, "dup.mp3")
	dupNestedFile := filepath.Join(dupNested, "dup.mp3")
	for _, p := range []string{dupChild, dupNestedFile} {
		if err := os.WriteFile(p, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dupInfo, _ := os.Stat(dupDir)
	nestedInfo, _ := os.Stat(dupNestedFile)
	dupFolder := `{"schema":3,"source_kind":"folder","files_total":1,"files_probed":1,"degraded":false,"duration_seconds":5,"files":[{"file":"dup.mp3","duration_seconds":5}],"fields":{"asin":{"values":["B0FOLDER03"],"source":"embedded","status":"present"}}}`
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, 'dup', 'dir', ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(dupDir), dupInfo.Size(), dupInfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"), dupFolder); err != nil {
		t.Fatal(err)
	}
	// A stored row for the NESTED same-basename file (fresh): a basename
	// match would make the omitted direct child look stored.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		 VALUES (?, 'dup.mp3', 'file', ?, ?, ?, datetime('now'), datetime('now'))`,
		canonicalRoot(dupNestedFile), nestedInfo.Size(), nestedInfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"), dupFolder); err != nil {
		t.Fatal(err)
	}
	// No row for the direct dup.mp3: the entry-cap-truncated walk omitted it.

	t.Run("omitted child shadowed by a nested same-basename row falls to live probe", func(t *testing.T) {
		// Rewrite the omitted direct child in place: same name, same size
		// (same content), so the dir's mtime and every stored child row
		// (including the nested shadow) are untouched.
		if err := os.WriteFile(dupChild, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
		if snap := h.storedIndexMetadata(dupDir); snap != nil {
			t.Fatal("stale (omitted child shadowed by a nested same-basename row) folder snapshot was reused")
		}
	})
}

// TestCreateBooksIntakeIndexGate pins the INTAKE-level Enabled() gate
// (the freshness gate above is storedIndexMetadata-only, reachable with
// the index off too): with a FRESH, complete stored row and a live probe
// available, a disabled index must run the probe (persisted row reflects
// the probe, not the stored snapshot) and an enabled index must reuse the
// stored snapshot (the probe never runs).
func TestCreateBooksIntakeIndexGate(t *testing.T) {
	// The stored snapshot carries a distinctive ASIN so a reuse is
	// observable; the live probe (stubbed ffprobe) carries a different one.
	const storedASIN = "B0STORED00"
	const probedASIN = "B0PROBED00"
	complete := `{"schema":3,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"duration_seconds":5,"files":[{"file":"1.mp3","duration_seconds":5}],"fields":{"asin":{"values":["` + storedASIN + `"],"source":"embedded","status":"present"}}}`

	setup := func(t *testing.T, enabled bool) (*Handler, string, string) {
		t.Helper()
		srcDir := t.TempDir()
		src := filepath.Join(srcDir, "1.mp3")
		if err := os.WriteFile(src, []byte("0123456789"), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		modtime := info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z")

		db := newTestDB(t)
		if _, err := db.Exec(`
			CREATE TABLE source_index (
				path TEXT PRIMARY KEY, name TEXT, type TEXT, size INTEGER, modtime TEXT, payload TEXT,
				indexed_at TEXT, seen_at TEXT
			)`); err != nil {
			t.Fatal(err)
		}
		// Fresh, complete row: size and modtime match the live file.
		if _, err := db.Exec(`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
			VALUES (?, '1.mp3', 'file', ?, ?, ?, datetime('now'), datetime('now'))`,
			canonicalRoot(src), info.Size(), modtime, complete); err != nil {
			t.Fatal(err)
		}

		// A stub ffprobe whose sidecar carries the probe's ASIN: if the
		// probe runs, the persisted snapshot shows B0PROBED00; a reuse of
		// the stored snapshot shows B0STORED00.
		ffprobe, respDir := stubFFprobeForMetadata(t)
		writeProbeSidecar(t, respDir, "1.mp3",
			`{"format": {"duration": "5.0", "tags": {"audible_asin": "`+probedASIN+`"}}, "streams": []}`)

		h := &Handler{svc: &Services{DB: db, FFprobe: ffprobe}}
		if enabled {
			cm := config.NewConfigManager()
			cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
			cm.Config().Directories.InputDir = srcDir
			cm.Config().Directories.IndexingEnabled = true
			cm.Store(cm.Config())
			h.svc.IndexSvc = NewIndexService(db, cm, "")
		}
		return h, src, probedASIN
	}

	asinOf := func(t *testing.T, db *sql.DB, bookID int64) string {
		t.Helper()
		snap := metadataPayloadFor(t, db, bookID)
		fields, ok := snap["fields"].(map[string]any)
		if !ok {
			t.Fatalf("payload fields = %T, want object", snap["fields"])
		}
		asin, ok := fields["asin"].(map[string]any)
		if !ok {
			t.Fatalf("payload has no asin field: %v", fields)
		}
		values, ok := asin["values"].([]any)
		if !ok || len(values) != 1 {
			t.Fatalf("asin values = %v, want a single value", asin["values"])
		}
		return values[0].(string)
	}

	t.Run("disabled index runs the live probe", func(t *testing.T) {
		h, src, probedASIN := setup(t, false)
		book := postBook(t, h, src)
		if got := asinOf(t, h.svc.DB, book.ID); got != probedASIN {
			t.Fatalf("persisted asin = %s, want %s (disabled index must run the live probe, not reuse the stored row)", got, probedASIN)
		}
	})

	t.Run("enabled index reuses the stored snapshot", func(t *testing.T) {
		h, src, _ := setup(t, true)
		book := postBook(t, h, src)
		if got := asinOf(t, h.svc.DB, book.ID); got != "B0STORED00" {
			t.Fatalf("persisted asin = %s, want B0STORED00 (enabled index with a fresh complete row must reuse the stored snapshot, no probe)", got)
		}
	})
}
