package audiobookdb

import (
	"encoding/json"
	"testing"
)

// TestReleaseDecodesLanguageAndPublishers is the repro+regression for
// issues #519 and #552: upstream sends a release language as a name-only
// reference and publisher credits as a `publishers` array with the
// singular `publisher` key null. Binding the language to a {id,title}
// struct or the publisher to the singular key decoded both as empty, so
// the Match page rendered "Language Unavailable"/"Publisher Unavailable"
// for releases that carry them.
func TestReleaseDecodesLanguageAndPublishers(t *testing.T) {
	// Trimmed from GET https://audiobookdb.org/api/releases/Bq93nTyJUUbd
	// with include=...,language,people,publishers.
	payload := []byte(`{
		"id": "Bq93nTyJUUbd",
		"title": "Accidental Astronaut 2",
		"publisher": null,
		"publishers": [{"id": "jwN6LnzQi4kQ", "name": "Podium Audio", "position": 0, "creditedName": "Podium Audio"}],
		"language": {"name": "English"}
	}`)

	var release Release
	if err := json.Unmarshal(payload, &release); err != nil {
		t.Fatalf("unmarshal release: %v", err)
	}
	if release.Language.Name != "English" {
		t.Errorf("language = %q; want English", release.Language.Name)
	}
	if got := release.PublisherName(); got != "Podium Audio" {
		t.Errorf("publisher = %q; want Podium Audio", got)
	}
}

// TestReleasePublisherName covers the display string built from the
// publishers array: upstream order is kept, blank entries are skipped, and
// multiple credited publishers are joined.
func TestReleasePublisherName(t *testing.T) {
	tests := []struct {
		name       string
		publishers []IdName
		want       string
	}{
		{name: "none", publishers: nil, want: ""},
		{name: "single", publishers: []IdName{{Name: "Podium Audio"}}, want: "Podium Audio"},
		{name: "blank entries skipped", publishers: []IdName{{Name: "  "}, {Name: "Podium Audio"}}, want: "Podium Audio"},
		{name: "multiple keep order", publishers: []IdName{{Name: "Podium Audio"}, {Name: "Second Press"}}, want: "Podium Audio, Second Press"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			release := &Release{Publishers: tc.publishers}
			if got := release.PublisherName(); got != tc.want {
				t.Errorf("PublisherName() = %q; want %q", got, tc.want)
			}
		})
	}
	var nilRelease *Release
	if got := nilRelease.PublisherName(); got != "" {
		t.Errorf("nil release PublisherName() = %q; want empty", got)
	}
}

// TestBookDecodesRangedSeriesPosition is the repro+regression for issue
// #528: a box-set/omnibus position arrives as a range object
// ({"value":"1-4","label":"1–4","kind":"range"}), which failed the whole
// Book decode and made every book fetch for that title a 502.
func TestBookDecodesRangedSeriesPosition(t *testing.T) {
	// Trimmed from GET https://audiobookdb.org/api/books/BWFkk3Vb9N83
	// with include=series.
	payload := []byte(`{
		"id": "BWFkk3Vb9N83",
		"title": "A Winter's Promise",
		"series": [
			{
				"ordinal": "1",
				"position": {
					"value": "1-4",
					"label": "1–4",
					"sortKey": 1,
					"kind": "range",
					"status": "complete",
					"spans": [{"start": 1, "end": 4}]
				},
				"series": {"id": "zVngdUDXgHNN", "title": "The Mirror Visitor Quartet"}
			}
		]
	}`)

	var book Book
	if err := json.Unmarshal(payload, &book); err != nil {
		t.Fatalf("unmarshal book: %v", err)
	}
	if book.Title != "A Winter's Promise" {
		t.Errorf("title = %q; want A Winter's Promise", book.Title)
	}
	if len(book.Series) != 1 {
		t.Fatalf("series entries = %d; want 1", len(book.Series))
	}
	if got := book.Series[0].Position; got != 0 {
		t.Errorf("ranged position = %d; want 0", got)
	}
}

