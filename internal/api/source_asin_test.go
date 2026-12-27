package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/models"
)

// sourceMetadataPayloadKeys is the set of top-level JSON keys a stored
// audio.SourceMetadata payload carries. If any of these appears as a key
// on a wire book object, the raw payload leaked into the response.
var sourceMetadataPayloadKeys = map[string]bool{
	"schema":           true,
	"source_kind":      true,
	"files_total":      true,
	"files_probed":     true,
	"truncated":        true,
	"degraded":         true,
	"duration_seconds": true,
	"files":            true,
	"fields":           true,
	"raw_tags":         true,
}

// asinSnap builds a complete single-file snapshot with only the ASIN
// field set to the given values/status/source.
func asinSnap(values []string, fieldStatus, source string) *audio.SourceMetadata {
	return &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldASIN: {Values: values, Source: source, Status: fieldStatus},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}
}

// expectASIN asserts the derivation output matches a status plus any set
// expectations; it fails the test on any mismatch.
func expectASIN(t *testing.T, got *models.SourceASIN, wantStatus string) {
	t.Helper()
	if got == nil {
		t.Fatalf("derived SourceASIN is nil; want status %s", wantStatus)
	}
	if got.Status != wantStatus {
		t.Fatalf("status = %q; want %q (got %+v)", got.Status, wantStatus, got)
	}
}

func TestDeriveSourceASINPresentEmbedded(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINPresent)
	if got.Value != "B123456789" || got.Count != 1 || got.Source != audio.SourceEmbedded {
		t.Errorf("present = %+v; want value B123456789 count 1 source embedded", got)
	}
}

func TestDeriveSourceASINPresentFilename(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"B0ABCDEF01"}, audio.StatusPresent, audio.SourceFilename))
	expectASIN(t, got, models.SourceASINPresent)
	if got.Value != "B0ABCDEF01" || got.Count != 1 || got.Source != audio.SourceFilename {
		t.Errorf("present = %+v; want value B0ABCDEF01 count 1 source filename", got)
	}
}

func TestDeriveSourceASINUnknownProvenanceOmitted(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"B123456789"}, audio.StatusPresent, "elsewhere"))
	expectASIN(t, got, models.SourceASINPresent)
	if got.Source != "" {
		t.Errorf("source = %q; want empty for an unrecognized provenance", got.Source)
	}
}

func TestDeriveSourceASINNormalizesCaseAndWhitespace(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"  b123456789 "}, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINPresent)
	if got.Value != "B123456789" {
		t.Errorf("value = %q; want B123456789", got.Value)
	}
}

func TestDeriveSourceASINMalformedSingleValue(t *testing.T) {
	// 8 characters after B (one short of the 9 required).
	got := deriveSourceASIN(asinSnap([]string{"B12345678"}, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("malformed value must not prefill; got value %q", got.Value)
	}
}

func TestDeriveSourceASINCaseDuplicateVariantsCollapse(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"b123456789", "B123456789"}, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINPresent)
	if got.Value != "B123456789" || got.Count != 1 {
		t.Errorf("present = %+v; want single value B123456789 count 1", got)
	}
}

func TestDeriveSourceASINTwoDistinctAmbiguous(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"B123456789", "B987654321"}, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINAmbiguous)
	if got.Count != 2 || got.Value != "" {
		t.Errorf("ambiguous = %+v; want count 2 and no value", got)
	}
}

// truncatedSnap builds a complete single-file snapshot whose ASIN field
// carries the per-field cap hit.
func truncatedSnap(values []string) *audio.SourceMetadata {
	snap := asinSnap(values, audio.StatusPresent, audio.SourceEmbedded)
	field := snap.Fields[audio.FieldASIN]
	field.Truncated = true
	snap.Fields[audio.FieldASIN] = field
	return snap
}

// A truncated field whose retained values normalize to one ASIN still
// degrades to unknown: the dropped value may have been a differing ASIN.
func TestDeriveSourceASINTruncatedSingleNormalizedUnknown(t *testing.T) {
	got := deriveSourceASIN(truncatedSnap([]string{"b123456789", "B123456789"}))
	expectASIN(t, got, models.SourceASINUnknown)
	if !got.CountTruncated {
		t.Errorf("truncated single = %+v; want count_truncated", got)
	}
	if got.Value != "" {
		t.Errorf("truncated single must not prefill; got value %q", got.Value)
	}
}

// A truncated field retaining two distinct ASINs is ambiguous with the
// truncation flag set.
func TestDeriveSourceASINTruncatedTwoNormalizedAmbiguous(t *testing.T) {
	got := deriveSourceASIN(truncatedSnap([]string{"B123456789", "b987654321"}))
	expectASIN(t, got, models.SourceASINAmbiguous)
	if got.Count != 2 || !got.CountTruncated {
		t.Errorf("truncated two = %+v; want count 2 and count_truncated", got)
	}
	if got.Value != "" {
		t.Errorf("truncated two must not prefill; got value %q", got.Value)
	}
}

// TestDeriveSourceASINFullValueListPrefills is the regression for the
// cap-length inference: a value list of exactly the per-field cap that
// every entry of normalizes to ONE ASIN is complete evidence of that
// ASIN, so the projection must prefill. The old code read
// len(field.Values) >= MaxDistinctValuesPerField as "capped" and degraded
// this to unknown/truncated — a false positive at exactly the cap, which
// 20 distinct raw spellings (case and whitespace variants) reach without
// any value being dropped.
func TestDeriveSourceASINFullValueListPrefills(t *testing.T) {
	values := make([]string, 20)
	for i := range values {
		// Distinct raw strings, one normalized ASIN.
		values[i] = strings.Repeat(" ", i) + "b123456789" + strings.Repeat(" ", 19-i)
	}
	snap := asinSnap(values, audio.StatusPresent, audio.SourceEmbedded)
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINPresent)
	if got.Value != "B123456789" || got.Count != 1 || got.CountTruncated {
		t.Errorf("present = %+v; want value B123456789 count 1 without count_truncated", got)
	}
}

// A list at the cap that normalizes to two ASINs is genuinely ambiguous,
// but its count is not exhaustive: the cap may have dropped a third.
func TestDeriveSourceASINFullValueListTwoNormalizedAmbiguous(t *testing.T) {
	values := make([]string, 20)
	for i := range values {
		if i%2 == 0 {
			values[i] = "b123456789"
		} else {
			values[i] = " B987654321"
		}
	}
	got := deriveSourceASIN(asinSnap(values, audio.StatusPresent, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINAmbiguous)
	if got.Count != 2 {
		t.Errorf("ambiguous count = %d; want 2", got.Count)
	}
}

func TestDeriveSourceASINCompleteMissing(t *testing.T) {
	got := deriveSourceASIN(asinSnap(nil, audio.StatusMissing, ""))
	expectASIN(t, got, models.SourceASINMissing)
}

func TestDeriveSourceASINErrorUnknown(t *testing.T) {
	got := deriveSourceASIN(asinSnap(nil, audio.StatusError, ""))
	expectASIN(t, got, models.SourceASINUnknown)
}

// TestDeriveSourceASINMissingWithValuesUnknown pins the contradictory
// missing-status-with-retained-values branch: a field marked missing that
// still carries values degrades to unknown and never prefills the retained
// ASIN — a missing claim with evidence is untrusted, not authoritative.
func TestDeriveSourceASINMissingWithValuesUnknown(t *testing.T) {
	got := deriveSourceASIN(asinSnap([]string{"B123456789"}, audio.StatusMissing, audio.SourceEmbedded))
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("missing-with-values must not prefill; got value %q", got.Value)
	}
}

