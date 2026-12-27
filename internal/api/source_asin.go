package api

import (
	"database/sql"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/models"
)

// sourceASINPattern is the canonical Audible ASIN form after
// normalization: uppercase, 11 characters.
var sourceASINPattern = regexp.MustCompile(`^B[A-Z0-9]{9}$`)

// sourceMetadataComplete reports whether the snapshot is a clean,
// complete extraction pass: current schema, no truncation, and every
// discovered file probed. Only a complete snapshot may claim a field is
// genuinely missing from the source.
//
// The schema check is the conservative half of the upgrade contract: a
// schema-1 payload predates the snapshot Degraded flag, so its stat-failure
// rows decode with Degraded == false and files_total/files_probed == 0,
// which Complete() alone would accept. Rejecting every older schema makes
// those rows derive "unknown" until the book is reprocessed.
func sourceMetadataComplete(snap *audio.SourceMetadata) bool {
	return snap != nil && snap.Schema == audio.SourceMetadataSchema && snap.Complete()
}

// sourceTagMetadataComplete reports whether a snapshot supports Match's tag
// evidence. Schema 2 already contains every tag field; schema 3 adds only
// per-stream audio evidence. Future schemas remain unknown until re-probed.
func sourceTagMetadataComplete(snap *audio.SourceMetadata) bool {
	return snap != nil && snap.Schema >= 2 && snap.Schema <= audio.SourceMetadataSchema && snap.Complete()
}

// sourceAudioMetadataCurrent reports whether a stored snapshot carries the
// per-stream evidence required for codec and bitrate decisions.
func sourceAudioMetadataCurrent(snap *audio.SourceMetadata) bool {
	return snap != nil && snap.Schema == audio.SourceMetadataSchema && snap.Complete()
}

// deriveSourceASIN projects one parsed source metadata snapshot onto the
// narrow SourceASIN view. It never reads the books table and never
// mutates the snapshot.
func deriveSourceASIN(snap *audio.SourceMetadata) *models.SourceASIN {
	if snap == nil {
		return nil
	}
	complete := sourceMetadataComplete(snap)

	field, ok := snap.Fields[audio.FieldASIN]
	if !ok {
		if complete {
			return &models.SourceASIN{Status: models.SourceASINMissing}
		}
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	}

	switch field.Status {
	case audio.StatusError:
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	case audio.StatusMissing:
		if len(field.Values) == 0 {
			if complete {
				return &models.SourceASIN{Status: models.SourceASINMissing}
			}
			return &models.SourceASIN{Status: models.SourceASINUnknown}
		}
		// Missing status with values is a contradictory combination.
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	case audio.StatusPresent:
		return derivePresentSourceASIN(complete, &field)
	default:
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	}
}

// deriveSourceAuthors projects the source's author credits onto the narrow
// list view the Match selection uses to disambiguate same-title records.
// Nil means no complete author evidence (no row, incomplete pass, missing
// field, or a truncated credit list); it never reads the books table.
func deriveSourceAuthors(snap *audio.SourceMetadata) []string {
	if snap == nil || !sourceTagMetadataComplete(snap) {
		return nil
	}
	field, ok := snap.Fields[audio.FieldAuthor]
	if !ok || field.Status != audio.StatusPresent || field.Truncated {
		return nil
	}
	return splitCreditNames(distinctValues(field.Values))
}

// firstPartValue returns the first non-empty, trimmed value of a present
// field. A missing field, a non-present status, or an empty value list
// carries no claim and reports false, so a caller can fall back. Only the
// FIRST value is read: a multi-part source keeps its contradiction in the
// snapshot, but a search query names one title, one author, and one
// narrator.
func firstPartValue(snap *audio.SourceMetadata, key string) (string, bool) {
	field, ok := snap.Fields[key]
	if !ok || field.Status != audio.StatusPresent {
		return "", false
	}
	for _, value := range field.Values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed, true
		}
	}
	return "", false
}

