package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/models"
)

// The Match page renders its Source details panel from a presentation
// report. The pending list can only state what the source itself says (the
// read status), because the catalog selection is chosen in the browser.
// The selection-scoped report is served by GetMatchEvidence.

// matchEvidenceBase returns a source-only report: it makes no claim about
// any catalog selection. Its empty selection can never match a loaded
// selection, so the UI cannot draw verification or comparison marks from
// it alone.
func matchEvidenceBase(sourceRead models.SourceRead) models.MatchEvidence {
	return models.MatchEvidence{
		SourceRead:  sourceRead,
		Selection:   models.MatchEvidenceSelection{BookID: ""},
		Origin:      models.MatchOriginTitle,
		Identifiers: []models.IdentifierEvidence{},
		Comparisons: map[string]models.FieldComparison{},
	}
}

// sourceReadForSnapshot maps extraction completeness onto the UI's read
// states. Schema 2 already carries every tag field used by Match; schema 3's
// additional per-stream evidence is required only for codec and bitrate
// decisions. Older schemas remain partial because they predate the snapshot
// completeness flags.
func sourceReadForSnapshot(snap *audio.SourceMetadata) models.SourceRead {
	if snap == nil {
		return models.SourceRead{Status: models.SourceReadNotRead}
	}
	if snap.Degraded {
		return models.SourceRead{Status: models.SourceReadFailed, Detail: degradedDetail(snap)}
	}
	if snap.Schema < 2 {
		return models.SourceRead{
			Status: models.SourceReadPartial,
			Detail: fmt.Sprintf("Source metadata was captured with schema %d; reprocess to refresh it.", snap.Schema),
		}
	}
	if snap.Schema < audio.SourceMetadataSchema {
		if !snap.Complete() {
			return models.SourceRead{Status: models.SourceReadPartial, Detail: incompleteDetail(snap)}
		}
		return models.SourceRead{
			Status: models.SourceReadPartial,
			Detail: fmt.Sprintf("Source metadata was captured with schema %d; reprocess to refresh codec and bitrate evidence.", snap.Schema),
		}
	}
	if snap.Schema > audio.SourceMetadataSchema {
		return models.SourceRead{
			Status: models.SourceReadPartial,
			Detail: fmt.Sprintf("Source metadata was captured with unsupported schema %d; reprocess to refresh it.", snap.Schema),
		}
	}
	if !snap.Complete() {
		return models.SourceRead{Status: models.SourceReadPartial, Detail: incompleteDetail(snap)}
	}
	return models.SourceRead{Status: models.SourceReadRead, Detail: "Embedded tags read from all source files."}
}

func degradedDetail(snap *audio.SourceMetadata) string {
	for _, key := range sourceFieldKeys {
		if field, ok := snap.Fields[key]; ok && field.Error != "" {
			return field.Error
		}
	}
	for _, file := range snap.Files {
		if file.Error != "" {
			return file.Error
		}
	}
	return "Source metadata extraction did not produce usable evidence."
}

func incompleteDetail(snap *audio.SourceMetadata) string {
	if snap.Truncated {
		return "Extraction stopped at an internal bound; not every source entry was read."
	}
	errored := 0
	for _, file := range snap.Files {
		if file.Error != "" {
			errored++
		}
	}
	unprobed := snap.FilesTotal - snap.FilesProbed
	if unprobed < 0 {
		unprobed = 0
	}
	return fmt.Sprintf("Extraction incomplete: %d errored, %d unprobed of %d files.", errored, unprobed, snap.FilesTotal)
}

// sourceFieldKeys is the comparison field order; it mirrors the UI's
// EvidenceField union (ASIN and the AudiobookDB IDs are identifiers, not
// compared fields).
var sourceFieldKeys = []string{
	audio.FieldTitle, audio.FieldAuthor, audio.FieldNarrator, audio.FieldDate,
	audio.FieldPublisher, audio.FieldLanguage,
}

var fieldProvenanceLabels = map[string]string{
	audio.FieldTitle:     "title",
	audio.FieldAuthor:    "author",
	audio.FieldNarrator:  "narrator",
	audio.FieldDate:      "date",
	audio.FieldPublisher: "publisher",
	audio.FieldLanguage:  "language",
}

func fieldProvenance(key string, field audio.SourceField) string {
	switch field.Source {
	case audio.SourceFilename:
		return "Source filename"
	case audio.SourceEmbedded:
		return "Embedded " + fieldProvenanceLabels[key] + " tag"
	}
	return "Source metadata"
}

// matchCatalog is the selected catalog record, fetched once per report.
// LookupErr is non-empty when a lookup failed; the report then stays
// truthful (nothing is verified or compared) instead of failing the
// request.
type matchCatalog struct {
	Book      *audiobookdb.Book
	Release   *audiobookdb.Release
	LookupErr string
}

func (c *matchCatalog) usable() bool {
	return c != nil && c.LookupErr == "" && c.Book != nil
}

// buildMatchEvidence derives the presentation report for one selection.
// malformed marks a stored payload that does not decode: the row exists but
// its contents cannot be trusted.
func buildMatchEvidence(
	snap *audio.SourceMetadata,
	catalog *matchCatalog,
	malformed bool,
	selection models.MatchEvidenceSelection,
	usVariant string,
) models.MatchEvidence {
	if malformed {
		report := matchEvidenceBase(models.SourceRead{
			Status: models.SourceReadFailed,
			Detail: "Stored source metadata could not be read.",
		})
		report.Selection = selection
		return report
	}
	if snap == nil {
		report := matchEvidenceBase(models.SourceRead{Status: models.SourceReadNotRead})
		report.Selection = selection
		return report
	}

	report := matchEvidenceBase(sourceReadForSnapshot(snap))
	report.SourceFormat = nil
	if sourceAudioMetadataCurrent(snap) {
		report.SourceFormat = deriveSourceFormat(snap)
	}
	report.Selection = selection
	complete := sourceTagMetadataComplete(snap)
	report.Identifiers = buildIdentifiers(snap, catalog, selection, complete, usVariant)
	report.Origin = originFor(report.Identifiers)
	if complete {
		report.Comparisons = buildComparisons(snap, catalog)
	}
	// A normalized identifier explains a source-vs-catalog ASIN mismatch with
	// the stored US-region mapping: surface it as a non-conflicting note. The
	// normalized mapping is never treated as proof of edition identity.
	for _, id := range report.Identifiers {
		if id.Normalized {
			report.NormalizedAsin = true
			report.IdentifierNote = "The source ASIN's US-region counterpart matches the selected catalog record; the raw source identifier is kept in the evidence report."
			break
		}
	}
	return report
}