// TestFlexIntDecodesUpstreamPositionForms covers the position shapes
// upstream sends: a bare number, a numeric/string scalar, and an object
// carrying value/label. A shape that is not a plain integer keeps 0
// instead of failing the enclosing decode.
func TestFlexIntDecodesUpstreamPositionForms(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want flexInt
	}{
		{"number", `3`, 3},
		{"string", `"3"`, 3},
		{"object value", `{"value":"3","label":"3"}`, 3},
		{"object numeric value", `{"value":3,"label":3}`, 3},
		{"object label only", `{"label":"7"}`, 7},
		{"fractional value integer label", `{"value":1.0,"label":"1"}`, 1},
		{"fractional value only", `{"value":1.5,"label":"1.5"}`, 0},
		{"range", `{"value":"1-4","label":"1–4","kind":"range"}`, 0},
		{"string range", `"1-4"`, 0},
		{"missing", `{}`, 0},
		{"null", `null`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got flexInt
			if err := json.Unmarshal([]byte(tc.in), &got); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("position = %d; want %d", got, tc.want)
			}
		})
	}
}

// TestBookDecodesMatchedReleaseID pins the by-ASIN endpoint's edition
// answer: the release the catalog resolved from the requested ASIN rides
// in `matchedReleaseId`. Bragi dropped the field, so a two-release book
// saved releases[0] instead of the edition the file is.
func TestBookDecodesMatchedReleaseID(t *testing.T) {
	payload := []byte(`{
		"id": "wxwi3QxXeGqF",
		"title": "Gears & Girls",
		"matchedReleaseId": "gzbPTrJ3trHy",
		"releases": [
			{"id": "BfexmzQ4Rzqb", "title": "Gears & Girls"},
			{"id": "gzbPTrJ3trHy", "title": "Gears & Girls, Book 3"}
		]
	}`)

	var book Book
	if err := json.Unmarshal(payload, &book); err != nil {
		t.Fatalf("unmarshal book: %v", err)
	}
	if book.MatchedReleaseID != "gzbPTrJ3trHy" {
		t.Errorf("matchedReleaseId = %q; want gzbPTrJ3trHy", book.MatchedReleaseID)
	}
}

// TestBookDetailKeepsSeriesName is the repro+regression for issue #627:
// the book detail endpoint nests the series relation under each entry as
// `series: {id, title}` (with the position as an object), while
// BookInSeries bound only the search-hit `seriesId` key. The decoder
// dropped the name and id, so the proxied book carried a nameless series
// entry, Match's buildUpdate omitted `series`, and the save left
// books.series empty.
func TestBookDetailKeepsSeriesName(t *testing.T) {
	// Trimmed from GET https://audiobookdb.org/api/books/4RJ43LtxwMDW
	// with include=series.
	payload := []byte(`{
		"id": "4RJ43LtxwMDW",
		"title": "Suburban Warlock",
		"series": [
			{
				"ordinal": "1",
				"position": {"value": "1", "label": "1", "kind": "point"},
				"series": {"id": "9QdigmA3N7wp", "title": "Suburban Warlock"}
			}
		]
	}`)

	var book Book
	if err := json.Unmarshal(payload, &book); err != nil {
		t.Fatalf("unmarshal book: %v", err)
	}
	if len(book.Series) != 1 {
		t.Fatalf("series entries = %d; want 1", len(book.Series))
	}
	if got := book.Series[0].Position; got != 1 {
		t.Errorf("position = %d; want 1", got)
	}

	// The proxy re-marshals Book and the Match page reads the name from
	// that payload, so the nested relation must survive the round trip.
	raw, err := json.Marshal(book)
	if err != nil {
		t.Fatalf("marshal book: %v", err)
	}
	var proxied struct {
		Series []map[string]json.RawMessage `json:"series"`
	}
	if err := json.Unmarshal(raw, &proxied); err != nil {
		t.Fatalf("unmarshal proxied book: %v", err)
	}
	if len(proxied.Series) != 1 {
		t.Fatalf("proxied series entries = %d; want 1", len(proxied.Series))
	}
	var relation IdTitle
	if err := json.Unmarshal(proxied.Series[0]["series"], &relation); err != nil {
		t.Fatalf("proxied series relation: %v; got %s", err, string(raw))
	}
	if relation.ID != "9QdigmA3N7wp" || relation.Title != "Suburban Warlock" {
		t.Errorf("proxied series relation = %+v; want {9QdigmA3N7wp Suburban Warlock}", relation)
	}
}

