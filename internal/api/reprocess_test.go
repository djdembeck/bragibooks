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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
)

// reprocessPreviewWire mirrors the GET /api/books/{id}/reprocess JSON shape
// for assertions (nested pointer fields distinguish omitted from present).
type reprocessPreviewWire struct {
	Available    bool   `json:"available"`
	Reason       string `json:"reason"`
	CompletedDir string `json:"completed_dir"`
	LastRun      *struct {
		JobID        string `json:"job_id"`
		CreatedAt    string `json:"created_at"`
		OutputDir    string `json:"output_dir"`
		OutputScheme string `json:"output_scheme"`
	} `json:"last_run"`
	Inputs *struct {
		Total            int      `json:"total"`
		Found            int      `json:"found"`
		FoundInCompleted int      `json:"found_in_completed"`
		FoundInMoved     int      `json:"found_in_moved_output"`
		FoundInOriginal  int      `json:"found_in_original"`
		Missing          []string `json:"missing"`
	} `json:"inputs"`
}

// newReprocessHandler wires a jobs handler with an explicit config manager
// (newTestJobsHandler leaves svc.Config nil) carrying the given directories
// and path format.
func newReprocessHandler(t *testing.T, outputDir, completedDir, pathFormat, m4bBinary string) *Handler {
	t.Helper()
	h, _ := newTestJobsHandler(t)
	cm := config.NewConfigManager()
	live := cm.Config()
	live.Directories.OutputDir = outputDir
	live.Directories.CompletedDir = completedDir
	live.Processing.PathFormat = pathFormat
	live.M4bMerge.Binary = m4bBinary
	cm.Store(live)
	h.svc.Config = cm
	return h
}

// seedReprocessBook inserts a book at a fixed ID with the given status and
// recorded src path.
func seedReprocessBook(t *testing.T, h *Handler, bookID int64, status, srcPath string) {
	t.Helper()
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status, src_path) VALUES (?, ?, ?, ?)",
		bookID, "Reprocess Book", status, srcPath,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, h.svc.DB, bookID)
}

// seedMergeRow inserts an action='merge' job row with the given stored args
// JSON and created_at, in caller-chosen order (rowid order = insert order).
func seedMergeRow(t *testing.T, h *Handler, jobID string, bookID int64, argsJSON, createdAt string) {
	t.Helper()
	if _, err := h.svc.DB.Exec(
		"INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, action, created_at) VALUES (?, ?, ?, 'done', 'merge', ?)",
		jobID, bookID, argsJSON, createdAt,
	); err != nil {
		t.Fatalf("seed merge row: %v", err)
	}
}

// postReprocess drives POST /api/process/reprocess with a JSON body.
func postReprocess(t *testing.T, h *Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	w := httptest.NewRecorder()
	h.StartReprocess(w, httptest.NewRequest("POST", "/api/process/reprocess", bytes.NewReader(b)))
	return w
}

// getReprocess drives GET /api/books/{id}/reprocess with the chi route param
// injected by hand (handlers are invoked directly, not through the router).
func getReprocess(t *testing.T, h *Handler, bookID int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/books/%d/reprocess", bookID), nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Keys = []string{"id"}
	rctx.URLParams.Values = []string{strconv.FormatInt(bookID, 10)}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h.GetBookReprocess(w, req)
	return w
}

// newestJobArgs reads back the book's newest merge row's stored args as the
// parsed jobArgs (the reprocess row, which is always inserted last in these
// tests).
func newestJobArgs(t *testing.T, db *sql.DB, bookID int64) jobArgs {
	t.Helper()
	var argsJSON string
	if err := db.QueryRow(
		"SELECT m4b_merge_args FROM processing_jobs WHERE book_id = ? AND action = 'merge' ORDER BY rowid DESC LIMIT 1",
		bookID,
	).Scan(&argsJSON); err != nil {
		t.Fatalf("read new job args: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		t.Fatalf("unmarshal new job args %q: %v", argsJSON, err)
	}
	if len(args.SrcPaths) == 0 {
		t.Fatalf("new job args have no src_paths: %q", argsJSON)
	}
	return args
}

// clearQueuedJobs drops the book's queued rows (no worker runs them in these
// tests, so they would trip the active-job guard on a later request).
func clearQueuedJobs(t *testing.T, db *sql.DB, bookID int64) {
	t.Helper()
	if _, err := db.Exec("DELETE FROM processing_jobs WHERE book_id = ? AND status = 'queued'", bookID); err != nil {
		t.Fatalf("clear queued jobs: %v", err)
	}
}

func jobCountForBook(t *testing.T, db *sql.DB, bookID int64) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM processing_jobs WHERE book_id = ?", bookID).Scan(&n); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	return n
}