// originFor describes how the selected record was identified. Only a
// verified relationship may promote the origin: an edition relationship
// outranks a book relationship, because it is also proof of the book.
func originFor(identifiers []models.IdentifierEvidence) string {
	bookVerified := false
	for _, id := range identifiers {
		if id.State != models.IdentifierVerified {
			continue
		}
		if id.Scope == models.IdentifierScopeEdition {
			return models.MatchOriginEditionID
		}
		bookVerified = true
	}
	if bookVerified {
		return models.MatchOriginBookID
	}
	return models.MatchOriginTitle
}

// distinctValues trims, dedupes, and preserves first-seen order.
func distinctValues(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, value)
	}
	return out
}

func asinProvenance(field audio.SourceField) string {
	if field.Source == audio.SourceFilename {
		return "Source filename"
	}
	return "Embedded ASIN tag"
}

func buildIdentifiers(
	snap *audio.SourceMetadata,
	catalog *matchCatalog,
	selection models.MatchEvidenceSelection,
	complete bool,
	usVariant string,
) []models.IdentifierEvidence {
	out := make([]models.IdentifierEvidence, 0, 3)

	if values, truncated := sourceValuesByField(snap, audio.FieldAudiobookdbReleaseID); len(values) > 0 {
		for _, value := range values {
			out = append(out, resolveReleaseID(value, catalog, selection, complete, truncated))
		}
	}
	if values, truncated := sourceValuesByField(snap, audio.FieldAudiobookdbBookID); len(values) > 0 {
		for _, value := range values {
			out = append(out, resolveBookID(value, catalog, selection, complete, truncated))
		}
	}
	if field, ok := snap.Fields[audio.FieldASIN]; ok && field.Status == audio.StatusPresent {
		values := normalizeASINValues(field.Values)
		if len(values) > 1 {
			for _, value := range values {
				out = append(out, models.IdentifierEvidence{
					Identifier: value,
					Provenance: asinProvenance(field),
					State:      models.IdentifierUnresolved,
					Scope:      models.IdentifierScopeBook,
					Reason:     "Multiple distinct ASINs were found; no single identifier is complete evidence.",
				})
			}
		} else if len(values) == 1 {
			out = append(out, resolveASIN(values[0], field, catalog, selection, complete, field.Truncated, usVariant))
		}
	}
	return out
}

// sourceValuesByField returns a present field's normalized values and
// whether the per-field cap dropped further values. A missing or errored
// field has no identifier claim.
func sourceValuesByField(snap *audio.SourceMetadata, key string) ([]string, bool) {
	field, ok := snap.Fields[key]
	if !ok || field.Status != audio.StatusPresent {
		return nil, false
	}
	return distinctValues(field.Values), field.Truncated
}

// untrustedIdentifierReason explains why a found identifier cannot be
// treated as complete evidence.
func untrustedIdentifierReason(complete, truncated bool) string {
	if truncated {
		return "The source identifier list was truncated; no retained value is complete evidence."
	}
	if !complete {
		return "Source extraction was incomplete; the identifier is not complete evidence."
	}
	return ""
}

func resolveReleaseID(
	value string,
	catalog *matchCatalog,
	selection models.MatchEvidenceSelection,
	complete bool,
	truncated bool,
) models.IdentifierEvidence {
	evidence := models.IdentifierEvidence{
		Identifier: value,
		Provenance: "Embedded AudiobookDB release ID tag",
		Scope:      models.IdentifierScopeEdition,
	}
	if reason := untrustedIdentifierReason(complete, truncated); reason != "" {
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = reason
		return evidence
	}
	if !catalog.usable() {
		evidence.State = models.IdentifierLookupFailed
		evidence.Reason = "AudiobookDB lookup failed, so the release ID could not be resolved."
		return evidence
	}
	if selection.ReleaseID == nil || *selection.ReleaseID == "" {
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = "No edition is selected."
		return evidence
	}
	if !strings.EqualFold(value, *selection.ReleaseID) {
		evidence.State = models.IdentifierConflict
		evidence.Reason = "The source release ID points to a different edition."
		return evidence
	}
	switch catalogEditionMembership(catalog.Book, *selection.ReleaseID) {
	case editionMembershipDisproven:
		evidence.State = models.IdentifierConflict
		evidence.Reason = "The selected edition does not belong to the selected book."
		return evidence
	case editionMembershipUnknown:
		// The expanded book did not list its releases, so nothing proves the
		// relationship. Never promote an unproven relationship to verified
		// edition identity (which would render the green exact-edition label).
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = "The selected book's releases were not expanded, so the source release ID could not be verified."
		return evidence
	}
	evidence.State = models.IdentifierVerified
	evidence.BookID = selection.BookID
	evidence.ReleaseID = *selection.ReleaseID
	evidence.Reason = "Resolved release belongs to this book."
	return evidence
}

// editionMembership is a tri-state check: only a positively listed release
// proves the edition-to-book relationship. An absent or unexpanded
// releases list is unknown, not proof.
type editionMembership int

const (
	editionMembershipUnknown editionMembership = iota
	editionMembershipProven
	editionMembershipDisproven
)