func TestDeriveSourceASINIncompleteSingleUnknown(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.FilesProbed = 0
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("incomplete single must not prefill; got value %q", got.Value)
	}
}

func TestDeriveSourceASINProbeErrorUnknown(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.FilesTotal = 2
	snap.FilesProbed = 2
	snap.Files = []audio.SourceFile{
		{File: "1.mp3"},
		{File: "2.mp3", Error: "probe failed"},
	}
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("probe error must not prefill; got value %q", got.Value)
	}
}

func TestDeriveSourceASINIncompleteTwoAmbiguous(t *testing.T) {
	snap := asinSnap([]string{"B123456789", "B987654321"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.FilesProbed = 0
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINAmbiguous)
	if got.Count != 2 {
		t.Errorf("incomplete ambiguous count = %d; want 2", got.Count)
	}
	if !got.CountTruncated {
		t.Errorf("incomplete ambiguous = %+v; want count_truncated (count is not exhaustive)", got)
	}
}

func TestDeriveSourceASINTruncatedSnapshotUnknown(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.Truncated = true
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("truncated snapshot must not prefill; got value %q", got.Value)
	}
}

// TestDeriveSourceASINStatFailureFilenameASINUnknown reproduces the
// stat-failed source: the snapshot is degraded, the ASIN field survived
// from the filename as present, and the derivation must not prefill from
// that incomplete evidence.
func TestDeriveSourceASINStatFailureFilenameASINUnknown(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceFilename)
	snap.Degraded = true
	snap.FilesTotal = 0
	snap.FilesProbed = 0
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("stat-failed source must not prefill; got value %q", got.Value)
	}
}

func TestDeriveSourceASINCompleteMissingField(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema:      audio.SourceMetadataSchema,
		FilesTotal:  1,
		FilesProbed: 1,
		Fields:      map[string]audio.SourceField{},
	}
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINMissing)
}

func TestDeriveSourceASINIncompleteMissingFieldUnknown(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema:      audio.SourceMetadataSchema,
		FilesTotal:  2,
		FilesProbed: 1,
		Fields:      map[string]audio.SourceField{},
	}
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
}

func TestDeriveSourceASINSchemaMismatchUnknown(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.Schema = audio.SourceMetadataSchema + 1
	got := deriveSourceASIN(snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("schema mismatch must not prefill; got value %q", got.Value)
	}
}

// legacyStatFailurePayload is a literal schema-1 stat-failure snapshot, as
// persisted before the Degraded flag existed: no "degraded" key, no files,
// zero counts, and a filename ASIN that survived. Decoded against the
// current struct it is Degraded == false, FilesTotal == FilesProbed == 0,
// and Complete() returns true — the upgrade hole.
const legacyStatFailurePayload = `{
  "schema": 1,
  "source_kind": "unknown",
  "files_total": 0,
  "files_probed": 0,
  "truncated": false,
  "duration_seconds": 0,
  "files": [],
  "fields": {
    "asin": {"values": ["B012345678"], "source": "filename", "status": "present"}
  },
  "raw_tags": []
}`

// TestDeriveSourceASINLegacyPayloadUnknown pins the schema-bump contract: a
// pre-Degraded persisted row must not prefill an ASIN on upgrade. The
// conservative read (any older schema is incomplete evidence) is what keeps
// this correct without guessing from the payload's shape.
func TestDeriveSourceASINLegacyPayloadUnknown(t *testing.T) {
	var snap audio.SourceMetadata
	if err := json.Unmarshal([]byte(legacyStatFailurePayload), &snap); err != nil {
		t.Fatalf("unmarshal legacy payload: %v", err)
	}
	// The decode really does look "complete" to Complete(); only the schema
	// test saves it.
	if !snap.Complete() {
		t.Fatalf("legacy payload should decode as Complete() to exercise the schema gate; got %+v", snap)
	}
	if snap.Schema != 1 {
		t.Fatalf("legacy payload schema = %d; want 1", snap.Schema)
	}
	got := deriveSourceASIN(&snap)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("legacy payload must not prefill; got value %q", got.Value)
	}
}

// TestDeriveSourceASINLegacyPayloadMissingFieldUnknown covers the other
// legacy shape: no ASIN field at all. A schema-1 row must not claim the
// field is genuinely missing either.
func TestDeriveSourceASINLegacyPayloadMissingFieldUnknown(t *testing.T) {
	var snap audio.SourceMetadata
	legacy := `{"schema": 1, "files_total": 0, "files_probed": 0, "fields": {}, "files": [], "raw_tags": []}`
	if err := json.Unmarshal([]byte(legacy), &snap); err != nil {
		t.Fatalf("unmarshal legacy payload: %v", err)
	}
	got := deriveSourceASIN(&snap)
	expectASIN(t, got, models.SourceASINUnknown)
}

func TestDeriveSourceASINNil(t *testing.T) {
	if got := deriveSourceASIN(nil); got != nil {
		t.Fatalf("nil snapshot must derive nil; got %+v", got)
	}
}

// seedBookWithASINMetadata inserts a book with the given id/status/asin
// and a book_source_metadata row carrying snap's JSON payload.
func seedBookWithASINMetadata(t *testing.T, h *Handler, id int64, status, asin string, snap *audio.SourceMetadata) {
	t.Helper()
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, asin, status) VALUES (?, ?, NULLIF(?, ''), ?)",
		id, fmt.Sprintf("Book %d", id), asin, status,
	); err != nil {
		t.Fatalf("seed book %d: %v", id, err)
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot for book %d: %v", id, err)
	}
	if _, err := h.svc.DB.Exec(
		"INSERT INTO book_source_metadata (book_id, payload) VALUES (?, ?)",
		id, payload,
	); err != nil {
		t.Fatalf("seed metadata for book %d: %v", id, err)
	}
}

