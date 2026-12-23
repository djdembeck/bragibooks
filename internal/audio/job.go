package audio

import (
	"encoding/json"
	"fmt"
	"strings"
)

// This file is Bragi's typed mirror of the m4b-merge engine's structured
// job protocol (schema_version 2, resolver_version "4") and its machine
// execution result. The engine is the authority for the wire contract; these
// types must stay field-for-field compatible with the pinned engine image.
// The job is always input_supplied: Bragi never performs a worker-time
// catalog lookup (that is the point of the authoritative snapshot cutover),
// so input_provider is deliberately not expressible here.

// JobSchemaVersion is the only protocol version Bragi supports.
const JobSchemaVersion = 2

// AcceptedEngineSchemaVersion is the job schema_version the worker requires
// a published result to report.
const AcceptedEngineSchemaVersion = 2

// PinnedEngineResolverVersion is the resolver_version the boot capability
// gate requires: the identity every queued snapshot was captured under. An
// engine reporting anything else (including an empty/missing value, which
// decodes as "") speaks different naming semantics and must not be started
// with existing jobs in the queue. Resolver "4" (m4b-merge >= 2.5.0) moved
// {series_name}/{series_position} from the scalar series fields to the first
// entry of the series list; the token vocabulary is otherwise identical to
// resolver "3" (m4b-merge >= 2.3.1), which added the supplied
// {metadata_id} and dropped token-only empty segments on top of the "2"
// vocabulary. Jobs queued under an older resolver must be re-previewed and
// requeued, never run silently under different substitution semantics.
const PinnedEngineResolverVersion = "4"

// EngineIdentity is the schema/resolver pair that names the naming semantics
// a job was captured under. It is snapshotted at queue time and re-checked
// against the live engine before execution: a changed resolver must never
// silently run a job under different naming semantics.
type EngineIdentity struct {
	SchemaVersion   int    `json:"schema_version"`
	ResolverVersion string `json:"resolver_version"`
}

// JobChapter mirrors engine JobChapter: one explicit chapter for the
// chapters write policy, integer-millisecond times.
type JobChapter struct {
	Title          string `json:"title"`
	StartMillis    uint64 `json:"start_millis"`
	DurationMillis uint64 `json:"duration_millis"`
}

// SuppliedSeriesEntry is one series on the job wire: the series name and its
// optional position. The list order is the order the entries were supplied
// in; the engine writes the first non-blank entry to the canonical
// series/series-part atoms and the ©grp entry, and the full list stays on
// the wire and in the model.
type SuppliedSeriesEntry struct {
	Name     string  `json:"name"`
	Position *string `json:"position,omitempty"`
}

// SuppliedMetadata is the effective supported metadata for a job, in the
// engine's input_supplied shape (field-for-field; the engine's SuppliedInput
// is deny_unknown_fields, so this mirror must never gain a field the engine
// does not accept). People are ORDERED arrays: the engine joins them with
// ", " (comma-space) and orders segments by array position, so the order
// Bragi captured is the order the output is named with.
//
// BookID is the canonical AudiobookDB book id that feeds the {book_id}
// naming token (#480). Since engine 2.2.0 supplied jobs accept it directly:
// it overrides no catalog fetch (there is none in supplied mode) and the
// provider mode keeps its catalog id authoritative.
//
// ASIN and ReleaseID (engine >= 2.3.0, resolver "2") are naming data for
// the {asin} and {release_id} tokens: used as-is, never looked up, and
// blank (absent) values yield no path segment. Both are distinct from
// MetadataID and BookID — never alias one to the other.
//
// MetadataID (engine >= 2.3.1, resolver "3") is the caller's naming id for
// the {metadata_id} token: used as-is, never looked up, blank (absent)
// yields no path segment. In the engine's provider mode the looked-up id
// stays authoritative; Bragi always runs supplied mode, so the supplied
// value IS what the token resolves to.
//
// Language and ISBN (engine >= 2.5.0, schema 2) are first-class captured
// fields with their own write/clear/preserve policies: blank (absent) means
// the source carries no value, so a write policy for it is a diagnosed
// failure and clear removes the atom.
type SuppliedMetadata struct {
	Title       string                `json:"title"`
	Subtitle    *string               `json:"subtitle,omitempty"`
	Authors     []string              `json:"authors"`
	Narrators   []string              `json:"narrators,omitempty"`
	Series      []SuppliedSeriesEntry `json:"series,omitempty"`
	Description *string               `json:"description,omitempty"`
	Genres      []string              `json:"genres,omitempty"`
	Year        *int                  `json:"year,omitempty"`
	// Publisher is the captured publisher (©pub): blank (absent) means the
	// source carries no publisher, so a write policy for it is a diagnosed
	// failure and clear removes the atom.
	Publisher *string `json:"publisher,omitempty"`
	// Language is the captured language (the freeform language atom): blank
	// (absent) means the source carries no language.
	Language *string `json:"language,omitempty"`
	// ISBN is the captured ISBN (the freeform isbn atom): blank (absent)
	// means the source carries no ISBN.
	ISBN *string `json:"isbn,omitempty"`
	// MetadataID, BookID, ASIN, and ReleaseID are naming data only: used
	// as-is, never looked up, blank (absent) yields no path segment.
	MetadataID *string `json:"metadata_id,omitempty"`
	BookID     *string `json:"book_id,omitempty"`
	ASIN       *string `json:"asin,omitempty"`
	ReleaseID  *string `json:"release_id,omitempty"`
}