func catalogEditionMembership(book *audiobookdb.Book, releaseID string) editionMembership {
	if book == nil || len(book.Releases) == 0 {
		return editionMembershipUnknown
	}
	for _, release := range book.Releases {
		if strings.EqualFold(release.ID, releaseID) {
			return editionMembershipProven
		}
	}
	return editionMembershipDisproven
}

func resolveBookID(
	value string,
	catalog *matchCatalog,
	selection models.MatchEvidenceSelection,
	complete bool,
	truncated bool,
) models.IdentifierEvidence {
	evidence := models.IdentifierEvidence{
		Identifier: value,
		Provenance: "Embedded AudiobookDB book ID tag",
		Scope:      models.IdentifierScopeBook,
	}
	if reason := untrustedIdentifierReason(complete, truncated); reason != "" {
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = reason
		return evidence
	}
	if !catalog.usable() {
		evidence.State = models.IdentifierLookupFailed
		evidence.Reason = "AudiobookDB lookup failed, so the book ID could not be resolved."
		return evidence
	}
	if !strings.EqualFold(value, selection.BookID) {
		evidence.State = models.IdentifierConflict
		evidence.Reason = "The source book ID points to a different catalog record."
		return evidence
	}
	evidence.State = models.IdentifierVerified
	evidence.BookID = selection.BookID
	evidence.Reason = "Resolved book is the selected catalog book."
	return evidence
}

func resolveASIN(
	value string,
	field audio.SourceField,
	catalog *matchCatalog,
	selection models.MatchEvidenceSelection,
	complete bool,
	truncated bool,
	usVariant string,
) models.IdentifierEvidence {
	evidence := models.IdentifierEvidence{
		Identifier: value,
		Provenance: asinProvenance(field),
		Scope:      models.IdentifierScopeBook,
	}
	if reason := untrustedIdentifierReason(complete, truncated); reason != "" {
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = reason
		return evidence
	}
	if !catalog.usable() {
		evidence.State = models.IdentifierLookupFailed
		evidence.Reason = "AudiobookDB lookup failed, so the ASIN could not be verified."
		return evidence
	}
	// The catalog ASIN is the SELECTED RELEASE's Audible relation when the
	// release carries one (production Audible links are release-scoped);
	// otherwise the book-level relation. Retain the raw source ASIN (value)
	// for the comparison.
	catalogASIN := catalogReleaseASIN(catalog.Release)
	if catalogASIN == "" {
		catalogASIN = catalogBookASIN(catalog.Book)
	}
	if catalogASIN == "" {
		evidence.State = models.IdentifierUnresolved
		evidence.Reason = "The selected catalog book has no ASIN to check."
		return evidence
	}
	if !strings.EqualFold(value, catalogASIN) {
		// A mismatch explained by the stored US-region mapping: the catalog
		// ASIN equals the source ASIN's stored US counterpart. Report it as a
		// non-conflicting normalized signal, never treated as proof of edition
		// identity. Independent conflicts remain visible.
		if usVariant != "" && strings.EqualFold(catalogASIN, usVariant) {
			evidence.State = models.IdentifierVerified
			evidence.Normalized = true
			evidence.BookID = selection.BookID
			evidence.Reason = "The source ASIN's US-region counterpart matches the selected catalog record."
			return evidence
		}
		evidence.State = models.IdentifierConflict
		evidence.Reason = "The source ASIN points to a different catalog record."
		return evidence
	}
	evidence.State = models.IdentifierVerified
	evidence.BookID = selection.BookID
	evidence.Reason = "The source ASIN matches the selected catalog book."
	return evidence
}

var asinURLPattern = regexp.MustCompile(`(?:dp|gp/product)/([A-Za-z0-9]{10})`)

// externalASIN mirrors the UI's extractAsin for one external relation. It
// recognizes both identifier shapes upstream sends: a flat `id` on an
// amazon/asin-typed relation, or an Audible relation (category.title
// "Audible") whose `itemId` carries the ASIN. It falls back to an ASIN
// embedded in the relation URL. This is the single reader both the book and
// release extractors use, so a release-scoped Audible link (the production
// shape) is recognized alongside the classic flat links.
func externalASIN(external audiobookdb.ExternalRelation) string {
	isAudibleCategory := strings.EqualFold(strings.TrimSpace(external.Category.Title), "Audible")
	isTypedAmazon := external.Type == "amazon" || external.Type == "asin"
	if !isTypedAmazon && !isAudibleCategory {
		return ""
	}
	// A typed amazon/asin relation carries the ASIN in its flat `id`; an
	// Audible-category relation carries it in `itemId` (its `id` is the
	// relation's own storage key, not the ASIN).
	if isTypedAmazon {
		if id := strings.TrimSpace(external.ID); id != "" {
			return id
		}
	} else if itemID := strings.TrimSpace(external.ItemID); itemID != "" {
		return itemID
	}
	if match := asinURLPattern.FindStringSubmatch(external.URL); len(match) == 2 {
		return match[1]
	}
	return ""
}

// catalogBookASIN reads the book-level Audible/ASIN relation, mirroring the
// UI's extractAsin.
func catalogBookASIN(book *audiobookdb.Book) string {
	if book == nil {
		return ""
	}
	for _, external := range book.External {
		if asin := externalASIN(external); asin != "" {
			return asin
		}
	}
	return ""
}

// catalogReleaseASIN reads the SELECTED RELEASE's Audible relation as the
// catalog ASIN. Production AudiobookDB Audible links are release-scoped
// (category + itemId), so the release's `external` array is where the ASIN
// lives when the book-level relation is absent. It uses the same extractor
// as the book so both identifier shapes are recognized.
func catalogReleaseASIN(release *audiobookdb.Release) string {
	if release == nil {
		return ""
	}
	for _, external := range release.External {
		if asin := externalASIN(external); asin != "" {
			return asin
		}
	}
	return ""
}

