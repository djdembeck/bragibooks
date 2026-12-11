package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
)

type upgradeReviewFixture struct {
	h        *Handler
	jobs     *ProcessingService
	index    *OutputIndexService
	source   string
	exact    string
	separate string
}

func newUpgradeReviewFixture(t *testing.T, separate bool, failRun bool) upgradeReviewFixture {
	t.Helper()
	h, jobs := newTestJobsHandler(t)
	if _, err := h.svc.DB.Exec(`
CREATE TABLE output_index (
 candidate_id TEXT NOT NULL UNIQUE, root TEXT NOT NULL, path TEXT NOT NULL,
 size INTEGER NOT NULL DEFAULT 0, modtime TEXT NOT NULL DEFAULT '',
 file_identity TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL DEFAULT '{}',
 indexed_at TEXT NOT NULL DEFAULT (datetime('now')), seen_at TEXT NOT NULL DEFAULT (datetime('now')),
 PRIMARY KEY (root, path));
CREATE TABLE output_index_state (
 root TEXT PRIMARY KEY, entries INTEGER NOT NULL DEFAULT 0, last_run_at TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'never', detail TEXT NOT NULL DEFAULT '', generation INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS book_source_metadata (book_id INTEGER PRIMARY KEY, payload BLOB NOT NULL);`); err != nil {
		t.Fatalf("create output index tables: %v", err)
	}
	root := t.TempDir()
	bin := writeUpgradeReviewEngine(t, t.TempDir())
	jobs.proc = testProcessor(&audio.Processor{Binary: bin, OutputDir: root, PathFormat: "{author}/{title}", LogLevel: "info"})
	cm := config.NewConfigManager()
	cfg := cm.Config()
	cfg.Directories.OutputDir = root
	cfg.Directories.OutputIndexingEnabled = true
	cm.Store(cfg)
	h.svc.Config = cm

	if _, err := h.svc.DB.Exec("INSERT INTO books (id, title, status) VALUES (1, 'Title', 'matched')"); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, h.svc.DB, 1)
	if _, err := h.svc.DB.Exec("UPDATE book_snapshots SET asin = 'B012345678' WHERE book_id = 1"); err != nil {
		t.Fatalf("set snapshot identity: %v", err)
	}
	sourceMetadata := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema, SourceKind: "file", FilesTotal: 1, FilesProbed: 1, DurationSeconds: 128.5,
		Files: []audio.SourceFile{{File: "source.m4b", DurationSeconds: 128.5, SizeBytes: int64(len("incoming")), Codec: "mp3", AudioBitrateBPS: 64000}},
		Fields: map[string]audio.SourceField{
			audio.FieldTitle:    {Values: []string{"Source title"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
			audio.FieldAuthor:   {Values: []string{"Source author"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
			audio.FieldNarrator: {Values: []string{"Source narrator"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
		},
	}
	sourcePayload, err := json.Marshal(sourceMetadata)
	if err != nil {
		t.Fatalf("marshal source metadata: %v", err)
	}
	if _, err := h.svc.DB.Exec("INSERT INTO book_source_metadata (book_id, payload) VALUES (1, ?)", sourcePayload); err != nil {
		t.Fatalf("seed source metadata: %v", err)
	}
	sourceDir := t.TempDir()
	source := filepath.Join(sourceDir, "source.m4b")
	if err := os.WriteFile(source, []byte("incoming"), 0o644); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	exact := filepath.Join(root, "Author", "Title.m4b")
	if err := os.MkdirAll(filepath.Dir(exact), 0o755); err != nil {
		t.Fatalf("create exact candidate directory: %v", err)
	}
	if err := os.WriteFile(exact, []byte("old exact media"), 0o644); err != nil {
		t.Fatalf("seed exact candidate: %v", err)
	}
	separatePath := ""
	if separate {
		separatePath = filepath.Join(root, "Other", "same-book.m4b")
		if err := os.MkdirAll(filepath.Dir(separatePath), 0o755); err != nil {
			t.Fatalf("create separate candidate directory: %v", err)
		}
		if err := os.WriteFile(separatePath, []byte("old separate media"), 0o644); err != nil {
			t.Fatalf("seed separate candidate: %v", err)
		}
	}
	responsePath := filepath.Join(t.TempDir(), "probe.json")
	writeOutputIndexProbe(t, responsePath, "Title", "B012345678")
	index := NewOutputIndexService(h.svc.DB, cm, outputIndexProbeStub(t, responsePath))
	h.svc.OutputIndexSvc = index
	roots, err := index.configuredRoots()
	if err != nil {
		t.Fatalf("configured roots: %v", err)
	}
	for _, outputRoot := range roots {
		index.scanRoot(context.Background(), outputRoot, 1)
	}
	if status := index.Status(); status.Generation > 0 {
		index.mu.Lock()
		index.generation = status.Generation
		index.mu.Unlock()
	}
	failMarker := filepath.Join(t.TempDir(), "fail-run")
	if failRun {
		if err := os.WriteFile(failMarker, []byte("fail"), 0o600); err != nil {
			t.Fatalf("create fail marker: %v", err)
		}
		t.Setenv("BRAGI_UPGRADE_REVIEW_FAIL", failMarker)
	}
	return upgradeReviewFixture{h: h, jobs: jobs, index: index, source: source, exact: exact, separate: separatePath}
}

func addUpgradeReviewBook(t *testing.T, fx upgradeReviewFixture, bookID int64, title string) {
	t.Helper()
	if _, err := fx.h.svc.DB.Exec("INSERT INTO books (id, title, status) VALUES (?, ?, 'matched')", bookID, title); err != nil {
		t.Fatalf("seed book %d: %v", bookID, err)
	}
	seedSnapshot(t, fx.h.svc.DB, bookID)
	if _, err := fx.h.svc.DB.Exec("UPDATE books SET title = ? WHERE id = ?", title, bookID); err != nil {
		t.Fatalf("set book %d title: %v", bookID, err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE book_snapshots SET title = ? WHERE book_id = ?", title, bookID); err != nil {
		t.Fatalf("set book %d snapshot title: %v", bookID, err)
	}
}

func writeUpgradeReviewEngine(t *testing.T, dir string) string {
	t.Helper()
	binary := filepath.Join(dir, "upgrade-review-engine")
	script := `#!/usr/bin/env python3
import json, os, sys
if "--version" in sys.argv:
    print("m4b-merge 2.3.1")
    sys.exit(0)
if "--capabilities" in sys.argv:
    print(json.dumps({"schema_version":1,"resolver_version":"3","default_path_format":"{author}/{title}",
      "path_tokens":[{"name":n,"value":n,"example":n} for n in ("author","authors","narrator","narrators","title","subtitle","series_name","series_position","year","genre","metadata_id","book_id","asin","release_id")],
      "field_policies":{"values":["write","preserve","clear"],"scalar_fields":["title","subtitle","authors","narrators","series","description","genres","year","publisher"]},
      "cover_policies":{"constraint":"str","variants":["write_url","preserve","clear"]},
      "chapter_policies":{"constraint":"str","variants":["write","preserve","clear"]},
      "extra_atom_policies":{"constraint":"str","variants":["preserve","clear"]}}))
    sys.exit(0)
job = None
for i, arg in enumerate(sys.argv):
    if arg == "--job" and i + 1 < len(sys.argv): job = sys.argv[i+1]
with open(job) as f: jf = json.load(f)
def rendered_path():
    title = jf.get("input_supplied", {}).get("title", "Title")
    parts = jf["path_format"].replace("{author}", "Author").replace("{title}", title).split("/")
    return "/".join(part for part in parts if part != "{subtitle}") + ".m4b"
if "--job-preview" in sys.argv:
    rel = rendered_path()
    print(json.dumps({"schema_version":1,"resolver_version":"3","path_format":jf["path_format"],"relative_path":rel,"metadata":None}))
    sys.exit(0)
if os.environ.get("BRAGI_UPGRADE_REVIEW_FAIL"):
    print(json.dumps({"schema_version":1,"resolver_version":"3","status":"failed","groups":[{"group":"main","outcome":"failed","artifacts":[],"files_moved":False,"error":"forced failure"}]}))
    sys.exit(1)
root = jf["output_root"]
rel = rendered_path()
if os.environ.get("BRAGI_UPGRADE_REVIEW_WRONG_PATH"):
    rel = "Author/Unexpected.m4b"
os.makedirs(os.path.dirname(os.path.join(root, rel)), exist_ok=True)
with open(os.path.join(root, rel), "w") as f: f.write("new processed media")
doc = json.dumps({"schema_version":1,"resolver_version":"3","status":"succeeded","groups":[{"group":"main","outcome":"succeeded","artifacts":[{"relative_path":rel,"kind":"audio","exists":True}],"files_moved":True}]})
print(doc)
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatalf("write upgrade review engine: %v", err)
	}
	return binary
}

func (fx upgradeReviewFixture) post(req StartProcessingRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	fx.h.StartProcessing(w, httptest.NewRequest("POST", "/api/process", bytes.NewReader(body)))
	return w
}

func (fx upgradeReviewFixture) initialRequest() StartProcessingRequest {
	return StartProcessingRequest{BookIDs: []int64{1}, SrcDirs: []string{fx.source}}
}

func (fx upgradeReviewFixture) review(t *testing.T) UpgradeReview {
	t.Helper()
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("start processing status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode processing response: %v", err)
	}
	if len(response.Jobs) != 0 || response.UpgradeReview == nil {
		t.Fatalf("response = %+v; want no jobs and an upgrade review", response)
	}
	return *response.UpgradeReview
}

func rescanUpgradeIndex(t *testing.T, fx upgradeReviewFixture, generation int64) {
	t.Helper()
	roots, err := fx.index.configuredRoots()
	if err != nil {
		t.Fatalf("configured roots: %v", err)
	}
	for _, root := range roots {
		fx.index.scanRoot(context.Background(), root, generation)
	}
	if status := fx.index.Status(); status.Generation > 0 {
		fx.index.mu.Lock()
		fx.index.generation = status.Generation
		fx.index.mu.Unlock()
	}
}

func (fx upgradeReviewFixture) confirm(review UpgradeReview, decisions []UpgradeDecision) *httptest.ResponseRecorder {
	req := fx.initialRequest()
	req.UpgradeReviewToken = review.Token
	req.UpgradeDecisions = decisions
	return fx.post(req)
}

func countProcessingJobs(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM processing_jobs").Scan(&count); err != nil {
		t.Fatalf("count processing jobs: %v", err)
	}
	return count
}

func TestUpgradeReviewKeepBothQueuesAlternateAndPreservesExactMedia(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	book := review.Books[0]
	want := filepath.Join(filepath.Dir(fx.exact), "Title (new).m4b")
	if book.KeepBothDestinationPath != want {
		t.Fatalf("keep-both destination = %q, want %q", book.KeepBothDestinationPath, want)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, jobStatusDone)
	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior media = %q, %v; want %q", got, err, before)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != "new processed media" {
		t.Fatalf("alternate media = %q, %v", got, err)
	}
	var output string
	if err := fx.h.svc.DB.QueryRow("SELECT output_file FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&output); err != nil || output != want {
		t.Fatalf("job output_file = %q, %v; want %q", output, err, want)
	}
}

func TestUpgradeReviewCustomKeepBothQueuesNamedAlternate(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	fx.jobs.proc.PathFormat = "{title}/{subtitle}"
	exact := filepath.Join(fx.jobs.proc.OutputDir, "Title.m4b")
	if err := os.Rename(fx.exact, exact); err != nil {
		t.Fatalf("move existing file to the output root: %v", err)
	}
	fx.exact = exact
	rescanUpgradeIndex(t, fx, 2)
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	name := "Director's Cut.M4B"
	path := filepath.Join(filepath.Dir(fx.exact), "Director's Cut.m4b")
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, jobStatusDone)
	if got, err := os.ReadFile(path); err != nil || string(got) != "new processed media" {
		t.Fatalf("custom alternate = %q, %v", got, err)
	}
	if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "old exact media" {
		t.Fatalf("exact media was changed: %q, %v", got, err)
	}
}

func TestUpgradeReviewNamedKeepBothUsesSelectedFolder(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	selected := t.TempDir()
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	name, directory := filepath.Base(fx.exact), selected
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name, KeepBothDirectory: &directory}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	job := response.Jobs[0]
	if job.OutputDir != selected || job.OutputScheme != name {
		t.Fatalf("queued destination = %q / %q, want %q / %q", job.OutputDir, job.OutputScheme, selected, name)
	}
	waitJobStatus(t, fx.h.svc.DB, job.ID, jobStatusDone)
	want := filepath.Join(selected, name)
	if got, err := os.ReadFile(want); err != nil || string(got) != "new processed media" {
		t.Fatalf("selected-folder output = %q, %v", got, err)
	}
	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior media = %q, %v; want %q", got, err, before)
	}
	jobs, err := fx.h.queryJobs("SELECT "+jobsColumns+" FROM processing_jobs WHERE id = ?", []any{job.ID})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("load queued job: %v (%d jobs)", err, len(jobs))
	}
	status := jobResp(jobs[0])
	if status["output_file"] != want || status["output_dir"] != selected || status["output_scheme"] != name {
		t.Fatalf("job destination fields = %v / %v / %v; want %q / %q / %q", status["output_file"], status["output_dir"], status["output_scheme"], want, selected, name)
	}
	reprocess := getReprocess(t, fx.h, 1)
	var preview reprocessPreviewWire
	err = json.Unmarshal(reprocess.Body.Bytes(), &preview)
	if reprocess.Code != http.StatusOK || err != nil || preview.LastRun == nil || preview.LastRun.OutputDir != selected || preview.LastRun.OutputScheme != name {
		t.Fatalf("reprocess did not show the selected destination: %d %s (decode %v)", reprocess.Code, reprocess.Body.String(), err)
	}
}

func TestUpgradeReviewSelectedFolderRejectsOccupiedDestinationAndRetries(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	selected := t.TempDir()
	name, directory := "Already there", selected
	occupied := filepath.Join(selected, "Already there.m4b")
	if err := os.WriteFile(occupied, []byte("keep these bytes"), 0o644); err != nil {
		t.Fatalf("occupy selected destination: %v", err)
	}
	review := fx.review(t)
	decision := []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name, KeepBothDirectory: &directory}}
	w := fx.confirm(review, decision)
	if w.Code != http.StatusConflict || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("occupied selected destination status = %d, jobs=%d: %s", w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
	}
	if err := os.Remove(occupied); err != nil {
		t.Fatalf("clear selected destination: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	w = fx.confirm(review, decision)
	if w.Code != http.StatusOK {
		t.Fatalf("retry with original token status = %d: %s", w.Code, w.Body.String())
	}
}

func TestUpgradeReviewSelectedFolderRejectsInvalidPathsAndChoices(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	name := "New copy"
	file := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(file, []byte("file"), 0o644); err != nil {
		t.Fatalf("create non-folder path: %v", err)
	}
	for _, directory := range []string{"relative", file} {
		w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name, KeepBothDirectory: &directory}})
		if w.Code != http.StatusBadRequest || countProcessingJobs(t, fx.h.svc.DB) != 0 {
			t.Fatalf("invalid selected folder %q status = %d, jobs=%d: %s", directory, w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
		}
	}
	folder := t.TempDir()
	choices := [][]UpgradeDecision{
		{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothDirectory: &folder}},
		{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name, KeepBothDirectory: &folder, ReplaceCandidateID: "candidate"}},
		{{BookID: 1, Queue: new(false), KeepBothDirectory: &folder}},
	}
	for _, decisions := range choices {
		w := fx.confirm(review, decisions)
		if w.Code != http.StatusBadRequest || countProcessingJobs(t, fx.h.svc.DB) != 0 {
			t.Fatalf("invalid folder choice status = %d, jobs=%d: %s", w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
		}
	}
}

func TestUpgradeReviewSelectedFolderPinsResolvedSymlinkTarget(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "selected")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	name, directory := "Pinned", link
	review := fx.review(t)
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name, KeepBothDirectory: &directory}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove selected symlink: %v", err)
	}
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatalf("redirect selected symlink: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, jobStatusDone)
	if _, err := os.Stat(filepath.Join(target, "Pinned.m4b")); err != nil {
		t.Fatalf("output did not use the originally resolved folder: %v", err)
	}
}

func TestUpgradeReviewCustomKeepBothErrorsKeepTokenRetryable(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	occupiedName := "Occupied"
	occupied := filepath.Join(filepath.Dir(fx.exact), occupiedName+".m4b")
	if err := os.WriteFile(occupied, []byte("occupied"), 0o644); err != nil {
		t.Fatalf("occupy custom destination: %v", err)
	}
	for _, name := range []*string{&occupiedName, new("../escape"), new("{title}")} {
		w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: name}})
		if name == &occupiedName {
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Choose another name") {
				t.Fatalf("occupied custom name status = %d: %s", w.Code, w.Body.String())
			}
		} else if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid custom name %q status = %d: %s", *name, w.Code, w.Body.String())
		}
		if countProcessingJobs(t, fx.h.svc.DB) != 0 {
			t.Fatal("rejected custom name created a job")
		}
	}
	validName := "Retry name"
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &validName}})
	if w.Code != http.StatusOK {
		t.Fatalf("retry with the original review token status = %d: %s", w.Code, w.Body.String())
	}
}

func TestUpgradeReviewRejectsDuplicateCustomBatchDestinations(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	addUpgradeReviewBook(t, fx, 2, "Second title")
	secondExact := filepath.Join(filepath.Dir(fx.exact), "Second title.m4b")
	if err := os.WriteFile(secondExact, []byte("second exact media"), 0o644); err != nil {
		t.Fatalf("seed second exact destination: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	req := StartProcessingRequest{BookIDs: []int64{1, 2}, SrcDirs: []string{fx.source, fx.source}}
	w := fx.post(req)
	if w.Code != http.StatusOK {
		t.Fatalf("start status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UpgradeReview == nil {
		t.Fatalf("review response = %+v (decode %v)", response, err)
	}
	name := "Shared alternate"
	decisions := []UpgradeDecision{
		{BookID: 1, Queue: new(true), KeepBoth: true, KeepBothName: &name},
		{BookID: 2, Queue: new(true), KeepBoth: true, KeepBothName: &name},
	}
	req.UpgradeReviewToken = response.UpgradeReview.Token
	req.UpgradeDecisions = decisions
	w = fx.post(req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already assigned") || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("duplicate custom destinations status = %d, jobs=%d: %s", w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
	}
}

func TestUpgradeReviewKeepBothRejectsConflictingChoices(t *testing.T) {
	fx := newUpgradeReviewFixture(t, true, false)
	review := fx.review(t)
	var exactID, separateID string
	for _, candidate := range review.Books[0].Candidates {
		if candidate.ExactDestination {
			exactID = candidate.ID
		} else {
			separateID = candidate.ID
		}
	}
	cases := []UpgradeDecision{
		{BookID: 1, Queue: new(true), KeepBoth: true, ReplaceCandidateID: exactID},
		{BookID: 1, Queue: new(true), KeepBoth: true, RetireCandidateIDs: []string{separateID}},
		{BookID: 1, Queue: new(false), KeepBoth: true},
	}
	for _, decision := range cases {
		w := fx.confirm(review, []UpgradeDecision{decision})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("conflicting decision %+v status = %d: %s", decision, w.Code, w.Body.String())
		}
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("conflicting decisions created jobs")
	}
}

func TestUpgradeReviewKeepBothSkipsOccupiedAlternateAndRefreshesStaleOffer(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	first := filepath.Join(filepath.Dir(fx.exact), "Title (new).m4b")
	if err := os.WriteFile(first, []byte("occupied"), 0o644); err != nil {
		t.Fatalf("occupy first alternate: %v", err)
	}
	review := fx.review(t)
	second := filepath.Join(filepath.Dir(fx.exact), "Title (2).m4b")
	if review.Books[0].KeepBothDestinationPath != second {
		t.Fatalf("alternate destination = %q, want %q", review.Books[0].KeepBothDestinationPath, second)
	}
	if err := os.WriteFile(second, []byte("arrived after review"), 0o644); err != nil {
		t.Fatalf("occupy reviewed alternate: %v", err)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true}})
	if w.Code != http.StatusOK {
		t.Fatalf("stale alternate confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UpgradeReview == nil || len(response.Jobs) != 0 {
		t.Fatalf("stale alternate response = %+v (decode %v)", response, err)
	}
	third := filepath.Join(filepath.Dir(fx.exact), "Title (3).m4b")
	if response.UpgradeReview.Books[0].KeepBothDestinationPath != third || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("refreshed alternate = %+v, jobs=%d", response.UpgradeReview.Books[0], countProcessingJobs(t, fx.h.svc.DB))
	}
}

func TestStartProcessingReturnsUpgradeReviewWithoutJobs(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("review response created processing jobs before confirmation")
	}
	if len(review.Books) != 1 || review.Books[0].BookID != 1 || review.Books[0].DestinationPath != fx.exact {
		t.Fatalf("review books = %+v", review.Books)
	}
	if len(review.Books[0].Candidates) != 1 || !review.Books[0].Candidates[0].ExactDestination {
		t.Fatalf("review candidates = %+v; want exact destination candidate", review.Books[0].Candidates)
	}
	source := review.Books[0].Source
	if source.Title != "Source title" || len(source.Authors) != 1 || source.Authors[0] != "Source author" || len(source.Narrators) != 1 || source.Narrators[0] != "Source narrator" || source.Codec != "mp3" || source.AudioBitrateBPS != 64000 || source.DurationSeconds == nil || *source.DurationSeconds != 128.5 || source.SizeBytes == nil || *source.SizeBytes != int64(len("incoming")) || source.QualityPartial {
		t.Fatalf("incoming source details = %+v", source)
	}
	candidate := review.Books[0].Candidates[0]
	if candidate.Title != "Title" || candidate.Codec != "aac" || candidate.AudioBitrateBPS != 62794 || candidate.DurationSeconds == nil || *candidate.DurationSeconds != 38.5 || candidate.SizeBytes != int64(len("old exact media")) {
		t.Fatalf("review candidate metadata = %+v", candidate)
	}
}

func TestUpgradeSourceDetailsMarksMeasuredPartialFacts(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	partial := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema, SourceKind: "folder", FilesTotal: 2, FilesProbed: 1, DurationSeconds: 80,
		Files: []audio.SourceFile{{File: "part-1.m4b", DurationSeconds: 80, SizeBytes: 50, Codec: "aac", AudioBitrateBPS: 64000}},
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {Values: []string{"Source title"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
		},
	}
	payload, err := json.Marshal(partial)
	if err != nil {
		t.Fatalf("marshal partial source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE book_source_metadata SET payload = ? WHERE book_id = 1", payload); err != nil {
		t.Fatalf("update partial source metadata: %v", err)
	}
	view := fx.h.upgradeSourceDetails(1, audio.SuppliedMetadata{})
	if view.Title != "Source title" || view.Codec != "aac" || view.AudioBitrateBPS != 64000 || view.DurationSeconds == nil || *view.DurationSeconds != 80 || view.SizeBytes == nil || *view.SizeBytes != 50 || !view.QualityPartial {
		t.Fatalf("partial incoming details = %+v", view)
	}

	partial.Files = []audio.SourceFile{{File: "part-1.m4b", Error: "probe failed"}}
	partial.DurationSeconds = 0
	payload, err = json.Marshal(partial)
	if err != nil {
		t.Fatalf("marshal degraded source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE book_source_metadata SET payload = ? WHERE book_id = 1", payload); err != nil {
		t.Fatalf("update degraded source metadata: %v", err)
	}
	view = fx.h.upgradeSourceDetails(1, audio.SuppliedMetadata{})
	if !view.QualityPartial || view.Codec != "" || view.AudioBitrateBPS != 0 || view.DurationSeconds != nil || view.SizeBytes != nil {
		t.Fatalf("degraded incoming details fabricated audio metrics: %+v", view)
	}
	if _, err := fx.h.svc.DB.Exec("DELETE FROM book_source_metadata WHERE book_id = 1"); err != nil {
		t.Fatalf("remove source metadata: %v", err)
	}
	view = fx.h.upgradeSourceDetails(1, audio.SuppliedMetadata{Title: "Snapshot title", Authors: []string{"Snapshot author"}, Narrators: []string{"Snapshot narrator"}})
	if view.Title != "Snapshot title" || len(view.Authors) != 1 || view.Authors[0] != "Snapshot author" || len(view.Narrators) != 1 || view.Narrators[0] != "Snapshot narrator" || !view.QualityPartial || view.Codec != "" || view.DurationSeconds != nil || view.SizeBytes != nil {
		t.Fatalf("missing source fallback = %+v", view)
	}
}

func TestUpgradeProcessingEvidenceUsesCompleteFileTags(t *testing.T) {
	base := func(tags map[string]string) *audio.SourceMetadata {
		return &audio.SourceMetadata{
			Schema: audio.SourceMetadataSchema, SourceKind: "file", FilesTotal: 1, FilesProbed: 1,
			Files:   []audio.SourceFile{{File: "book.m4b"}},
			RawTags: []audio.SourceFileTags{{File: "book.m4b", Tags: tags}},
		}
	}
	tests := []struct {
		name     string
		metadata *audio.SourceMetadata
		want     *processingEvidence
	}{
		{"engine stamp", base(map[string]string{"----:org.m4b-merge:m4b_merge_processor": "m4b-merge", "----:org.m4b-merge:m4b_merge_audio_action": "transcode"}), &processingEvidence{AudioAction: "transcode"}},
		{"BragiBooks custom processor", base(map[string]string{"bragibooks_caller": "BragiBooks", "m4b_merge_processor": "m4b-merge", "m4b_merge_audio_action": "stream_copy"}), &processingEvidence{BragiBooks: true, AudioAction: "stream_copy"}},
		{"namespaced caller", base(map[string]string{"----:com.bragibooks:bragibooks_caller": "BragiBooks"}), &processingEvidence{BragiBooks: true}},
		{"generic processor tag", base(map[string]string{"processor": "BragiBooks"}), nil},
		{"BragiBooks legacy stamp", base(map[string]string{"----:org.bragibooks:bragibooks_processor": "BragiBooks", "----:org.bragibooks:bragibooks_audio_action": "stream_copy"}), &processingEvidence{BragiBooks: true, AudioAction: "stream_copy"}},
		{"missing action", base(map[string]string{"----:org.m4b-merge:m4b_merge_processor": "m4b-merge"}), nil},
		{"malformed action", base(map[string]string{"----:org.bragibooks:bragibooks_processor": "BragiBooks", "----:org.bragibooks:bragibooks_audio_action": "copy"}), nil},
		{"no tags", base(nil), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := upgradeProcessingEvidence(tt.metadata)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("evidence = %#v, want %#v", got, tt.want)
			}
		})
	}
	older := base(map[string]string{"----:org.bragibooks:bragibooks_processor": "BragiBooks", "----:org.bragibooks:bragibooks_audio_action": "transcode"})
	older.Schema = 1
	if got := upgradeProcessingEvidence(older); !reflect.DeepEqual(got, &processingEvidence{BragiBooks: true, AudioAction: "transcode"}) {
		t.Fatalf("stored older-snapshot tags were ignored: %#v", got)
	}
	incomplete := base(map[string]string{"bragibooks_processor": "BragiBooks", "bragibooks_audio_action": "transcode"})
	incomplete.FilesProbed = 0
	if got := upgradeProcessingEvidence(incomplete); got != nil {
		t.Fatalf("incomplete file snapshot evidence = %#v, want nil", got)
	}
}

func TestCompactOutputMetadataRetainsOnlyStampTags(t *testing.T) {
	metadata := &audio.SourceMetadata{RawTags: []audio.SourceFileTags{{File: "book.m4b", Tags: map[string]string{
		"----:org.m4b-merge:m4b_merge_processor": "m4b-merge", "----:org.m4b-merge:m4b_merge_audio_action": "stream_copy", "title": "private title",
	}}}}
	got := compactOutputMetadata(metadata)
	if !reflect.DeepEqual(got.RawTags, []audio.SourceFileTags{{File: "book.m4b", Tags: map[string]string{
		"----:org.m4b-merge:m4b_merge_processor": "m4b-merge", "----:org.m4b-merge:m4b_merge_audio_action": "stream_copy",
	}}}) {
		t.Fatalf("compacted raw tags = %#v", got.RawTags)
	}
}

func TestUpgradeReviewEvidenceSerializesAsStrings(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("start processing status = %d: %s", w.Code, w.Body.String())
	}
	var response struct {
		UpgradeReview struct {
			Books []struct {
				Candidates []struct {
					Evidence json.RawMessage `json:"evidence"`
				} `json:"candidates"`
			} `json:"books"`
		} `json:"upgrade_review"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.UpgradeReview.Books) != 1 || len(response.UpgradeReview.Books[0].Candidates) != 1 {
		t.Fatalf("review response = %+v", response)
	}
	var evidence []string
	if err := json.Unmarshal(response.UpgradeReview.Books[0].Candidates[0].Evidence, &evidence); err != nil || len(evidence) == 0 || !strings.Contains(evidence[0], "Exact planned destination") {
		t.Fatalf("evidence JSON = %s, decoded %v (%v)", response.UpgradeReview.Books[0].Candidates[0].Evidence, evidence, err)
	}
}

func TestUpgradeReviewMatchesSourceASINAlongsideCatalogSuggestions(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	source, malformed := loadSourceMetadataSnapshot(fx.h.svc.DB, 1)
	if source == nil || malformed {
		t.Fatalf("source metadata = %+v, malformed=%v", source, malformed)
	}
	source.Fields[audio.FieldTitle] = audio.SourceField{Values: []string{"Title"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	source.Fields[audio.FieldAuthor] = audio.SourceField{Values: []string{"Suzanne Collins"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	source.Fields[audio.FieldNarrator] = audio.SourceField{Values: []string{"Tatiana Maslany"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	source.Fields[audio.FieldASIN] = audio.SourceField{Values: []string{"B012345678"}, Source: audio.SourceFilename, Status: audio.StatusPresent}
	payload, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("marshal source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE book_source_metadata SET payload = ? WHERE book_id = 1", payload); err != nil {
		t.Fatalf("update source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec(`UPDATE book_snapshots SET asin = '', title = 'Catalog Edition', authors = '["Catalog Author"]', narrators = '["Catalog Narrator"]' WHERE book_id = 1`); err != nil {
		t.Fatalf("clear catalog identity and diverge title: %v", err)
	}

	review := fx.review(t)
	if len(review.Books) != 1 || review.Books[0].Title != "Catalog Edition" || review.Books[0].Source.Title != "Title" {
		t.Fatalf("catalog/source review details = %+v", review.Books)
	}
	var matched *UpgradeReviewCandidate
	for i := range review.Books[0].Candidates {
		candidate := &review.Books[0].Candidates[i]
		if candidate.Path == fx.exact {
			matched = candidate
		}
	}
	if matched == nil || matched.ExactDestination {
		t.Fatalf("source identity did not find the separately named output: %+v", review.Books[0].Candidates)
	}
	hasASIN, hasTitleSuggestion := false, false
	for _, evidence := range matched.Evidence {
		hasASIN = hasASIN || strings.HasPrefix(evidence, "ASIN match:")
		hasTitleSuggestion = hasTitleSuggestion || strings.HasPrefix(evidence, "Title/author suggestion:")
	}
	if !hasASIN || !hasTitleSuggestion {
		t.Fatalf("source identity/title suggestions = %v", matched.Evidence)
	}

	truncated := *source
	truncated.Fields = make(map[string]audio.SourceField, len(source.Fields))
	for key, field := range source.Fields {
		truncated.Fields[key] = field
	}
	asinField := truncated.Fields[audio.FieldASIN]
	asinField.Truncated = true
	truncated.Fields[audio.FieldASIN] = asinField
	query := OutputIndexQuery{}
	appendCompleteSourceQueryValues(&query, &truncated)
	if len(query.ASINs) != 0 {
		t.Fatalf("truncated source ASIN entered query: %v", query.ASINs)
	}
}

func TestUpgradeReviewSuggestsSpecialEditionWithoutASINAndPreservesMetrics(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	outputTitle := "The Hunger Games: Special Edition (Hunger Games, Book 1)"
	probePath := filepath.Join(t.TempDir(), "special-edition-probe.json")
	probe := `{"format":{"duration":"38133.714","tags":{"title":"The Hunger Games: Special Edition (Hunger Games, Book 1)","artist":"Tatiana Maslany","album_artist":"Suzanne Collins","narratedby":"Tatiana Maslany","composer":"Tatiana Maslany"}},"streams":[{"codec_type":"audio","codec_name":"aac","bit_rate":"62800","tags":{}}]}`
	if err := os.WriteFile(probePath, []byte(probe), 0o644); err != nil {
		t.Fatalf("write special-edition probe: %v", err)
	}
	fx.index.ffprobe = outputIndexProbeStub(t, probePath)
	const incomingSize = int64(605496400)
	const outputSize = int64(305982915)
	if err := os.Truncate(fx.exact, outputSize); err != nil {
		t.Fatalf("set existing output size: %v", err)
	}
	source, malformed := loadSourceMetadataSnapshot(fx.h.svc.DB, 1)
	if source == nil || malformed {
		t.Fatalf("source metadata = %+v, malformed=%v", source, malformed)
	}
	source.DurationSeconds = 38134.060
	source.Files[0].DurationSeconds = 38134.060
	source.Files[0].SizeBytes = incomingSize
	source.Files[0].Codec = "aac"
	source.Files[0].AudioBitrateBPS = 125600
	source.Fields[audio.FieldTitle] = audio.SourceField{Values: []string{"The Hunger Games"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	source.Fields[audio.FieldAuthor] = audio.SourceField{Values: []string{"Suzanne Collins"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	source.Fields[audio.FieldNarrator] = audio.SourceField{Values: []string{"Tatiana Maslany"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	delete(source.Fields, audio.FieldASIN)
	payload, err := json.Marshal(source)
	if err != nil {
		t.Fatalf("marshal source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec("UPDATE book_source_metadata SET payload = ? WHERE book_id = 1", payload); err != nil {
		t.Fatalf("update source metadata: %v", err)
	}
	if _, err := fx.h.svc.DB.Exec(`UPDATE book_snapshots SET asin = '', title = 'The Hunger Games', authors = '["Suzanne Collins"]', narrators = '["Tatiana Maslany"]' WHERE book_id = 1`); err != nil {
		t.Fatalf("set catalog title and credits without ASIN: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)

	review := fx.review(t)
	if len(review.Books) != 1 || review.Books[0].Title != "The Hunger Games" || review.Books[0].Source.Title != "The Hunger Games" {
		t.Fatalf("review source/catalog titles = %+v", review.Books)
	}
	if review.Books[0].Source.AudioBitrateBPS != 125600 || review.Books[0].Source.DurationSeconds == nil || *review.Books[0].Source.DurationSeconds != 38134.060 || review.Books[0].Source.SizeBytes == nil || *review.Books[0].Source.SizeBytes != incomingSize {
		t.Fatalf("incoming source metrics = %+v", review.Books[0].Source)
	}
	var candidate *UpgradeReviewCandidate
	for i := range review.Books[0].Candidates {
		if review.Books[0].Candidates[i].Title == outputTitle {
			candidate = &review.Books[0].Candidates[i]
			break
		}
	}
	if candidate == nil || candidate.ExactDestination {
		t.Fatalf("special-edition suggestion not surfaced: %+v", review.Books[0].Candidates)
	}
	if candidate.Codec != "aac" || candidate.AudioBitrateBPS != 62800 || candidate.DurationSeconds == nil || *candidate.DurationSeconds != 38133.714 || candidate.SizeBytes != outputSize {
		t.Fatalf("existing output metrics = %+v", candidate)
	}
	hasTitleNarrator, hasASIN := false, false
	for _, evidence := range candidate.Evidence {
		hasTitleNarrator = hasTitleNarrator || strings.HasPrefix(evidence, "Title/narrator suggestion:")
		hasASIN = hasASIN || strings.HasPrefix(evidence, "ASIN match:")
	}
	if !hasTitleNarrator || hasASIN {
		t.Fatalf("title/narrator suggestion evidence without ASIN = %v", candidate.Evidence)
	}
}

func TestUpgradeReviewRejectsSelectedBooksWithoutAudio(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	addUpgradeReviewBook(t, fx, 2, "No Audio")
	sourceLessDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceLessDir, "notes.txt"), []byte("not media"), 0o644); err != nil {
		t.Fatalf("write source-less selection: %v", err)
	}
	w := fx.post(StartProcessingRequest{
		BookIDs: []int64{1, 2}, SrcDirs: []string{fx.source, sourceLessDir},
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("start status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "no audio files found") {
		t.Fatalf("start error = %s; want the empty-source rejection", w.Body.String())
	}
}

func TestUpgradeReviewConfirmationReplacesAndRetiresExplicitCandidates(t *testing.T) {
	fx := newUpgradeReviewFixture(t, true, false)
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	var exactID, separateID string
	for _, candidate := range review.Books[0].Candidates {
		if candidate.ExactDestination {
			exactID = candidate.ID
		} else {
			separateID = candidate.ID
		}
	}
	if exactID == "" || separateID == "" {
		t.Fatalf("candidates = %+v; want exact and separately located copies", review.Books[0].Candidates)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: exactID, RetireCandidateIDs: []string{separateID}}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 || response.UpgradeReview != nil {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, "done")
	if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "new processed media" {
		t.Fatalf("replacement contents = %q, %v", got, err)
	}
	if _, err := os.Stat(fx.separate); !os.IsNotExist(err) {
		t.Fatalf("separate copy still exists after retirement (stat error %v)", err)
	}
}

func TestUpgradeReviewRefreshesChangedCandidateWithoutCreatingJobs(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	oldID := review.Books[0].Candidates[0].ID
	if err := os.WriteFile(fx.exact, []byte("candidate changed while reviewed"), 0o644); err != nil {
		t.Fatalf("change candidate: %v", err)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: oldID}})
	if w.Code != 200 {
		t.Fatalf("stale confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode refreshed review: %v", err)
	}
	if len(response.Jobs) != 0 || response.UpgradeReview == nil {
		t.Fatalf("stale response = %+v; want fresh review and no jobs", response)
	}
	// The refresh rotates the token (finding 10): the old token is deleted
	// atomically and a new one is returned, so a stale retry carrying the
	// old token can never queue the refreshed inputs.
	if response.UpgradeReview.Token == review.Token {
		t.Fatalf("refreshed review token = %q; want a NEW token (the confirmed token must be rotated)", response.UpgradeReview.Token)
	}
	fx.h.upgradeReviewsMu.Lock()
	_, oldStill := fx.h.upgradeReviews[review.Token]
	_, newStored := fx.h.upgradeReviews[response.UpgradeReview.Token]
	fx.h.upgradeReviewsMu.Unlock()
	if oldStill {
		t.Fatal("old token still resolves after refresh; a stale retry could queue the refreshed inputs")
	}
	if !newStored {
		t.Fatal("refreshed review token is not stored; the client could not confirm the refreshed review")
	}
	if response.UpgradeReview.Coverage.Complete {
		t.Fatal("candidate point refresh left output coverage marked complete")
	}
	if len(response.UpgradeReview.Books) != 1 || len(response.UpgradeReview.Books[0].Candidates) != 1 || response.UpgradeReview.Books[0].Candidates[0].ID == oldID {
		t.Fatalf("fresh candidate = %+v; expected a new candidate ID", response.UpgradeReview.Books)
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("stale candidate confirmation created a job")
	}
}

func TestUpgradeReviewRefreshesWhenNewCandidateAppears(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	newPath := filepath.Join(filepath.Dir(fx.exact), "added-after-review.m4b")
	if err := os.WriteFile(newPath, []byte("new indexed candidate"), 0o644); err != nil {
		t.Fatalf("add candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	oldExactID := review.Books[0].Candidates[0].ID
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: oldExactID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode fresh review: %v", err)
	}
	if len(response.Jobs) != 0 || response.UpgradeReview == nil {
		t.Fatalf("confirmation = %+v; want a fresh review and no jobs", response)
	}
	foundNew := false
	for _, candidate := range response.UpgradeReview.Books[0].Candidates {
		foundNew = foundNew || candidate.Path == newPath
	}
	if !foundNew || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("fresh candidates = %+v; added candidate missing or a job was queued", response.UpgradeReview.Books[0].Candidates)
	}
}

func TestUpgradeReviewRefreshesWhenCoverageChanges(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	if _, err := fx.h.svc.DB.Exec(`UPDATE output_index_state SET status = 'incomplete', detail = 'coverage changed'`); err != nil {
		t.Fatalf("change output coverage: %v", err)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(false)}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode fresh review: %v", err)
	}
	if len(response.Jobs) != 0 || response.UpgradeReview == nil || response.UpgradeReview.Coverage.Complete || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("coverage change response = %+v; want fresh incomplete review and no jobs", response)
	}
}

func TestIncompleteCoverageWithoutCandidatesStillRequiresReview(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove exact candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	if _, err := fx.h.svc.DB.Exec(`UPDATE output_index_state SET status = 'incomplete', detail = 'partial scan'`); err != nil {
		t.Fatalf("mark coverage incomplete: %v", err)
	}
	review := fx.review(t)
	if review.Coverage.Complete || len(review.Books) != 1 || len(review.Books[0].Candidates) != 0 {
		t.Fatalf("coverage-only review = %+v", review)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true)}})
	if w.Code != 200 {
		t.Fatalf("coverage-only confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 || response.UpgradeReview != nil {
		t.Fatalf("coverage-only confirmation = %+v (decode %v)", response, err)
	}
}

func TestStartProcessingFindsDestinationAddedAfterLastScan(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove exact candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	if err := os.WriteFile(fx.exact, []byte("unindexed destination"), 0o644); err != nil {
		t.Fatalf("add destination after scan: %v", err)
	}
	review := fx.review(t)
	if review.Coverage.Complete || len(review.Books) != 1 || len(review.Books[0].Candidates) != 1 || !review.Books[0].Candidates[0].ExactDestination {
		t.Fatalf("direct destination review = %+v", review)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(false)}})
	if w.Code != 200 || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("skip direct destination status = %d, jobs=%d: %s", w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
	}
	if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "unindexed destination" {
		t.Fatalf("direct destination after skip = %q, %v", got, err)
	}
}

func TestUpgradeReviewRejectsDuplicateBatchDestinations(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	addUpgradeReviewBook(t, fx, 2, "Title")
	req := StartProcessingRequest{BookIDs: []int64{1, 2}, SrcDirs: []string{fx.source, fx.source}}
	w := fx.post(req)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate destination status = %d; want 409: %s", w.Code, w.Body.String())
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("duplicate destination request created processing jobs")
	}
}

func TestUpgradeReviewRejectsCandidatesThatAreOtherBooksInputs(t *testing.T) {
	fx := newUpgradeReviewFixture(t, true, false)
	addUpgradeReviewBook(t, fx, 2, "Other book")
	req := StartProcessingRequest{BookIDs: []int64{1, 2}, SrcDirs: []string{fx.source, fx.separate}}
	w := fx.post(req)
	if w.Code != 200 {
		t.Fatalf("start batch status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.UpgradeReview == nil {
		t.Fatalf("batch response = %+v (decode %v)", response, err)
	}
	var exactID, separateID string
	for _, candidate := range response.UpgradeReview.Books[0].Candidates {
		if candidate.ExactDestination {
			exactID = candidate.ID
		} else if candidate.Path == fx.separate {
			separateID = candidate.ID
		}
	}
	if exactID == "" || separateID == "" {
		t.Fatalf("book 1 candidates = %+v", response.UpgradeReview.Books[0].Candidates)
	}
	fx.h.upgradeReviewsMu.Lock()
	state := fx.h.upgradeReviews[response.UpgradeReview.Token]
	candidate := state.ReviewBooks[1].Candidates[separateID]
	fx.h.upgradeReviewsMu.Unlock()
	action := &upgradeJobAction{DestinationPath: response.UpgradeReview.Books[0].DestinationPath, BatchInputs: []string{fx.separate}, Retire: []candidateIdentity{candidate}}
	const jobID = "cross-book-input-check"
	assignUpgradeRecoveryPaths(jobID, action)
	if _, err := prepareUpgradeLifecycle(context.Background(), fx.index, jobID, action, []string{fx.source}); err == nil {
		t.Fatal("job-time media lifecycle accepted another book's input as a retirement candidate")
	}
	var decisions []UpgradeDecision
	for _, book := range response.UpgradeReview.Books {
		if book.BookID == 1 {
			decisions = append(decisions, UpgradeDecision{BookID: 1, Queue: new(true), ReplaceCandidateID: exactID, RetireCandidateIDs: []string{separateID}})
		} else {
			decisions = append(decisions, UpgradeDecision{BookID: book.BookID, Queue: new(false)})
		}
	}
	w = fx.confirm(*response.UpgradeReview, decisions)
	if w.Code != http.StatusBadRequest || countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatalf("cross-book candidate confirmation status = %d, jobs=%d: %s", w.Code, countProcessingJobs(t, fx.h.svc.DB), w.Body.String())
	}
	if _, err := os.Stat(fx.separate); err != nil {
		t.Fatalf("other book input was moved: %v", err)
	}
}

func TestUpgradeReplacementRecoversAfterServiceRestart(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	if _, err := backupUpgradeCandidate(fx.index.outputRootForPath(args.Upgrade.Replace.Path), *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	if err := os.WriteFile(fx.exact, []byte("new output before crash"), 0o644); err != nil {
		t.Fatalf("simulate published output: %v", err)
	}
	// Record the durable publication evidence the real run captures at
	// publication, so the restart recovery can bind the destination occupant
	// to this job's output (N06).
	pubInfo, err := os.Lstat(fx.exact)
	if err != nil {
		t.Fatalf("stat published output: %v", err)
	}
	pubIdentity := outputFileIdentity(fx.exact, pubInfo)
	args.Upgrade.PublishedOutput = fx.exact
	args.Upgrade.PublishedIdentity = &pubIdentity
	if reSerialized, marshalErr := json.Marshal(args); marshalErr != nil {
		t.Fatalf("re-marshal job arguments: %v", marshalErr)
	} else if _, updateErr := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); updateErr != nil {
		t.Fatalf("persist publication evidence: %v", updateErr)
	}
	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior output after restart = %q, %v; want %q", got, err, before)
	}
	newOutput := filepath.Join(filepath.Dir(args.Upgrade.Replace.RecoveryPath), "new-output")
	if got, err := os.ReadFile(newOutput); err != nil || string(got) != "new output before crash" {
		t.Fatalf("new output recovery artifact = %q, %v", got, err)
	}
	status, err := jobStatusFromDB(t, fx.h.svc.DB, response.Jobs[0].ID)
	if err != nil || status != jobStatusError {
		t.Fatalf("orphan job status = %q, %v; want error", status, err)
	}
}

// TestUpgradeRestartRecoveryRefusesSymlinkEscapedRoot exercises R8: a
// directory holding the recovery copy is moved outside its authorized root
// while the service is stopped, and its old path is left as a symlink. The
// lexical containment in the anchor cannot see through the symlink, so the
// restart recovery must re-resolve the stored root and refuse the restore,
// leaving the recovery copy untouched rather than renaming outside the root.
func TestUpgradeRestartRecoveryRefusesSymlinkEscapedRoot(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	if _, err := backupUpgradeCandidate(fx.index.outputRootForPath(args.Upgrade.Replace.Path), *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	recoveryDir := filepath.Dir(args.Upgrade.Replace.RecoveryPath)
	recoveryCopy := args.Upgrade.Replace.RecoveryPath
	// Move the recovery directory outside the authorized root and leave the
	// old path as a symlink pointing at it, so a lexical containment check
	// still sees the copy as contained while a rename would follow the link.
	outside := t.TempDir()
	movedDir := filepath.Join(outside, "recovery")
	if err := os.Rename(recoveryDir, movedDir); err != nil {
		t.Skipf("cannot relocate recovery directory: %v", err)
	}
	if err := os.Symlink(movedDir, recoveryDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The recovery copy is still reachable through the symlink; assert it is
	// there before the restart so the refusal is about the root, not absence.
	if _, err := os.Lstat(recoveryCopy); err != nil {
		t.Fatalf("recovery copy unreachable after symlink move: %v", err)
	}
	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	// The restore must be refused: the prior media is NOT moved back over the
	// destination, and the recovery copy is left untouched at its location.
	if _, err := os.Lstat(recoveryCopy); err != nil {
		t.Fatalf("recovery copy was moved during restart recovery (stat error %v); want it left untouched", err)
	}
	if _, err := os.Lstat(fx.exact); !os.IsNotExist(err) {
		t.Fatalf("prior media was restored over the destination (stat error %v); want the restore refused", err)
	}
}

func TestUpgradeRestartRecoveryRefusesRelocatingNonPublishedOccupant(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	// The published file is the exact candidate the review indexed. Record its
	// identity BEFORE the crash backup moves it away, so the publication
	// evidence binds to the file this job published, not to a later occupant.
	pubInfo, err := os.Lstat(fx.exact)
	if err != nil {
		t.Fatalf("stat exact candidate: %v", err)
	}
	pubIdentity := outputFileIdentity(fx.exact, pubInfo)
	args.Upgrade.PublishedOutput = fx.exact
	args.Upgrade.PublishedIdentity = &pubIdentity
	if _, err := backupUpgradeCandidate(fx.index.outputRootForPath(args.Upgrade.Replace.Path), *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	// A LATER occupant replaced the published file after publication, so the
	// restart recovery must not relocate it (N06).
	if err := os.WriteFile(fx.exact, []byte("later occupant"), 0o644); err != nil {
		t.Fatalf("simulate later occupant: %v", err)
	}
	if reSerialized, marshalErr := json.Marshal(args); marshalErr != nil {
		t.Fatalf("re-marshal job arguments: %v", marshalErr)
	} else if _, updateErr := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); updateErr != nil {
		t.Fatalf("persist publication evidence: %v", updateErr)
	}
	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, []byte("later occupant")) {
		t.Fatalf("later occupant after restart = %q, %v; want it left in place", got, err)
	}
	// The recovery copy stays put when the occupant is not the published file.
	newOutput := filepath.Join(filepath.Dir(args.Upgrade.Replace.RecoveryPath), "new-output")
	if _, err := os.Stat(newOutput); !os.IsNotExist(err) {
		t.Fatalf("occupant was relocated (stat error %v)", err)
	}
	if _, err := os.Stat(args.Upgrade.Replace.RecoveryPath); err != nil {
		t.Fatalf("recovery copy was moved (stat error %v)", err)
	}
}

func TestUpgradeRestartRecoveryRelocatesMatchingPublishedOccupant(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	if _, err := backupUpgradeCandidate(fx.index.outputRootForPath(args.Upgrade.Replace.Path), *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	if err := os.WriteFile(fx.exact, []byte("new output before crash"), 0o644); err != nil {
		t.Fatalf("simulate published output: %v", err)
	}
	// Record the durable publication evidence the real run captures at
	// publication. The occupant written above is that published file, so the
	// identity matches and the restart recovery relocates it (N06).
	pubInfo, err := os.Lstat(fx.exact)
	if err != nil {
		t.Fatalf("stat published output: %v", err)
	}
	pubIdentity := outputFileIdentity(fx.exact, pubInfo)
	args.Upgrade.PublishedOutput = fx.exact
	args.Upgrade.PublishedIdentity = &pubIdentity
	if reSerialized, marshalErr := json.Marshal(args); marshalErr != nil {
		t.Fatalf("re-marshal job arguments: %v", marshalErr)
	} else if _, updateErr := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); updateErr != nil {
		t.Fatalf("persist publication evidence: %v", updateErr)
	}
	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	if got, err := os.ReadFile(fx.exact); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("prior output after restart = %q, %v; want %q", got, err, before)
	}
	newOutput := filepath.Join(filepath.Dir(args.Upgrade.Replace.RecoveryPath), "new-output")
	if got, err := os.ReadFile(newOutput); err != nil || string(got) != "new output before crash" {
		t.Fatalf("new output recovery artifact = %q, %v", got, err)
	}
}

func TestOutputOnlyUpgradeRecoveryIsRecordedOnRestart(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove exact candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	w := fx.post(fx.initialRequest())
	if w.Code != http.StatusOK {
		t.Fatalf("collision-free start status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("collision-free response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.OutputRecoveryPath == "" || args.Upgrade.Replace != nil || len(args.Upgrade.Retire) != 0 {
		t.Fatalf("output-only recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	unexpected := filepath.Join(filepath.Dir(fx.exact), "Unexpected.m4b")
	if err := os.WriteFile(unexpected, []byte("unexpected processed output"), 0o644); err != nil {
		t.Fatalf("write unexpected output: %v", err)
	}
	unexpectedInfo, err := os.Lstat(unexpected)
	if err != nil {
		t.Fatalf("stat unexpected output: %v", err)
	}
	unexpectedIdentity := outputFileIdentity(unexpected, unexpectedInfo)
	recovery, err := preserveProducedOutput(unexpected, args.Upgrade.OutputRecoveryPath, fx.index.outputRootForPath(fx.exact), jobSourceRoots(args), &unexpectedIdentity)
	if err != nil || recovery != args.Upgrade.OutputRecoveryPath {
		t.Fatalf("move unexpected output to recovery = %q, %v", recovery, err)
	}
	if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
		t.Fatalf("unexpected output remained at its final path (stat error %v)", err)
	}

	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	if got, err := os.ReadFile(args.Upgrade.OutputRecoveryPath); err != nil || string(got) != "unexpected processed output" {
		t.Fatalf("output recovery artifact after restart = %q, %v", got, err)
	}
	status, err := jobStatusFromDB(t, fx.h.svc.DB, response.Jobs[0].ID)
	if err != nil || status != jobStatusError {
		t.Fatalf("orphan job status = %q, %v; want error", status, err)
	}
	var output string
	if err := fx.h.svc.DB.QueryRow("SELECT output FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&output); err != nil {
		t.Fatalf("read recovered job output: %v", err)
	}
	if !strings.Contains(output, "produced output retained at "+args.Upgrade.OutputRecoveryPath) {
		t.Fatalf("startup recovery output = %q; want recorded output recovery path", output)
	}
}

func TestUpgradeReviewRejectsMalformedDuplicateAndForeignDecisions(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	bookID := review.Books[0].BookID
	cases := []struct {
		name      string
		decisions []UpgradeDecision
	}{
		{name: "missing queue", decisions: []UpgradeDecision{{BookID: bookID}}},
		{name: "duplicate book", decisions: []UpgradeDecision{{BookID: bookID, Queue: new(false)}, {BookID: bookID, Queue: new(false)}}},
		{name: "foreign book", decisions: []UpgradeDecision{{BookID: 999, Queue: new(false)}}},
		{name: "foreign candidate", decisions: []UpgradeDecision{{BookID: bookID, Queue: new(true), ReplaceCandidateID: "not-a-candidate"}}},
		{name: "exact collision not replaced", decisions: []UpgradeDecision{{BookID: bookID, Queue: new(true)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := fx.confirm(review, tc.decisions)
			if w.Code != 400 {
				t.Fatalf("status = %d; want 400: %s", w.Code, w.Body.String())
			}
		})
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("invalid decisions created processing jobs")
	}
}

func TestUpgradeReviewIncompleteCoverageRejectsRetirementButAllowsExactReplace(t *testing.T) {
	fx := newUpgradeReviewFixture(t, true, false)
	if _, err := fx.h.svc.DB.Exec(`UPDATE output_index_state SET status = 'incomplete', detail = 'partial scan'`); err != nil {
		t.Fatalf("mark coverage incomplete: %v", err)
	}
	review := fx.review(t)
	if review.Coverage.Complete {
		t.Fatalf("coverage = %+v; want incomplete", review.Coverage)
	}
	var exactID, separateID string
	for _, candidate := range review.Books[0].Candidates {
		if candidate.ExactDestination {
			exactID = candidate.ID
		} else {
			separateID = candidate.ID
		}
	}
	if exactID == "" || separateID == "" {
		t.Fatalf("incomplete-coverage candidates = %+v", review.Books[0].Candidates)
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: exactID, RetireCandidateIDs: []string{separateID}}})
	if w.Code != 400 {
		t.Fatalf("retirement under incomplete coverage status = %d; want 400: %s", w.Code, w.Body.String())
	}
	w = fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: exactID}})
	if w.Code != 200 {
		t.Fatalf("exact replacement under incomplete coverage status = %d: %s", w.Code, w.Body.String())
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 1 {
		t.Fatal("explicit exact replacement under incomplete coverage did not queue one job")
	}
}

func TestFailedUpgradeProcessingRestoresPriorDestination(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, true)
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, "error")
	after, err := os.ReadFile(fx.exact)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("prior destination after failed run = %q, %v; want %q", after, err, before)
	}
}

func TestUpgradeReplacementRestoresPriorMediaOnUnexpectedOutputPath(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	t.Setenv("BRAGI_UPGRADE_REVIEW_WRONG_PATH", "1")
	before, err := os.ReadFile(fx.exact)
	if err != nil {
		t.Fatalf("read prior media: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, "error")
	after, err := os.ReadFile(fx.exact)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("prior destination after output mismatch = %q, %v; want %q", after, err, before)
	}
	unexpected := filepath.Join(filepath.Dir(fx.exact), "Unexpected.m4b")
	if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
		t.Fatalf("unexpected output remains at final path (stat error %v)", err)
	}
	var jobError string
	if err := fx.h.svc.DB.QueryRow("SELECT error FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&jobError); err != nil {
		t.Fatalf("read job error: %v", err)
	}
	if !strings.Contains(jobError, ".bragibooks-upgrade-recovery-") {
		t.Fatalf("job error = %q; want recoverable unexpected output path", jobError)
	}
}

func TestStartProcessingQueuesImmediatelyWhenOutputIndexDisabled(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	cfg := fx.index.cfg.Config()
	cfg.Directories.OutputIndexingEnabled = false
	fx.index.cfg.Store(cfg)
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("start with disabled index status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode queue response: %v", err)
	}
	if response.UpgradeReview != nil || len(response.Jobs) != 1 {
		t.Fatalf("response = %+v; want immediate processing with disabled index", response)
	}
}

func TestStartProcessingQueuesImmediatelyWithoutCandidates(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove candidate: %v", err)
	}
	roots, err := fx.index.configuredRoots()
	if err != nil {
		t.Fatalf("configured roots: %v", err)
	}
	for _, root := range roots {
		fx.index.scanRoot(context.Background(), root, 2)
	}
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("start without candidates status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode queue response: %v", err)
	}
	if response.UpgradeReview != nil || len(response.Jobs) != 1 {
		t.Fatalf("response = %+v; want immediate processing without a review", response)
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 1 {
		t.Fatal("collision-free request did not queue its job")
	}
}

func TestJobRefusesDestinationAddedAfterReviewPass(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("queue without prior candidate status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 || response.UpgradeReview != nil {
		t.Fatalf("immediate queue response = %+v (decode %v)", response, err)
	}
	var storedArgs string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&storedArgs); err != nil {
		t.Fatalf("read queued arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(storedArgs), &args); err != nil || args.Upgrade == nil || args.Upgrade.DestinationPath != fx.exact {
		t.Fatalf("queued no-review guard = %+v (decode %v)", args.Upgrade, err)
	}
	if err := os.WriteFile(fx.exact, []byte("arrived after queue"), 0o644); err != nil {
		t.Fatalf("add destination after queue: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, jobStatusError)
	if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "arrived after queue" {
		t.Fatalf("late destination after worker = %q, %v", got, err)
	}
}

func waitForCompleteIndex(t *testing.T, index *OutputIndexService, afterGeneration int64) OutputIndexStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status := index.Status()
		index.mu.Lock()
		settled := !index.queued && !index.running
		index.mu.Unlock()
		if settled && status.Status == "complete" && status.Generation > afterGeneration {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("output scan did not finish after generation %d: %+v", afterGeneration, index.Status())
	return OutputIndexStatus{}
}

func TestMergeAndReprocessRefreshOutputIndex(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	initialGeneration := fx.index.Status().Generation
	indexCtx, cancelIndex := context.WithCancel(context.Background())
	go fx.index.Run(indexCtx)
	defer func() {
		cancelIndex()
		fx.index.Wait()
	}()
	fx.jobs.RunWorkers(t.Context(), 1)
	w := fx.post(fx.initialRequest())
	if w.Code != 200 {
		t.Fatalf("queue status = %d: %s", w.Code, w.Body.String())
	}
	var first StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil || len(first.Jobs) != 1 {
		t.Fatalf("initial queue response = %+v (decode %v)", first, err)
	}
	waitJobStatus(t, fx.h.svc.DB, first.Jobs[0].ID, jobStatusDone)
	firstScan := waitForCompleteIndex(t, fx.index, initialGeneration)

	request := StartReprocessRequest{BookID: 1}
	reprocess := postReprocess(t, fx.h, request)
	if reprocess.Code != 200 {
		t.Fatalf("reprocess status = %d: %s", reprocess.Code, reprocess.Body.String())
	}
	var second StartProcessingResponse
	if err := json.Unmarshal(reprocess.Body.Bytes(), &second); err != nil {
		t.Fatalf("reprocess response decode: %v", err)
	}
	// The first run published this book's destination, so reprocess now
	// stops at the same existing-media review and queues only after the
	// replacement is confirmed.
	if second.UpgradeReview == nil || len(second.Jobs) != 0 {
		t.Fatalf("reprocess response = %+v; want an existing-media review", second)
	}
	replaceID := ""
	for _, candidate := range second.UpgradeReview.Books[0].Candidates {
		if candidate.ExactDestination {
			replaceID = candidate.ID
		}
	}
	if replaceID == "" {
		t.Fatalf("reprocess candidates = %+v; want the exact destination", second.UpgradeReview.Books[0].Candidates)
	}
	queue := true
	request.UpgradeReviewToken = second.UpgradeReview.Token
	request.UpgradeDecisions = []UpgradeDecision{{BookID: 1, Queue: &queue, ReplaceCandidateID: replaceID}}
	reprocess = postReprocess(t, fx.h, request)
	if reprocess.Code != 200 {
		t.Fatalf("reprocess confirm status = %d: %s", reprocess.Code, reprocess.Body.String())
	}
	if err := json.Unmarshal(reprocess.Body.Bytes(), &second); err != nil || len(second.Jobs) != 1 {
		t.Fatalf("reprocess confirm response = %+v (decode %v)", second, err)
	}
	waitJobStatus(t, fx.h.svc.DB, second.Jobs[0].ID, jobStatusDone)
	if after := waitForCompleteIndex(t, fx.index, firstScan.Generation); after.Generation <= firstScan.Generation {
		t.Fatalf("reprocess output scan generation = %d; prior = %d", after.Generation, firstScan.Generation)
	}
}

func TestUpgradeReviewRefusedOccupantIsExactCandidateAndAllowsKeepBoth(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	// Drop the exact candidate and rescan so the index carries no row for the
	// destination. The scan with the symlink absent is complete, so the stale
	// row is pruned (C18).
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove exact candidate: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)
	// A symlink appears after the last scan: a non-regular occupant the review
	// cannot replace. ensureDestinationCandidate refuses it, so the review must
	// still represent the collision as an exact candidate and accept a Keep
	// both decision (N05).
	outside := filepath.Join(t.TempDir(), "target.m4b")
	if err := os.WriteFile(outside, []byte("outside target"), 0o644); err != nil {
		t.Fatalf("write outside target: %v", err)
	}
	if err := os.Symlink(outside, fx.exact); err != nil {
		t.Fatalf("create symlink occupant: %v", err)
	}
	fx.jobs.RunWorkers(t.Context(), 1)
	review := fx.review(t)
	if len(review.Books) != 1 {
		t.Fatalf("review books = %d, want 1", len(review.Books))
	}
	book := review.Books[0]
	if book.DestinationPath != fx.exact {
		t.Fatalf("review destination = %q, want %q", book.DestinationPath, fx.exact)
	}
	var refused *UpgradeReviewCandidate
	for i, candidate := range book.Candidates {
		if candidate.ExactDestination && strings.HasPrefix(candidate.ID, "refused-occupant-") {
			refused = &book.Candidates[i]
			break
		}
	}
	if refused == nil {
		t.Fatalf("review offers no derived refused-occupant exact candidate: %+v", book.Candidates)
	}
	if refused.Path != fx.exact {
		t.Fatalf("refused occupant candidate path = %q, want %q", refused.Path, fx.exact)
	}
	if book.KeepBothDestinationPath == "" {
		t.Fatal("review offers no keep-both destination")
	}
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), KeepBoth: true}})
	if w.Code != 200 {
		t.Fatalf("keep-both confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode confirmation response: %v: %s", err, w.Body.String())
	}
	if len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v; want one job: %s", response, w.Body.String())
	}
	// The refusal still stands, so the symlink is untouched and the keep-both
	// job published at the alternate destination, not over the occupant.
	if _, err := os.Lstat(fx.exact); err != nil {
		t.Fatalf("symlink occupant was disturbed (stat error %v)", err)
	}
	waitJobStatus(t, fx.h.svc.DB, response.Jobs[0].ID, jobStatusDone)
	if got, err := os.ReadFile(book.KeepBothDestinationPath); err != nil || string(got) != "new processed media" {
		t.Fatalf("alternate keep-both media = %q, %v", got, err)
	}
}

func TestUpgradeReviewCanSkipConflictedBook(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(false)}})
	if w.Code != 200 {
		t.Fatalf("skip confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode skip response: %v", err)
	}
	if len(response.Jobs) != 0 || response.UpgradeReview != nil {
		t.Fatalf("skip response = %+v; want no jobs and no further review", response)
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("skipped book created a processing job")
	}
}