// WritePolicies names the per-atom operation for the scalar metadata fields.
// The engine DEFAULT is "preserve" (leave the source's tag untouched), so the
// all-supported-available write policy the snapshot cutover relies on must be
// set EXPLICITLY: every supported field is "write" (the tag comes from the
// effective supplied metadata, the same values that name the output path).
type WritePolicies struct {
	Title       string `json:"title"`
	Subtitle    string `json:"subtitle"`
	Authors     string `json:"authors"`
	Narrators   string `json:"narrators"`
	Series      string `json:"series"`
	Description string `json:"description"`
	Genres      string `json:"genres"`
	Year        string `json:"year"`
	// Publisher owns ©pub (engine >= 2.4.0).
	Publisher string `json:"publisher"`
	// Language owns the freeform language atom (engine >= 2.5.0).
	Language string `json:"language"`
	// ISBN owns the freeform isbn atom (engine >= 2.5.0).
	ISBN string `json:"isbn"`
}

// AllSupportedWritePolicyFor derives the all-supported-available write
// policy for one snapshot: every field that carries a value is written from
// the snapshot (the tag comes from the effective supplied metadata, the same
// values that name the output path), and a field with no value keeps the
// source tag (preserve). The engine rejects a write whose effective value is
// blank, so an unconditional all-write policy fails for partial snapshots.
func AllSupportedWritePolicyFor(m SuppliedMetadata) WritePolicies {
	p := WritePolicies{
		Title:       "preserve",
		Subtitle:    "preserve",
		Authors:     "preserve",
		Narrators:   "preserve",
		Series:      "preserve",
		Description: "preserve",
		Genres:      "preserve",
		Year:        "preserve",
		Publisher:   "preserve",
		Language:    "preserve",
		ISBN:        "preserve",
	}
	if strings.TrimSpace(m.Title) != "" {
		p.Title = "write"
	}
	if m.Subtitle != nil && strings.TrimSpace(*m.Subtitle) != "" {
		p.Subtitle = "write"
	}
	if len(m.Authors) > 0 {
		p.Authors = "write"
	}
	if len(m.Narrators) > 0 {
		p.Narrators = "write"
	}
	if hasSeriesValue(m.Series) {
		p.Series = "write"
	}
	if m.Description != nil && strings.TrimSpace(*m.Description) != "" {
		p.Description = "write"
	}
	if len(m.Genres) > 0 {
		p.Genres = "write"
	}
	if m.Year != nil {
		p.Year = "write"
	}
	if m.Publisher != nil && strings.TrimSpace(*m.Publisher) != "" {
		p.Publisher = "write"
	}
	if m.Language != nil && strings.TrimSpace(*m.Language) != "" {
		p.Language = "write"
	}
	if m.ISBN != nil && strings.TrimSpace(*m.ISBN) != "" {
		p.ISBN = "write"
	}
	return p
}