// TestBookDetailRangeKeepsNameWithoutPosition pins the ranged case after
// #627: flexInt decodes a range ("1-4") as 0 because it has no single
// position. With the nested title now preserved, re-marshalling a 0 would
// make the Match page render and save a fabricated "Name #0". The proxy
// must omit the position and keep the name.
func TestBookDetailRangeKeepsNameWithoutPosition(t *testing.T) {
	// Trimmed from GET https://audiobookdb.org/api/books/BWFkk3Vb9N83
	// with include=series.
	payload := []byte(`{
		"id": "BWFkk3Vb9N83",
		"title": "A Winter's Promise",
		"series": [
			{
				"ordinal": "1",
				"position": {"value": "1-4", "label": "1–4", "kind": "range"},
				"series": {"id": "zVngdUDXgHNN", "title": "The Mirror Visitor Quartet"}
			}
		]
	}`)

	var book Book
	if err := json.Unmarshal(payload, &book); err != nil {
		t.Fatalf("unmarshal book: %v", err)
	}

	raw, err := json.Marshal(book)
	if err != nil {
		t.Fatalf("marshal book: %v", err)
	}
	var proxied struct {
		Series []map[string]json.RawMessage `json:"series"`
	}
	if err := json.Unmarshal(raw, &proxied); err != nil {
		t.Fatalf("unmarshal proxied book: %v", err)
	}
	if len(proxied.Series) != 1 {
		t.Fatalf("proxied series entries = %d; want 1", len(proxied.Series))
	}
	if position, ok := proxied.Series[0]["position"]; ok {
		t.Errorf("proxied ranged position = %s; want omitted (a range has no single position)", position)
	}
	var relation IdTitle
	if err := json.Unmarshal(proxied.Series[0]["series"], &relation); err != nil {
		t.Fatalf("proxied series relation: %v; got %s", err, string(raw))
	}
	if relation.Title != "The Mirror Visitor Quartet" {
		t.Errorf("proxied series title = %q; want The Mirror Visitor Quartet", relation.Title)
	}
}

// TestBookDetailKeepsExplicitZeroPosition pins the other half of the
// ranged fix: an explicit 0 is a parsed position (a prequel), not the
// fallback for a range, so the proxy must emit it. Only an absent or
// unparseable position is omitted.
func TestBookDetailKeepsExplicitZeroPosition(t *testing.T) {
	payload := []byte(`{
		"id": "zeroPos",
		"title": "Prequel",
		"series": [
			{
				"ordinal": "0",
				"position": 0,
				"series": {"id": "s0", "title": "Prequel Series"}
			}
		]
	}`)

	var book Book
	if err := json.Unmarshal(payload, &book); err != nil {
		t.Fatalf("unmarshal book: %v", err)
	}
	raw, err := json.Marshal(book)
	if err != nil {
		t.Fatalf("marshal book: %v", err)
	}
	var proxied struct {
		Series []struct {
			Position *flexInt `json:"position"`
			Series   *IdTitle `json:"series"`
		} `json:"series"`
	}
	if err := json.Unmarshal(raw, &proxied); err != nil {
		t.Fatalf("unmarshal proxied book: %v", err)
	}
	if len(proxied.Series) != 1 {
		t.Fatalf("proxied series entries = %d; want 1", len(proxied.Series))
	}
	if proxied.Series[0].Position == nil {
		t.Fatalf("proxied position = nil; want explicit 0; got %s", string(raw))
	}
	if got := *proxied.Series[0].Position; got != 0 {
		t.Errorf("proxied position = %d; want 0", got)
	}
	if proxied.Series[0].Series == nil || proxied.Series[0].Series.Title != "Prequel Series" {
		t.Errorf("proxied series relation = %+v; want title Prequel Series", proxied.Series[0].Series)
	}
}

// TestReleaseDecodesExternal pins the release-scoped Audible link: the
// relation carries the identifier in `itemId` under an `Audible` category,
// and the book's own `external` array is empty for these records.
func TestReleaseDecodesExternal(t *testing.T) {
	payload := []byte(`{
		"id": "gzbPTrJ3trHy",
		"title": "Gears & Girls, Book 3",
		"external": [
			{
				"id": "GKgA3gWCABNx",
				"itemId": "B0HM1TJ6L1",
				"category": {"title": "Audible", "url": "https://www.audible.com"}
			}
		]
	}`)

	var release Release
	if err := json.Unmarshal(payload, &release); err != nil {
		t.Fatalf("unmarshal release: %v", err)
	}
	if len(release.External) != 1 {
		t.Fatalf("external entries = %d; want 1", len(release.External))
	}
	if release.External[0].ID != "GKgA3gWCABNx" {
		t.Errorf("relation id = %q; want GKgA3gWCABNx", release.External[0].ID)
	}
	if release.External[0].ItemID != "B0HM1TJ6L1" {
		t.Errorf("itemId = %q; want B0HM1TJ6L1", release.External[0].ItemID)
	}
	if release.External[0].Category.Title != "Audible" {
		t.Errorf("category = %q; want Audible", release.External[0].Category.Title)
	}
}
