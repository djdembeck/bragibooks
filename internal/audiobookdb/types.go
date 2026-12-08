package audiobookdb

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Book represents an audiobookdb book entity.
type Book struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	// Subtitle and Disambiguation feed the snapshot's subtitle capture with
	// the engine's own book-fallback, disambiguation-last precedence (the
	// selected release's own subtitle wins; see captureSnapshot).
	Subtitle              *string `json:"subtitle"`
	Disambiguation        *string `json:"disambiguation"`
	Type                  *string `json:"type"`
	OriginallyPublishedAt *string `json:"originallyPublishedAt"`
	// MatchedReleaseId names the release the catalog resolved from the
	// requested ASIN (the by-ASIN endpoint's answer to "which edition is
	// this file"). The Match page selects it instead of the book's first
	// release. Empty when the record carries no single release.
	MatchedReleaseID string `json:"matchedReleaseId"`
	// CoverImage is the cover the catalog selected for the record; Images
	// carries every image, so the proxy keeps the selection as sent.
	CoverImage *Image `json:"coverImage"`
	// Copyright is the record's copyright year. The counts describe the
	// book's releases, upcoming ones included.
	Copyright            *int                 `json:"copyright"`
	CreatedAt            *string              `json:"createdAt"`
	UpdatedAt            *string              `json:"updatedAt"`
	EditToken            string               `json:"editToken"`
	ReleaseCount         int                  `json:"releaseCount"`
	UpcomingReleaseCount int                  `json:"upcomingReleaseCount"`
	Images               []Image              `json:"images"`
	People               []PersonRoleRelation `json:"people"`
	// Releases is a full release summary per edition (date, duration,
	// cover, language, publishers, credits), not just {id, title}.
	Releases []ReleaseSummary   `json:"releases"`
	Series   []BookInSeries     `json:"series"`
	External []ExternalRelation `json:"external"`
	Genres   []IdTitle          `json:"genres"`
	Tags     []IdTitle          `json:"tags"`
}

// Release represents an audiobookdb release entity.
type Release struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Book is the release's book backref; the catalog fills it when the
	// include asks for `book` (the proxy's default include does).
	Book *BookRef `json:"book"`
	// Description and Disambiguation are the release-level strings the
	// catalog sends alongside the title; EditToken is its optimistic
	// concurrency token, as on the book.
	Description    *string `json:"description"`
	Disambiguation *string `json:"disambiguation"`
	EditToken      string  `json:"editToken"`
	// Subtitle is the release's own subtitle; it wins over the book-level
	// value in the snapshot's subtitle capture (the engine's documented
	// release-first precedence).
	Subtitle         string               `json:"subtitle"`
	Duration         string               `json:"duration"`
	RuntimeLengthMs  int                  `json:"runtimeLengthMs"`
	RuntimeLengthSec int                  `json:"runtimeLengthSec"`
	ISBN             *string              `json:"isbn"`
	ReleaseDate      *string              `json:"releaseDate"`
	ChapterDetail    *ChapterDetail       `json:"chapterDetail"`
	People           []PersonRoleRelation `json:"people"`
	// Upstream sends publisher credits as a `publishers` array ordered by
	// position; the singular `publisher` key is always null.
	Publishers []Publisher `json:"publishers"`
	// Upstream sends the release language as a name-only reference
	// ({"name":"English"}), not the {id,title} shape used by genres,
	// tags, and series.
	Language NameRef `json:"language"`
	// External carries the release's own external relations (Audible,
	// Goodreads, ...). Every production AudiobookDB Audible link is
	// release-scoped: the book's `external` array is empty for them, so
	// the release is where the ASIN lives.
	External []ExternalRelation `json:"external"`
	Images   []Image            `json:"images"`
}