// TestReprocessResolvesCompletedFirst pins the candidate order: a basename
// present in BOTH the completed dir and the recorded original path resolves
// to the completed-dir file; every input found => 200 + one queued job whose
// stored args carry the completed-dir paths and the reprocess provenance
// detail, with the book status untouched (the worker does that transition).
func TestReprocessResolvesCompletedFirst(t *testing.T) {
	remain, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")

	originals := []string{filepath.Join(remain, "a.m4b"), filepath.Join(remain, "b.m4b")}
	for _, p := range originals {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write original: %v", err)
		}
	}
	for _, base := range []string{"a.m4b", "b.m4b"} {
		if err := os.WriteFile(filepath.Join(completed, base), []byte("x"), 0o644); err != nil {
			t.Fatalf("write completed: %v", err)
		}
	}
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-1", 1, `{"src_paths":["`+originals[0]+`","`+originals[1]+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	want := []string{filepath.Join(completed, "a.m4b"), filepath.Join(completed, "b.m4b")}
	if got := newestJobArgs(t, h.svc.DB, 1).SrcPaths; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("resolved src_paths = %v; want %v", got, want)
	}
	var detail string
	if err := h.svc.DB.QueryRow(
		"SELECT detail FROM processing_jobs WHERE book_id = 1 ORDER BY rowid DESC LIMIT 1",
	).Scan(&detail); err != nil {
		t.Fatalf("read detail: %v", err)
	}
	if detail != "reprocess: 2 of 2 inputs from completed directory" {
		t.Errorf("detail = %q; want %q", detail, "reprocess: 2 of 2 inputs from completed directory")
	}
	if jobCountForBook(t, h.svc.DB, 1) != 2 {
		t.Errorf("job count = %d; want 2 (seeded + reprocess)", jobCountForBook(t, h.svc.DB, 1))
	}
	if got := bookStatusFromDB(t, h.svc.DB, 1); got != "done" {
		t.Errorf("book status = %q at queue time; want done", got)
	}
}

// TestReprocessUsesFrozenCompletedDir pins that reprocess locates a run's
// inputs against the FROZEN completed directory recorded on that run, not the
// live global: the run's sources moved into frozenCompleted, the operator then
// re-pointed the global completed dir elsewhere, and reprocess must still find
// the inputs in the recorded job's directory (not report them missing).
func TestReprocessUsesFrozenCompletedDir(t *testing.T) {
	frozenCompleted, liveCompleted := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), liveCompleted, "{author}/{title}", "")
	// The recorded source path is a location where the file DOES NOT exist
	// (it has been moved); the file exists ONLY in the run's frozen completed
	// dir. The live completed dir is empty, so neither the recorded original
	// path nor the live dir can resolve the input — only the frozen dir can.
	origDir := t.TempDir()
	recorded := filepath.Join(origDir, "a.m4b")
	src := filepath.Join(frozenCompleted, "a.m4b")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	if ok, _ := mustFile(recorded); ok {
		t.Fatalf("test setup: recorded original path %q must not exist", recorded)
	}
	seedReprocessBook(t, h, 1, "done", origDir)
	// A post-cutover row: it carries the frozen completed_dir.
	seedMergeRow(t, h, "seeded-frozen", 1,
		fmt.Sprintf(`{"src_paths":[%q],"completed_dir":%q}`, recorded, frozenCompleted), "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	got := newestJobArgs(t, h.svc.DB, 1).SrcPaths
	if len(got) != 1 || got[0] != src {
		t.Fatalf("resolved src_paths = %v; want the frozen-completed-dir input %v", got, src)
	}

	// The preview reports the input found (not missing) against the frozen dir.
	pw := getReprocess(t, h, 1)
	if pw.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", pw.Code, pw.Body.String())
	}
	var preview reprocessPreviewWire
	if err := json.Unmarshal(pw.Body.Bytes(), &preview); err != nil {
		t.Fatalf("preview decode: %v", err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 1 || len(preview.Inputs.Missing) != 0 {
		t.Fatalf("preview inputs = %+v; want 1 found, none missing (via the frozen completed dir)", preview.Inputs)
	}
}

// TestReprocessDisabledCompletionKeepsFrozenEmptyDir pins the legacy gate on
// the live-global fallback: a POST-CUTOVER row (it carries a snapshot) with
// completion deliberately DISABLED freezes an empty completed_dir. Re-
// processing must keep that empty directory — it must NOT fall back to the
// live global completed dir and locate an unrelated same-basename file in a
// directory the run never used. Inputs resolve only from the recorded source
// paths.
func TestReprocessDisabledCompletionKeepsFrozenEmptyDir(t *testing.T) {
	liveCompleted := t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), liveCompleted, "{author}/{title}", "")
	origDir := t.TempDir()
	recorded := filepath.Join(origDir, "a.m4b")
	if err := os.WriteFile(recorded, []byte("x"), 0o644); err != nil {
		t.Fatalf("write recorded source: %v", err)
	}
	// The decoy: the same basename in the LIVE completed dir, a directory
	// this run never used (completion was disabled at enqueue).
	if err := os.WriteFile(filepath.Join(liveCompleted, "a.m4b"), []byte("decoy"), 0o644); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", origDir)
	// A post-cutover row: snapshot present, completed_dir explicitly empty.
	seedMergeRow(t, h, "seeded-disabled", 1,
		`{"src_paths":["`+recorded+`"],"completed_dir":"","snapshot":{"snapshot_version":1,"snapshot":{"book_id":1}}}`,
		"2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	got := newestJobArgs(t, h.svc.DB, 1).SrcPaths
	if len(got) != 1 || got[0] != recorded {
		t.Fatalf("resolved src_paths = %v; want the recorded source path %v (never the live-completed-dir decoy)", got, recorded)
	}

	// The preview agrees: found via the recorded path, found_in_completed 0.
	pw := getReprocess(t, h, 1)
	if pw.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", pw.Code, pw.Body.String())
	}
	var preview reprocessPreviewWire
	if err := json.Unmarshal(pw.Body.Bytes(), &preview); err != nil {
		t.Fatalf("preview decode: %v", err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 1 || preview.Inputs.FoundInCompleted != 0 || len(preview.Inputs.Missing) != 0 {
		t.Fatalf("preview inputs = %+v; want 1 found in the original path, 0 in completed, none missing", preview.Inputs)
	}
}

// TestReprocessMixedLocations covers one input in the completed dir and one
// only at its recorded original path: order is preserved and the detail
// counts the completed share.
func TestReprocessMixedLocations(t *testing.T) {
	remain, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")
	origA, origB := filepath.Join(remain, "a.m4b"), filepath.Join(remain, "b.m4b")
	for _, p := range []string{origA, origB, filepath.Join(completed, "a.m4b")} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-mix", 1, `{"src_paths":["`+origA+`","`+origB+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	got := newestJobArgs(t, h.svc.DB, 1).SrcPaths
	want := []string{filepath.Join(completed, "a.m4b"), origB}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("resolved src_paths = %v; want %v", got, want)
	}
	var detail string
	h.svc.DB.QueryRow("SELECT detail FROM processing_jobs WHERE book_id = 1 ORDER BY rowid DESC LIMIT 1").Scan(&detail)
	if detail != "reprocess: 1 of 2 inputs from completed directory" {
		t.Errorf("detail = %q; want %q", detail, "reprocess: 1 of 2 inputs from completed directory")
	}
}

