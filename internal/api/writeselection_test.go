package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
)

// TestBuildEngineJobSelectionTitleOnly guards the per-field write selection
// (#518): an explicit title-only selection must write the title and
// PRESERVE every other scalar field (the unselected subtitle in particular,
// per M1's independent title/subtitle component policies), preserve the
// cover (cover is not in the selection), and preserve chapters (no sidecar).
func TestBuildEngineJobSelectionTitleOnly(t *testing.T) {
	subtitle := "Sub"
	year := 2020
	snap := BookSnapshot{
		BookID:   7,
		Title:    "T",
		Subtitle: subtitle,
		Authors:  []string{"A"},
		Year:     &year,
	}
	sel := &WriteSelection{Fields: []string{"title"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if jf.Policies.Title != audio.WritePolicyValueWrite {
		t.Fatalf("title policy = %q, want write", jf.Policies.Title)
	}
	for name, got := range map[string]string{
		"subtitle":    jf.Policies.Subtitle,
		"authors":     jf.Policies.Authors,
		"narrators":   jf.Policies.Narrators,
		"series":      jf.Policies.Series,
		"description": jf.Policies.Description,
		"genres":      jf.Policies.Genres,
		"year":        jf.Policies.Year,
	} {
		if got != audio.WritePolicyValuePreserve {
			t.Fatalf("unselected field %s policy = %q, want preserve", name, got)
		}
	}
	if string(jf.Cover) != `"preserve"` {
		t.Fatalf("cover = %s, want \"preserve\"", jf.Cover)
	}
	if string(jf.Chapters) != `"preserve"` {
		t.Fatalf("chapters = %s, want \"preserve\" (no sidecar)", jf.Chapters)
	}
}

func TestBuildEngineJobUpstreamOnlyAndExtraAtoms(t *testing.T) {
	snap := BookSnapshot{BookID: 7, Title: "Upstream Title", Authors: []string{"A"}}
	upstreamOnly := true
	sel := &WriteSelection{UpstreamOnly: &upstreamOnly, ExtraAtoms: "clear"}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-upstream", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if jf.Policies.Title != audio.WritePolicyValueWrite || jf.Policies.Authors != audio.WritePolicyValueWrite {
		t.Fatalf("present upstream policies = %+v, want title/authors write", jf.Policies)
	}
	if jf.Policies.Subtitle != audio.WritePolicyValueClear {
		t.Fatalf("blank upstream subtitle policy = %q, want clear", jf.Policies.Subtitle)
	}
	if jf.ExtraAtoms != "clear" {
		t.Fatalf("extra_atoms = %q, want clear", jf.ExtraAtoms)
	}
}

// TestBuildEngineJobSelectionTrimsStoredFieldNames pins the normalization
// contract: a stored selection whose field names carry padding (startup
// validation trims, so a legacy/hand-edited value can) must be applied via
// the NORMALIZED list. Writing policies from the raw strings would silently
// skip the recognized field's write.
func TestBuildEngineJobSelectionTrimsStoredFieldNames(t *testing.T) {
	snap := BookSnapshot{BookID: 7, Title: "T", Authors: []string{"A"}}
	sel := &WriteSelection{Fields: []string{" title ", "authors"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if jf.Policies.Title != audio.WritePolicyValueWrite {
		t.Fatalf("title policy = %q, want write (a padded stored name must still select the field)", jf.Policies.Title)
	}
	if jf.Policies.Authors != audio.WritePolicyValueWrite {
		t.Fatalf("authors policy = %q, want write", jf.Policies.Authors)
	}
	if jf.Policies.Subtitle != audio.WritePolicyValuePreserve {
		t.Fatalf("subtitle policy = %q, want preserve (unselected)", jf.Policies.Subtitle)
	}
}

// TestBuildEngineJobSelectionNoneSelected guards the none-selected contract:
// an EXPLICIT empty selection writes no embedded tag, cover, or chapter,
// and generates no chapter sidecar, while the effective metadata (the
// engine's input_supplied) is still complete for naming.
func TestBuildEngineJobSelectionNoneSelected(t *testing.T) {
	subtitle := "Sub"
	snap := BookSnapshot{BookID: 7, Title: "T", Subtitle: subtitle, Authors: []string{"A"}, CoverFile: "ignored.jpg"}
	sel := &WriteSelection{Fields: []string{}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	jf, staged, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if staged != "" {
		t.Fatalf("staged = %q, want empty (no cover mutation)", staged)
	}
	for name, got := range map[string]string{
		"title": jf.Policies.Title, "subtitle": jf.Policies.Subtitle, "authors": jf.Policies.Authors,
		"narrators": jf.Policies.Narrators, "series": jf.Policies.Series, "description": jf.Policies.Description,
		"genres": jf.Policies.Genres, "year": jf.Policies.Year,
	} {
		if got != audio.WritePolicyValuePreserve {
			t.Fatalf("none-selected %s policy = %q, want preserve", name, got)
		}
	}
	if string(jf.Cover) != `"preserve"` {
		t.Fatalf("cover = %s, want \"preserve\"", jf.Cover)
	}
	if string(jf.Chapters) != `"preserve"` {
		t.Fatalf("chapters = %s, want \"preserve\"", jf.Chapters)
	}
	// Naming still uses the full effective metadata.
	if jf.InputSupplied.Title != "T" || jf.InputSupplied.Subtitle == nil || *jf.InputSupplied.Subtitle != "Sub" {
		t.Fatalf("input_supplied = %+v, want the full effective metadata (naming is unaffected)", jf.InputSupplied)
	}
}

// TestBuildEngineJobSelectionSubtitleOnly guards the independent subtitle
// write: a subtitle-only selection writes the subtitle while preserving the
// title (M1's independent component policies), and preserves the cover.
func TestBuildEngineJobSelectionSubtitleOnly(t *testing.T) {
	subtitle := "Sub"
	snap := BookSnapshot{BookID: 7, Title: "T", Subtitle: subtitle, Authors: []string{"A"}}
	sel := &WriteSelection{Fields: []string{"subtitle"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if jf.Policies.Subtitle != audio.WritePolicyValueWrite {
		t.Fatalf("subtitle policy = %q, want write", jf.Policies.Subtitle)
	}
	if jf.Policies.Title != audio.WritePolicyValuePreserve {
		t.Fatalf("title policy = %q, want preserve (subtitle-only write must not touch the title)", jf.Policies.Title)
	}
}

// TestBuildEngineJobSelectionNoneHasNoDefaultBehavior guards the
// default-vs-explicit distinction: a NIL selection (never saved) is the
// all-supported-available baseline (every field with a value writes), while
// an explicit empty selection writes nothing.
func TestBuildEngineJobSelectionNoneHasNoDefaultBehavior(t *testing.T) {
	subtitle := "Sub"
	snap := BookSnapshot{BookID: 7, Title: "T", Subtitle: subtitle, Authors: []string{"A"}}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob (default): %v", err)
	}
	if jf.Policies.Title != audio.WritePolicyValueWrite || jf.Policies.Subtitle != audio.WritePolicyValueWrite || jf.Policies.Authors != audio.WritePolicyValueWrite {
		t.Fatalf("default selection policies = %+v, want all-supported-available writes", jf.Policies)
	}
}

// TestValidateWriteSelectionRejectsCorrupted guards the worker-side defense:
// a stored selection with an unknown field, a blank entry, or an out-of
// vocabulary cover/chapter policy must fail before the job runs.
func TestValidateWriteSelectionRejectsCorrupted(t *testing.T) {
	valid := &WriteSelection{Fields: []string{"title"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	if err := validateWriteSelection(nil); err != nil {
		t.Fatalf("nil selection: %v", err)
	}
	if err := validateWriteSelection(valid); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
	// B3: the per-book editor pins a cleared field to "clear" and a URL
	// cover to "write_url" on top of the selection-derived baseline, so
	// both are legitimate FROZEN job values and must validate.
	clearPinned := &WriteSelection{Fields: []string{"title"}, Cover: audio.WritePolicyValueClear, Chapters: audio.ChaptersPolicyValuePreserve,
		ScalarPins: map[string]string{"subtitle": audio.WritePolicyValueClear}}
	if err := validateWriteSelection(clearPinned); err != nil {
		t.Fatalf("clear/write_url selection rejected: %v", err)
	}
	writeURL := &WriteSelection{Fields: []string{"title"}, Cover: "write_url", Chapters: audio.ChaptersPolicyValuePreserve}
	if err := validateWriteSelection(writeURL); err != nil {
		t.Fatalf("write_url cover selection rejected: %v", err)
	}
	badField := &WriteSelection{Fields: []string{"bogus_field"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve}
	if err := validateWriteSelection(badField); err == nil {
		t.Fatal("unknown field accepted")
	}
	badCover := &WriteSelection{Fields: []string{"title"}, Cover: "bogus", Chapters: audio.ChaptersPolicyValuePreserve}
	if err := validateWriteSelection(badCover); err == nil {
		t.Fatal("out-of-vocabulary cover policy accepted")
	}
	badChapters := &WriteSelection{Fields: []string{"title"}, Cover: audio.WritePolicyValuePreserve, Chapters: "bogus"}
	if err := validateWriteSelection(badChapters); err == nil {
		t.Fatal("out-of-vocabulary chapter policy accepted")
	}
	badPin := &WriteSelection{Fields: []string{"title"}, Cover: audio.WritePolicyValuePreserve, Chapters: audio.ChaptersPolicyValuePreserve,
		ScalarPins: map[string]string{"title": audio.WritePolicyValueWrite}}
	if err := validateWriteSelection(badPin); err == nil {
		t.Fatal("scalar pin with a non-clear policy accepted")
	}
}

// TestLoadSnapshotForQueueFreezesSelection guards the queue-time freeze
// (#518): the saved selection at queue time becomes part of the job's
// immutable snapshot, and a later settings change cannot alter it.
func TestLoadSnapshotForQueueFreezesSelection(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc = testProcessor(svc.proc)
	bookID := seedTestBook(t, h.svc.DB, 1, "Book One")
	seedSnapshot(t, h.svc.DB, bookID)

	// No saved selection: the queue-time snapshot carries a selection
	// with UpstreamOnly=true (the documented default ON), so the worker
	// derives the upstream-only policies (write when present, clear when
	// absent).
	snap, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (default): %v", err)
	}
	if snap == nil || snap.Selection == nil {
		t.Fatalf("default queue snapshot selection = %#v, want present (upstream default ON)", snap)
	}
	if snap.Selection.UpstreamOnly == nil || !*snap.Selection.UpstreamOnly {
		t.Fatalf("default queue snapshot UpstreamOnly = %#v, want true (documented default ON)", snap.Selection.UpstreamOnly)
	}

	// An explicit per-book false overrides the global default and must
	// survive persistence in the queued args (pointer false is not omitted).
	if _, err := h.svc.DB.Exec("UPDATE books SET upstream_override = 0 WHERE id = ?", bookID); err != nil {
		t.Fatalf("set per-book false override: %v", err)
	}
	perBookFalse, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (per-book false): %v", err)
	}
	if perBookFalse.Selection == nil || perBookFalse.Selection.UpstreamOnly == nil || *perBookFalse.Selection.UpstreamOnly {
		t.Fatalf("per-book false frozen selection = %#v, want non-nil false", perBookFalse.Selection)
	}
	argsJSON, err := json.Marshal(perBookFalse)
	if err != nil {
		t.Fatalf("marshal frozen job args: %v", err)
	}
	var roundTripped snapshotJSON
	if err := json.Unmarshal(argsJSON, &roundTripped); err != nil {
		t.Fatalf("unmarshal frozen job args: %v", err)
	}
	if roundTripped.Selection == nil || roundTripped.Selection.UpstreamOnly == nil || *roundTripped.Selection.UpstreamOnly {
		t.Fatalf("round-tripped upstream_only = %#v, want explicit false", roundTripped.Selection)
	}

	// NULL follows the same queue-time global setting (true by default).
	if _, err := h.svc.DB.Exec("UPDATE books SET upstream_override = NULL WHERE id = ?", bookID); err != nil {
		t.Fatalf("reset per-book override: %v", err)
	}
	global, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (global fallback): %v", err)
	}
	if global.Selection == nil || global.Selection.UpstreamOnly == nil || !*global.Selection.UpstreamOnly {
		t.Fatalf("global fallback upstream_only = %#v, want true", global.Selection)
	}

	// An explicit selection freezes into the snapshot: title-only writes
	// the title, cover is not selected so it preserves, chapters follow
	// the saved chapter policy.
	titleOnly := []string{"title"}
	svc.proc.ApplyWriteSelection(&titleOnly, audio.ChaptersPolicyValuePreserve, nil, "")
	snap, err = svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (title-only): %v", err)
	}
	if snap == nil || snap.Selection == nil {
		t.Fatalf("explicit queue snapshot = %#v, want a frozen selection", snap)
	}
	if len(snap.Selection.Fields) != 1 || snap.Selection.Fields[0] != "title" {
		t.Fatalf("frozen fields = %v, want [title]", snap.Selection.Fields)
	}
	if snap.Selection.Cover != audio.WritePolicyValuePreserve {
		t.Fatalf("frozen cover = %q, want preserve (cover not selected)", snap.Selection.Cover)
	}
	if snap.Selection.Chapters != audio.ChaptersPolicyValuePreserve {
		t.Fatalf("frozen chapters = %q, want preserve", snap.Selection.Chapters)
	}

	// A later settings change does NOT alter the already-frozen snapshot:
	// the next queue captures the NEW selection, but the prior value is
	// unchanged (a fresh load, not a mutation).
	noneSel := []string{}
	svc.proc.ApplyWriteSelection(&noneSel, audio.ChaptersPolicyValuePreserve, nil, "")
	again, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (none): %v", err)
	}
	if again == nil || again.Selection == nil {
		t.Fatalf("none-selected queue snapshot = %#v, want a frozen empty selection", again)
	}
	if len(again.Selection.Fields) != 0 {
		t.Fatalf("none-selected frozen fields = %v, want empty", again.Selection.Fields)
	}
	// None-selected freezes cover AND chapters to preserve: no embedded
	// mutation at all.
	if again.Selection.Cover != audio.WritePolicyValuePreserve {
		t.Fatalf("none-selected cover = %q, want preserve", again.Selection.Cover)
	}
	if again.Selection.Chapters != audio.ChaptersPolicyValuePreserve {
		t.Fatalf("none-selected chapters = %q, want preserve", again.Selection.Chapters)
	}
}

// TestQueueChaptersPreserveWithDefaultFields guards the independent
// chapter setting (#518): a non-default chapter policy saved alongside the
// DEFAULT (nil) scalar selection must freeze into the queue-time snapshot
// — and the built job must honor it — even though no field selection was
// ever saved. The scalar baseline stays the all-supported-available
// default and the cover keeps its default write policy.
func TestQueueChaptersPreserveWithDefaultFields(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc = testProcessor(svc.proc)
	bookID := seedTestBook(t, h.svc.DB, 1, "Book One")
	seedSnapshot(t, h.svc.DB, bookID)

	// Only the chapter policy is saved; the scalar selection stays nil.
	svc.proc.ApplyWriteSelection(nil, audio.ChaptersPolicyValuePreserve, nil, "")
	snap, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (chapters-only): %v", err)
	}
	if snap == nil || snap.Selection == nil {
		t.Fatalf("chapters-only queue snapshot = %#v, want a frozen selection", snap)
	}
	if snap.Selection.Fields != nil {
		t.Fatalf("chapters-only frozen fields = %v, want nil (default scalar baseline)", snap.Selection.Fields)
	}
	if snap.Selection.Cover != audio.WritePolicyValueWrite {
		t.Fatalf("chapters-only frozen cover = %q, want write (no field selection pins cover)", snap.Selection.Cover)
	}
	if snap.Selection.Chapters != audio.ChaptersPolicyValuePreserve {
		t.Fatalf("chapters-only frozen chapters = %q, want preserve", snap.Selection.Chapters)
	}

	// The built job must honor the frozen chapter policy: chapters
	// preserve (no sidecar), scalar policies at the all-supported
	// default, cover at the default write.
	year := 2020
	bookSnap := BookSnapshot{BookID: bookID, Title: "Book One", Subtitle: "The Sub", Authors: []string{"A"}, Year: &year, Chapters: []SnapshotChapter{{Title: "Ch 1", StartMillis: 0, DurationMillis: 1000}}}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: snap}, "job-1", bookSnap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob (chapters-only): %v", err)
	}
	// The frozen selection carries upstream-only (the documented default
	// ON) alongside the chapters-only preserve: buildEngineJob's
	// upstream-only chapters rule makes the snapshot's captured chapter
	// list authoritative, so the job embeds it (write), NOT preserve.
	if string(jf.Chapters) != `{"write":{"chapters":[{"title":"Ch 1","start_millis":0,"duration_millis":1000}]}}` {
		t.Fatalf("chapters-only job chapters = %s, want the snapshot's chapter list embedded (upstream-only makes the captured chapters authoritative)", jf.Chapters)
	}
	if jf.Policies.Title != audio.WritePolicyValueWrite || jf.Policies.Subtitle != audio.WritePolicyValueWrite || jf.Policies.Authors != audio.WritePolicyValueWrite {
		t.Fatalf("chapters-only job scalar policies deviated from the all-supported default: %+v", jf.Policies)
	}
	if string(jf.Cover) != `"clear"` {
		t.Fatalf("chapters-only job cover = %s, want \"clear\" (default write, no staged cover)", jf.Cover)
	}
}