// deriveCatalogSearchQuery composes one catalog-search string from the
// source's embedded title, author, and narrator: title first, then author,
// then narrator. It is a pure projection of the snapshot and never reads or
// writes the books table.
//
// A field joins the query only when it is present and carries a value; the
// first value of a multi-value field is used. Values deduplicate across
// parts case-insensitively, and an author or narrator that equals the title
// verbatim is dropped before adding (the title already names it, so
// repeating it weakens the query). When the source carries no title,
// fallbackTitle (the filename-derived title) stands in.
func deriveCatalogSearchQuery(snap *audio.SourceMetadata, fallbackTitle string) string {
	var title, author, narrator string
	var hasTitle, hasAuthor, hasNarrator bool
	if sourceTagMetadataComplete(snap) {
		title, hasTitle = firstPartValue(snap, audio.FieldTitle)
		author, hasAuthor = firstPartValue(snap, audio.FieldAuthor)
		narrator, hasNarrator = firstPartValue(snap, audio.FieldNarrator)
	}
	if !hasTitle {
		title = strings.TrimSpace(fallbackTitle)
		hasTitle = title != ""
	}

	parts := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	// add appends a part once: dedupe across parts case-insensitively, so a
	// credit that repeats an earlier part (including a credit equal to the
	// title, checked at the call sites) is named only once.
	add := func(value string) {
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if seen[key] {
			return
		}
		seen[key] = true
		parts = append(parts, value)
	}

	if hasTitle {
		add(title)
	}
	if hasAuthor && !strings.EqualFold(author, title) {
		add(author)
	}
	if hasNarrator && !strings.EqualFold(narrator, title) {
		add(narrator)
	}
	return strings.Join(parts, " ")
}

// explicitAuthorTagKeys are the raw tag keys that name an author without the
// shared "artist" alias. FieldAuthor accepts "artist" too (many files carry
// only that tag), but "artist" is shared with FieldNarrator and may name the
// narrator. Raw tags retain which key supplied a credit, so an explicit
// author key verifies the value while an artist-only tag does not.
var explicitAuthorTagKeys = []string{"album_artist", "author"}

// Commas can reverse a single name. The other credit separators cannot.
var multiAuthorSeparator = regexp.MustCompile(`(?i)[;&]|\band\b`)

// stripAudioExtension removes a trailing audio container extension from a
// filename-derived title, mirroring the frontend's filename fallback. A
// period elsewhere in the name ("Dr.", "Vol. 2") is not an extension and
// stays.
func stripAudioExtension(name string) string {
	trimmed := strings.TrimSpace(name)
	ext := filepath.Ext(trimmed)
	if ext == "" || !audioExtensions[strings.ToLower(ext)] {
		return trimmed
	}
	return strings.TrimSpace(strings.TrimSuffix(trimmed, ext))
}

// deriveCatalogDiscovery projects the clean automatic catalog-search seed:
// the embedded title with at most one reliable author credit, and never a
// narrator. It is a pure projection and never writes to the books table.
//
// The title is the first non-empty embedded title on a complete pass. A
// conflicting or truncated title field still keeps that first title, but
// its author is omitted because the title evidence is uncertain. When the
// source carries no embedded title, the basename-derived book title
// (fallbackTitle, with its audio extension stripped like the client's
// filename fallback) stands in so the seed matches the client. Nil means
// no complete seed (no row, incomplete pass, or no usable title).
func deriveCatalogDiscovery(snap *audio.SourceMetadata, fallbackTitle string) *models.CatalogDiscovery {
	if snap == nil || !sourceTagMetadataComplete(snap) {
		return nil
	}

	field, hasField := snap.Fields[audio.FieldTitle]
	title, hasEmbedded := firstPartValue(snap, audio.FieldTitle)
	titleUncertain := false
	if hasField && field.Status == audio.StatusPresent {
		if field.Truncated || len(distinctValues(field.Values)) > 1 {
			titleUncertain = true
		}
	}
	if !hasEmbedded {
		title = stripAudioExtension(fallbackTitle)
		if title == "" {
			return nil
		}
	}

	discovery := &models.CatalogDiscovery{Title: title}
	if titleUncertain {
		return discovery
	}
	if author := deriveCatalogDiscoveryAuthor(snap, title); author != "" {
		discovery.Author = author
	}
	return discovery
}