func TestUpgradeReviewConfirmationBindsOriginalRequest(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	req := fx.initialRequest()
	req.UpgradeReviewToken = review.Token
	req.UpgradeDecisions = []UpgradeDecision{{BookID: 1, Queue: new(false)}}
	req.SrcDirs = []string{filepath.Dir(fx.source)}
	w := fx.post(req)
	if w.Code != 400 {
		t.Fatalf("changed source binding status = %d; want 400: %s", w.Code, w.Body.String())
	}
	if countProcessingJobs(t, fx.h.svc.DB) != 0 {
		t.Fatal("mismatched confirmation created processing jobs")
	}
}

// TestUpgradeWorkerCrashRestartRefusesUnpublishedOccupant is the D33
// refusal counterpart: the worker crashes after publication but the job row
// carries NO publication evidence (the persistence window never landed), so
// the restart recovery must leave the occupant and the backup in place
// instead of relocating on a guess.
func TestUpgradeWorkerCrashRestartRefusesUnpublishedOccupant(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	review := fx.review(t)
	candidate := review.Books[0].Candidates[0]
	w := fx.confirm(review, []UpgradeDecision{{BookID: 1, Queue: new(true), ReplaceCandidateID: candidate.ID}})
	if w.Code != 200 {
		t.Fatalf("confirmation status = %d: %s", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Jobs) != 1 {
		t.Fatalf("confirmation response = %+v (decode %v)", response, err)
	}
	var stored string
	if err := fx.h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID).Scan(&stored); err != nil {
		t.Fatalf("read persisted job arguments: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil || args.Upgrade == nil || args.Upgrade.Replace == nil || args.Upgrade.Replace.RecoveryPath == "" {
		t.Fatalf("job recovery mapping = %+v (decode %v)", args.Upgrade, err)
	}
	// Simulate the crash window: the exact backup ran, the published file is
	// at the destination, but the row carries NO publication evidence.
	if _, err := backupUpgradeCandidate(fx.index.outputRootForPath(args.Upgrade.Replace.Path), *args.Upgrade.Replace); err != nil {
		t.Fatalf("simulate crash after exact backup: %v", err)
	}
	if err := os.WriteFile(fx.exact, []byte("published before crash"), 0o644); err != nil {
		t.Fatalf("simulate published output: %v", err)
	}
	args.Upgrade.PublishedOutput = ""
	args.Upgrade.PublishedIdentity = nil
	if reSerialized, marshalErr := json.Marshal(args); marshalErr != nil {
		t.Fatalf("re-marshal job arguments: %v", marshalErr)
	} else if _, updateErr := fx.h.svc.DB.Exec("UPDATE processing_jobs SET m4b_merge_args = ? WHERE id = ?", string(reSerialized), response.Jobs[0].ID); updateErr != nil {
		t.Fatalf("persist un-evidenced row: %v", updateErr)
	}
	NewProcessingService(fx.h.svc.DB, fx.jobs.proc, 1)
	// The occupant is left in place and the recovery copy stays put: without
	// affirmative evidence the restart refuses to relocate (D22).
	if got, err := os.ReadFile(fx.exact); err != nil || string(got) != "published before crash" {
		t.Fatalf("occupant after restart = %q, %v; want it left in place", got, err)
	}
	if _, err := os.Stat(args.Upgrade.Replace.RecoveryPath); err != nil {
		t.Fatalf("recovery copy was moved (stat error %v)", err)
	}
}