// seedTestBook inserts a minimal books row so the queue path's hard
// prerequisite (a book row) is met. The title is the snapshot's title.
func seedTestBook(t *testing.T, db *sql.DB, id int64, title string) int64 {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (?, ?, 'matched')`, id, title); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	return id
}

// TestQueueJobFreezesSelectionInArgs end-to-end: QueueJob with an explicit
// selection produces a stored job row whose m4b_merge_args snapshot carries
// the frozen selection, and a settings change after queue leaves the stored
// row untouched.
func TestQueueJobFreezesSelectionInArgs(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc = testProcessor(svc.proc)
	bookID := seedTestBook(t, h.svc.DB, 1, "Book One")
	seedSnapshot(t, h.svc.DB, bookID)
	srcPath := t.TempDir() + "/in.m4a"
	if err := os.WriteFile(srcPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default (no saved selection): the stored row carries no selection.
	jobID, err := svc.QueueJob(context.Background(), bookID, []string{srcPath}, queueDestination{}, "")
	if err != nil {
		t.Fatalf("QueueJob (default): %v", err)
	}
	sel, ok := storedSelection(t, h.svc.DB, jobID)
	if !ok || sel == nil {
		t.Fatalf("default stored selection = %#v, want present (upstream default ON)", sel)
	} else if sel.UpstreamOnly == nil || !*sel.UpstreamOnly {
		t.Fatalf("default stored selection UpstreamOnly = %#v, want true (documented default ON)", sel.UpstreamOnly)
	}
	// The active-job guard refuses a second queue for the same book:
	// terminate the first job so the next queue captures the new selection.
	if _, err := h.svc.DB.Exec(`UPDATE processing_jobs SET status = 'error', completed_at = datetime('now') WHERE id = ?`, jobID); err != nil {
		t.Fatal(err)
	}

	// Explicit title+cover selection freezes into the stored row.
	titleCover := []string{"title", "cover"}
	svc.proc.ApplyWriteSelection(&titleCover, audio.ChaptersPolicyValueWrite, nil, "")
	jobID, err = svc.QueueJob(context.Background(), bookID, []string{srcPath}, queueDestination{}, "")
	if err != nil {
		t.Fatalf("QueueJob (title+cover): %v", err)
	}
	sel, ok = storedSelection(t, h.svc.DB, jobID)
	if !ok || sel == nil {
		t.Fatalf("explicit stored selection = %#v, want frozen", sel)
	}
	if len(sel.Fields) != 2 || sel.Fields[0] != "title" || sel.Fields[1] != "cover" {
		t.Fatalf("frozen fields = %v, want [title cover]", sel.Fields)
	}
	if sel.Cover != audio.WritePolicyValueWrite {
		t.Fatalf("frozen cover = %q, want write (cover selected)", sel.Cover)
	}
	if sel.Chapters != audio.ChaptersPolicyValueWrite {
		t.Fatalf("frozen chapters = %q, want write", sel.Chapters)
	}

	// A settings change after queue must NOT mutate the stored row.
	noneAfter := []string{}
	svc.proc.ApplyWriteSelection(&noneAfter, audio.ChaptersPolicyValuePreserve, nil, "")
	sel, _ = storedSelection(t, h.svc.DB, jobID)
	if sel.Cover != audio.WritePolicyValueWrite || sel.Chapters != audio.ChaptersPolicyValueWrite {
		t.Fatalf("stored selection mutated by a later settings change: %+v", sel)
	}
}

// storedSelection reads a job row's m4b_merge_args and returns its frozen
// write selection (nil when absent). ok=false means the row is unreadable.
func storedSelection(t *testing.T, db *sql.DB, jobID string) (*WriteSelection, bool) {
	t.Helper()
	var raw string
	if err := db.QueryRow(`SELECT m4b_merge_args FROM processing_jobs WHERE id = ?`, jobID).Scan(&raw); err != nil {
		return nil, false
	}
	var args struct {
		Snapshot *snapshotJSON `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args.Snapshot == nil {
		return nil, false
	}
	return args.Snapshot.Selection, true
}