// PublisherName renders the release's publisher credits as the single
// string the catalog stores and the Match UI displays. Multiple credited
// publishers keep their upstream (position) order, joined with ", ".
func (r *Release) PublisherName() string {
	if r == nil {
		return ""
	}
	names := make([]string, 0, len(r.Publishers))
	for _, p := range r.Publishers {
		if name := strings.TrimSpace(p.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// ChapterDetail wraps the chapters array on a release.
type ChapterDetail struct {
	Chapters []Chapter `json:"chapters"`
}

// Chapter represents a single chapter within an audiobook release.
type Chapter struct {
	Title         string `json:"title"`
	Ordinal       int    `json:"ordinal"`
	StartOffsetMs int64  `json:"startOffsetMs"`
	LengthMs      int64  `json:"lengthMs"`
	LengthString  string `json:"lengthString"`
}

// PersonRoleRelation links a person to their role on a book or release.
type PersonRoleRelation struct {
	Role   RoleRef   `json:"role"`
	Person PersonRef `json:"person"`
}

// RoleRef identifies a role by name (e.g. "Author", "Narrator").
type RoleRef struct {
	Name string `json:"name"`
}

// PersonRef identifies a person by name and audiobookdb ID.
type PersonRef struct {
	Name string `json:"name"`
	ID   string `json:"id"`
	// Roles is the person's credit cross-reference, present on book-detail
	// people: each entry names the role held and the book it was held on.
	// An explicit empty list means no credits; an absent key means the
	// relation was not expanded, so omitzero keeps that difference.
	Roles []PersonCredit `json:"roles,omitzero"`
}

// PersonCredit is one entry in a person's roles cross-reference.
type PersonCredit struct {
	Role RoleRef  `json:"role"`
	Book *BookRef `json:"book,omitempty"`
}

// Image represents a cover image or other media asset.
//
// URL is the content-addressed base key: fetching it alone returns 404. A
// derivative is fetched by appending a size suffix (`/small.jpg` 192px,
// `/medium.jpg` 384px, `/large.jpg` 768px, `/detail.jpg` 1200px, each also
// `.webp`). SourceUrl is the full-resolution original when the catalog
// carries one; it is empty when the record has no original.
type Image struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SourceURL string `json:"sourceUrl,omitempty"`
	Blurdata  string `json:"blurdata,omitempty"`
}

// IdTitle is a lightweight reference with an ID and title.
type IdTitle struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// BookRef is the compact book reference the catalog embeds: id and title on
// a release's `book` backref, plus the cover images inside a person's role
// cross-reference. Images is omitted when the reference carries none, but
// an explicit empty array stays an array.
type BookRef struct {
	ID     string  `json:"id"`
	Title  string  `json:"title"`
	Images []Image `json:"images,omitzero"`
}

// ReleaseSummary is a release as a book detail's releases array carries it.
// The catalog sends the full release card there, not {id, title}: a consumer
// can read the date, duration, cover, language, publishers, and credits
// without a second fetch.
type ReleaseSummary struct {
	ID             string               `json:"id"`
	Title          string               `json:"title"`
	Subtitle       string               `json:"subtitle"`
	Disambiguation *string              `json:"disambiguation"`
	ReleaseDate    *string              `json:"releaseDate"`
	Duration       string               `json:"duration"`
	ISBN           *string              `json:"isbn"`
	Language       NameRef              `json:"language"`
	Publishers     []Publisher          `json:"publishers"`
	People         []PersonRoleRelation `json:"people"`
	Images         []Image              `json:"images"`
}

// Publisher is one publisher credit on a release. Upstream orders credits
// by Position and repeats the display string in CreditedName.
type Publisher struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Position     flexInt `json:"position"`
	CreditedName string  `json:"creditedName"`
}

// NameRef is a name-only reference, used where upstream sends just a label
// (for example a release's language).
type NameRef struct {
	Name string `json:"name"`
}

// BookInSeries indicates a book's position within a series. Upstream
// sends Position as either a plain integer or an object
// ({"value":"1","label":"1",...}) depending on the record; a box set or
// omnibus carries a range instead ("1-4"), which has no single integer
// position and decodes as 0.
type BookInSeries struct {
	SeriesId string  `json:"seriesId"`
	Position flexInt `json:"position"`
}

// flexInt accepts a JSON number or an object whose "value"/"label" field is
// a number or string-encoded number, as upstream series positions vary. A
// position that is not a plain integer (a "1-4" range, a null, an
// unexpected shape) decodes as 0: one odd series record must not fail the
// enclosing book.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	*f = 0
	// A bare number or string position.
	var flat flexText
	if err := json.Unmarshal(data, &flat); err == nil && flat != "" {
		if n, ok := flexIntOf(flat); ok {
			*f = n
		}
		return nil
	}
	// An object position: {"value":"1","label":"1","kind":"range",...}.
	var obj struct {
		Value flexText `json:"value"`
		Label flexText `json:"label"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	// value wins over label, but an unparseable value falls through to the
	// label ({"value":1.0,"label":"1"}) rather than pinning the position to
	// the zero fallback.
	for _, cand := range []flexText{obj.Value, obj.Label} {
		if cand == "" {
			continue
		}
		if n, ok := flexIntOf(cand); ok {
			*f = n
			return nil
		}
	}
	return nil
}

// flexText keeps a JSON string or number as its literal text; any other
// JSON value (object, array, bool, null) decodes as empty.
type flexText string

func (t *flexText) UnmarshalJSON(data []byte) error {
	*t = ""
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*t = flexText(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err == nil {
		*t = flexText(n)
		return nil
	}
	return nil
}

// flexIntOf parses a plain integer. The bool is false when the text is not
// an integer (e.g. the "1-4" range of a box set, or a fractional 1.0).
func flexIntOf(t flexText) (flexInt, bool) {
	n, err := strconv.Atoi(string(t))
	if err != nil {
		return 0, false
	}
	return flexInt(n), true
}

// ExternalCategory describes the external resource a relation points at and
// the catalog's matching rules for identifiers attached to each entity kind.
type ExternalCategory struct {
	Title              string `json:"title"`
	URL                string `json:"url"`
	AllowedOnBook      bool   `json:"allowedOnBook"`
	AllowedOnPerson    bool   `json:"allowedOnPerson"`
	AllowedOnRelease   bool   `json:"allowedOnRelease"`
	AllowedOnSeries    bool   `json:"allowedOnSeries"`
	AllowedOnPublisher bool   `json:"allowedOnPublisher"`
	Icon               string `json:"icon"`
	Regex              string `json:"regex"`
	SuffixForPerson    string `json:"suffixForPerson"`
	SuffixForRelease   string `json:"suffixForRelease"`
	SuffixForSeries    string `json:"suffixForSeries"`
	ItemKind           string `json:"itemKind"`
}

// ExternalRelation links to an external resource (Goodreads, Audible, ...).
// The identifier rides in two shapes: a flat `id` (with `type` naming the
// resource) for the classic links, or an `itemId` under a `category` for the
// release-scoped Audible links the catalog sends today.
type ExternalRelation struct {
	Type     string           `json:"type"`
	ID       string           `json:"id"`
	URL      string           `json:"url"`
	ItemID   string           `json:"itemId"`
	Category ExternalCategory `json:"category"`
}

// SearchResponse wraps the paginated search results.
type SearchResponse struct {
	Results []SearchHit `json:"results"`
}

// SearchHit is a single result row from a search query.
type SearchHit struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}