// TestReprocessMissingInputsRefused: any input in neither location 400s
// before a job exists, names the basename and both looked-in locations, and
// leaves the book untouched.
func TestReprocessMissingInputsRefused(t *testing.T) {
	remain, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")
	if err := os.WriteFile(filepath.Join(completed, "a.m4b"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	// b.m4b exists in NEITHER location; its recorded path points into remain.
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-miss", 1, `{"src_paths":["`+filepath.Join(remain, "a.m4b")+`","`+filepath.Join(remain, "b.m4b")+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"b.m4b", completed, "recorded source paths"} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q does not name %q", body, want)
		}
	}
	if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
		t.Errorf("job count = %d; want 1 (seeded only)", n)
	}
	if got := bookStatusFromDB(t, h.svc.DB, 1); got != "done" {
		t.Errorf("book status = %q; want done", got)
	}

	// Empty completed dir shortens the sentence to the single location.
	cm := h.svc.Config
	live := cm.Config()
	live.Directories.CompletedDir = ""
	cm.Store(live)
	w = postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "in the recorded source paths") {
		t.Fatalf("no-completed-dir body = %q; want the recorded-source-paths-only sentence", w.Body.String())
	}
}

// TestReprocessNoRun covers the two history-less refusals: a book with no
// merge rows at all (no-run sentence) and one whose newest merge row
// recorded no inputs (no-inputs sentence); the preview reports available
// false with the same operator sentence in either case.
func TestReprocessNoRun(t *testing.T) {
	h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedReprocessBook(t, h, 2, "done", t.TempDir())
	seedReprocessBook(t, h, 3, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-empty", 2, `{"src_paths":[]}`, "2026-07-03 10:00:00")
	// Legacy rows predate the m4b_merge_args column and carry SQL NULL.
	if _, err := h.svc.DB.Exec(
		"INSERT INTO processing_jobs (id, book_id, m4b_merge_args, status, action, created_at) VALUES (?, ?, NULL, 'done', 'merge', '2026-07-03 10:00:00')",
		"seeded-null", 3,
	); err != nil {
		t.Fatalf("seed null-args row: %v", err)
	}

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "No recorded processing run for this book") {
		t.Fatalf("no-run: status %d body %q; want 400 + no-run sentence", w.Code, w.Body.String())
	}
	w = postReprocess(t, h, StartReprocessRequest{BookID: 2})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "No original input files were recorded") {
		t.Fatalf("no-inputs: status %d body %q; want 400 + no-inputs sentence", w.Code, w.Body.String())
	}
	w = postReprocess(t, h, StartReprocessRequest{BookID: 3})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "No original input files were recorded") {
		t.Fatalf("null-args: status %d body %q; want the no-inputs sentence, not a 500", w.Code, w.Body.String())
	}

	rec := getReprocess(t, h, 1)
	var prev reprocessPreviewWire
	if err := json.NewDecoder(rec.Body).Decode(&prev); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if prev.Available || prev.Reason == "" || prev.LastRun != nil || prev.Inputs != nil {
		t.Fatalf("preview = %+v; want available=false with reason and no last_run/inputs", prev)
	}

	// The SQL-NULL args row (book 3) is refusal state, not a server error:
	// the same no-inputs sentence as book 2, last_run/inputs omitted.
	rec = getReprocess(t, h, 3)
	if rec.Code != http.StatusOK {
		t.Fatalf("null-args preview status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if err := json.NewDecoder(rec.Body).Decode(&prev); err != nil {
		t.Fatalf("decode null-args preview: %v", err)
	}
	if prev.Available || prev.Reason == "" {
		t.Fatalf("null-args preview = %+v; want available=false with a reason", prev)
	}
	if !strings.Contains(prev.Reason, "No original input files were recorded") {
		t.Errorf("null-args preview reason = %q; want the no-inputs sentence", prev.Reason)
	}
	if prev.LastRun != nil || prev.Inputs != nil {
		t.Errorf("null-args preview = %+v; want last_run/inputs omitted", prev)
	}

	// Unknown book is a 404 on the preview.
	if rec := getReprocess(t, h, 99); rec.Code != http.StatusNotFound {
		t.Errorf("preview unknown book = %d; want 404", rec.Code)
	}
}

// TestReprocessActiveJob409: a queued job for the book blocks the reprocess
// POST with the same sentence as StartProcessing.
func TestReprocessActiveJob409(t *testing.T) {
	h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
	completed := t.TempDir()
	if err := os.WriteFile(filepath.Join(completed, "a.m4b"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-active", 1, `{"src_paths":["`+filepath.Join(completed, "a.m4b")+`"]}`, "2026-07-03 10:00:00")
	// Seeded AFTER NewProcessingService's startup sweep, so it is read as
	// queued by the active-job guard.
	if _, err := h.svc.DB.Exec(
		"INSERT INTO processing_jobs (id, book_id, status, action) VALUES ('active-1', 1, 'queued', 'merge')",
	); err != nil {
		t.Fatalf("seed active job: %v", err)
	}

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "book 1 already has an active processing job") {
		t.Fatalf("status %d body %q; want 409 + active-job sentence", w.Code, w.Body.String())
	}
	if n := jobCountForBook(t, h.svc.DB, 1); n != 2 {
		t.Errorf("job count = %d; want 2 (seeded merge + active)", n)
	}
}

// TestReprocessQueueJobFailure500: a QueueJob error that is not the
// active-job conflict (here the unsupported-format refusal) is a 500 that
// carries the queue job: prefix, with no reprocess row created.
func TestReprocessQueueJobFailure500(t *testing.T) {
	remain := t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
	wav := filepath.Join(remain, "a.wav")
	if err := os.WriteFile(wav, []byte("x"), 0o644); err != nil {
		t.Fatalf("write wav: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-fmt", 1, `{"src_paths":["`+wav+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "queue job:") {
		t.Errorf("body %q does not carry the queue job: prefix", body)
	}
	if !strings.Contains(body, "a.wav") {
		t.Errorf("body %q does not name the refused input", body)
	}
	if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
		t.Errorf("job count = %d; want 1 (seeded only)", n)
	}
}

// TestReprocessDirectoryShadowsInput: a DIRECTORY in the completed dir named
// like a recorded input (or at its recorded path) is not an input — the real
// file at the other location must win, or the input counts as missing.
func TestReprocessDirectoryShadowsInput(t *testing.T) {
	remain, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")
	// a.m4b: a directory in completed must NOT shadow the real file in remain.
	if err := os.Mkdir(filepath.Join(completed, "a.m4b"), 0o755); err != nil {
		t.Fatalf("mkdir completed a.m4b: %v", err)
	}
	origA := filepath.Join(remain, "a.m4b")
	if err := os.WriteFile(origA, []byte("x"), 0o644); err != nil {
		t.Fatalf("write a.m4b: %v", err)
	}
	// b.m4b: a directory at the recorded path, nowhere else — not an input.
	if err := os.Mkdir(filepath.Join(remain, "b.m4b"), 0o755); err != nil {
		t.Fatalf("mkdir recorded b.m4b: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-dir", 1, `{"src_paths":["`+origA+`","`+filepath.Join(remain, "b.m4b")+`"]}`, "2026-07-03 10:00:00")

	rec := getReprocess(t, h, 1)
	var prev reprocessPreviewWire
	if err := json.NewDecoder(rec.Body).Decode(&prev); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if !prev.Available || prev.LastRun == nil || prev.Inputs == nil {
		t.Fatalf("preview = %+v; want available with a last run", prev)
	}
	if got := prev.Inputs.FoundInCompleted; got != 0 {
		t.Errorf("found_in_completed = %d; want 0 (a directory is not an input)", got)
	}
	if got := prev.Inputs.FoundInOriginal; got != 1 {
		t.Errorf("found_in_original = %d; want 1 (the real a.m4b file)", got)
	}
	if len(prev.Inputs.Missing) != 1 || prev.Inputs.Missing[0] != "b.m4b" {
		t.Errorf("missing = %v; want [b.m4b]", prev.Inputs.Missing)
	}

	// The same rule blocks the run: b.m4b is a directory, so it is missing.
	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "b.m4b") {
		t.Fatalf("status %d body %q; want 400 naming b.m4b", w.Code, w.Body.String())
	}
	if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
		t.Errorf("job count = %d; want 1 (seeded only)", n)
	}
}

// TestReprocessProfileSnapshot: a profile resolves exactly like the queue
// page (directory only inherits the global format) into the stored job
// snapshot, and a profile combined with an explicit override is refused.
func TestReprocessProfileSnapshot(t *testing.T) {
	outputRoot := t.TempDir()
	completed := t.TempDir()
	h := newReprocessHandler(t, outputRoot, completed, "{author}/{title}", "")
	profileRoot := filepath.Join(t.TempDir(), "profile-out")
	os.MkdirAll(profileRoot, 0o755)
	completedIn := filepath.Join(completed, "a.m4b")
	if err := os.WriteFile(completedIn, []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}

	var profileID int64
	if _, err := h.svc.DB.Exec(
		"INSERT INTO output_profiles (name, output_dir, output_scheme) VALUES ('reprocess-dir', ?, '')", profileRoot,
	); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	if err := h.svc.DB.QueryRow("SELECT id FROM output_profiles WHERE name = 'reprocess-dir'").Scan(&profileID); err != nil {
		t.Fatalf("read profile id: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-prof", 1, `{"src_paths":["`+completedIn+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1, OutputProfileID: &profileID})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	args := newestJobArgs(t, h.svc.DB, 1)
	absProfile, _ := filepath.Abs(profileRoot)
	if args.OutputDir != absProfile {
		t.Errorf("stored output_dir = %q; want %q", args.OutputDir, absProfile)
	}
	if args.OutputScheme != "{author}/{title}" {
		t.Errorf("stored output_scheme = %q; want the inherited global {author}/{title}", args.OutputScheme)
	}
	var resp StartProcessingResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Jobs) != 1 || resp.Jobs[0].BookID != 1 {
		t.Fatalf("response jobs = %+v; want exactly one entry for book 1", resp.Jobs)
	}
	if resp.OutputDir != absProfile || resp.OutputScheme != "{author}/{title}" {
		t.Errorf("response destination = %q / %q; want the resolved pair", resp.OutputDir, resp.OutputScheme)
	}

	// The first post queued a job (no worker runs it): the active-job guard
	// would 409 the next request, so clear queued rows between posts.
	clearQueuedJobs(t, h.svc.DB, 1)

	// Profile id PLUS an explicit override is one source of truth violation.
	w = postReprocess(t, h, StartReprocessRequest{BookID: 1, OutputProfileID: &profileID, OutputDir: outputRoot})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not both") {
		t.Fatalf("both-services: status %d body %q; want 400 + both-services sentence", w.Code, w.Body.String())
	}
}

