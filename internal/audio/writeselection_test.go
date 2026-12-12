package audio

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeSelectableFieldsTrimsDedupesAndRejectsUnknown(t *testing.T) {
	got, err := NormalizeSelectableFields([]string{" title ", "cover", "subtitle", "subtitle"})
	if err != nil {
		t.Fatalf("NormalizeSelectableFields: %v", err)
	}
	want := []string{"title", "cover", "subtitle"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeSelectableFields = %v, want %v", got, want)
	}
	// Case is significant: an uppercase field is unknown, not "year".
	if _, err := NormalizeSelectableFields([]string{"YEAR"}); err == nil {
		t.Fatal("uppercase field accepted; the vocabulary is case-sensitive")
	}

	// isbn is a supported field (engine >= 2.5.0); a genuinely unknown field
	// is still rejected with an error naming it.
	if _, err := NormalizeSelectableFields([]string{"title", "isbn"}); err != nil {
		t.Fatalf("isbn is a supported field; NormalizeSelectableFields rejected it: %v", err)
	}
	if _, err := NormalizeSelectableFields([]string{"title", "bogus_field"}); err == nil {
		t.Fatal("unknown field accepted, want an error naming it")
	} else if err.Error() == "" {
		t.Fatal("error is empty")
	}
}

func TestNormalizeSelectableFieldsEmptyIsExplicitEmpty(t *testing.T) {
	got, err := NormalizeSelectableFields(nil)
	if err != nil {
		t.Fatalf("NormalizeSelectableFields(nil): %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty input = %#v, want a non-nil empty slice (explicit write-nothing)", got)
	}
}

func TestWritePolicyForNilSelectionIsAllPreserve(t *testing.T) {
	// WritePolicyFor handles ONLY explicit selections: a nil (default)
	// selection must NOT be routed through it — that would silently turn the
	// all-supported-available default into "write nothing". The function's
	// documented contract is that a nil input yields no writes at all.
	m := SuppliedMetadata{Title: "T", Authors: []string{"A"}}
	got := WritePolicyFor(nil, m)
	for name, v := range map[string]string{
		"title": got.Title, "subtitle": got.Subtitle, "authors": got.Authors,
		"narrators": got.Narrators, "series": got.Series, "description": got.Description,
		"genres": got.Genres, "year": got.Year,
	} {
		if v != WritePolicyValuePreserve {
			t.Fatalf("nil selection %s = %q, want preserve (a nil selection must write nothing)", name, v)
		}
	}
}

func TestWritePolicyForWritesSelectedWithValuesPreservesRest(t *testing.T) {
	subtitle := "S"
	m := SuppliedMetadata{
		Title:     "T",
		Subtitle:  &subtitle,
		Authors:   []string{"A"},
		Narrators: []string{"N"},
		Year:      new(2020),
	}
	got := WritePolicyFor([]string{"title", "cover", "narrators"}, m)
	want := WritePolicies{
		Title:       WritePolicyValueWrite,
		Subtitle:    WritePolicyValuePreserve,
		Authors:     WritePolicyValuePreserve,
		Narrators:   WritePolicyValueWrite,
		Series:      WritePolicyValuePreserve,
		Description: WritePolicyValuePreserve,
		Genres:      WritePolicyValuePreserve,
		Year:        WritePolicyValuePreserve,
		Publisher:   WritePolicyValuePreserve,
		Language:    WritePolicyValuePreserve,
		ISBN:        WritePolicyValuePreserve,
	}
	if got != want {
		t.Fatalf("WritePolicyFor = %+v, want %+v", got, want)
	}
}

func TestWritePolicyForSelectedButUnavailableDegradesToPreserve(t *testing.T) {
	// A selected field with no value must preserve (the engine refuses blank
	// writes); it must never become clear.
	got := WritePolicyFor([]string{"title", "authors", "description"}, SuppliedMetadata{})
	if got.Title != WritePolicyValuePreserve || got.Authors != WritePolicyValuePreserve || got.Description != WritePolicyValuePreserve {
		t.Fatalf("unavailable selected fields = %+v, want all preserve", got)
	}
}