func TestListBooksPendingIncludesSourceASIN(t *testing.T) {
	h := newTestHandler(t)
	seedBookWithASINMetadata(t, h, 1, "pending", "LEGACY12345",
		asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded))
	seedBookWithASINMetadata(t, h, 2, "pending", "",
		asinSnap([]string{"B123456789", "B987654321"}, audio.StatusPresent, audio.SourceEmbedded))

	req := httptest.NewRequest("GET", "/api/books?status=pending", nil)
	w := httptest.NewRecorder()
	h.ListBooks(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 2 {
		t.Fatalf("books = %d; want 2", len(resp.Books))
	}
	byID := map[int64]*models.BookWithPeople{}
	for i := range resp.Books {
		byID[resp.Books[i].ID] = &resp.Books[i]
	}

	present := byID[1]
	if present == nil || present.SourceASIN == nil {
		t.Fatalf("book 1 missing or without source_asin; books: %+v", resp.Books)
	}
	if present.SourceASIN.Status != models.SourceASINPresent ||
		present.SourceASIN.Value != "B123456789" ||
		present.SourceASIN.Count != 1 ||
		present.SourceASIN.Source != audio.SourceEmbedded {
		t.Errorf("book 1 source_asin = %+v; want present B123456789 count 1 embedded", present.SourceASIN)
	}
	// books.asin must remain untouched by the projection.
	if !present.ASIN.Valid || present.ASIN.String != "LEGACY12345" {
		t.Errorf("book 1 asin = %v; want LEGACY12345 untouched", present.ASIN)
	}

	amb := byID[2]
	if amb == nil || amb.SourceASIN == nil {
		t.Fatalf("book 2 missing or without source_asin; books: %+v", resp.Books)
	}
	if amb.SourceASIN.Status != models.SourceASINAmbiguous || amb.SourceASIN.Count != 2 {
		t.Errorf("book 2 source_asin = %+v; want ambiguous count 2", amb.SourceASIN)
	}
	if amb.ASIN.Valid {
		t.Errorf("book 2 asin = %v; want NULL untouched", amb.ASIN)
	}
}

// TestDeriveSourceAuthors pins the projection: a complete pass with a
// present credit field splits its multi-credit tag into ordered distinct
// normalized names; an incomplete pass, a missing field, or a truncated
// credit list carries no claim and returns nil.
func TestDeriveSourceAuthors(t *testing.T) {
	authorSnap := func(values []string, status string, truncated bool) *audio.SourceMetadata {
		snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
		snap.Fields[audio.FieldAuthor] = audio.SourceField{
			Values: values, Source: audio.SourceEmbedded, Status: status, Truncated: truncated,
		}
		return snap
	}

	got := deriveSourceAuthors(authorSnap([]string{"Jim Swanson, Raya Kane"}, audio.StatusPresent, false))
	want := []string{"jim swanson", "raya kane"}
	if len(got) != len(want) {
		t.Fatalf("authors = %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("authors[%d] = %q; want %q", i, got[i], want[i])
		}
	}

	// A single credit stays a single value.
	if got := deriveSourceAuthors(authorSnap([]string{"Sole Author"}, audio.StatusPresent, false)); len(got) != 1 || got[0] != "sole author" {
		t.Errorf("single author = %v; want [sole author]", got)
	}
	// An incomplete pass cannot claim the field at all.
	incomplete := authorSnap([]string{"Someone"}, audio.StatusPresent, false)
	incomplete.Degraded = true
	if got := deriveSourceAuthors(incomplete); got != nil {
		t.Errorf("incomplete pass authors = %v; want nil", got)
	}
	// A truncated credit list is not complete evidence.
	if got := deriveSourceAuthors(authorSnap([]string{"Someone"}, audio.StatusPresent, true)); got != nil {
		t.Errorf("truncated authors = %v; want nil", got)
	}
	// A missing author field carries no claim.
	noAuthor := authorSnap(nil, audio.StatusMissing, false)
	delete(noAuthor.Fields, audio.FieldAuthor)
	if got := deriveSourceAuthors(noAuthor); got != nil {
		t.Errorf("missing-field authors = %v; want nil", got)
	}
}

// TestListBooksPendingIncludesSourceAuthors pins the wire projection: a
// pending book's source_authors carries the split, distinct credit names.
func TestListBooksPendingIncludesSourceAuthors(t *testing.T) {
	h := newTestHandler(t)
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.Fields[audio.FieldAuthor] = audio.SourceField{
		Values: []string{"Jim Swanson, Raya Kane"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent,
	}
	seedBookWithASINMetadata(t, h, 1, "pending", "", snap)

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 1 {
		t.Fatalf("books = %d; want 1", len(resp.Books))
	}
	got := resp.Books[0].SourceAuthors
	want := []string{"jim swanson", "raya kane"}
	if len(got) != len(want) {
		t.Fatalf("source_authors = %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("source_authors[%d] = %q; want %q", i, got[i], want[i])
		}
	}
}

// querySnap builds a complete single-file snapshot carrying the title,
// author, and narrator fields at the given values/status. An empty value
// slice with a present status models a present-but-empty field.
func querySnap(title, author, narrator audio.SourceField) *audio.SourceMetadata {
	snap := asinSnap(nil, audio.StatusMissing, audio.SourceEmbedded)
	snap.Fields[audio.FieldTitle] = title
	snap.Fields[audio.FieldAuthor] = author
	snap.Fields[audio.FieldNarrator] = narrator
	return snap
}

// TestDeriveCatalogSearchQuery pins the composition: the embedded title,
// author, and narrator join in that order, one value per part, deduped
// case-insensitively, with a credit that equals the title skipped, and the
// filename-derived title standing in when the source carries no title.
func TestDeriveCatalogSearchQuery(t *testing.T) {
	present := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	}
	missing := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusMissing}
	}
	empty := audio.SourceField{Values: []string{}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}

	t.Run("title only", func(t *testing.T) {
		snap := querySnap(present("Winter's Lament"), missing(), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament")
		}
	})

	t.Run("title plus author", func(t *testing.T) {
		snap := querySnap(present("Winter's Lament"), present("Jane Doe"), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament Jane Doe" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament Jane Doe")
		}
	})

	t.Run("title plus author and narrator", func(t *testing.T) {
		snap := querySnap(present("Winter's Lament"), present("Jane Doe"), present("John Smith"))
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament Jane Doe John Smith" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament Jane Doe John Smith")
		}
	})

	t.Run("missing title falls back to the filename title", func(t *testing.T) {
		snap := querySnap(missing("Winter's Lament"), present("Jane Doe"), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Book 7 Jane Doe" {
			t.Errorf("query = %q; want %q", got, "Book 7 Jane Doe")
		}
	})

	t.Run("present-but-empty title falls back to the filename title", func(t *testing.T) {
		snap := querySnap(empty, present("Jane Doe"), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Book 7 Jane Doe" {
			t.Errorf("query = %q; want %q", got, "Book 7 Jane Doe")
		}
	})

	t.Run("missing status or empty values are ignored", func(t *testing.T) {
		// A present-but-empty author carries no claim.
		snap := querySnap(present("Winter's Lament"), empty, missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament")
		}
		// A missing author field carries no claim.
		snap = querySnap(present("Winter's Lament"), missing("Jane Doe"), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament")
		}
	})

	t.Run("multiple values use the first value per part", func(t *testing.T) {
		snap := querySnap(present("First Title", "Second Title"), present("First Author", "Second Author"), present("First Narrator", "Second Narrator"))
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "First Title First Author First Narrator" {
			t.Errorf("query = %q; want %q", got, "First Title First Author First Narrator")
		}
	})

	t.Run("author equal to the title is skipped", func(t *testing.T) {
		snap := querySnap(present("Winter's Lament"), present("Winter's Lament"), missing())
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament")
		}
	})

	t.Run("narrator equal to the title is skipped", func(t *testing.T) {
		snap := querySnap(present("Winter's Lament"), missing(), present("Winter's Lament"))
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament")
		}
	})

	t.Run("author and narrator resolving to the same credit appear once", func(t *testing.T) {
		// FieldAuthor and FieldNarrator both accept the "artist" alias, so a
		// source that carries only "artist" yields the same credit in both
		// parts. The query must name it once, not twice.
		snap := querySnap(present("Winter's Lament"), present("Same Credit"), present("Same Credit"))
		if got := deriveCatalogSearchQuery(snap, "Book 7"); got != "Winter's Lament Same Credit" {
			t.Errorf("query = %q; want %q", got, "Winter's Lament Same Credit")
		}
	})

	t.Run("nil snapshot falls back to the filename title", func(t *testing.T) {
		if got := deriveCatalogSearchQuery(nil, "Book 7"); got != "Book 7" {
			t.Errorf("query = %q; want %q", got, "Book 7")
		}
	})
}