func buildComparisons(snap *audio.SourceMetadata, catalog *matchCatalog) map[string]models.FieldComparison {
	comparisons := make(map[string]models.FieldComparison, 7)
	lookupFailed := catalog == nil || catalog.LookupErr != ""
	for _, key := range sourceFieldKeys {
		comparisons[key] = compareTextField(key, snap, catalog, lookupFailed)
	}
	comparisons["runtime"] = compareRuntime(snap, catalog, lookupFailed)
	// The UI renders Source/Selected verbatim: name the language instead
	// of echoing ffprobe's ISO 639 tag.
	comparisons[audio.FieldLanguage] = withLanguageLabels(comparisons[audio.FieldLanguage])
	return comparisons
}

func compareTextField(
	key string,
	snap *audio.SourceMetadata,
	catalog *matchCatalog,
	lookupFailed bool,
) models.FieldComparison {
	field := snap.Fields[key]
	provenance := fieldProvenance(key, field)
	selectedValue := ""
	if catalog != nil && !lookupFailed {
		selectedValue = catalogTextValue(key, catalog)
	}

	if key == audio.FieldAuthor || key == audio.FieldNarrator {
		return compareCredits(key, field, selectedValue, catalog, provenance, lookupFailed)
	}

	values := distinctValues(field.Values)
	if field.Status != audio.StatusPresent || len(values) == 0 {
		return comparisonUnavailable("", selectedValue, provenance, missingValueReason(field))
	}
	if lookupFailed {
		return comparisonUnavailable(joinValues(values), "", provenance, "AudiobookDB lookup failed, so the catalog value is unavailable.")
	}
	if field.Truncated {
		return models.FieldComparison{
			State:      models.ComparisonNotComparable,
			Source:     new(joinValues(values)),
			Selected:   nullable(selectedValue),
			Provenance: provenance,
			Reason:     "The source value list was truncated, so it is not complete evidence.",
		}
	}
	if len(values) > 1 {
		return models.FieldComparison{
			State:      models.ComparisonNotComparable,
			Source:     new(joinValues(values)),
			Selected:   nullable(selectedValue),
			Provenance: provenance,
			Reason:     "The source has multiple distinct values for this field.",
		}
	}

	sourceValue := values[0]
	if key == audio.FieldDate {
		return compareDates(sourceValue, selectedValue, provenance)
	}
	if selectedValue == "" {
		return comparisonUnavailable(sourceValue, "", provenance, "The selected catalog record has no value for this field.")
	}
	sameValue := normalizeText(sourceValue) == normalizeText(selectedValue)
	if !sameValue && key == audio.FieldLanguage {
		sameValue = languageEquivalent(sourceValue, selectedValue)
	}
	if sameValue {
		return comparisonMatch(sourceValue, selectedValue, provenance, sameValueReason(key))
	}
	return comparisonDifferent(sourceValue, selectedValue, provenance, differReason(key))
}

func compareCredits(
	key string,
	field audio.SourceField,
	selectedValue string,
	catalog *matchCatalog,
	provenance string,
	lookupFailed bool,
) models.FieldComparison {
	values := distinctValues(field.Values)
	if field.Status != audio.StatusPresent || len(values) == 0 {
		return comparisonUnavailable("", selectedValue, provenance, missingValueReason(field))
	}
	sourceDisplay := joinValues(values)
	if lookupFailed {
		return comparisonUnavailable(sourceDisplay, "", provenance, "AudiobookDB lookup failed, so the catalog credits are unavailable.")
	}
	if field.Truncated {
		return models.FieldComparison{
			State:      models.ComparisonNotComparable,
			Source:     new(sourceDisplay),
			Selected:   nullable(selectedValue),
			Provenance: provenance,
			Reason:     "The source credit list was truncated, so it is not a complete credit set.",
		}
	}
	if selectedValue == "" {
		return comparisonUnavailable(sourceDisplay, "", provenance, "The selected catalog record has no credits for this role.")
	}
	sourceCredits := creditSet(values)
	catalogCredits := catalogCreditSet(catalog, key)
	if creditSetsEqual(sourceCredits, catalogCredits) {
		return comparisonMatch(sourceDisplay, selectedValue, provenance, "Same complete credit set.")
	}
	return comparisonDifferent(sourceDisplay, selectedValue, provenance, "Credits differ.")
}

// catalogTextValue mirrors the client's buildUpdate fallbacks so the
// comparison names the value the Save path would persist.
func catalogTextValue(key string, catalog *matchCatalog) string {
	book := catalog.Book
	var release *audiobookdb.Release
	if catalog.usable() {
		release = catalog.Release
	}
	if book == nil {
		return ""
	}
	switch key {
	case audio.FieldTitle:
		if release != nil && strings.TrimSpace(release.Title) != "" {
			return strings.TrimSpace(release.Title)
		}
		return strings.TrimSpace(book.Title)
	case audio.FieldAuthor, audio.FieldNarrator:
		role := "author"
		if key == audio.FieldNarrator {
			role = "narrator"
		}
		return strings.Join(catalogPeople(book, release, role), ", ")
	case audio.FieldDate:
		if release != nil && release.ReleaseDate != nil && strings.TrimSpace(*release.ReleaseDate) != "" {
			return strings.TrimSpace(*release.ReleaseDate)
		}
		if book.OriginallyPublishedAt != nil {
			return strings.TrimSpace(*book.OriginallyPublishedAt)
		}
		return ""
	case audio.FieldPublisher:
		if release != nil {
			return release.PublisherName()
		}
		return ""
	case audio.FieldLanguage:
		if release != nil {
			return strings.TrimSpace(release.Language.Name)
		}
		return ""
	}
	return ""
}