// hasSeriesValue reports whether the series list carries a value the engine
// can write: any entry with a non-blank name. A blank name is absent, so a
// list of blank entries carries no series value.
func hasSeriesValue(series []SuppliedSeriesEntry) bool {
	for _, e := range series {
		if strings.TrimSpace(e.Name) != "" {
			return true
		}
	}
	return false
}

// UpstreamOnlyPolicies derives the engine write policies for an
// upstream-only job: EVERY scalar field is derived from the snapshot's
// presence of a value — write when the effective metadata carries a
// non-blank value, clear when it does not (never preserve, never a blank
// write). The matched AudiobookDB metadata is authoritative, so a book
// whose record has no subtitle gets subtitle: clear and the engine removes
// the component.
func UpstreamOnlyPolicies(m SuppliedMetadata) WritePolicies {
	p := WritePolicies{
		Title:       "clear",
		Subtitle:    "clear",
		Authors:     "clear",
		Narrators:   "clear",
		Series:      "clear",
		Description: "clear",
		Genres:      "clear",
		Year:        "clear",
		Publisher:   "clear",
		Language:    "clear",
		ISBN:        "clear",
	}
	if strings.TrimSpace(m.Title) != "" {
		p.Title = "write"
	}
	if m.Subtitle != nil && strings.TrimSpace(*m.Subtitle) != "" {
		p.Subtitle = "write"
	}
	if len(m.Authors) > 0 {
		p.Authors = "write"
	}
	if len(m.Narrators) > 0 {
		p.Narrators = "write"
	}
	if hasSeriesValue(m.Series) {
		p.Series = "write"
	}
	if m.Description != nil && strings.TrimSpace(*m.Description) != "" {
		p.Description = "write"
	}
	if len(m.Genres) > 0 {
		p.Genres = "write"
	}
	if m.Year != nil {
		p.Year = "write"
	}
	if m.Publisher != nil && strings.TrimSpace(*m.Publisher) != "" {
		p.Publisher = "write"
	}
	if m.Language != nil && strings.TrimSpace(*m.Language) != "" {
		p.Language = "write"
	}
	if m.ISBN != nil && strings.TrimSpace(*m.ISBN) != "" {
		p.ISBN = "write"
	}
	return p
}

// JobFile is the complete structured job handed to the engine. OutputRoot is
// the engine's claim root AND the final destination: the engine publishes
// every artifact directly under it with atomic no-replace links. Cover and
// Chapters are json.RawMessage because they are struct-tagged policy enums:
// cover "clear" (the supplied default) or {"write":"<abs path>"} for a
// staged local file; chapters {"write":{"chapters":[...]}} (an empty list is
// an explicit clear, a populated list embeds the selected release's
// chapters).
type JobFile struct {
	SchemaVersion int              `json:"schema_version"`
	Inputs        []string         `json:"inputs"`
	InputSupplied SuppliedMetadata `json:"input_supplied"`
	OutputRoot    string           `json:"output_root"`
	PathFormat    string           `json:"path_format"`
	Policies      WritePolicies    `json:"-"`
	// ExtraAtoms is the engine's non-core atom policy ("clear" removes
	// every unowned mp4ameta-named atom; empty/absent preserves). It is a
	// separate top-level job key, not part of the flat policy map.
	ExtraAtoms      string          `json:"extra_atoms,omitempty"`
	CompletedDir    *string         `json:"completed_directory,omitempty"`
	Cover           json.RawMessage `json:"cover,omitempty"`
	Chapters        json.RawMessage `json:"chapters,omitempty"`
	EngineStamp     bool            `json:"engine_stamp,omitempty"`
	CustomStamps    []CustomStamp   `json:"custom_stamps,omitempty"`
	ProcessingStamp string          `json:"processing_stamp,omitempty"`
	// OutputCodec and OutputBitrateKbps are the optional USAC-era audio
	// output contract (engine schema 2/resolver 4, capability-gated). They
	// are omitted for legacy jobs so an older engine still accepts the job
	// unchanged: OutputCodec is "auto" (or omitted), "match", or "usac";
	// OutputBitrateKbps is the resolved effective total audio-stream bitrate
	// in kbit/s for a transcode, omitted for verified stream-copy jobs and
	// blank-target auto jobs.
	OutputCodec       string `json:"output_codec,omitempty"`
	OutputBitrateKbps *int   `json:"output_bitrate_kbps,omitempty"`
}