// TestListBooksPendingIncludesCatalogSearchQuery pins the wire projection:
// a pending book's catalog_search_query carries the composed string, and a
// book whose source carries no title falls back to its own title.
func TestListBooksPendingIncludesCatalogSearchQuery(t *testing.T) {
	h := newTestHandler(t)
	snap := asinSnap(nil, audio.StatusMissing, audio.SourceEmbedded)
	snap.Fields[audio.FieldTitle] = audio.SourceField{Values: []string{"Winter's Lament"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	snap.Fields[audio.FieldAuthor] = audio.SourceField{Values: []string{"Jane Doe"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	seedBookWithASINMetadata(t, h, 1, "pending", "", snap)
	// Book 2's source carries no title: its query falls back to its title.
	seedBookWithASINMetadata(t, h, 2, "pending", "", asinSnap(nil, audio.StatusMissing, audio.SourceEmbedded))

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 2 {
		t.Fatalf("books = %d; want 2", len(resp.Books))
	}
	byID := map[int64]string{}
	for _, book := range resp.Books {
		byID[book.ID] = book.CatalogSearchQuery
	}
	if got := byID[1]; got != "Winter's Lament Jane Doe" {
		t.Errorf("book 1 catalog_search_query = %q; want %q", got, "Winter's Lament Jane Doe")
	}
	if got := byID[2]; got != "Book 2" {
		t.Errorf("book 2 catalog_search_query = %q; want %q", got, "Book 2")
	}
}

// TestDeriveCatalogDiscovery pins the clean automatic seed: the embedded
// title plus at most one reliable author in raw spelling, never a narrator.
// Conflicting or truncated title evidence keeps the first embedded title
// but omits the author. The manual catalog_search_query, source_authors and
// release narrator evidence keep their existing separate behavior.
func TestDeriveCatalogDiscovery(t *testing.T) {
	present := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	}
	missing := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusMissing}
	}
	empty := audio.SourceField{Values: []string{}, Source: audio.SourceEmbedded, Status: audio.StatusPresent}

	t.Run("reversed author spelling and narrator excluded", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Tolkien, J.R.R."), present("Rob Inglis"))
		got := deriveCatalogDiscovery(snap, "The Hobbit.m4b")
		if got == nil {
			t.Fatal("deriveCatalogDiscovery returned nil")
		}
		if got.Title != "The Hobbit" || got.Author != "Tolkien, J.R.R." {
			t.Errorf("discovery = %+v; want title The Hobbit author Tolkien, J.R.R.", got)
		}
		// The manual seed and source_authors keep their existing contracts.
		if q := deriveCatalogSearchQuery(snap, "The Hobbit.m4b"); q != "The Hobbit Tolkien, J.R.R. Rob Inglis" {
			t.Errorf("manual query = %q; want narrator retained", q)
		}
		hints := deriveSourceReleaseHints(snap, "The Hobbit.m4b")
		if hints == nil || len(hints.Narrators) != 1 || hints.Narrators[0] != "rob inglis" {
			t.Errorf("release hints narrators = %+v; want [rob inglis]", hints)
		}
		authors := deriveSourceAuthors(snap)
		wantAuthors := []string{"tolkien", "j.r.r."}
		if len(authors) != len(wantAuthors) {
			t.Fatalf("source_authors = %v; want %v", authors, wantAuthors)
		}
		for i := range wantAuthors {
			if authors[i] != wantAuthors[i] {
				t.Errorf("source_authors[%d] = %q; want %q", i, authors[i], wantAuthors[i])
			}
		}
	})

	t.Run("title only when author is absent", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), missing(), missing())
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "The Hobbit" || got.Author != "" {
			t.Errorf("discovery = %+v; want title The Hobbit without author", got)
		}
	})

	t.Run("title-equal author is omitted", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("the hobbit"), missing())
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "The Hobbit" || got.Author != "" {
			t.Errorf("discovery = %+v; want title The Hobbit without title-equal author", got)
		}
	})

	t.Run("ambiguous multi-value author is omitted", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Jane Doe", "John Doe"), missing())
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "The Hobbit" || got.Author != "" {
			t.Errorf("discovery = %+v; want title only for ambiguous author evidence", got)
		}
	})

	t.Run("one tag listing multiple authors does not become one person filter", func(t *testing.T) {
		for _, author := range []string{"Jane Doe & John Doe", "Jane Doe; John Doe", "Jane Doe and John Doe"} {
			snap := querySnap(present("The Hobbit"), present(author), missing())
			got := deriveCatalogDiscovery(snap, "Book 1")
			if got == nil || got.Title != "The Hobbit" || got.Author != "" {
				t.Errorf("discovery for %q = %+v; want title without an author filter", author, got)
			}
		}
	})

	t.Run("case variants of one author collapse to the raw first spelling", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Tolkien, J.R.R.", "tolkien, j.r.r."), missing())
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Author != "Tolkien, J.R.R." {
			t.Errorf("discovery = %+v; want raw author spelling Tolkien, J.R.R.", got)
		}
	})

	t.Run("truncated author is omitted", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Jane Doe"), missing())
		author := snap.Fields[audio.FieldAuthor]
		author.Truncated = true
		snap.Fields[audio.FieldAuthor] = author
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "The Hobbit" || got.Author != "" {
			t.Errorf("discovery = %+v; want truncated author omitted", got)
		}
	})

	t.Run("conflicting title keeps the first title and omits author", func(t *testing.T) {
		snap := querySnap(present("First Title", "Second Title"), present("Jane Doe"), missing())
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "First Title" || got.Author != "" {
			t.Errorf("discovery = %+v; want first title only on conflicting title evidence", got)
		}
	})

	t.Run("truncated title keeps the first title and omits author", func(t *testing.T) {
		snap := querySnap(present("First Title"), present("Jane Doe"), missing())
		title := snap.Fields[audio.FieldTitle]
		title.Truncated = true
		snap.Fields[audio.FieldTitle] = title
		got := deriveCatalogDiscovery(snap, "Book 1")
		if got == nil || got.Title != "First Title" || got.Author != "" {
			t.Errorf("discovery = %+v; want first title only on truncated title evidence", got)
		}
	})

	t.Run("no embedded title falls back to the filename title without audio extension", func(t *testing.T) {
		snap := querySnap(missing(), present("Jane Doe"), missing())
		got := deriveCatalogDiscovery(snap, "Winter's Lament.m4b")
		if got == nil || got.Title != "Winter's Lament" || got.Author != "Jane Doe" {
			t.Errorf("discovery = %+v; want title Winter's Lament author Jane Doe", got)
		}
		// A present-but-empty title field takes the same fallback path.
		snap = querySnap(empty, present("Jane Doe"), missing())
		got = deriveCatalogDiscovery(snap, "Dr. No.mp3")
		if got == nil || got.Title != "Dr. No" || got.Author != "Jane Doe" {
			t.Errorf("present-but-empty title discovery = %+v; want title Dr. No author Jane Doe", got)
		}
	})

	t.Run("filename fallback title equal to author omits author", func(t *testing.T) {
		snap := querySnap(missing(), present("Winter's Lament"), missing())
		got := deriveCatalogDiscovery(snap, "Winter's Lament.m4b")
		if got == nil || got.Title != "Winter's Lament" || got.Author != "" {
			t.Errorf("discovery = %+v; want title only when author repeats fallback title", got)
		}
	})

	t.Run("artist-only shared narrator alias is not promoted", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Tatiana Maslany"), present("Tatiana Maslany"))
		snap.RawTags = []audio.SourceFileTags{{
			File: "01.m4b",
			Tags: map[string]string{"artist": "Tatiana Maslany"},
		}}
		got := deriveCatalogDiscovery(snap, "The Hobbit.m4b")
		if got == nil || got.Title != "The Hobbit" || got.Author != "" {
			t.Errorf("discovery = %+v; want artist-only alias omitted", got)
		}
	})

	t.Run("explicit author who also narrates is kept", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Jane Doe"), present("Jane Doe"))
		snap.RawTags = []audio.SourceFileTags{{
			File: "01.m4b",
			Tags: map[string]string{
				"album_artist": "Jane Doe",
				"artist":       "Jane Doe",
				"narratedby":   "Jane Doe",
			},
		}}
		got := deriveCatalogDiscovery(snap, "The Hobbit.m4b")
		if got == nil || got.Title != "The Hobbit" || got.Author != "Jane Doe" {
			t.Errorf("discovery = %+v; want explicitly verified author Jane Doe kept", got)
		}
	})

	t.Run("explicit raw author key disambiguates the artist alias", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Jane Doe"), present("Jane Doe"))
		snap.RawTags = []audio.SourceFileTags{{
			File: "01.m4b",
			Tags: map[string]string{
				"artist": "Jane Doe",
				"author": "Jane Doe",
			},
		}}
		got := deriveCatalogDiscovery(snap, "The Hobbit.m4b")
		if got == nil || got.Author != "Jane Doe" {
			t.Errorf("discovery = %+v; want explicit raw author key to keep Jane Doe", got)
		}
	})

	t.Run("incomplete snapshot produces no discovery seed", func(t *testing.T) {
		snap := querySnap(present("The Hobbit"), present("Jane Doe"), missing())
		snap.FilesProbed = 0
		if got := deriveCatalogDiscovery(snap, "The Hobbit.m4b"); got != nil {
			t.Errorf("incomplete discovery = %+v; want nil", got)
		}
	})

	t.Run("no usable title produces no discovery seed", func(t *testing.T) {
		snap := querySnap(missing(), present("Jane Doe"), missing())
		if got := deriveCatalogDiscovery(snap, ""); got != nil {
			t.Errorf("no-title discovery = %+v; want nil", got)
		}
		if got := deriveCatalogDiscovery(nil, "Book 1"); got != nil {
			t.Errorf("nil snapshot discovery = %+v; want nil", got)
		}
	})
}