// catalogPeople mirrors the UI's rolePeople: book people first, then
// release people, deduped by person ID (then by name for ID-less credits).
func catalogPeople(book *audiobookdb.Book, release *audiobookdb.Release, role string) []string {
	var out []string
	seenIDs := map[string]bool{}
	seenNames := map[string]bool{}
	add := func(people []audiobookdb.PersonRoleRelation) {
		for _, entry := range people {
			if !strings.EqualFold(entry.Role.Name, role) {
				continue
			}
			name := strings.TrimSpace(entry.Person.Name)
			if name == "" {
				continue
			}
			id := strings.TrimSpace(entry.Person.ID)
			if id != "" {
				if seenIDs[id] {
					continue
				}
				seenIDs[id] = true
			} else if seenNames[strings.ToLower(name)] {
				continue
			}
			seenNames[strings.ToLower(name)] = true
			out = append(out, name)
		}
	}
	if book != nil {
		add(book.People)
	}
	if release != nil {
		add(release.People)
	}
	return out
}

func catalogCreditSet(catalog *matchCatalog, key string) map[string]bool {
	role := "author"
	if key == audio.FieldNarrator {
		role = "narrator"
	}
	var book *audiobookdb.Book
	var release *audiobookdb.Release
	if catalog != nil && catalog.usable() {
		book = catalog.Book
		release = catalog.Release
	}
	return creditSet(catalogPeople(book, release, role))
}

var creditSeparator = regexp.MustCompile(`(?i)\s*(?:,|;|&|\band\b)\s*`)

// creditSet splits multi-credit tags ("A & B", "A; B") into normalized
// names so a single tag can match the catalog's separate people.
func creditSet(values []string) map[string]bool {
	out := map[string]bool{}
	for _, value := range values {
		for _, part := range creditSeparator.Split(value, -1) {
			name := normalizeText(part)
			if name != "" {
				out[name] = true
			}
		}
	}
	return out
}

func creditSetsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for name := range a {
		if !b[name] {
			return false
		}
	}
	return true
}

func normalizeText(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// languageNameNamer renders a base language as the English display name
// AudiobookDB uses ("English", "French").
var languageNameNamer = display.English.Languages()

// languageEquivalent reports whether two language spellings name the same
// language: a source tag (ffprobe writes "eng", "en", or "en-US") against
// the catalog's expanded reference ("English", "French"). A tag's base
// language and its CLDR English name bridge the two vocabularies.
func languageEquivalent(source, selected string) bool {
	sourceText, selectedText := normalizeText(source), normalizeText(selected)
	if sourceText == selectedText {
		return true
	}
	sourceBase, sourceIsTag := languageBase(sourceText)
	selectedBase, selectedIsTag := languageBase(selectedText)
	switch {
	case sourceIsTag && selectedIsTag:
		return sourceBase == selectedBase
	case sourceIsTag:
		return languageDisplayName(sourceBase) == selectedText
	case selectedIsTag:
		return languageDisplayName(selectedBase) == sourceText
	}
	return false
}

// languageBase canonicalizes an ISO 639 tag to its explicitly stated base
// language, which drops region subtags ("en-US" -> "en") and folds ISO
// 639-2/B and /T spellings onto the same language ("ger"/"deu" -> "de"). The
// raw base is used, not Tag.Base: the latter infers a language from the
// region, so "und-US" would claim "en". A non-tag (the catalog's expanded
// names) and an undetermined base have no language.
func languageBase(value string) (string, bool) {
	tag, err := language.Parse(value)
	if err != nil {
		return "", false
	}
	base, _, _ := tag.Raw()
	if base.String() == language.Und.String() {
		return "", false
	}
	return base.String(), true
}

func languageDisplayName(base string) string {
	tag, err := language.Parse(base)
	if err != nil {
		return ""
	}
	return normalizeText(languageNameNamer.Name(tag))
}

// languageDisplayLabel renders a language value as the English label the
// UI shows: ffprobe's tags ("eng", "en-US") become "English", and the
// standard undetermined identifier "und" becomes "Undetermined". Expanded
// catalog names ("English") pass through unchanged, as do codes that name
// no language we can label. Comparison state is decided on the raw values;
// only the displayed strings change.
func languageDisplayLabel(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return value
	}
	tag, err := language.Parse(trimmed)
	if err != nil {
		return value
	}
	base, _, _ := tag.Raw()
	if base.String() == language.Und.String() {
		return "Undetermined"
	}
	if name := languageNameNamer.Name(base); name != "" && !strings.EqualFold(name, trimmed) {
		return name
	}
	return value
}

// withLanguageLabels rewrites a language comparison's source display
// string. Only the source is a tag: the catalog side is an expanded name
// and must not be re-read as a code, because a valid name can look like
// one ("Ga" names the Ga language, it is not the Irish tag "ga").
func withLanguageLabels(comparison models.FieldComparison) models.FieldComparison {
	raw := comparison.Source
	comparison.Source = languageLabelPointer(comparison.Source)
	// A different comparison must stay legible: when the label collides
	// with the catalog's own label, keep the raw tag beside it.
	if comparison.State == models.ComparisonDifferent &&
		comparison.Source != nil && comparison.Selected != nil && raw != nil &&
		*comparison.Source != *raw && strings.EqualFold(*comparison.Source, *comparison.Selected) {
		labeled := fmt.Sprintf("%s (%s)", *comparison.Source, *raw)
		comparison.Source = &labeled
	}
	return comparison
}

func languageLabelPointer(value *string) *string {
	if value == nil {
		return nil
	}
	label := languageDisplayLabel(*value)
	if label == *value {
		return value
	}
	return &label
}

var datePrefix = regexp.MustCompile(`^(\d{4})(?:-(\d{1,2})(?:-(\d{1,2}))?)?`)

// dateTimeSuffix matches the clock that follows a date prefix in a
// timestamp: "T00:00:00Z", " 00:00", or an offset form.
var dateTimeSuffix = regexp.MustCompile(`^[Tt ]\d{1,2}:\d{2}`)

type dateParts struct {
	year, month, day int
	hasMonth, hasDay bool
}