// TestReprocessOverrideValidation: explicit overrides are validated
// identically to profile overrides and stored verbatim (dir absolutized),
// and a fully blank request snapshots nothing (global-settings run).
func TestReprocessOverrideValidation(t *testing.T) {
	h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
	completed := h.svc.Config.Config().Directories.CompletedDir
	altDir := filepath.Join(t.TempDir(), "alt-out")
	os.MkdirAll(altDir, 0o755)
	completedIn := filepath.Join(completed, "a.m4b")
	if err := os.WriteFile(completedIn, []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-ov", 1, `{"src_paths":["`+completedIn+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1, PathFormat: "/abs/bad"})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "output path format") {
		t.Fatalf("bad format: status %d body %q; want 400 + format sentence", w.Code, w.Body.String())
	}

	// Each non-blank override alone is legal (the other side inherits).
	w = postReprocess(t, h, StartReprocessRequest{BookID: 1, OutputDir: altDir, PathFormat: "{title}"})
	if w.Code != http.StatusOK {
		t.Fatalf("valid overrides: status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	args := newestJobArgs(t, h.svc.DB, 1)
	absAlt, _ := filepath.Abs(altDir)
	if args.OutputDir != absAlt || args.OutputScheme != "{title}" {
		t.Errorf("stored snapshot = %q / %q; want %q / %q", args.OutputDir, args.OutputScheme, absAlt, "{title}")
	}

	// Blank overrides + no profile => the globals are FROZEN into the job
	// args at queue time: the effective root + format must be present.
	clearQueuedJobs(t, h.svc.DB, 1)
	w = postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("globals: status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var raw string
	h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE book_id = 1 ORDER BY rowid DESC LIMIT 1").Scan(&raw)
	// The globals must be frozen into the args (both fields present), not
	// omitted. The exact values are the processor's live globals, asserted
	// field-by-field here (not the Config string, which the reprocess
	// harness does not re-apply to the processor).
	var f jobArgs
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("parse stored args: %v", err)
	}
	if f.OutputDir == "" || f.OutputScheme == "" {
		t.Errorf("global-settings args = %q; want the frozen global destination fields (dir + scheme present)", raw)
	}
}

// TestReprocessOverrideDirFormatRejects pins the override-branch refusals:
// a RELATIVE output_dir 400s (destination roots are absolute; blank inherits
// the global) and a WHITESPACE-ONLY path_format 400s (a sent field is an
// override, not blank), and an absolute dir alone is stored as accepted.
func TestReprocessOverrideDirFormatRejects(t *testing.T) {
	completed := t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")
	if err := os.WriteFile(filepath.Join(completed, "a.m4b"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-rejects", 1, `{"src_paths":["`+filepath.Join(completed, "a.m4b")+`"]}`, "2026-07-03 10:00:00")
	absAlt := filepath.Join(t.TempDir(), "alt-out")
	if err := os.MkdirAll(absAlt, 0o755); err != nil {
		t.Fatalf("mkdir alt: %v", err)
	}

	t.Run("relative dir", func(t *testing.T) {
		w := postReprocess(t, h, StartReprocessRequest{BookID: 1, OutputDir: "relative/out"})
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "output directory must be an absolute path") {
			t.Fatalf("status %d body %q; want 400 + absolute-path sentence", w.Code, w.Body.String())
		}
	})

	t.Run("whitespace-only format", func(t *testing.T) {
		w := postReprocess(t, h, StartReprocessRequest{BookID: 1, PathFormat: "   \t "})
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "output path format is empty") {
			t.Fatalf("status %d body %q; want 400 + empty-format sentence", w.Code, w.Body.String())
		}
	})

	t.Run("absolute dir accepted", func(t *testing.T) {
		clearQueuedJobs(t, h.svc.DB, 1) // t.Run is non-parallel: order is stable
		w := postReprocess(t, h, StartReprocessRequest{BookID: 1, OutputDir: absAlt})
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
		}
		args := newestJobArgs(t, h.svc.DB, 1)
		if args.OutputDir != absAlt {
			t.Errorf("stored output_dir = %q; want %q", args.OutputDir, absAlt)
		}
	})
}

// TestReprocessDestinationProbeRejectsBeforeQueueing: an effective output
// destination (profile, explicit-override-free global) that is an EXISTING
// REGULAR FILE — plus a completed dir that is — must 400 the request,
// naming the failing destination, with no reprocess job row created
// (mirrors the queue-endpoint probe test on the reprocess path).
func TestReprocessDestinationProbeRejectsBeforeQueueing(t *testing.T) {
	remain := t.TempDir()
	origA := filepath.Join(remain, "a.m4b")
	if err := os.WriteFile(origA, []byte("x"), 0o644); err != nil {
		t.Fatalf("write original: %v", err)
	}
	aRegularFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(aRegularFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write regular-file destination: %v", err)
	}

	seedAndPost := func(h *Handler, req StartReprocessRequest) *httptest.ResponseRecorder {
		seedReprocessBook(t, h, 1, "done", remain)
		seedMergeRow(t, h, "seeded-probe", 1, `{"src_paths":["`+origA+`"]}`, "2026-07-03 10:00:00")
		return postReprocess(t, h, req)
	}

	t.Run("profile output dir", func(t *testing.T) {
		h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
		var profileID int64
		if _, err := h.svc.DB.Exec(
			"INSERT INTO output_profiles (name, output_dir) VALUES ('probe-blockaded', ?)", aRegularFile,
		); err != nil {
			t.Fatalf("seed profile: %v", err)
		}
		if err := h.svc.DB.QueryRow("SELECT id FROM output_profiles WHERE name = 'probe-blockaded'").Scan(&profileID); err != nil {
			t.Fatalf("read profile id: %v", err)
		}

		w := seedAndPost(h, StartReprocessRequest{BookID: 1, OutputProfileID: &profileID})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "output directory") || !strings.Contains(w.Body.String(), aRegularFile) {
			t.Errorf("body = %q; want it naming the failing profile destination", w.Body.String())
		}
		if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
			t.Errorf("job count = %d; want 1 (seeded only — probe runs before queueing)", n)
		}
	})

	t.Run("global output dir", func(t *testing.T) {
		h := newReprocessHandler(t, aRegularFile, t.TempDir(), "{author}/{title}", "")
		w := seedAndPost(h, StartReprocessRequest{BookID: 1})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "output directory") || !strings.Contains(w.Body.String(), aRegularFile) {
			t.Errorf("body = %q; want it naming the failing global destination", w.Body.String())
		}
		if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
			t.Errorf("job count = %d; want 1 (seeded only — probe runs before queueing)", n)
		}
	})

	t.Run("completed dir", func(t *testing.T) {
		// The output dir is a healthy temp dir so the probe reaches the
		// completed-dir check; the input resolves at its recorded path
		// (stat under a regular-file "dir" fails, original wins).
		h := newReprocessHandler(t, t.TempDir(), aRegularFile, "{author}/{title}", "")
		w := seedAndPost(h, StartReprocessRequest{BookID: 1})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "completed directory") || !strings.Contains(w.Body.String(), aRegularFile) {
			t.Errorf("body = %q; want it naming the failing completed directory", w.Body.String())
		}
		if n := jobCountForBook(t, h.svc.DB, 1); n != 1 {
			t.Errorf("job count = %d; want 1 (seeded only — probe runs before queueing)", n)
		}
	})
}

// TestReprocessPreview pins the preview wire shape on mixed locations:
// completed_dir from the live config, the seeded row's created_at +
// snapshot pair (absent fields read as ""), and the 2/1/1 input split with
// no missing names.
func TestReprocessPreview(t *testing.T) {
	remain, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{author}/{title}", "")
	origB := filepath.Join(remain, "b.m4b")
	for _, p := range []string{origB, filepath.Join(completed, "a.m4b")} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	seedReprocessBook(t, h, 1, "done", remain)
	seedMergeRow(t, h, "seeded-prev", 1,
		`{"src_paths":["`+origB+`","`+filepath.Join(completed, "a.m4b")+`"],`+
			`"output_dir":"`+t.TempDir()+`","output_scheme":"Genre/{title}"}`, "2026-07-03 09:15:00")

	rec := getReprocess(t, h, 1)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var prev reprocessPreviewWire
	if err := json.NewDecoder(rec.Body).Decode(&prev); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if !prev.Available || prev.Reason != "" {
		t.Fatalf("preview = %+v; want available", prev)
	}
	if prev.CompletedDir != completed {
		t.Errorf("completed_dir = %q; want %q", prev.CompletedDir, completed)
	}
	if prev.LastRun == nil || prev.LastRun.JobID != "seeded-prev" || prev.LastRun.CreatedAt != "2026-07-03 09:15:00" {
		t.Fatalf("last_run = %+v; want the seeded row's identity + created_at", prev.LastRun)
	}
	if prev.LastRun.OutputScheme != "Genre/{title}" || prev.LastRun.OutputDir == "" {
		t.Errorf("last_run destination = %q / %q; want the seeded snapshot pair", prev.LastRun.OutputDir, prev.LastRun.OutputScheme)
	}
	if prev.Inputs == nil || prev.Inputs.Total != 2 || prev.Inputs.Found != 2 ||
		prev.Inputs.FoundInCompleted != 1 || prev.Inputs.FoundInOriginal != 1 || len(prev.Inputs.Missing) != 0 {
		t.Fatalf("inputs = %+v; want 2/2 with a 1/1 split and nothing missing", prev.Inputs)
	}

	// A global-settings run (no snapshot) reads back as the empty pair.
	seedMergeRow(t, h, "seeded-nosnap", 1, `{"src_paths":["`+filepath.Join(completed, "a.m4b")+`"]}`, "2026-07-03 09:16:00")
	rec = getReprocess(t, h, 1)
	if err := json.NewDecoder(rec.Body).Decode(&prev); err != nil {
		t.Fatalf("decode second preview: %v", err)
	}
	if prev.LastRun == nil || prev.LastRun.JobID != "seeded-nosnap" || prev.LastRun.OutputDir != "" || prev.LastRun.OutputScheme != "" {
		t.Fatalf("unsnapshotted last_run = %+v; want the newer row with an empty pair", prev.LastRun)
	}
}

func TestReprocessRejectsStaleMoveAndCapturesLegacyIdentity(t *testing.T) {
	root, completed := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, t.TempDir(), completed, "{title}", "")
	moved := filepath.Join(root, "moved.m4b")
	if err := os.WriteFile(moved, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	firstInfo, err := os.Lstat(moved)
	if err != nil {
		t.Fatal(err)
	}
	firstID, ok := audio.FileIdentityFor(moved, firstInfo)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	replacement := filepath.Join(root, "replacement.m4b")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, moved); err != nil {
		t.Fatal(err)
	}
	seedReprocessBook(t, h, 1, "done", filepath.Join(root, "gone.m4b"))
	staleArgs, _ := json.Marshal(jobArgs{SrcPaths: []string{filepath.Join(root, "gone.m4b")}, OutputDir: root,
		MovedSource: &movedSourceProvenance{Root: root, Relative: filepath.Base(moved), Identity: firstID}})
	seedMergeRow(t, h, "stale-move", 1, string(staleArgs), "2026-07-03 10:00:00")
	var preview reprocessPreviewWire
	if err := json.NewDecoder(getReprocess(t, h, 1).Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 0 || len(preview.Inputs.Missing) != 1 {
		t.Fatalf("stale preview = %+v; want no trusted input", preview.Inputs)
	}
	before := jobCountForBook(t, h.svc.DB, 1)
	if response := postReprocess(t, h, StartReprocessRequest{BookID: 1}); response.Code != http.StatusBadRequest {
		t.Fatalf("stale enqueue status=%d body=%s; want 400", response.Code, response.Body.String())
	}
	if got := jobCountForBook(t, h.svc.DB, 1); got != before {
		t.Fatalf("stale enqueue created job: count %d -> %d", before, got)
	}

	legacyRoot := t.TempDir()
	legacyMoved := filepath.Join(legacyRoot, "legacy.m4b")
	if err := os.WriteFile(legacyMoved, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedReprocessBook(t, h, 2, "done", filepath.Join(legacyRoot, "gone.m4b"))
	legacyArgs, _ := json.Marshal(jobArgs{SrcPaths: []string{filepath.Join(legacyRoot, "gone.m4b")}, OutputDir: legacyRoot, MovedSourcePath: legacyMoved})
	seedMergeRow(t, h, "legacy-move", 2, string(legacyArgs), "2026-07-03 10:00:00")
	response := postReprocess(t, h, StartReprocessRequest{BookID: 2})
	if response.Code != http.StatusOK {
		t.Fatalf("legacy path-only enqueue status=%d body=%s", response.Code, response.Body.String())
	}
	legacyQueued := newestJobArgs(t, h.svc.DB, 2)
	if legacyQueued.ReprocessInput == nil || legacyQueued.ReprocessInput.Identity == (audio.FileIdentity{}) || legacyQueued.SrcPaths[0] != legacyMoved {
		t.Fatalf("legacy moved provenance was not captured: %+v", legacyQueued)
	}

	ordinary := filepath.Join(t.TempDir(), "ordinary.m4b")
	if err := os.WriteFile(ordinary, []byte("ordinary"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedReprocessBook(t, h, 3, "done", ordinary)
	ordinaryArgs, _ := json.Marshal(jobArgs{SrcPaths: []string{ordinary}})
	seedMergeRow(t, h, "ordinary-source", 3, string(ordinaryArgs), "2026-07-03 10:00:00")
	response = postReprocess(t, h, StartReprocessRequest{BookID: 3})
	if response.Code != http.StatusOK || newestJobArgs(t, h.svc.DB, 3).ReprocessInput != nil {
		t.Fatalf("ordinary fallback status=%d args=%+v body=%s", response.Code, newestJobArgs(t, h.svc.DB, 3), response.Body.String())
	}
}

func TestRepeatedCopyReprocessRetainsMovedInputIdentity(t *testing.T) {
	output := t.TempDir()
	h := newReprocessHandler(t, output, t.TempDir(), "{title}", "")
	root := t.TempDir()
	moved := filepath.Join(root, "moved.m4b")
	if err := os.WriteFile(moved, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(moved)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(moved, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	seedReprocessBook(t, h, 1, "done", moved)
	originalArgs, _ := json.Marshal(jobArgs{SrcPaths: []string{moved}, OutputDir: output,
		ReprocessInput: &movedSourceProvenance{Root: root, Relative: filepath.Base(moved), Identity: identity}})
	seedMergeRow(t, h, "copy-reprocess-history", 1, string(originalArgs), "2026-07-03 10:00:00")
	response := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if response.Code != http.StatusOK {
		t.Fatalf("first reprocess status=%d body=%s", response.Code, response.Body.String())
	}
	var queued struct {
		Jobs []struct {
			ID string `json:"id"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(response.Body).Decode(&queued); err != nil || len(queued.Jobs) != 1 {
		t.Fatalf("decode reprocess response: jobs=%+v err=%v", queued.Jobs, err)
	}
	if _, err := h.svc.DB.Exec("UPDATE processing_jobs SET status = 'done' WHERE id = ?", queued.Jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	copyArgs := newestJobArgs(t, h.svc.DB, 1)
	if copyArgs.MovedSource != nil || copyArgs.ReprocessInput == nil || !copyArgs.ReprocessInput.Identity.Equal(identity) {
		t.Fatalf("copy reprocess args lost input provenance: %+v", copyArgs)
	}
	preview := getReprocess(t, h, 1)
	var wire reprocessPreviewWire
	if err := json.NewDecoder(preview.Body).Decode(&wire); err != nil {
		t.Fatal(err)
	}
	if wire.Inputs == nil || wire.Inputs.FoundInMoved != 1 {
		t.Fatalf("repeated-copy preview = %+v; want same identity-bound input", wire.Inputs)
	}

	replacement := filepath.Join(root, "replacement.m4b")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, moved); err != nil {
		t.Fatal(err)
	}
	preview = getReprocess(t, h, 1)
	if err := json.NewDecoder(preview.Body).Decode(&wire); err != nil {
		t.Fatal(err)
	}
	if wire.Inputs == nil || wire.Inputs.Found != 0 {
		t.Fatalf("replacement preview = %+v; want identity mismatch refused", wire.Inputs)
	}
	response = postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if response.Code != http.StatusBadRequest {
		t.Fatalf("replacement enqueue status=%d body=%s; want 400", response.Code, response.Body.String())
	}
}

// TestProcessJobReprocessReconcilesCompletedRelocation covers the copy-mode
// reprocess chain: the engine archives the verified input in the job's frozen
// completed directory without recording a file-mode MovedSource, so the job
// record itself must carry the verified completed entry for the next
// reprocess. A later completed entry with a different identity is NOT adopted:
// the record keeps the saved identity and reprocess fails closed.
func TestProcessJobReprocessReconcilesCompletedRelocation(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	outputDir, priorDir, completedDir := t.TempDir(), t.TempDir(), t.TempDir()
	cm := config.NewConfigManager()
	cfg := cm.Config()
	cfg.Directories.OutputDir = outputDir
	cfg.Directories.CompletedDir = completedDir
	cfg.Processing.PathFormat = "{title}"
	cm.Store(cfg)
	h.svc.Config = cm
	svc.proc = testProcessor(&audio.Processor{
		OutputDir: outputDir, CompletedDir: completedDir, PathFormat: "{title}", LogLevel: "info",
	})

	prior := filepath.Join(priorDir, "book.m4b")
	if err := os.WriteFile(prior, []byte("source"), 0o600); err != nil {
		t.Fatalf("write prior output: %v", err)
	}
	priorInfo, err := os.Lstat(prior)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(prior, priorInfo)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	seedReprocessBook(t, h, 1, "done", prior)
	priorArgs, err := json.Marshal(jobArgs{
		SrcPaths:       []string{prior},
		OutputDir:      outputDir,
		OutputScheme:   "{title}",
		ReprocessInput: &movedSourceProvenance{Root: priorDir, Relative: filepath.Base(prior), Identity: identity},
	})
	if err != nil {
		t.Fatalf("marshal prior args: %v", err)
	}
	seedMergeRow(t, h, "prior-run", 1, string(priorArgs), "2026-07-03 10:00:00")

	// The engine stand-in archives each successful input in the frozen
	// completed directory. Run 1 moves the prior output (same identity); run 2
	// replaces the completed entry with a rewritten copy (new identity), which
	// the record must not adopt.
	runs := 0
	svc.runJobHook = func(_ context.Context, _ string, jf audio.JobFile, opts audio.JobRunOptions) (*audio.JobRunResult, error) {
		runs++
		src := jf.Inputs[0]
		if jf.CompletedDir == nil || *jf.CompletedDir == "" {
			return nil, fmt.Errorf("engine stand-in received no completed directory")
		}
		dest := filepath.Join(*jf.CompletedDir, filepath.Base(src))
		if runs == 1 {
			if err := os.Rename(src, dest); err != nil {
				return nil, fmt.Errorf("relocate input: %w", err)
			}
		} else {
			data, err := os.ReadFile(src)
			if err != nil {
				return nil, err
			}
			staged := dest + ".staged"
			if err := os.WriteFile(staged, data, 0o600); err != nil {
				return nil, err
			}
			if err := os.Rename(staged, dest); err != nil {
				return nil, err
			}
			if filepath.Clean(src) != filepath.Clean(dest) {
				os.Remove(src)
			}
		}
		out := filepath.Join(opts.OutputRoot, "Book.m4b")
		if err := os.WriteFile(out, []byte("output"), 0o600); err != nil {
			return nil, err
		}
		return &audio.JobRunResult{PrimaryOutput: out}, nil
	}
	svc.RunWorkers(t.Context(), 1)

	first := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if first.Code != http.StatusOK {
		t.Fatalf("first reprocess status=%d body=%s", first.Code, first.Body.String())
	}
	var firstCreated StartProcessingResponse
	if err := json.NewDecoder(first.Body).Decode(&firstCreated); err != nil || len(firstCreated.Jobs) != 1 {
		t.Fatalf("decode first reprocess: jobs=%+v err=%v", firstCreated.Jobs, err)
	}
	waitJobStatus(t, h.svc.DB, firstCreated.Jobs[0].ID, "done")

	completedRoot, err := filepath.EvalSymlinks(completedDir)
	if err != nil {
		t.Fatalf("resolve completed dir: %v", err)
	}
	archived := filepath.Join(completedRoot, filepath.Base(prior))
	relocated := newestJobArgs(t, h.svc.DB, 1)
	if relocated.MovedSource != nil {
		t.Fatalf("copy reprocess recorded a file-mode moved source: %+v", relocated.MovedSource)
	}
	if relocated.ReprocessInput == nil || !relocated.ReprocessInput.Identity.Equal(identity) ||
		relocated.ReprocessInput.Root != completedRoot || relocated.ReprocessInput.Relative != filepath.Base(prior) {
		t.Fatalf("reconciled reprocess input = %+v; want the identity-matching completed entry", relocated.ReprocessInput)
	}
	if len(relocated.SrcPaths) != 1 || relocated.SrcPaths[0] != archived {
		t.Fatalf("reconciled src_paths = %v; want [%s]", relocated.SrcPaths, archived)
	}
	if _, err := os.Stat(prior); !os.IsNotExist(err) {
		t.Fatalf("prior output %q still exists after engine relocation (err %v)", prior, err)
	}
	var preview reprocessPreviewWire
	if err := json.NewDecoder(getReprocess(t, h, 1).Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 1 || preview.Inputs.FoundInMoved != 1 || len(preview.Inputs.Missing) != 0 {
		t.Fatalf("post-relocation preview = %+v; want the verified completed entry", preview.Inputs)
	}

	second := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if second.Code != http.StatusOK {
		t.Fatalf("successive reprocess status=%d body=%s", second.Code, second.Body.String())
	}
	var secondCreated StartProcessingResponse
	if err := json.NewDecoder(second.Body).Decode(&secondCreated); err != nil || len(secondCreated.Jobs) != 1 {
		t.Fatalf("decode second reprocess: jobs=%+v err=%v", secondCreated.Jobs, err)
	}
	waitJobStatus(t, h.svc.DB, secondCreated.Jobs[0].ID, "done")

	replacedInfo, err := os.Lstat(archived)
	if err != nil {
		t.Fatalf("stat rewritten completed entry: %v", err)
	}
	replacedID, ok := audio.FileIdentityFor(archived, replacedInfo)
	if !ok || replacedID.Equal(identity) {
		t.Fatalf("completed entry identity = %+v ok=%v; want a different file than the saved identity", replacedID, ok)
	}
	after := newestJobArgs(t, h.svc.DB, 1)
	if after.ReprocessInput == nil || !after.ReprocessInput.Identity.Equal(identity) ||
		len(after.SrcPaths) != 1 || after.SrcPaths[0] != archived {
		t.Fatalf("identity mismatch rewrote the record: input=%+v src=%v", after.ReprocessInput, after.SrcPaths)
	}
	preview = reprocessPreviewWire{}
	if err := json.NewDecoder(getReprocess(t, h, 1).Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 0 || len(preview.Inputs.Missing) != 1 {
		t.Fatalf("identity-mismatch preview = %+v; want the input refused", preview.Inputs)
	}
	before := jobCountForBook(t, h.svc.DB, 1)
	if w := postReprocess(t, h, StartReprocessRequest{BookID: 1}); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "Moved source could not be verified") {
		t.Fatalf("identity-mismatch enqueue status=%d body=%s; want 400 + verified-source refusal", w.Code, w.Body.String())
	}
	if got := jobCountForBook(t, h.svc.DB, 1); got != before {
		t.Fatalf("identity-mismatch enqueue created a job: count %d -> %d", before, got)
	}
}

// TestProcessJobReprocessAdoptsCrossDeviceCopy covers the engine's EXDEV
// fallback: completed-directory relocation by copy+delete leaves a different
// inode, so the saved identity cannot match. The digest captured from the
// verified input handle before launch proves the same bytes landed in the
// completed directory, and the record adopts the entry's ACTUAL identity. A
// later copy whose content differs is refused: the record keeps the saved
// identity and reprocess fails closed.
func TestProcessJobReprocessAdoptsCrossDeviceCopy(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	outputDir, priorDir, completedDir := t.TempDir(), t.TempDir(), t.TempDir()
	cm := config.NewConfigManager()
	cfg := cm.Config()
	cfg.Directories.OutputDir = outputDir
	cfg.Directories.CompletedDir = completedDir
	cfg.Processing.PathFormat = "{title}"
	cm.Store(cfg)
	h.svc.Config = cm
	svc.proc = testProcessor(&audio.Processor{
		OutputDir: outputDir, CompletedDir: completedDir, PathFormat: "{title}", LogLevel: "info",
	})

	prior := filepath.Join(priorDir, "book.m4b")
	if err := os.WriteFile(prior, []byte("source bytes"), 0o600); err != nil {
		t.Fatalf("write prior output: %v", err)
	}
	priorInfo, err := os.Lstat(prior)
	if err != nil {
		t.Fatal(err)
	}
	originalIdentity, ok := audio.FileIdentityFor(prior, priorInfo)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	seedReprocessBook(t, h, 1, "done", prior)
	priorArgs, err := json.Marshal(jobArgs{
		SrcPaths:       []string{prior},
		OutputDir:      outputDir,
		OutputScheme:   "{title}",
		ReprocessInput: &movedSourceProvenance{Root: priorDir, Relative: filepath.Base(prior), Identity: originalIdentity},
	})
	if err != nil {
		t.Fatalf("marshal prior args: %v", err)
	}
	seedMergeRow(t, h, "prior-run", 1, string(priorArgs), "2026-07-03 10:00:00")

	// The engine stand-in emulates move_completed_files' EXDEV branch: copy to
	// a staging name in the completed directory, rename it into place (new
	// inode), then delete the source. Run 1 copies the same bytes; run 2
	// copies different bytes.
	runs := 0
	svc.runJobHook = func(_ context.Context, _ string, jf audio.JobFile, opts audio.JobRunOptions) (*audio.JobRunResult, error) {
		runs++
		src := jf.Inputs[0]
		if jf.CompletedDir == nil || *jf.CompletedDir == "" {
			return nil, fmt.Errorf("engine stand-in received no completed directory")
		}
		content := []byte("replacement bytes")
		if runs == 1 {
			data, err := os.ReadFile(src)
			if err != nil {
				return nil, err
			}
			content = data
		}
		dest := filepath.Join(*jf.CompletedDir, filepath.Base(src))
		staged := dest + ".staged"
		if err := os.WriteFile(staged, content, 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(staged, dest); err != nil {
			return nil, err
		}
		if filepath.Clean(src) != filepath.Clean(dest) {
			if err := os.Remove(src); err != nil {
				return nil, err
			}
		}
		out := filepath.Join(opts.OutputRoot, "Book.m4b")
		if err := os.WriteFile(out, []byte("output"), 0o600); err != nil {
			return nil, err
		}
		return &audio.JobRunResult{PrimaryOutput: out}, nil
	}
	svc.RunWorkers(t.Context(), 1)

	first := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if first.Code != http.StatusOK {
		t.Fatalf("first reprocess status=%d body=%s", first.Code, first.Body.String())
	}
	var firstCreated StartProcessingResponse
	if err := json.NewDecoder(first.Body).Decode(&firstCreated); err != nil || len(firstCreated.Jobs) != 1 {
		t.Fatalf("decode first reprocess: jobs=%+v err=%v", firstCreated.Jobs, err)
	}
	waitJobStatus(t, h.svc.DB, firstCreated.Jobs[0].ID, "done")

	completedRoot, err := filepath.EvalSymlinks(completedDir)
	if err != nil {
		t.Fatalf("resolve completed dir: %v", err)
	}
	archived := filepath.Join(completedRoot, filepath.Base(prior))
	archivedInfo, err := os.Lstat(archived)
	if err != nil {
		t.Fatalf("stat completed entry: %v", err)
	}
	copiedIdentity, ok := audio.FileIdentityFor(archived, archivedInfo)
	if !ok {
		t.Fatal("completed entry identity unavailable")
	}
	if copiedIdentity.Equal(originalIdentity) {
		t.Fatal("completed entry kept the source identity; the copy path was not exercised")
	}
	adopted := newestJobArgs(t, h.svc.DB, 1)
	if adopted.MovedSource != nil {
		t.Fatalf("copy reprocess recorded a file-mode moved source: %+v", adopted.MovedSource)
	}
	if adopted.ReprocessInput == nil || !adopted.ReprocessInput.Identity.Equal(copiedIdentity) ||
		adopted.ReprocessInput.Root != completedRoot || adopted.ReprocessInput.Relative != filepath.Base(prior) {
		t.Fatalf("cross-device adoption = %+v; want the completed entry with its copied identity %+v", adopted.ReprocessInput, copiedIdentity)
	}
	if len(adopted.SrcPaths) != 1 || adopted.SrcPaths[0] != archived {
		t.Fatalf("cross-device src_paths = %v; want [%s]", adopted.SrcPaths, archived)
	}
	if _, err := os.Stat(prior); !os.IsNotExist(err) {
		t.Fatalf("prior output %q still exists after the emulated copy+delete (err %v)", prior, err)
	}
	var preview reprocessPreviewWire
	if err := json.NewDecoder(getReprocess(t, h, 1).Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 1 || preview.Inputs.FoundInMoved != 1 || len(preview.Inputs.Missing) != 0 {
		t.Fatalf("post-copy preview = %+v; want the verified completed entry", preview.Inputs)
	}

	second := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if second.Code != http.StatusOK {
		t.Fatalf("successive reprocess status=%d body=%s", second.Code, second.Body.String())
	}
	var secondCreated StartProcessingResponse
	if err := json.NewDecoder(second.Body).Decode(&secondCreated); err != nil || len(secondCreated.Jobs) != 1 {
		t.Fatalf("decode second reprocess: jobs=%+v err=%v", secondCreated.Jobs, err)
	}
	waitJobStatus(t, h.svc.DB, secondCreated.Jobs[0].ID, "done")

	replaced, err := os.ReadFile(archived)
	if err != nil {
		t.Fatalf("read rewritten completed entry: %v", err)
	}
	if string(replaced) != "replacement bytes" {
		t.Fatalf("completed entry content = %q; want the emulated different content", replaced)
	}
	after := newestJobArgs(t, h.svc.DB, 1)
	if after.ReprocessInput == nil || !after.ReprocessInput.Identity.Equal(copiedIdentity) ||
		len(after.SrcPaths) != 1 || after.SrcPaths[0] != archived {
		t.Fatalf("differing content rewrote the record: input=%+v src=%v", after.ReprocessInput, after.SrcPaths)
	}
	preview = reprocessPreviewWire{}
	if err := json.NewDecoder(getReprocess(t, h, 1).Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	if preview.Inputs == nil || preview.Inputs.Found != 0 || len(preview.Inputs.Missing) != 1 {
		t.Fatalf("differing-content preview = %+v; want the input refused", preview.Inputs)
	}
	before := jobCountForBook(t, h.svc.DB, 1)
	if w := postReprocess(t, h, StartReprocessRequest{BookID: 1}); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "Moved source could not be verified") {
		t.Fatalf("differing-content enqueue status=%d body=%s; want 400 + verified-source refusal", w.Code, w.Body.String())
	}
	if got := jobCountForBook(t, h.svc.DB, 1); got != before {
		t.Fatalf("differing-content enqueue created a job: count %d -> %d", before, got)
	}
}

func TestMovedProvenancePreservesWhitespacePaths(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "output ")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	relative := "moved.m4b "
	path := filepath.Join(root, relative)
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(path, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	got, gotIdentity, err := verifyMovedSource(movedSourceProvenance{Root: root, Relative: relative, Identity: identity})
	if err != nil || got != path || !gotIdentity.Equal(identity) {
		t.Fatalf("verified path=%q identity=%+v err=%v; want exact path %q", got, gotIdentity, err, path)
	}
}

func TestReprocessWorkerRejectsChangedMovedSourceBeforeEngine(t *testing.T) {
	root := t.TempDir()
	output := t.TempDir()
	h := newReprocessHandler(t, output, t.TempDir(), "{title}", "")
	h.svc.ProcessingSvc.proc = testProcessor(&audio.Processor{OutputDir: output, PathFormat: "{title}"})
	moved := filepath.Join(root, "moved.m4b")
	if err := os.WriteFile(moved, []byte("captured"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(moved)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(moved, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	seedReprocessBook(t, h, 1, "done", filepath.Join(root, "gone.m4b"))
	argsJSON, _ := json.Marshal(jobArgs{SrcPaths: []string{filepath.Join(root, "gone.m4b")}, OutputDir: root,
		MovedSource: &movedSourceProvenance{Root: root, Relative: filepath.Base(moved), Identity: identity}})
	seedMergeRow(t, h, "verified-move", 1, string(argsJSON), "2026-07-03 10:00:00")
	response := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if response.Code != http.StatusOK {
		t.Fatalf("queue reprocess status=%d body=%s", response.Code, response.Body.String())
	}
	var queued struct {
		Jobs []struct {
			ID string `json:"id"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(response.Body).Decode(&queued); err != nil || len(queued.Jobs) != 1 {
		t.Fatalf("decode queued job response: jobs=%+v err=%v", queued, err)
	}
	jobID := queued.Jobs[0].ID
	var invoked bool
	h.svc.ProcessingSvc.runJobHook = func(context.Context, string, audio.JobFile, audio.JobRunOptions) (*audio.JobRunResult, error) {
		invoked = true
		return nil, nil
	}
	replacement := filepath.Join(root, "replacement.m4b")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, moved); err != nil {
		t.Fatal(err)
	}
	h.svc.ProcessingSvc.RunWorkers(t.Context(), 1)
	waitJobStatus(t, h.svc.DB, jobID, "error")
	if invoked {
		t.Fatal("engine hook ran for a moved source whose identity changed after enqueue")
	}
}

func TestProcessJobReprocessDeadlineBeforeEngineIsError(t *testing.T) {
	root, output := t.TempDir(), t.TempDir()
	h := newReprocessHandler(t, output, t.TempDir(), "{title}", "")
	svc := h.svc.ProcessingSvc
	svc.proc = testProcessor(&audio.Processor{OutputDir: output, PathFormat: "{title}"})
	moved := filepath.Join(root, "moved.m4b")
	if err := os.WriteFile(moved, []byte("captured"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(moved)
	if err != nil {
		t.Fatal(err)
	}
	identity, ok := audio.FileIdentityFor(moved, info)
	if !ok {
		t.Fatal("file identity unavailable")
	}
	seedReprocessBook(t, h, 1, "done", filepath.Join(root, "gone.m4b"))
	argsJSON, _ := json.Marshal(jobArgs{SrcPaths: []string{filepath.Join(root, "gone.m4b")}, OutputDir: root,
		MovedSource: &movedSourceProvenance{Root: root, Relative: filepath.Base(moved), Identity: identity}})
	seedMergeRow(t, h, "verified-move", 1, string(argsJSON), "2026-07-03 10:00:00")
	response := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if response.Code != http.StatusOK {
		t.Fatalf("queue reprocess status=%d body=%s", response.Code, response.Body.String())
	}
	var queued struct {
		Jobs []struct {
			ID string `json:"id"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(response.Body).Decode(&queued); err != nil || len(queued.Jobs) != 1 {
		t.Fatalf("decode queued job response: jobs=%+v err=%v", queued, err)
	}
	jobID := queued.Jobs[0].ID
	var invoked bool
	svc.runJobHook = func(context.Context, string, audio.JobFile, audio.JobRunOptions) (*audio.JobRunResult, error) {
		invoked = true
		return nil, nil
	}
	// Expire the run deadline without cancelling the job context.
	svc.jobRunDeadline = -time.Second
	svc.RunWorkers(t.Context(), 1)
	waitJobStatus(t, h.svc.DB, jobID, "error")
	if invoked {
		t.Fatal("engine hook ran after the job deadline fired before the engine launched")
	}
	if got := bookStatusFromDB(t, h.svc.DB, 1); got != "error" {
		t.Fatalf("book status = %q; want error (a deadline is a job error, not a cancel-restore)", got)
	}
	var jobErr string
	if err := h.svc.DB.QueryRow("SELECT COALESCE(error,'') FROM processing_jobs WHERE id = ?", jobID).Scan(&jobErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jobErr, "deadline") {
		t.Fatalf("job error = %q; want a deadline classification, not a cancel", jobErr)
	}
}

func TestReprocessLatestJobTieBreak(t *testing.T) {
	h := newReprocessHandler(t, t.TempDir(), t.TempDir(), "{author}/{title}", "")
	completed := t.TempDir()
	completedIn := filepath.Join(completed, "x.m4b")
	if err := os.WriteFile(completedIn, []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-old", 1, `{"src_paths":["/does/not/exist.m4b"]}`, "2026-07-03 10:00:00")
	seedMergeRow(t, h, "seeded-new", 1, `{"src_paths":["`+completedIn+`"]}`, "2026-07-03 10:00:00")

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s) — the newer rowid must win the tied created_at", w.Code, w.Body.String())
	}
	if got := newestJobArgs(t, h.svc.DB, 1).SrcPaths; len(got) != 1 || got[0] != completedIn {
		t.Errorf("resolved src_paths = %v; want [%s]", got, completedIn)
	}
}

// TestReprocessEndToEndOnce runs the full worker path once: reprocess queues,
// m4b-merge (fake) merges, the job reaches done and the book gets its
// dest_path with status done.
func TestReprocessEndToEndOnce(t *testing.T) {
	out, completed := t.TempDir(), t.TempDir()
	bin := writeMergingBinary(t, t.TempDir())
	h := newReprocessHandler(t, out, completed, "{author}/{title}", bin)
	h.svc.ProcessingSvc.proc = testProcessor(&audio.Processor{})
	h.svc.ProcessingSvc.proc.ApplyConfig(h.svc.Config.Config())

	completedIn := filepath.Join(completed, "a.m4b")
	if err := os.WriteFile(completedIn, []byte("x"), 0o644); err != nil {
		t.Fatalf("write completed: %v", err)
	}
	seedReprocessBook(t, h, 1, "done", t.TempDir())
	seedMergeRow(t, h, "seeded-e2e", 1, `{"src_paths":["`+completedIn+`"]}`, "2026-07-03 10:00:00")

	ctx := t.Context()
	h.svc.ProcessingSvc.RunWorkers(ctx, 1)

	w := postReprocess(t, h, StartReprocessRequest{BookID: 1})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var resp StartProcessingResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Jobs) != 1 {
		t.Fatalf("jobs = %+v; want exactly one", resp.Jobs)
	}
	waitJobStatus(t, h.svc.DB, resp.Jobs[0].ID, jobStatusDone)
	if got := bookStatusFromDB(t, h.svc.DB, 1); got != "done" {
		t.Errorf("book status after run = %q; want done", got)
	}
	var dest string
	if err := h.svc.DB.QueryRow("SELECT dest_path FROM books WHERE id = 1").Scan(&dest); err != nil {
		t.Fatalf("dest_path query: %v", err)
	}
	if dest == "" {
		t.Error("dest_path empty after a successful reprocess run")
	}
}