// deriveCatalogDiscoveryAuthor returns the source's author credit when the
// complete snapshot carries exactly one distinct non-empty untruncated
// author value, it does not repeat the title, and it is not merely the
// shared "artist" narrator alias. The raw spelling is preserved ("Tolkien,
// J.R.R." stays one reversed credit; source_authors keeps its separate
// comma-splitting contract). Empty means no reliable author.
func deriveCatalogDiscoveryAuthor(snap *audio.SourceMetadata, title string) string {
	field, ok := snap.Fields[audio.FieldAuthor]
	if !ok || field.Status != audio.StatusPresent || field.Truncated {
		return ""
	}
	values := distinctValues(field.Values)
	if len(values) != 1 {
		return ""
	}
	author := values[0]
	if author == "" || strings.EqualFold(author, title) || multiAuthorSeparator.MatchString(author) {
		return ""
	}
	if authorFromSharedArtistAlias(snap, author) {
		return ""
	}
	return author
}

// authorFromSharedArtistAlias reports whether the candidate author is known
// only from the shared "artist" tag and no raw tag verifies it with an
// explicit author key (album_artist/author). A snapshot without raw tags
// carries no contradicting provenance and keeps its author field. An
// explicit author key keeps the credit even when the same person also
// narrates.
func authorFromSharedArtistAlias(snap *audio.SourceMetadata, author string) bool {
	if len(snap.RawTags) == 0 {
		return false
	}
	explicitAuthor := false
	artistAlias := false
	for _, raw := range snap.RawTags {
		for _, key := range explicitAuthorTagKeys {
			if value, ok := raw.Tags[key]; ok && strings.EqualFold(strings.TrimSpace(value), author) {
				explicitAuthor = true
			}
		}
		if value, ok := raw.Tags["artist"]; ok && strings.EqualFold(strings.TrimSpace(value), author) {
			artistAlias = true
		}
	}
	return artistAlias && !explicitAuthor
}