func parseDatePrefix(value string) (dateParts, bool) {
	match := datePrefix.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return dateParts{}, false
	}
	year, err := strconv.Atoi(match[1])
	if err != nil {
		return dateParts{}, false
	}
	parts := dateParts{year: year}
	if match[2] != "" {
		parts.month, _ = strconv.Atoi(match[2])
		parts.hasMonth = true
	}
	if match[3] != "" {
		parts.day, _ = strconv.Atoi(match[3])
		parts.hasDay = true
	}
	return parts, true
}

// dateOnlyDisplay drops a recognized clock suffix from a date value.
// AudiobookDB sends date-only fields as midnight UTC instants
// ("2025-09-29T00:00:00Z"), and the Match tooltip renders the comparison's
// display values verbatim; the zero clock is noise there. Only a date
// prefix followed by a clock is trimmed: other formats ("2025/09/30") and
// unparseable values are returned unchanged, because a permissive prefix
// match alone would hide a month and day that carry no time component.
func dateOnlyDisplay(value string) string {
	trimmed := strings.TrimSpace(value)
	loc := datePrefix.FindStringIndex(trimmed)
	if loc == nil || !dateTimeSuffix.MatchString(trimmed[loc[1]:]) {
		return value
	}
	return trimmed[:loc[1]]
}

func compareDates(sourceValue, selectedValue, provenance string) models.FieldComparison {
	if selectedValue == "" {
		return comparisonUnavailable(sourceValue, "", provenance, "The selected catalog record has no release date.")
	}
	sourceValue = dateOnlyDisplay(sourceValue)
	selectedValue = dateOnlyDisplay(selectedValue)
	source, sourceOK := parseDatePrefix(sourceValue)
	catalog, catalogOK := parseDatePrefix(selectedValue)
	if !sourceOK || !catalogOK {
		if normalizeText(sourceValue) == normalizeText(selectedValue) {
			return comparisonMatch(sourceValue, selectedValue, provenance, "Same release date.")
		}
		return comparisonDifferent(sourceValue, selectedValue, provenance, "Release dates differ.")
	}
	if source.year != catalog.year {
		return comparisonDifferent(sourceValue, selectedValue, provenance, "Release years differ.")
	}
	// Match at the SAME precision: a year-only source date matches only a
	// year-only catalog date (and so on for month/day). A precision
	// MISMATCH is not_comparable, not a match: a year-only "2020" and a
	// day-precise "2020-05-10" agree on the year, but the source carries no
	// month/day evidence, so the dates are not comparable at the precision
	// the source asserts. Within one precision, any component disagreement
	// is a difference.
	precision := "year"
	if source.hasMonth && catalog.hasMonth {
		if source.month != catalog.month {
			return comparisonDifferent(sourceValue, selectedValue, provenance, "Release months differ.")
		}
		precision = "month"
		if source.hasDay && catalog.hasDay {
			if source.day != catalog.day {
				return comparisonDifferent(sourceValue, selectedValue, provenance, "Release dates differ.")
			}
			precision = "day"
		}
	}
	if (source.hasDay && !catalog.hasDay) || (!source.hasDay && catalog.hasDay) ||
		(source.hasMonth && !catalog.hasMonth) || (!source.hasMonth && catalog.hasMonth) {
		return models.FieldComparison{
			State:      models.ComparisonNotComparable,
			Source:     &sourceValue,
			Selected:   &selectedValue,
			Provenance: provenance,
			Reason:     "Source and catalog dates have different precision.",
		}
	}
	reason := "Same release date."
	if precision != "day" {
		reason = "Same release date at " + precision + " precision."
	}
	return comparisonMatch(sourceValue, selectedValue, provenance, reason)
}

// runtimeCloseToleranceMs is the widest difference still reported as
// "close": a measured runtime is a sum of probed files, so a minute of
// chapters or a rounding difference is not a disagreement about the
// edition.
const runtimeCloseToleranceMs = 60_000

func compareRuntime(snap *audio.SourceMetadata, catalog *matchCatalog, lookupFailed bool) models.FieldComparison {
	provenance := "Measured from probed source files"
	sourceMs := int64(math.Round(snap.DurationSeconds * 1000))
	if sourceMs <= 0 {
		return comparisonUnavailable("", "", provenance, "The source duration was not measured.")
	}
	if lookupFailed {
		return comparisonUnavailable(formatDurationMs(sourceMs), "", provenance, "AudiobookDB lookup failed, so the catalog runtime is unavailable.")
	}
	catalogMs := catalogRuntimeMs(catalog)
	if catalogMs <= 0 {
		return comparisonUnavailable(formatDurationMs(sourceMs), "", provenance, "The selected catalog release has no runtime.")
	}

	comparison := models.FieldComparison{
		Source:     new(formatDurationMs(sourceMs)),
		Selected:   new(formatDurationMs(catalogMs)),
		Provenance: provenance,
		Durations: &models.RuntimeDurations{
			Source:  models.DurationReading{Milliseconds: sourceMs, Precision: "exact"},
			Catalog: models.DurationReading{Milliseconds: catalogMs, Precision: "exact"},
		},
	}
	diff := sourceMs - catalogMs
	if diff < 0 {
		diff = -diff
	}
	switch {
	case diff == 0:
		comparison.State = models.ComparisonMatch
		comparison.Reason = "Same measured runtime."
	case diff <= runtimeCloseToleranceMs:
		comparison.State = models.ComparisonClose
		comparison.Reason = "Runtimes are within one minute."
	default:
		comparison.State = models.ComparisonDifferent
		comparison.Reason = "Runtimes differ."
	}
	return comparison
}

func catalogRuntimeMs(catalog *matchCatalog) int64 {
	if catalog == nil || catalog.Release == nil {
		return 0
	}
	if catalog.Release.RuntimeLengthMs > 0 {
		return int64(catalog.Release.RuntimeLengthMs)
	}
	if catalog.Release.RuntimeLengthSec > 0 {
		return int64(catalog.Release.RuntimeLengthSec) * 1000
	}
	return 0
}