// TestListBooksPendingIncludesCatalogDiscovery pins the pending-list wire
// projection: catalog_discovery carries the embedded title and raw author
// spelling without the narrator, while catalog_search_query, source_authors
// and source_release_hints keep narrator and split-credit evidence. A book
// without an embedded title gets the basename-derived title with the audio
// extension stripped, and ambiguous author/title evidence omits the author.
func TestListBooksPendingIncludesCatalogDiscovery(t *testing.T) {
	h := newTestHandler(t)
	present := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusPresent}
	}
	missing := func(values ...string) audio.SourceField {
		return audio.SourceField{Values: values, Source: audio.SourceEmbedded, Status: audio.StatusMissing}
	}

	seedBookWithASINMetadata(t, h, 1, "pending", "",
		querySnap(present("The Hobbit"), present("Tolkien, J.R.R."), present("Rob Inglis")))
	seedBookWithASINMetadata(t, h, 2, "pending", "",
		querySnap(missing(), present("Jane Doe"), missing()))
	if _, err := h.svc.DB.Exec("UPDATE books SET title = ? WHERE id = ?", "Winter's Lament.m4b", 2); err != nil {
		t.Fatalf("update book 2 title: %v", err)
	}
	seedBookWithASINMetadata(t, h, 3, "pending", "",
		querySnap(present("First Title", "Second Title"), present("First Author", "Second Author"), present("Rob Inglis")))

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 3 {
		t.Fatalf("books = %d; want 3", len(resp.Books))
	}
	byID := map[int64]models.BookWithPeople{}
	for _, book := range resp.Books {
		byID[book.ID] = book
	}

	book1 := byID[1]
	if book1.CatalogDiscovery == nil {
		t.Fatalf("book 1 missing catalog_discovery; book: %+v", book1)
	}
	if book1.CatalogDiscovery.Title != "The Hobbit" || book1.CatalogDiscovery.Author != "Tolkien, J.R.R." {
		t.Errorf("book 1 catalog_discovery = %+v; want title The Hobbit author Tolkien, J.R.R.", *book1.CatalogDiscovery)
	}
	if book1.CatalogSearchQuery != "The Hobbit Tolkien, J.R.R. Rob Inglis" {
		t.Errorf("book 1 catalog_search_query = %q; want narrator retained", book1.CatalogSearchQuery)
	}
	if len(book1.SourceAuthors) != 2 || book1.SourceAuthors[0] != "tolkien" || book1.SourceAuthors[1] != "j.r.r." {
		t.Errorf("book 1 source_authors = %v; want [tolkien j.r.r.]", book1.SourceAuthors)
	}
	if book1.SourceReleaseHints == nil || len(book1.SourceReleaseHints.Narrators) != 1 || book1.SourceReleaseHints.Narrators[0] != "rob inglis" {
		t.Errorf("book 1 source_release_hints = %+v; want narrator [rob inglis]", book1.SourceReleaseHints)
	}

	book2 := byID[2]
	if book2.CatalogDiscovery == nil {
		t.Fatalf("book 2 missing catalog_discovery; book: %+v", book2)
	}
	if book2.CatalogDiscovery.Title != "Winter's Lament" || book2.CatalogDiscovery.Author != "Jane Doe" {
		t.Errorf("book 2 catalog_discovery = %+v; want title Winter's Lament author Jane Doe", *book2.CatalogDiscovery)
	}
	if book2.CatalogSearchQuery != "Winter's Lament.m4b Jane Doe" {
		t.Errorf("book 2 catalog_search_query = %q; want old fallback-title behavior", book2.CatalogSearchQuery)
	}

	book3 := byID[3]
	if book3.CatalogDiscovery == nil {
		t.Fatalf("book 3 missing catalog_discovery; book: %+v", book3)
	}
	if book3.CatalogDiscovery.Title != "First Title" || book3.CatalogDiscovery.Author != "" {
		t.Errorf("book 3 catalog_discovery = %+v; want first title only for ambiguous title/author evidence", *book3.CatalogDiscovery)
	}
	if book3.CatalogSearchQuery != "First Title First Author Rob Inglis" {
		t.Errorf("book 3 catalog_search_query = %q; want old first-value behavior", book3.CatalogSearchQuery)
	}
	if book3.SourceReleaseHints == nil || len(book3.SourceReleaseHints.Narrators) != 1 || book3.SourceReleaseHints.Narrators[0] != "rob inglis" {
		t.Errorf("book 3 source_release_hints = %+v; want narrator retained", book3.SourceReleaseHints)
	}
}