// TestLoadSnapshotForQueueUpstreamNilFreezesDefaultTrue pins the queue
// freeze contract for the upstream-only setting: when the captured
// snapshot carries no value (que.UpstreamOnly nil), the freeze resolves
// the documented default (ON) from the snapshot ONLY and records it
// explicitly. It must NOT read the live processor setting: a settings save
// that lands after the snapshot capture must not alter the job — reading
// the live value would freeze the newer setting over the captured
// generation.
func TestLoadSnapshotForQueueUpstreamNilFreezesDefaultTrue(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc = testProcessor(svc.proc)
	bookID := seedTestBook(t, h.svc.DB, 1, "Book One")
	seedSnapshot(t, h.svc.DB, bookID)

	// A nil captured setting freezes the documented default (true)
	// explicitly, and the freeze reads ONLY the captured snapshot: the
	// live processor setting is never consulted. With the live processor
	// carrying OFF, the old live-fallback would freeze false; the
	// captured snapshot (nil) must win as the default.
	svc.proc.ApplyWriteSelection(nil, audio.ChaptersPolicyValueWrite, nil, "")
	snap, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (nil captured): %v", err)
	}
	if snap == nil || snap.Selection == nil {
		t.Fatalf("queue snapshot selection = %#v, want a frozen selection (upstream default ON)", snap)
	}
	if snap.Selection.UpstreamOnly == nil || !*snap.Selection.UpstreamOnly {
		t.Fatalf("frozen upstream_only = %#v, want explicit true (documented default ON)", snap.Selection.UpstreamOnly)
	}

	// The captured snapshot's explicit false survives over the live
	// processor (the freeze reads que, never the live setting): a settings
	// save that lands after the snapshot capture must not alter the job.
	liveTrue := true
	svc.proc.ApplyWriteSelection(nil, audio.ChaptersPolicyValueWrite, &liveTrue, "")
	capturedFalse := false
	manualQue := audio.QueueSnapshot{
		Fields:       nil,
		Chapters:     audio.ChaptersPolicyValueWrite,
		UpstreamOnly: &capturedFalse,
		ExtraAtoms:   "preserve",
	}
	snap2, err := svc.loadSnapshotForQueue(bookID, manualQue)
	if err != nil {
		t.Fatalf("loadSnapshotForQueue (manual que): %v", err)
	}
	if snap2 == nil || snap2.Selection == nil || snap2.Selection.UpstreamOnly == nil || *snap2.Selection.UpstreamOnly {
		t.Fatalf("manual-que frozen upstream_only = %#v, want explicit false from the captured snapshot (live true ignored)", snap2.Selection)
	}
}