func formatDurationMs(milliseconds int64) string {
	minutes := (milliseconds + 30_000) / 60_000
	if minutes <= 0 {
		return "Under 1 min"
	}
	hours := minutes / 60
	remaining := minutes % 60
	switch {
	case hours == 0:
		return fmt.Sprintf("%dm", remaining)
	case remaining == 0:
		return fmt.Sprintf("%dh", hours)
	default:
		return fmt.Sprintf("%dh %dm", hours, remaining)
	}
}

func missingValueReason(field audio.SourceField) string {
	if field.Status == audio.StatusError && field.Error != "" {
		return "Source extraction could not read this field: " + field.Error
	}
	return "The source has no value for this field."
}

func sameValueReason(key string) string {
	switch key {
	case audio.FieldTitle:
		return "Same title."
	case audio.FieldPublisher:
		return "Same publisher."
	case audio.FieldLanguage:
		return "Same language."
	}
	return "Same value after case and whitespace normalization."
}

func differReason(key string) string {
	switch key {
	case audio.FieldTitle:
		return "Titles differ."
	case audio.FieldPublisher:
		return "Publishers differ."
	case audio.FieldLanguage:
		return "Languages differ."
	}
	return "Values differ."
}

func comparisonMatch(source, selected, provenance, reason string) models.FieldComparison {
	return models.FieldComparison{
		State: models.ComparisonMatch, Source: new(source), Selected: new(selected),
		Provenance: provenance, Reason: reason,
	}
}

func comparisonDifferent(source, selected, provenance, reason string) models.FieldComparison {
	return models.FieldComparison{
		State: models.ComparisonDifferent, Source: new(source), Selected: new(selected),
		Provenance: provenance, Reason: reason,
	}
}

func comparisonUnavailable(source, selected, provenance, reason string) models.FieldComparison {
	return models.FieldComparison{
		State: models.ComparisonUnavailable, Source: nullable(source), Selected: nullable(selected),
		Provenance: provenance, Reason: reason,
	}
}

func nullable(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return new(value)
}

func joinValues(values []string) string {
	return strings.Join(values, ", ")
}

// attachSourceProjections batch-loads book_source_metadata for the given
// books and sets each book's source-only projections: SourceASIN (the
// narrow pending-queue prefill), SourceAuthors (the author credits the
// Match selection uses), CatalogSearchQuery (the composed catalog-search
// string the Match page keeps for its manual seed), CatalogDiscovery (the
// clean automatic title/author seed with no narrator), and MatchEvidence
// (the Match read-state banner). Best-effort: a missing row leaves the
// pointer projections nil and CatalogSearchQuery empty, a malformed payload
// yields an explicit failed read report, and a query failure logs and
// leaves everything nil — it never fails the list.
//
// Element addresses are stable for the caller's slice: `&books[i]` points
// into the caller's backing array, so the writes below are visible to the
// caller without a second pass. Do NOT pass a copy of the slice here.
func (h *Handler) attachSourceProjections(books []models.BookWithPeople) {
	if len(books) == 0 {
		return
	}

	placeholders := make([]string, len(books))
	args := make([]any, len(books))
	byID := make(map[int64]*models.BookWithPeople, len(books))
	for i := range books {
		placeholders[i] = "?"
		args[i] = books[i].ID
		byID[books[i].ID] = &books[i]
	}

	rows, err := h.svc.DB.Query(
		fmt.Sprintf("SELECT book_id, payload FROM book_source_metadata WHERE book_id IN (%s)", strings.Join(placeholders, ",")),
		args...,
	)
	if err != nil {
		log.Printf("attach source projections: query book_source_metadata: %v", err)
		return
	}
	defer rows.Close()

	// Collect the present source ASINs so the asin_region registry can be
	// batch-loaded once (enrichment is a separate step; deriveSourceASIN
	// stays pure).
	asinSet := make(map[string]bool)
	for rows.Next() {
		var bookID int64
		var payload []byte
		if err := rows.Scan(&bookID, &payload); err != nil {
			log.Printf("attach source projections: scan row: %v", err)
			continue
		}
		book, ok := byID[bookID]
		if !ok {
			continue
		}
		var snap audio.SourceMetadata
		if err := json.Unmarshal(payload, &snap); err != nil {
			report := matchEvidenceBase(models.SourceRead{
				Status: models.SourceReadFailed,
				Detail: "Stored source metadata could not be read.",
			})
			book.MatchEvidence = &report
			continue
		}
		book.SourceASIN = deriveSourceASIN(&snap)
		if book.SourceASIN != nil && book.SourceASIN.Status == models.SourceASINPresent && book.SourceASIN.Value != "" {
			asinSet[book.SourceASIN.Value] = true
		}
		book.SourceAuthors = deriveSourceAuthors(&snap)
		book.CatalogSearchQuery = deriveCatalogSearchQuery(&snap, book.Title)
		book.CatalogDiscovery = deriveCatalogDiscovery(&snap, book.Title)
		book.SourceReleaseHints = deriveSourceReleaseHints(&snap, book.Title)
		book.SourceFormat = deriveSourceFormat(&snap)
		report := matchEvidenceBase(sourceReadForSnapshot(&snap))
		report.SourceFormat = deriveSourceFormat(&snap)
		book.MatchEvidence = &report
	}
	if err := rows.Err(); err != nil {
		log.Printf("attach source projections: read rows: %v", err)
	}

	// Enrich the projections with the stored US variant — only while the
	// region-normalization feature is live. After the operator disables it,
	// Match must fall back to the source ASIN even when a mapping is still
	// stored (the mappings are kept for a re-enable).
	if len(asinSet) > 0 && h.asinRegionEnabled() {
		asins := make([]string, 0, len(asinSet))
		for a := range asinSet {
			asins = append(asins, a)
		}
		regions := attachASINRegion(h.svc.DB, asins)
		for _, book := range books {
			enrichSourceASINRegion(regions, book.SourceASIN)
		}
	}
}