// CustomStamp is a caller-owned UTF-8 provenance stamp. The engine reserves
// the org.bragibooks namespace for its own stamp vocabulary.
type CustomStamp struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Value     string `json:"value"`
}

// JobFileJSON serializes a job for the engine. The WritePolicies fields
// serialize as the engine's flat top-level policy keys (title, subtitle,
// authors, ...) via an embedded map, which is exactly the shape its
// deny_unknown_fields Job struct expects. Optional processing-stamp fields
// are omitted unless the per-launch capability report enables them.
func JobFileJSON(jf JobFile) ([]byte, error) {
	// Build the flat policy object.
	flat := map[string]string{
		"title":       jf.Policies.Title,
		"subtitle":    jf.Policies.Subtitle,
		"authors":     jf.Policies.Authors,
		"narrators":   jf.Policies.Narrators,
		"series":      jf.Policies.Series,
		"description": jf.Policies.Description,
		"genres":      jf.Policies.Genres,
		"year":        jf.Policies.Year,
		"publisher":   jf.Policies.Publisher,
		"language":    jf.Policies.Language,
		"isbn":        jf.Policies.ISBN,
	}
	// Marshal the non-policy fields into a map, then add the flat keys.
	var base map[string]any
	b, err := json.Marshal(struct {
		SchemaVersion   int              `json:"schema_version"`
		Inputs          []string         `json:"inputs"`
		InputSupplied   SuppliedMetadata `json:"input_supplied"`
		OutputRoot      string           `json:"output_root"`
		PathFormat      string           `json:"path_format"`
		ExtraAtoms      string           `json:"extra_atoms,omitempty"`
		CompletedDir    *string          `json:"completed_directory,omitempty"`
		Cover           json.RawMessage  `json:"cover,omitempty"`
		Chapters        json.RawMessage  `json:"chapters,omitempty"`
		EngineStamp     bool             `json:"engine_stamp,omitempty"`
		CustomStamps    []CustomStamp    `json:"custom_stamps,omitempty"`
		ProcessingStamp string           `json:"processing_stamp,omitempty"`
		OutputCodec     string           `json:"output_codec,omitempty"`
		OutputBitrate   *int             `json:"output_bitrate_kbps,omitempty"`
	}{
		jf.SchemaVersion, jf.Inputs, jf.InputSupplied, jf.OutputRoot,
		jf.PathFormat, jf.ExtraAtoms, jf.CompletedDir, jf.Cover, jf.Chapters,
		jf.EngineStamp, jf.CustomStamps, jf.ProcessingStamp,
		jf.OutputCodec, jf.OutputBitrateKbps,
	})
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &base); err != nil {
		return nil, err
	}
	for k, v := range flat {
		base[k] = v
	}
	return json.Marshal(base)
}

// HasAudioOutputPolicy reports whether the job carries the new audio output
// contract fields. A legacy job has neither field and keeps auto behavior.
func (jf JobFile) HasAudioOutputPolicy() bool {
	return strings.TrimSpace(jf.OutputCodec) != "" || jf.OutputBitrateKbps != nil
}

// NativeCopySingleInput reports whether this job may replace its single
// source file with the published output bytes by file-mode replacement (and
// honor source-byte-preserving policies): exactly one .m4a/.m4b input and no
// re-encode bitrate. A new-mode transcode always carries an explicit
// OutputBitrateKbps, so a USAC/AAC input is not treated as an ordinary AAC
// copy merely because its suffix is .m4a/.m4b.
func (jf JobFile) NativeCopySingleInput() bool {
	if jf.OutputBitrateKbps != nil {
		return false
	}
	return NativeCopySingleInput(jf.Inputs)
}