func TestListBooksDoneOmitsSourceASIN(t *testing.T) {
	h := newTestHandler(t)
	seedBookWithASINMetadata(t, h, 1, "done", "",
		asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded))

	req := httptest.NewRequest("GET", "/api/books?status=done", nil)
	w := httptest.NewRecorder()
	h.ListBooks(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	var resp ListBooksResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 1 {
		t.Fatalf("books = %d; want 1", len(resp.Books))
	}
	if resp.Books[0].SourceASIN != nil {
		t.Errorf("done list must omit source_asin; got %+v", resp.Books[0].SourceASIN)
	}
	// Raw payload must never leak: the wire body is just the contract, and
	// a SourceMetadata payload would only appear nested inside a book.
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("re-decode wire body: %v", err)
	}
	books, ok := raw["books"].([]any)
	if !ok || len(books) != 1 {
		t.Fatalf("wire body books = %v; want exactly one entry", raw["books"])
	}
	book, ok := books[0].(map[string]any)
	if !ok {
		t.Fatalf("wire body books[0] = %T; want an object", books[0])
	}
	for key := range book {
		if _, isPayloadField := sourceMetadataPayloadKeys[key]; isPayloadField {
			t.Errorf("wire response leaks source metadata payload field %q", key)
		}
	}
}

// TestListBooksPendingFullValueListPrefills drives the false positive end
// to end: 20 files carry 20 DISTINCT raw ASIN spellings (whitespace and
// case variants) that all normalize to one ASIN, so the retained list has
// exactly the per-field cap's worth of entries and nothing was dropped.
// The old cap-length inference saw len == 20 and degraded this to
// unknown/truncated; the field's own Truncated flag is false, so the
// projection prefills.
func TestListBooksPendingFullValueListPrefills(t *testing.T) {
	srcDir := t.TempDir()
	ffprobe, respDir := stubFFprobeForMetadata(t)
	for i := range 20 {
		name := fmt.Sprintf("%03d.mp3", i)
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
		// Distinct raw strings (leading/trailing spaces plus case variants),
		// one normalized ASIN after trim+uppercase.
		raw := strings.Repeat(" ", i%5) + "b123456789" + strings.Repeat(" ", i/5)
		if i%2 == 1 {
			raw = strings.ToUpper(raw)
		}
		writeProbeSidecar(t, respDir, name,
			fmt.Sprintf(`{"format": {"duration": "1", "tags": {"audible_asin": "%s"}}, "streams": []}`, raw))
	}

	h := &Handler{svc: &Services{DB: newTestDB(t), FFprobe: ffprobe}}
	book := postBook(t, h, srcDir)

	var snap audio.SourceMetadata
	var payload string
	if err := h.svc.DB.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = ?", book.ID).
		Scan(&payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	asinField := snap.Fields[audio.FieldASIN]
	if len(asinField.Values) != 20 {
		t.Fatalf("asin values = %d; want 20 distinct raw spellings", len(asinField.Values))
	}
	if asinField.Truncated {
		t.Error("asin field truncated = true; nothing was dropped at exactly the cap")
	}
	if !snap.Complete() {
		t.Error("Complete() = false; a complete 20-file pass is complete evidence")
	}

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 1 || resp.Books[0].SourceASIN == nil {
		t.Fatalf("books = %+v; want one book with source_asin", resp.Books)
	}
	got := resp.Books[0].SourceASIN
	if got.Status != models.SourceASINPresent || got.Value != "B123456789" ||
		got.Count != 1 || got.CountTruncated {
		t.Errorf("source_asin = %+v; want present B123456789 count 1 without count_truncated", got)
	}
}

// TestListBooksAllIDsOmitsSourceASIN pins the code path's claim: the bulk
// selection mode returns only ids/total/truncated, so the projection is
// not attached (and cannot leak) there.
func TestListBooksAllIDsOmitsSourceASIN(t *testing.T) {
	h := newTestHandler(t)
	seedBookWithASINMetadata(t, h, 1, "pending", "",
		asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded))

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?all_ids=1&status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "source_asin") {
		t.Errorf("all_ids body carries source_asin: %s", body)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("re-decode wire body: %v", err)
	}
	ids, ok := raw["ids"].([]any)
	if !ok || len(ids) != 1 || ids[0] != float64(1) {
		t.Fatalf("wire ids = %v; want [1]", raw["ids"])
	}
	for _, key := range []string{"books", "source_asin"} {
		if _, present := raw[key]; present {
			t.Errorf("all_ids body carries %q; want the ids contract only", key)
		}
	}
}

