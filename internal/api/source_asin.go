package api

import (
	"regexp"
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
	return snap.Schema == audio.SourceMetadataSchema && snap.Complete()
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
	if snap == nil || !sourceMetadataComplete(snap) {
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

// deriveSourceTitleEvidence returns the source's TITLE alone, free of the
// author/narrator credits the composed catalog query appends. The Match
// page scores this title for containment (and reads its position), so the
// appended credits must stay OUT of the string that is scored: a hit that
// merely repeats an appended credit would otherwise win the containment
// score, and a correct longer-titled hit would be dragged below the
// threshold. When the source carries no embedded title, fallbackTitle (the
// filename-derived title) stands in.
func deriveSourceTitleEvidence(snap *audio.SourceMetadata, fallbackTitle string) string {
	var title string
	var hasTitle bool
	if snap != nil {
		title, hasTitle = firstPartValue(snap, audio.FieldTitle)
	}
	if !hasTitle {
		title = strings.TrimSpace(fallbackTitle)
	}
	return title
}

// deriveCatalogSearchQuery composes the catalog-search string from the
// source's title evidence (deriveSourceTitleEvidence) plus the author and
// narrator credits. The composed string drives catalog DISCOVERY; the
// page scores the source TITLE alone for containment, never this string.
//
// A field joins the query only when it is present and carries a value; the
// first value of a multi-value field is used. Values deduplicate across
// parts case-insensitively, and an author or narrator that equals the title
// verbatim is dropped before adding (the title already names it, so
// repeating it weakens the query).
func deriveCatalogSearchQuery(snap *audio.SourceMetadata, fallbackTitle string) string {
	var author, narrator string
	var hasAuthor, hasNarrator bool
	if snap != nil {
		author, hasAuthor = firstPartValue(snap, audio.FieldAuthor)
		narrator, hasNarrator = firstPartValue(snap, audio.FieldNarrator)
	}
	title := deriveSourceTitleEvidence(snap, fallbackTitle)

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

	// An empty title (no embedded title AND no fallback) contributes no
	// part; the page then falls back to the filename-derived title on its
	// own. A non-empty title is always present, so it joins first.
	if title != "" {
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