// asinRegionEnabled reports whether ASIN region normalization is live. It is
// nil-safe: a Handler built without the service (or without a config manager)
// reports disabled, so stored-mapping consumers fall back to source-ASIN
// behavior instead of panicking or enriching unconditionally.
func (h *Handler) asinRegionEnabled() bool {
	if h.svc == nil || h.svc.AsinRegionSvc == nil || h.svc.Config == nil {
		return false
	}
	return h.svc.AsinRegionSvc.Enabled()
}

// GetMatchEvidence handles GET /api/books/{id}/match-evidence with the
// selected catalog ids. It returns the selection-scoped presentation
// report: identifiers resolved against the selected record and per-field
// source-vs-catalog comparisons. A failed catalog lookup degrades the
// report instead of failing the request; the UI then shows no false
// verification.
func (h *Handler) GetMatchEvidence(w http.ResponseWriter, r *http.Request) {
	bookID, err := strconv.ParseInt(chiURLParam(r, "id"), 10, 64)
	if err != nil || bookID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid book id")
		return
	}

	catalogBookID := strings.TrimSpace(r.URL.Query().Get("book_id"))
	if catalogBookID == "" {
		writeError(w, http.StatusBadRequest, "book_id parameter is required")
		return
	}
	releaseID := strings.TrimSpace(r.URL.Query().Get("release_id"))

	var exists int
	if err := h.svc.DB.QueryRow("SELECT COUNT(*) FROM books WHERE id = ?", bookID).Scan(&exists); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("query book: %v", err))
		return
	}
	if exists == 0 {
		writeError(w, http.StatusNotFound, "book not found")
		return
	}

	snap, malformed := loadSourceMetadataSnapshot(h.svc.DB, bookID)
	selection := models.MatchEvidenceSelection{BookID: catalogBookID}
	if releaseID != "" {
		selection.ReleaseID = &releaseID
	}

	// The stored US-region variant of the source ASIN, when a normalization
	// scan has settled it. It explains a source-vs-catalog ASIN mismatch:
	// when the catalog ASIN equals the US counterpart, the mismatch is a
	// non-conflicting normalized signal, not a conflict.
	usVariant := h.lookupUSVariant(snap)

	report := buildMatchEvidence(snap, h.fetchMatchCatalog(r.Context(), catalogBookID, releaseID), malformed, selection, usVariant)
	writeJSON(w, http.StatusOK, report)
}

// lookupUSVariant returns the stored US-region counterpart of the snapshot's
// source ASIN, or "" when the snapshot carries no present ASIN, no mapping is
// stored, or region normalization is disabled. Gating on the live setting
// restores source-ASIN behavior after the operator disables the feature
// (stored mappings are kept for a re-enable).
func (h *Handler) lookupUSVariant(snap *audio.SourceMetadata) string {
	if snap == nil {
		return ""
	}
	proj := deriveSourceASIN(snap)
	if proj == nil || proj.Status != models.SourceASINPresent || proj.Value == "" {
		return ""
	}
	if !h.asinRegionEnabled() {
		return ""
	}
	regions := attachASINRegion(h.svc.DB, []string{proj.Value})
	if row, ok := regions[proj.Value]; ok {
		return row.UsAsin
	}
	return ""
}

// loadSourceMetadataSnapshot reads one book's stored snapshot. A missing
// row is (nil, false); an undecodable payload is (nil, true).
func loadSourceMetadataSnapshot(db *sql.DB, bookID int64) (*audio.SourceMetadata, bool) {
	var payload []byte
	err := db.QueryRow("SELECT payload FROM book_source_metadata WHERE book_id = ?", bookID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false
	}
	if err != nil {
		log.Printf("match evidence for book %d: read snapshot: %v", bookID, err)
		return nil, true
	}
	var snap audio.SourceMetadata
	if err := json.Unmarshal(payload, &snap); err != nil {
		log.Printf("match evidence for book %d: decode snapshot: %v", bookID, err)
		return nil, true
	}
	return &snap, false
}

func (h *Handler) fetchMatchCatalog(ctx context.Context, catalogBookID, releaseID string) *matchCatalog {
	if h.svc.AudiobookDB == nil {
		return &matchCatalog{LookupErr: "AudiobookDB is not configured."}
	}
	client := h.getAudiobookDB()
	if client == nil {
		return &matchCatalog{LookupErr: "AudiobookDB is not configured."}
	}

	book, err := client.GetBook(ctx, catalogBookID, "external,people,releases")
	if err != nil {
		// %q (not %s): catalogBookID is caller-controlled from a query
		// parameter; an embedded newline in an unquoted %s would split the
		// log record and let a caller forge following log entries.
		log.Printf("match evidence: audiobookdb book %q: %v", catalogBookID, err)
		return &matchCatalog{LookupErr: "AudiobookDB book lookup failed."}
	}
	catalog := &matchCatalog{Book: book}
	if releaseID == "" {
		return catalog
	}
	// The plural relation carries publisher credits; upstream leaves the
	// singular `publisher` key null, so requesting it yields no value. The
	// `external` include is required: production AudiobookDB Audible links
	// are release-scoped, so the release's external array is where the
	// selected release's ASIN lives for the identifier comparison.
	release, err := client.GetRelease(ctx, releaseID, "people,publishers,language,external")
	if err != nil {
		log.Printf("match evidence: audiobookdb release %q: %v", releaseID, err)
		catalog.LookupErr = "AudiobookDB release lookup failed."
		return catalog
	}
	// Do not use a release's data for comparisons when the expanded book
	// POSITIVELY excludes it: title, credits, date, language, and runtime
	// would then all be compared against an unrelated edition, letting a
	// different edition produce matching badges. An unknown membership
	// (releases not expanded) keeps the release — it is the best available
	// edition data, and resolveReleaseID already reports it unverified.
	if catalogEditionMembership(book, releaseID) != editionMembershipDisproven {
		catalog.Release = release
	}
	return catalog
}