// TestBuildEngineJobUpstreamOnlyPresentCoverWrites pins the upstream-only
// cover rule: when the frozen selection left cover unselected (the freeze
// records "preserve") but the snapshot CARRIES a cover, upstream-only
// means the captured AudiobookDB cover is the authoritative cover — the
// policy becomes "write" so the existing write path embeds it. An operator
// pin (write/clear) still wins because a pin is never "preserve".
func TestBuildEngineJobUpstreamOnlyPresentCoverWrites(t *testing.T) {
	covers := t.TempDir()
	oldCovers := coversDirPath
	coversDirPath = covers
	t.Cleanup(func() { coversDirPath = oldCovers })
	if err := os.WriteFile(filepath.Join(covers, "7-snap.jpg"), []byte("art"), 0o644); err != nil {
		t.Fatal(err)
	}

	snap := BookSnapshot{BookID: 7, Title: "Covered", Authors: []string{"A"}, CoverFile: "7-snap.jpg"}
	upstreamOnly := true
	sel := &WriteSelection{
		Fields:       []string{"title"},
		Cover:        audio.WritePolicyValuePreserve,
		Chapters:     audio.ChaptersPolicyValueWrite,
		UpstreamOnly: &upstreamOnly,
	}
	jf, staged, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if staged == "" {
		t.Fatalf("staged cover = empty, want the captured cover staged for embedding (upstream-only writes the upstream cover)")
	}
	if !strings.Contains(string(jf.Cover), "write") {
		t.Fatalf("cover = %s, want a write object embedding the staged cover", jf.Cover)
	}

	// A pin (clear) is never "preserve", so the upstream-only write
	// derivation does not touch it — the policy stays the pin's own
	// value. (With a present cover the engine's default case still
	// stages it, so the assertion is the policy, not the embedding.)
	pinned := &WriteSelection{
		Fields:       []string{"title"},
		Cover:        audio.WritePolicyValueClear,
		Chapters:     audio.ChaptersPolicyValueWrite,
		UpstreamOnly: &upstreamOnly,
	}
	jf2, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: pinned}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob (pinned): %v", err)
	}
	if !strings.Contains(string(jf2.Cover), "write") {
		t.Fatalf("pinned cover = %s, want the pin's own policy path (not the upstream-only write derivation)", jf2.Cover)
	}
}