func TestWritePolicyForNoneSelectedAllPreserve(t *testing.T) {
	// An explicit empty selection (the UI's "nothing checked") is a valid
	// selection: no embedded mutation. It must behave like the nil case
	// above — everything preserves — even when the snapshot carries values.
	m := SuppliedMetadata{Title: "T", Authors: []string{"A"}}
	got := WritePolicyFor([]string{}, m)
	for name, v := range map[string]string{
		"title": got.Title, "subtitle": got.Subtitle, "authors": got.Authors,
		"narrators": got.Narrators, "series": got.Series, "description": got.Description,
		"genres": got.Genres, "year": got.Year,
	} {
		if v != WritePolicyValuePreserve {
			t.Fatalf("empty selection %s = %q, want preserve", name, v)
		}
	}
}

func TestValidateWriteSelectionForEngine(t *testing.T) {
	caps := &Capabilities{
		FieldPolicies: FieldPolicies{
			ScalarFields: []string{"title", "subtitle", "authors", "narrators", "series", "description", "genres", "year"},
		},
	}
	if err := ValidateWriteSelectionForEngine([]string{"title", "cover", "year"}, caps); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
	if err := ValidateWriteSelectionForEngine([]string{"title", "isbn"}, caps); err == nil {
		t.Fatal("field missing from the engine's scalar_fields accepted")
	}
	if err := ValidateWriteSelectionForEngine([]string{"title"}, nil); err == nil {
		t.Fatal("nil capabilities accepted, want a nameable failure")
	}
}