// TestListBooksPendingWireCountTruncatedKey asserts the serialized key, not
// just the Go field: a client reads `count_truncated`, so a renamed tag
// would silently drop the evidence.
func TestListBooksPendingWireCountTruncatedKey(t *testing.T) {
	h := newTestHandler(t)
	// An incomplete pass with two distinct ASINs: ambiguous, and its count
	// is not exhaustive.
	incomplete := asinSnap([]string{"B123456789", "B987654321"}, audio.StatusPresent, audio.SourceEmbedded)
	incomplete.FilesProbed = 0
	seedBookWithASINMetadata(t, h, 1, "pending", "", incomplete)

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var raw struct {
		Books []map[string]any `json:"books"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("re-decode wire body: %v", err)
	}
	if len(raw.Books) != 1 {
		t.Fatalf("wire books = %d; want 1", len(raw.Books))
	}
	evidence, ok := raw.Books[0]["source_asin"].(map[string]any)
	if !ok {
		t.Fatalf("wire source_asin = %T; want an object", raw.Books[0]["source_asin"])
	}
	if got, ok := evidence["count_truncated"].(bool); !ok || !got {
		t.Errorf("wire count_truncated = %v; want true", evidence["count_truncated"])
	}
}

func TestListBooksPendingMalformedMetadataRow(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status) VALUES (1, 'Book 1', 'pending')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec(
		"INSERT INTO book_source_metadata (book_id, payload) VALUES (1, 'not-json')",
	); err != nil {
		t.Fatalf("seed malformed metadata: %v", err)
	}

	req := httptest.NewRequest("GET", "/api/books?status=pending", nil)
	w := httptest.NewRecorder()
	h.ListBooks(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 1 {
		t.Fatalf("books = %d; want 1", len(resp.Books))
	}
	if resp.Books[0].SourceASIN != nil {
		t.Errorf("malformed payload must leave source_asin nil; got %+v", resp.Books[0].SourceASIN)
	}
}

// TestSourceMetadataSchemaTwoFlagsRoundTrip pins the JSON tags of the two
// load-bearing flags — the snapshot Degraded flag and the per-field
// Truncated flag, of which only the latter is new in schema 2: both must
// survive a marshal/unmarshal cycle exactly as a stored payload does — a
// dropped key would silently turn incomplete evidence into complete
// evidence. A decoded snapshot with both flags set must not prefill the
// ASIN.
func TestSourceMetadataSchemaTwoFlagsRoundTrip(t *testing.T) {
	snap := asinSnap([]string{"B123456789"}, audio.StatusPresent, audio.SourceEmbedded)
	snap.Degraded = true
	field := snap.Fields[audio.FieldASIN]
	field.Truncated = true
	snap.Fields[audio.FieldASIN] = field

	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	var decoded audio.SourceMetadata
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if !decoded.Degraded {
		t.Errorf("decoded Degraded = false; want true (the JSON tag must carry the flag)")
	}
	decodedField, ok := decoded.Fields[audio.FieldASIN]
	if !ok {
		t.Fatalf("decoded snapshot lost the %s field", audio.FieldASIN)
	}
	if !decodedField.Truncated {
		t.Errorf("decoded field Truncated = false; want true (the JSON tag must carry the flag)")
	}
	got := deriveSourceASIN(&decoded)
	expectASIN(t, got, models.SourceASINUnknown)
	if got.Value != "" {
		t.Errorf("decoded snapshot must not prefill; got value %q", got.Value)
	}
}

// TestDeriveSourceReleaseHintsComplete pins the projection: a complete
// snapshot with narrator/date/publisher/language fields produces the
// expected hints. Incomplete snapshots or missing fields carry no claim.
func TestDeriveSourceReleaseHintsComplete(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldNarrator: {
				Values: []string{"Tatiana Maslany", "Sisay Demesse"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
			audio.FieldDate: {
				Values: []string{"2019-09-10"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
			audio.FieldPublisher: {
				Values: []string{"Scholastic"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
			audio.FieldLanguage: {
				Values: []string{"eng"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
			audio.FieldTitle: {
				Values: []string{"The Hunger Games"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		DurationSeconds: 46800, // 13 hours
		FilesTotal:      1,
		FilesProbed:     1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil; want hints")
	}
	if len(got.Narrators) != 2 || got.Narrators[0] != "tatiana maslany" || got.Narrators[1] != "sisay demesse" {
		t.Errorf("narrators = %v; want [tatiana maslany sisay demesse]", got.Narrators)
	}
	if got.RuntimeMs != 46800000 {
		t.Errorf("runtime_ms = %d; want 46800000", got.RuntimeMs)
	}
	if got.Date != "2019-09-10" {
		t.Errorf("date = %q; want 2019-09-10", got.Date)
	}
	if got.Publisher != "Scholastic" {
		t.Errorf("publisher = %q; want Scholastic", got.Publisher)
	}
	if got.Language != "eng" {
		t.Errorf("language = %q; want eng", got.Language)
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (no volume in title)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsVolumeFromTitle pins the volume read from
// title text: 'Book 3' in the title asserts volume 3.
func TestDeriveSourceReleaseHintsVolumeFromTitle(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (from 'Book 3' in title)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsVolumeFromRawPart pins the volume read from
// the raw `part` tag when `track` is present (track has precedence in
// tagPrecedence, so `part=Volume 3` with `track=1/12` would otherwise be
// lost).
func TestDeriveSourceReleaseHintsVolumeFromRawPart(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldSeriesPart: {
				Values: []string{"1"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{
					"track": "1/12",
					"part":  "Volume 3",
				},
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (from 'Volume 3' in raw part tag)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsConflictingPartValues pins the conflict
// rule: conflicting volume-style part values across files yield NO
// assertion (volume = 0).
func TestDeriveSourceReleaseHintsConflictingPartValues(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{
					"part": "Volume 3",
				},
			},
			{
				File: "02.m4b",
				Tags: map[string]string{
					"part": "Volume 4",
				},
			},
		},
		FilesTotal:  2,
		FilesProbed: 2,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (conflicting part values yield none)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsIncompleteSnapshotOmitsClaims pins that an
// incomplete snapshot carries no claims: all fields are zero/empty.
func TestDeriveSourceReleaseHintsIncompleteSnapshotOmitsClaims(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldNarrator: {
				Values: []string{"Someone"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
			audio.FieldDate: {
				Values: []string{"2020-01-01"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		DurationSeconds: 3600,
		FilesTotal:      2,
		FilesProbed:     1, // Incomplete: not all files probed
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Narrators != nil {
		t.Errorf("narrators = %v; want nil (incomplete snapshot)", got.Narrators)
	}
	if got.RuntimeMs != 0 {
		t.Errorf("runtime_ms = %d; want 0 (incomplete snapshot)", got.RuntimeMs)
	}
	if got.Date != "" {
		t.Errorf("date = %q; want empty (incomplete snapshot)", got.Date)
	}
}

// TestDeriveSourceReleaseHintsBareNumberIsNeverVolume pins that a bare
// number in a part tag is NEVER a volume assertion.
func TestDeriveSourceReleaseHintsBareNumberIsNeverVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{
					"part": "3",
				},
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (bare number is never a volume)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsNilSnapshot pins the nil guard.
func TestDeriveSourceReleaseHintsNilSnapshot(t *testing.T) {
	got := deriveSourceReleaseHints(nil, "Fallback Title")
	if got != nil {
		t.Errorf("deriveSourceReleaseHints(nil, ...) = %+v; want nil", got)
	}
}

// TestDeriveSourceReleaseHintsFallbackTitleCarriesVolume pins the production
// path where the snapshot's title field carries no value but the book title
// (fallbackTitle) asserts the position: the volume must still be read from
// the fallback. attachSourceProjections calls deriveSourceReleaseHints with
// book.Title, so dropping this path would silently zero the volume for every
// such book.
func TestDeriveSourceReleaseHintsFallbackTitleCarriesVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema:      audio.SourceMetadataSchema,
		Fields:      map[string]audio.SourceField{},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "Warlock Book 3")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (fallback title asserts Book 3)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsNoClaimTitleValueDoesNotConflict pins that a
// retained title value with no position assertion (0) carries no claim and
// never conflicts with a positive one: only positive assertions are compared.
func TestDeriveSourceReleaseHintsNoClaimTitleValueDoesNotConflict(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Unabridged", "Warlock Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  2,
		FilesProbed: 2,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (no-claim value carries no claim, must not conflict)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsTitleAndRawPartConflict pins that when both
// title and raw part yield assertions and they CONFLICT, yield none.
func TestDeriveSourceReleaseHintsTitleAndRawPartConflict(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Book 5"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{
					"part": "Volume 3",
				},
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (title says 5, raw part says 3, conflict yields none)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsTitleAndRawPartAgree pins that when both
// title and raw part yield the same assertion, the volume is set.
func TestDeriveSourceReleaseHintsTitleAndRawPartAgree(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{
					"part": "Volume 3",
				},
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (title and raw part agree)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsWordFormVolume pins that word forms like
// "Book Three" are read as volume assertions.
func TestDeriveSourceReleaseHintsWordFormVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"The Hobbit Book Two"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 2 {
		t.Errorf("volume = %d; want 2 (from 'Book Two' in title)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsHashVolume pins that #N form is read as a
// volume assertion.
func TestDeriveSourceReleaseHintsHashVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Dune #4"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 4 {
		t.Errorf("volume = %d; want 4 (from '#4' in title)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsFourDigitYearNotVolume pins that a 4-digit
// number is a year, not a position.
func TestDeriveSourceReleaseHintsFourDigitYearNotVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Dune 2021"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (4-digit number is a year, not a position)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsRangeNotVolume pins that a range like
// "Books 1-3" reads no volume assertion.
func TestDeriveSourceReleaseHintsRangeNotVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Books 1-3 Collection"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (range 'Books 1-3' reads no volume)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsIncompleteSnapshotNoVolume pins that an
// incomplete snapshot carries NO volume claim: an unprobed file may hide a
// disagreeing title or part tag, so a partial pass publishes nothing.
func TestDeriveSourceReleaseHintsIncompleteSnapshotNoVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{"part": "Volume 3"},
			},
		},
		FilesTotal:  2,
		FilesProbed: 1, // Incomplete: one file unprobed
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (incomplete snapshot carries no volume claim)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsConflictingTitleValues pins the cross-file
// title-volume rule: a folder whose retained title values disagree ("Warlock
// Book 3" + "Warlock Book 4") carries no volume claim.
func TestDeriveSourceReleaseHintsConflictingTitleValues(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Book 3", "Warlock Book 4"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  2,
		FilesProbed: 2,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (conflicting title values yield none)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsTitleConflictSuppressesRawVolume pins that a
// title CONFLICT suppresses the raw-part fallback: titles "Book 4" + "Book 3"
// with part tags that both read Volume 3 publish NO volume. The titles
// contradict each other, so the raw tags are not one-volume evidence either —
// the pre-change code published 3 here.
func TestDeriveSourceReleaseHintsTitleConflictSuppressesRawVolume(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Book 4", "Warlock Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{"part": "Volume 3"},
			},
			{
				File: "02.m4b",
				Tags: map[string]string{"part": "Volume 3"},
			},
		},
		FilesTotal:  2,
		FilesProbed: 2,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (conflicting titles suppress the raw-part fallback)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsTruncatedTitleCarriesNoClaim pins the
// truncation rule: a TRUNCATED title field yields no title-derived claim,
// even when the fallback title asserts one — the retained values may
// contradict discarded ones, and the fallback describes the book, not the
// cut-short field. The sibling helpers (deriveSourceAuthors, narrators)
// suppress truncated values the same way. A raw-part assertion still
// applies.
func TestDeriveSourceReleaseHintsTruncatedTitleCarriesNoClaim(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values:    []string{"Warlock Book 3"},
				Source:    audio.SourceEmbedded,
				Status:    audio.StatusPresent,
				Truncated: true,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	// The fallback title asserts Book 3, but the truncated field carries no
	// claim: the fallback must not stand in for a cut-short field.
	if got := deriveSourceReleaseHints(snap, "Warlock Book 3"); got == nil || got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (truncated title field carries no claim)", got.Volume)
	}

	// A raw-part assertion still applies on the same snapshot.
	snap.RawTags = []audio.SourceFileTags{
		{
			File: "01.m4b",
			Tags: map[string]string{"part": "Volume 3"},
		},
	}
	if got := deriveSourceReleaseHints(snap, ""); got == nil || got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (raw part tag still applies)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsRawConflictSuppressesTitleFallback pins that a
// raw-part CONFLICT suppresses the title fallback: title "Book 3" with part
// tags "Volume 3" + "Volume 4" publishes no volume.
func TestDeriveSourceReleaseHintsRawConflictSuppressesTitleFallback(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{"part": "Volume 3"},
			},
			{
				File: "02.m4b",
				Tags: map[string]string{"part": "Volume 4"},
			},
		},
		FilesTotal:  2,
		FilesProbed: 2,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (raw conflict suppresses the title fallback)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsNonVolumePartNoAssertion pins the sentinel
// contract: raw tags with no volume-style `part` value ("Disc 1") yield no
// assertion (volume 0) — never a negative sentinel — and the title still
// falls back when it asserts one.
func TestDeriveSourceReleaseHintsNonVolumePartNoAssertion(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		RawTags: []audio.SourceFileTags{
			{
				File: "01.m4b",
				Tags: map[string]string{"part": "Disc 1"},
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	// The title asserts 3; the non-volume part tag carries no claim, so the
	// title stands.
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (non-volume part tag carries no claim)", got.Volume)
	}
	// Same snapshot without the title: no assertion anywhere means 0, not a
	// sentinel.
	snap.Fields = map[string]audio.SourceField{}
	got = deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 0 {
		t.Errorf("volume = %d; want 0 (no assertion anywhere)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsColonSegmentNotScanned pins that the colon
// segment is NOT scanned for position.
func TestDeriveSourceReleaseHintsColonSegmentNotScanned(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Tigress 3: 24 Hours to Escape"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	// The "3" before the colon is in the first segment, so it should be
	// read. The "24" after the colon is not scanned.
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (from '3' before colon)", got.Volume)
	}
}

// TestDeriveSourceReleaseHintsLastAssertionWins pins that scanning
// right-to-left means the LAST assertion wins.
func TestDeriveSourceReleaseHintsLastAssertionWins(t *testing.T) {
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema,
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {
				Values: []string{"Warlock, Book 3"},
				Source: audio.SourceEmbedded,
				Status: audio.StatusPresent,
			},
		},
		FilesTotal:  1,
		FilesProbed: 1,
	}

	got := deriveSourceReleaseHints(snap, "")
	if got == nil {
		t.Fatal("deriveSourceReleaseHints returned nil")
	}
	if got.Volume != 3 {
		t.Errorf("volume = %d; want 3 (last assertion wins: 'Book 3')", got.Volume)
	}
}

// TestListBooksPendingMetadataQueryFailureLeavesNil pins
// attachSourceProjections' best-effort contract: a query failure (here: the
// metadata table is absent) is logged and leaves every book's source_asin
// nil — it never fails the list.
func TestListBooksPendingMetadataQueryFailureLeavesNil(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.svc.DB.Exec(
		"INSERT INTO books (id, title, status) VALUES (1, 'Book 1', 'pending')",
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := h.svc.DB.Exec("DROP TABLE book_source_metadata"); err != nil {
		t.Fatalf("drop metadata table: %v", err)
	}

	w := httptest.NewRecorder()
	h.ListBooks(w, httptest.NewRequest("GET", "/api/books?status=pending", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp ListBooksResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Books) != 1 {
		t.Fatalf("books = %d; want 1", len(resp.Books))
	}
	if resp.Books[0].SourceASIN != nil {
		t.Errorf("query failure must leave source_asin nil; got %+v", resp.Books[0].SourceASIN)
	}
}