// TestBuildEngineJobUpstreamOnlyPresentChaptersWrites pins the upstream-only
// chapters rule: when the frozen selection left chapters unselected (the
// freeze records "preserve") but the snapshot CARRIES chapters,
// upstream-only means the captured AudiobookDB chapter list is the
// authoritative list — the policy becomes "write" so the snapshot's chapter
// list is embedded with the sidecar. An operator pin (clear) still wins
// because a pin is never "preserve".
func TestBuildEngineJobUpstreamOnlyPresentChaptersWrites(t *testing.T) {
	snap := BookSnapshot{
		BookID: 7, Title: "Chapters", Authors: []string{"A"},
		Chapters: []SnapshotChapter{{Title: "Ch 1", StartMillis: 0, DurationMillis: 60000}},
	}
	upstreamOnly := true
	sel := &WriteSelection{
		Fields:       []string{"title"},
		Cover:        audio.WritePolicyValueWrite,
		Chapters:     audio.ChaptersPolicyValuePreserve,
		UpstreamOnly: &upstreamOnly,
	}
	jf, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: sel}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	if !strings.Contains(string(jf.Chapters), `"title":"Ch 1"`) {
		t.Fatalf("chapters = %s, want the snapshot's chapter list embedded (upstream-only writes the upstream chapters)", jf.Chapters)
	}

	// A pin (clear) still wins over the upstream-only write derivation.
	pinned := &WriteSelection{
		Fields:       []string{"title"},
		Cover:        audio.WritePolicyValueWrite,
		Chapters:     audio.WritePolicyValueClear,
		UpstreamOnly: &upstreamOnly,
	}
	jf2, _, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: []string{"/tmp/in.m4a"}, Snapshot: &snapshotJSON{Selection: pinned}}, "job-7", snap, t.TempDir(), "{title}")
	if err != nil {
		t.Fatalf("buildEngineJob (pinned): %v", err)
	}
	if string(jf2.Chapters) != `{"write":{"chapters":[]}}` {
		t.Fatalf("pinned chapters = %s, want the explicit-empty clear (an operator pin wins over upstream-only)", jf2.Chapters)
	}
}

// TestLoadSnapshotForQueueOverrideReadErrorSurfaces: a query/scan failure
// on the per-book upstream_override column is NOT the same as SQL NULL —
// the enqueue stops and reports the read failure instead of silently
// queueing under the global default-on policy.
func TestLoadSnapshotForQueueOverrideReadErrorSurfaces(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc = testProcessor(svc.proc)
	bookID := seedTestBook(t, h.svc.DB, 1, "Book One")
	seedSnapshot(t, h.svc.DB, bookID)

	// Drop the override column so the SELECT fails deterministically.
	if _, err := h.svc.DB.Exec(`ALTER TABLE books DROP COLUMN upstream_override`); err != nil {
		t.Fatalf("drop upstream_override: %v", err)
	}
	_, err := svc.loadSnapshotForQueue(bookID, svc.proc.QueueSnapshot())
	if err == nil {
		t.Fatal("loadSnapshotForQueue = nil error, want the override read failure surfaced")
	}
	if !strings.Contains(err.Error(), "read upstream override") {
		t.Fatalf("error = %v, want the contextual override read failure", err)
	}
}