func TestValidateCapabilitiesRejectsMissingScalarFields(t *testing.T) {
	p := &Processor{}
	good := &Capabilities{
		SchemaVersion:   AcceptedEngineSchemaVersion,
		ResolverVersion: PinnedEngineResolverVersion,
		PathTokens: []PathToken{
			{Name: "book_id"}, {Name: "metadata_id"}, {Name: "authors"}, {Name: "narrators"},
			{Name: "asin"}, {Name: "release_id"},
		},
		FieldPolicies: FieldPolicies{
			Values:       []string{WritePolicyValueWrite, WritePolicyValuePreserve, WritePolicyValueClear},
			ScalarFields: SupportedWriteFields,
		},
		// The real engine vocabulary, verbatim: a written cover is
		// "write_url" (or the object form in constraint text), never
		// bare "write". A fixture that invents "write" is why the boot
		// gate regressed into rejecting the pinned engine.
		CoverPolicies:     PolicyVariantSet{Variants: []string{"write_url", "preserve", "clear"}},
		ChapterPolicies:   PolicyVariantSet{Variants: []string{"write", "preserve", "clear"}},
		ExtraAtomPolicies: PolicyVariantSet{Variants: []string{"preserve", "clear"}},
	}
	if _, err := p.validateCapabilities(good); err != nil {
		t.Fatalf("valid capabilities rejected: %v", err)
	}
	dropped := *good
	dropped.FieldPolicies.ScalarFields = []string{"title", "authors", "narrators", "series", "description", "genres", "year"}
	if _, err := p.validateCapabilities(&dropped); err == nil {
		t.Fatal("engine without the subtitle scalar field accepted; the write selection would silently ignore it")
	}
	// An engine that dropped "preserve" from a policy path would boot, then
	// reject every unselected-field / preserve job at run time: the gate must
	// name that at startup.
	noCoverPreserve := *good
	noCoverPreserve.CoverPolicies.Variants = []string{"write_url", "clear"}
	if _, err := p.validateCapabilities(&noCoverPreserve); err == nil {
		t.Fatal("engine without cover preserve accepted; a preserved cover would fail at job time")
	}
	// Bragi emits the bare "write_url" for a URL pin with no staged file,
	// so an engine advertising only preserve/clear cannot honor that job:
	// the gate must refuse it instead of passing startup.
	noCoverWriteURL := *good
	noCoverWriteURL.CoverPolicies.Variants = []string{WritePolicyValuePreserve, WritePolicyValueClear}
	if _, err := p.validateCapabilities(&noCoverWriteURL); err == nil {
		t.Fatal("engine without cover write_url accepted; a write_url job would fail at run time")
	}
	noChapterPreserve := *good
	noChapterPreserve.ChapterPolicies.Variants = []string{"write", "clear"}
	if _, err := p.validateCapabilities(&noChapterPreserve); err == nil {
		t.Fatal("engine without chapter preserve accepted; a preserved chapter list would fail at job time")
	}
	noExtraAtoms := *good
	noExtraAtoms.ExtraAtomPolicies = PolicyVariantSet{}
	if _, err := p.validateCapabilities(&noExtraAtoms); err == nil || !strings.Contains(err.Error(), "extra_atom_policies") {
		t.Fatalf("engine without extra_atom_policies accepted or had an unnamed error: %v", err)
	}
	noExtraAtomsClear := *good
	noExtraAtomsClear.ExtraAtomPolicies.Variants = []string{WritePolicyValuePreserve}
	if _, err := p.validateCapabilities(&noExtraAtomsClear); err == nil {
		t.Fatal("engine without extra_atom_policies clear accepted; extra tags could not be removed")
	}
	// An engine that lists every scalar field but drops one of the policy
	// VALUES Bragi emits passes the field checks and only rejects the job
	// at run time: the gate must name the missing value at startup.
	noFieldValues := *good
	noFieldValues.FieldPolicies.Values = []string{WritePolicyValueWrite, WritePolicyValuePreserve}
	if _, err := p.validateCapabilities(&noFieldValues); err == nil {
		t.Fatal("engine without the clear field-policy value accepted; a cleared field would fail at job time")
	}
	// A missing resolver_version decodes as "" and must be refused at the
	// gate: it would pass every later identity comparison against a job
	// captured under a newer resolver.
	emptyResolver := *good
	emptyResolver.ResolverVersion = ""
	if _, err := p.validateCapabilities(&emptyResolver); err == nil {
		t.Fatal("engine with a missing resolver_version accepted; the identity comparison would be meaningless")
	}
	// An old-resolver engine ("1") speaks the pre-{asin}/{release_id}
	// naming semantics: its identity comparison would reject every queued
	// job, so the gate must refuse it at startup with a nameable error.
	oldResolver := *good
	oldResolver.ResolverVersion = "1"
	if _, err := p.validateCapabilities(&oldResolver); err == nil {
		t.Fatal("engine with the old resolver_version 1 accepted; queued jobs captured under 2 would be refused at run time")
	}
	// An engine that dropped one of the resolver-2 naming tokens would
	// boot, then fail every {asin}/{release_id} path format at run time:
	// the gate must name the missing token at startup.
	noAsin := *good
	noAsin.PathTokens = []PathToken{{Name: "book_id"}, {Name: "authors"}, {Name: "narrators"}, {Name: "release_id"}}
	if _, err := p.validateCapabilities(&noAsin); err == nil {
		t.Fatal("engine without the {asin} token accepted; an {asin} path format would fail at job time")
	}
	noReleaseID := *good
	noReleaseID.PathTokens = []PathToken{{Name: "book_id"}, {Name: "authors"}, {Name: "narrators"}, {Name: "asin"}}
	if _, err := p.validateCapabilities(&noReleaseID); err == nil {
		t.Fatal("engine without the {release_id} token accepted; a {release_id} path format would fail at job time")
	}
	// An engine that reports resolver "3" but dropped the {metadata_id}
	// token would write that segment empty for every supplied-mode job: the
	// gate must name it at startup, not only on the ASIN/release tokens.
	noMetadataID := *good
	noMetadataID.PathTokens = []PathToken{{Name: "book_id"}, {Name: "authors"}, {Name: "narrators"}, {Name: "asin"}, {Name: "release_id"}}
	if _, err := p.validateCapabilities(&noMetadataID); err == nil {
		t.Fatal("engine without the {metadata_id} token accepted; a {metadata_id} path format would write the segment empty")
	}
}