// splitCreditNames splits multi-credit tag values ("A, B", "A & B") into
// ordered, normalized, distinct names — the same split the evidence
// comparison runs, so a projection and a comparison agree on what the
// source's credits are.
func splitCreditNames(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range creditSeparator.Split(value, -1) {
			name := normalizeText(part)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// normalizeASINValues uppercases and trims each raw value, keeps only
// canonical ASINs, dedupes, and preserves first-seen order.
func normalizeASINValues(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		v = strings.ToUpper(strings.TrimSpace(v))
		if !sourceASINPattern.MatchString(v) || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// positionWords maps spelled-out position words to their numeric value.
// Only words used in book/volume/number markers are included.
var positionWords = map[string]int{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
}

// positionTokenPattern matches position tokens in title text: #N, book,
// volume, number, or 1-3 digit numbers.
var positionTokenPattern = regexp.MustCompile(`#[0-9]{1,3}|[a-z0-9]+`)

// volumeMarkerPattern matches explicit volume markers: book, volume, number.
var volumeMarkerPattern = regexp.MustCompile(`^(?:book|volume|number)$`)

// volumeStylePartPattern matches volume-style part values: explicit marker
// (Book/Volume/Number) + N or word form, or #N. A bare number is NEVER a
// volume.
var volumeStylePartPattern = regexp.MustCompile(`^(?:(?:book|volume|number)\s+(?:[0-9]{1,3}|[a-z]+)|#[0-9]{1,3})$`)

// rangePattern matches a range like "Books 1-3" or "1-3" after a marker.
var rangePattern = regexp.MustCompile(`^[0-9]+\s*[-–—]\s*[0-9]+$`)

// inlineRangePattern matches a number-dash-number range anywhere in text
// (unanchored), used to reject titles that assert a range of positions.
var inlineRangePattern = regexp.MustCompile(`[0-9]+\s*[-–—]\s*[0-9]+`)

// positionFromText reads ONE position from a title string, porting the
// client's positionFromText rules:
//   - The colon segment (": " split) is NOT scanned.
//   - Scan right-to-left so the LAST assertion wins.
//   - A WORD form (one..ten) needs its book/volume/number marker.
//   - A 4-digit number is a year, not a position.
//   - A range ("Books 1-3") reads none.
//   - A bare number is a position on its own.
//   - #N is read as one token.
func positionFromText(text string) int {
	if text == "" {
		return 0
	}
	// Trim leading separators, then split on ": " and use only the first
	// segment (the colon segment is not scanned).
	trimmed := strings.TrimLeft(text, " \t-–—:")
	segments := strings.SplitN(trimmed, ": ", 2)
	segment := strings.TrimSpace(segments[0])
	if segment == "" {
		return 0
	}

	lower := strings.ToLower(segment)

	// Check for ranges in the original text before tokenizing. A range
	// like "Books 1-3" or "1-3" should not yield a position.
	if inlineRangePattern.MatchString(lower) {
		return 0
	}

	tokens := positionTokenPattern.FindAllString(lower, -1)
	if len(tokens) == 0 {
		return 0
	}

	// Scan right to left: the last assertion wins.
	for i := len(tokens) - 1; i >= 0; i-- {
		token := tokens[i]

		// #N form
		if strings.HasPrefix(token, "#") {
			val, err := strconv.Atoi(token[1:])
			if err != nil || val < 1 || val > 999 {
				continue
			}
			return val
		}

		// Marker + next token (book/volume/number)
		if volumeMarkerPattern.MatchString(token) {
			if i+1 >= len(tokens) {
				return 0
			}
			next := tokens[i+1]
			// Numeric
			if val, err := strconv.Atoi(next); err == nil && val >= 1 && val <= 999 {
				return val
			}
			// Word form
			if v, ok := positionWords[next]; ok {
				return v
			}
			return 0
		}

		// Bare 1-3 digit number (not 4+ which is a year)
		if len(token) >= 1 && len(token) <= 3 {
			if val, err := strconv.Atoi(token); err == nil && val >= 1 && val <= 999 {
				return val
			}
		}
	}

	return 0
}

// volumeFromRawPart reads the volume assertion from a file's `part` tag
// value. The value must be volume-style (explicit marker + N or word form,
// or #N). A bare number is NEVER a volume.
func volumeFromRawPart(value string) int {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	if !volumeStylePartPattern.MatchString(strings.ToLower(trimmed)) {
		return 0
	}
	// Extract the numeric value from the volume-style pattern.
	lower := strings.ToLower(trimmed)

	// #N form
	if strings.HasPrefix(lower, "#") {
		val, err := strconv.Atoi(lower[1:])
		if err != nil || val < 1 || val > 999 {
			return 0
		}
		return val
	}

	// Marker + value: find the number or word after the marker.
	for _, marker := range []string{"book", "volume", "number"} {
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(lower[idx+len(marker):])
		// Check for range
		if rangePattern.MatchString(rest) {
			return 0
		}
		if val, err := strconv.Atoi(rest); err == nil && val >= 1 && val <= 999 {
			return val
		}
		if v, ok := positionWords[rest]; ok {
			return v
		}
		return 0
	}

	return 0
}

// collectVolumeAssertions collects all volume assertions from a snapshot's
// RawTags `part` values. Returns the single assertion if every file agrees.
// conflict reports whether the files DISAGREE (different volume-style part
// values): it distinguishes a conflict from missing evidence (no volume-style
// part values at all), so the caller can suppress the title fallback on a
// conflict while still falling back when the raw tags carry no claim. When
// no part value parses as a volume, the return is 0 with no conflict.
func collectVolumeAssertions(snap *audio.SourceMetadata) (volume int, conflict bool) {
	if snap == nil || len(snap.RawTags) == 0 {
		return 0, false
	}

	first := -1 // -1 = unset
	for _, rt := range snap.RawTags {
		partVal, ok := rt.Tags["part"]
		if !ok {
			continue
		}
		v := volumeFromRawPart(partVal)
		if v == 0 {
			continue
		}
		if first < 0 {
			first = v
		} else if first != v {
			// Conflict: different volume assertions across files.
			return 0, true
		}
	}
	if first < 0 {
		// No volume-style part value parsed: no assertion, no conflict.
		return 0, false
	}
	return first, false
}

// titleVolumeAssertions reads the volume assertions from a snapshot's title
// field values — every retained value, distinct first-seen order — and the
// fallback title when the field carries no value. It returns the shared
// assertion when every value agrees, or 0 when the values conflict or assert
// no position. A value with no position assertion (0) carries no claim and
// never conflicts: only positive assertions are compared. Conflict reports
// whether the retained title values DISAGREE: it distinguishes a conflict
// from missing evidence (no value asserts a position), so the caller can
// suppress the raw-tag fallback on a conflict while still falling back when
// the titles carry no claim. A TRUNCATED title field yields no claim and no
// conflict: its value list was cut short, so discarded values may
// contradict, and the fallback title — which describes the book, not a
// truncated field — must not stand in for it (the sibling helpers suppress
// truncated values the same way). Raw part-tag assertions still apply.
func titleVolumeAssertions(snap *audio.SourceMetadata, fallbackTitle string) (volume int, conflict bool) {
	if snap == nil {
		return positionFromText(fallbackTitle), false
	}
	titleField, ok := snap.Fields[audio.FieldTitle]
	if !ok || titleField.Status != audio.StatusPresent {
		// No title field (or a non-present status): no value, so the fallback
		// title stands in.
		return positionFromText(fallbackTitle), false
	}
	if titleField.Truncated {
		// A truncated title field still carries values, but the retained list
		// was cut short: discarded values may contradict, so the titles carry
		// no claim — not even the fallback title's.
		return 0, false
	}
	if len(titleField.Values) == 0 {
		// The field carries no value: the fallback title stands in.
		return positionFromText(fallbackTitle), false
	}
	first := 0
	for _, value := range distinctValues(titleField.Values) {
		v := positionFromText(value)
		if v <= 0 {
			continue
		}
		if first != 0 && first != v {
			// Conflict: the retained title values disagree.
			return 0, true
		}
		first = v
	}
	return first, false
}

// deriveSourceReleaseHints projects one parsed source metadata snapshot onto
// the release-hints view the client scorer uses to pick the closest catalog
// release. It is a pure projection: never writes to the books table; never
// feeds the save path. Nil means no complete evidence (no row, incomplete
// pass, or missing fields).
func deriveSourceReleaseHints(snap *audio.SourceMetadata, fallbackTitle string) *models.SourceReleaseHints {
	if snap == nil {
		return nil
	}

	complete := sourceTagMetadataComplete(snap)

	// Narrators: split credits like deriveSourceAuthors.
	var narrators []string
	if complete {
		field, ok := snap.Fields[audio.FieldNarrator]
		if ok && field.Status == audio.StatusPresent && !field.Truncated {
			narrators = splitCreditNames(distinctValues(field.Values))
			if len(narrators) == 0 {
				narrators = nil
			}
		}
	}

	// RuntimeMs: snap.DurationSeconds * 1000, 0 when unknown.
	var runtimeMs int64
	if complete && snap.DurationSeconds > 0 {
		runtimeMs = int64(snap.DurationSeconds * 1000)
	}

	// Date, Publisher, Language: firstPartValue for each.
	var date, publisher, language string
	if complete {
		date, _ = firstPartValue(snap, audio.FieldDate)
		publisher, _ = firstPartValue(snap, audio.FieldPublisher)
		language, _ = firstPartValue(snap, audio.FieldLanguage)
	}

	// Volume: read from the title values first, then from raw part tags.
	// An incomplete snapshot carries no volume claim at all (the same gate
	// the other fields use): a partial pass may have missed a file whose
	// title or part tag disagrees. A CONFLICT in either source suppresses
	// the other fallback — the source says the source is not one volume —
	// while a source with no assertion still lets the other stand. If title
	// and raw assertions disagree, yield none.
	var volume int
	if complete {
		titleVolume, titleConflict := titleVolumeAssertions(snap, fallbackTitle)
		rawVolume, rawConflict := collectVolumeAssertions(snap)

		if titleConflict || rawConflict {
			// One source's values contradict each other: no volume claim,
			// and the other source's fallback is suppressed with it.
			volume = 0
		} else if titleVolume > 0 && rawVolume > 0 {
			if titleVolume != rawVolume {
				// Conflict: yield none.
				volume = 0
			} else {
				volume = titleVolume
			}
		} else if titleVolume > 0 {
			volume = titleVolume
		} else if rawVolume > 0 {
			volume = rawVolume
		}
	}

	return &models.SourceReleaseHints{
		Narrators: narrators,
		RuntimeMs: runtimeMs,
		Date:      date,
		Publisher: publisher,
		Language:  language,
		Volume:    volume,
	}
}

func derivePresentSourceASIN(complete bool, field *audio.SourceField) *models.SourceASIN {
	normalized := normalizeASINValues(field.Values)
	if len(normalized) == 0 {
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	}

	if field.Truncated {
		// The per-field cap dropped at least one further distinct value, so
		// the true distinct count is unknown: never prefill, mark
		// truncation. A truncated-but-single value still degrades to
		// "unknown" on purpose — the dropped value may have been a
		// differing ASIN, and a retained-count of one is not evidence of
		// agreement.
		if len(normalized) > 1 {
			return &models.SourceASIN{Status: models.SourceASINAmbiguous, Count: len(normalized), CountTruncated: true}
		}
		return &models.SourceASIN{Status: models.SourceASINUnknown, CountTruncated: true}
	}

	if !complete {
		if len(normalized) > 1 {
			// The pass was incomplete, so the retained list cannot claim an
			// exact count even when it did not hit the per-field cap.
			return &models.SourceASIN{Status: models.SourceASINAmbiguous, Count: len(normalized), CountTruncated: true}
		}
		return &models.SourceASIN{Status: models.SourceASINUnknown}
	}

	if len(normalized) == 1 {
		source := field.Source
		if source != audio.SourceEmbedded && source != audio.SourceFilename {
			source = ""
		}
		return &models.SourceASIN{
			Status: models.SourceASINPresent,
			Value:  normalized[0],
			Count:  1,
			Source: source,
		}
	}
	return &models.SourceASIN{Status: models.SourceASINAmbiguous, Count: len(normalized)}
}

// attachASINRegion batch-loads the asin_region registry for the given set
// of ASINs and returns a map keyed by ASIN. A missing row is simply absent
// from the map (the caller leaves the projection unchanged). It keeps
// deriveSourceASIN pure: enrichment is a separate step so the pure
// projection stays testable.
func attachASINRegion(db *sql.DB, asins []string) map[string]asinRegionRow {
	out := make(map[string]asinRegionRow, len(asins))
	if len(asins) == 0 {
		return out
	}
	placeholders := make([]string, len(asins))
	args := make([]any, len(asins))
	for i, a := range asins {
		placeholders[i] = "?"
		args[i] = a
	}
	rows, err := db.Query(
		"SELECT asin, region, us_asin FROM asin_region WHERE asin IN ("+strings.Join(placeholders, ",")+")",
		args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r asinRegionRow
		if err := rows.Scan(&r.Asin, &r.Region, &r.UsAsin); err != nil {
			continue
		}
		out[r.Asin] = r
	}
	return out
}

// enrichSourceASINRegion applies the stored asin_region mapping to a
// source-ASIN projection: it sets USASIN and Region when a stored row
// exists for the projection's Value. A projection with no Value (or no
// stored row) is left unchanged.
func enrichSourceASINRegion(regions map[string]asinRegionRow, proj *models.SourceASIN) {
	if proj == nil || proj.Value == "" {
		return
	}
	if r, ok := regions[proj.Value]; ok {
		proj.USASIN = r.UsAsin
		proj.Region = r.Region
	}
}