// machineResult is the engine's single machine-execution document: one
// status plus every produced artifact per group, with diagnosed errors. The
// worker validates and publishes from this, never by scanning for the
// newest file.
type machineResult struct {
	SchemaVersion   int    `json:"schema_version"`
	ResolverVersion string `json:"resolver_version"`
	Status          string `json:"status"`
	// Pid is the engine process's own pid, which is what it names its
	// staging siblings with. Absent (nil) when the engine does not
	// report it; the caller then falls back to the direct child's pid
	// (correct for a bare engine, wrong for a wrapper — see RunJob).
	Pid *int `json:"pid"`
	// Error is the setup-level diagnosed error when the run failed before
	// producing any group outcome.
	Error  *string  `json:"error"`
	Groups []mGroup `json:"groups"`
}

type mGroup struct {
	Group      string      `json:"group"`
	Outcome    string      `json:"outcome"`
	Artifacts  []mArtifact `json:"artifacts"`
	FilesMoved bool        `json:"files_moved"`
	Error      *string     `json:"error"`
	// Warnings carries the group's non-fatal notices (e.g. a degraded
	// preserved subtitle). The engine emits it only when non-empty.
	Warnings []string `json:"warnings,omitempty"`
}

type mArtifact struct {
	RelativePath string `json:"relative_path"`
	Kind         string `json:"kind"`
	Exists       bool   `json:"exists"`
}

// jobPreviewResult is the engine's non-mutating preview document: the exact
// sanitized relative path the run WOULD produce plus the effective metadata
// it resolved. Preview is exact in supplied mode (no catalog request).
type jobPreviewResult struct {
	SchemaVersion   int              `json:"schema_version"`
	ResolverVersion string           `json:"resolver_version"`
	PathFormat      string           `json:"path_format"`
	RelativePath    string           `json:"relative_path"`
	Metadata        *PreviewMetadata `json:"metadata"`
}

// PreviewMetadata is the effective resolved metadata the preview reports. It
// mirrors the engine's BookMetadata projection for the supported fields
// (engine >= 2.5.0: a series LIST, plus language and ISBN). ASIN,
// ReleaseID, Language, and ISBN are *string without omitempty: the engine's
// Option<String> fields serialize as null when absent, and a preview that
// supplies a value must report it back verbatim (the Match and editor
// surfaces compare preview metadata against the queued job's snapshot).
type PreviewMetadata struct {
	MetadataID  string               `json:"metadata_id"`
	BookID      string               `json:"book_id"`
	ASIN        *string              `json:"asin"`
	ReleaseID   *string              `json:"release_id"`
	Title       string               `json:"title"`
	Subtitle    *string              `json:"subtitle"`
	Authors     []string             `json:"authors"`
	Narrators   []string             `json:"narrators"`
	Series      []PreviewSeriesEntry `json:"series"`
	Description string               `json:"description"`
	Genres      []string             `json:"genres"`
	Year        *int                 `json:"year"`
	Publisher   *string              `json:"publisher"`
	Language    *string              `json:"language"`
	ISBN        *string              `json:"isbn"`
}

// PreviewSeriesEntry is one series entry in the preview's effective metadata,
// mirroring the engine's SeriesEntry serialization ({name, position}).
type PreviewSeriesEntry struct {
	Name     string  `json:"name"`
	Position *string `json:"position"`
}

// JobPreviewResponse is the JSON shape served to the Match and Settings
// preview surfaces. RelativePath is the path execution will produce
// (sanitized); it is distinct from a successful filesystem publication.
type JobPreviewResponse struct {
	Engine       EngineIdentity   `json:"engine"`
	RelativePath string           `json:"relative_path"`
	Metadata     *PreviewMetadata `json:"metadata"`
}

// parseMachineResult decodes and sanity-checks an engine machine result.
func parseMachineResult(b []byte) (machineResult, error) {
	var r machineResult
	if err := json.Unmarshal(b, &r); err != nil {
		return machineResult{}, fmt.Errorf("parse machine result: %w", err)
	}
	return r, nil
}

// parsePreviewResult decodes an engine preview result.
func parsePreviewResult(b []byte) (jobPreviewResult, error) {
	var r jobPreviewResult
	if err := json.Unmarshal(b, &r); err != nil {
		return jobPreviewResult{}, fmt.Errorf("parse preview result: %w", err)
	}
	return r, nil
}
