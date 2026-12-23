package audio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SourceMetadataSchema is the payload schema version carried in every
// SourceMetadata document. Version 2 adds the per-field Truncated flag;
// version 3 adds per-audio-stream evidence (codec, profile, bitrate, channel
// layout, sample rate, and audio configuration) for every audio stream so
// codec and bitrate decisions never infer USAC from an AAC codec_name or a
// file suffix alone. Older payloads cannot express that evidence: a reader
// must treat them as incomplete evidence for codec/bitrate decisions (see
// api.sourceMetadataComplete) and re-probe the source first.
const SourceMetadataSchema = 3

// Field keys used in SourceMetadata.Fields.
const (
	FieldTitle                = "title"
	FieldAuthor               = "author"
	FieldNarrator             = "narrator"
	FieldSeries               = "series"
	FieldSeriesPart           = "series_part"
	FieldDate                 = "date"
	FieldPublisher            = "publisher"
	FieldLanguage             = "language"
	FieldASIN                 = "asin"
	FieldAudiobookdbBookID    = "audiobookdb_book_id"
	FieldAudiobookdbReleaseID = "audiobookdb_release_id"
)

// Source value constants: where a field's value came from.
const (
	SourceEmbedded = "embedded"
	SourceFilename = "filename"
	// SourceDegraded is the empty source marker for degraded rows.
	SourceDegraded = ""
)

// Status value constants: the per-field extraction outcome.
const (
	StatusPresent = "present"
	StatusMissing = "missing"
	StatusError   = "error"
)

// SourceField is one normalized metadata field with its provenance and
// per-field outcome.
type SourceField struct {
	Values []string `json:"values"` // distinct, first-seen order; >1 = preserved contradiction
	Source string   `json:"source"` // "embedded" | "filename" | ""
	Status string   `json:"status"` // "present" | "missing" | "error"
	Error  string   `json:"error,omitempty"`
	// Truncated marks a value list the per-field cap cut short: further
	// distinct values existed in the source and were dropped. It is
	// evidence about THIS field only — the snapshot-level Truncated flag
	// covers discovery, probe, and raw-tag bounds.
	Truncated bool `json:"truncated,omitempty"`
}

// SourceAudioStream is one probed audio stream's measured configuration.
// FFprobe reports USAC as codec_name "aac" with the "xHE-AAC" profile, so the
// profile and normalized audio configuration are retained alongside the
// codec name; no consumer may infer USAC from Codec alone.
type SourceAudioStream struct {
	Index              int    `json:"index,omitempty"`
	Codec              string `json:"codec,omitempty"`
	Profile            string `json:"profile,omitempty"`
	AudioBitrateBPS    int64  `json:"audio_bitrate_bps,omitempty"`
	Channels           int    `json:"channels,omitempty"`
	ChannelLayout      string `json:"channel_layout,omitempty"`
	SampleRate         int    `json:"sample_rate,omitempty"`
	SampleFormat       string `json:"sample_format,omitempty"`
	BitsPerSample      int    `json:"bits_per_sample,omitempty"`
	CodecTag           string `json:"codec_tag,omitempty"`
	AudioConfiguration string `json:"audio_configuration,omitempty"`
}

// SourceFile is one probed file's measured outcome.
type SourceFile struct {
	File            string  `json:"file"` // basename
	DurationSeconds float64 `json:"duration_seconds"`
	SizeBytes       int64   `json:"size_bytes,omitempty"`
	Error           string  `json:"error,omitempty"`
	// Optional measurements are additive: older snapshots without them
	// remain valid and consumers can render the values as unavailable.
	// The top-level summary mirrors the first audio stream; AudioStreams
	// carries every audio stream in probe order.
	Codec              string              `json:"codec,omitempty"`
	Profile            string              `json:"profile,omitempty"`
	AudioBitrateBPS    int64               `json:"audio_bitrate_bps,omitempty"`
	Channels           int                 `json:"channels,omitempty"`
	ChannelLayout      string              `json:"channel_layout,omitempty"`
	SampleRate         int                 `json:"sample_rate,omitempty"`
	AudioConfiguration string              `json:"audio_configuration,omitempty"`
	AudioStreams       []SourceAudioStream `json:"audio_streams,omitempty"`
}

// SourceFileTags is one probed file's scope-aware normalized tag map
// (format tags overlaid by the first audio stream's, case-folded with
// stream scope winning collisions — the map the field projection runs
// from), retained for recoverability.
type SourceFileTags struct {
	File string            `json:"file"` // basename
	Tags map[string]string `json:"tags"`
}

// SourceMetadata is the per-book snapshot of what the source itself says:
// embedded tags, embedded/filename IDs, and measured durations. It is
// independent of catalog data: a Save-match never touches it.
type SourceMetadata struct {
	Schema      int    `json:"schema"`
	SourceKind  string `json:"source_kind"` // "file" | "folder" | "unknown"
	FilesTotal  int    `json:"files_total"`
	FilesProbed int    `json:"files_probed"`
	Truncated   bool   `json:"truncated"`
	// Degraded marks a snapshot no file produced usable evidence for: the
	// source was unreadable (stat failure), discovery failed, or every
	// probe failed. Its surviving values (e.g. a filename ASIN) are not
	// complete evidence.
	Degraded        bool                   `json:"degraded"`
	DurationSeconds float64                `json:"duration_seconds"` // sum of probed, non-errored files
	Files           []SourceFile           `json:"files"`
	Fields          map[string]SourceField `json:"fields"`
	RawTags         []SourceFileTags       `json:"raw_tags"`
}

// Boundedness of the extraction pass.
const (
	sourceMetadataTimeout = 60 * time.Second
	maxDiscoveredEntries  = 1000
	maxProbedParts        = 100
	// maxDistinctValuesPerField caps the distinct values retained per
	// field in a snapshot's merged value lists. A cap hit is recorded on
	// the field itself (SourceField.Truncated), never inferred by a reader
	// from the retained length: a list of exactly the cap length is
	// indistinguishable from an exactly-capped one.
	maxDistinctValuesPerField = 20
	maxProbeOutputBytes       = 1 << 20 // 1 MiB
	maxProbeStderrBytes       = 512
	maxTagValueBytes          = 2048
	maxRawTagBytes            = 64 << 10 // 64 KiB
)

// asinPattern matches Audible ASINs (case-insensitive; matches are
// normalized to uppercase).
var asinPattern = regexp.MustCompile(`(?i)\bB[A-Z0-9]{9}\b`)

// tagPrecedence maps each normalized field to its candidate tag keys in
// priority order (first present wins; keys compared case-insensitively).
var tagPrecedence = map[string][]string{
	FieldTitle:                {"title"},
	FieldAuthor:               {"album_artist", "author", "artist"},
	FieldNarrator:             {"narratedby", "composer", "artist"},
	FieldSeries:               {"series", "album", "tvshow"},
	FieldSeriesPart:           {"track", "part"},
	FieldDate:                 {"date", "year"},
	FieldPublisher:            {"publisher"},
	FieldLanguage:             {"language"},
	FieldASIN:                 {"audible_asin", "asin"},
	FieldAudiobookdbBookID:    {"audiobookdb_book_id", "adb_book_id"},
	FieldAudiobookdbReleaseID: {"audiobookdb_release_id", "adb_release_id"},
}

// fieldKeys is the fixed set of normalized fields, in stable order.
var fieldKeys = []string{
	FieldTitle, FieldAuthor, FieldNarrator, FieldSeries, FieldSeriesPart,
	FieldDate, FieldPublisher, FieldLanguage, FieldASIN,
	FieldAudiobookdbBookID, FieldAudiobookdbReleaseID,
}

// limitedWriter retains the first maxProbeStderrBytes of a probe's stderr
// and silently discards the rest. It always reports success so the child
// never sees a broken pipe.
type limitedWriter struct{ b []byte }

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := maxProbeStderrBytes - len(w.b); room > 0 {
		keep := min(len(p), room)
		w.b = append(w.b, p[:keep]...)
	}
	return len(p), nil
}

// ExtractSourceMetadata reads the source's embedded tags, IDs, and
// measured durations with ffprobe and returns a complete snapshot.
// Every boundedness outcome — unreadable source, probe failures,
// deadline expiry, empty source — is expressed inside the returned
// snapshot; the returned error is non-nil only for programming-level
// faults.
//
// srcName is the source's IDENTITY: the original path the operator sees,
// used for the ASIN filename fallback and file naming. srcKind is the
// row's KIND, decided by the caller ("file" or "folder"): an indexed
// source's kind is the walk's row type, NOT a fresh stat of srcName —
// the name is mutable, and re-statting it would let a source swapped to
// a directory after the walk enter folder discovery with unpinned child
// paths. "unknown" (standalone callers with no row) classifies by
// stat, as before.
// probePath is what ffprobe actually reads: for an indexed source this is
// the PINNED descriptor's path (the resolved target inside the input
// root), so a symlink swap after the open-time check cannot repoint the
// probe, while srcName keeps the stored metadata naming the real source.
// The two are equal for the standalone (intake) path. srcFile is the
// verified open descriptor for probePath (nil on the standalone path,
// where no descriptor is available): for a file it is handed to the
// ffprobe child via cmd.ExtraFiles so the child probes /dev/fd/3, the
// inherited descriptor, instead of reopening the mutable name; for a
// folder it is the verified directory descriptor that folder discovery
// enumerates through. pinPart,
// when set, is called for each discovered audio part of a folder and
// returns the part's pinned probe path, the part's verified descriptor
// (nil when the part is probed by name), plus a release func (and false
// when the part cannot be pinned, in which case the part is recorded as
// one errored file rather than probing it by name); nil probes every
// part by name.
func ExtractSourceMetadata(ctx context.Context, ffprobe, srcName, probePath, srcKind string, pinPart func(part string) (string, *os.File, func(), bool), srcFile *os.File) (*SourceMetadata, error) {
	passCtx, cancel := context.WithTimeout(ctx, sourceMetadataTimeout)
	defer cancel()

	snap := &SourceMetadata{
		Schema:     SourceMetadataSchema,
		SourceKind: "unknown",
		Fields:     make(map[string]SourceField, len(tagPrecedence)),
	}

	isDir := srcKind == "folder"
	if srcKind != "folder" && srcKind != "file" {
		// No row kind (standalone caller): classify by the source's own
		// stat, the pre-index behavior. A stat failure degrades exactly
		// as before — a vanished source is a degraded snapshot, not a
		// probe of a name that resolves to nothing.
		stat, serr := os.Stat(srcName)
		if serr != nil {
			snap = degradedSnapshot(snap, serr.Error())
			// Filename extraction needs no successful probe: a stat
			// failure (renamed source, vanished file) still leaves a
			// scannable name. Set the field only when a value is found
			// so a clean degradation stays all-error.
			if values := findASINs([]string{filepath.Base(srcName)}); len(values) > 0 {
				snap.Fields[FieldASIN] = SourceField{Values: values, Source: SourceFilename, Status: StatusPresent}
			}
			return snap, nil
		}
		isDir = stat.IsDir()
	}

	var paths, probePaths []string
	var probeFds []*os.File
	var pinClosers []func()
	defer func() {
		for i := len(pinClosers) - 1; i >= 0; i-- {
			pinClosers[i]()
		}
	}()
	if isDir {
		snap.SourceKind = "folder"
		var derr error
		// Discover through the PINNED directory path (probePath), not
		// srcName: for an indexed folder, srcName is the row's mutable
		// pathname, and a symlink swap of that name to an outside
		// directory after openInsideRoot verified it would otherwise be
		// ENUMERATED here — the parts' basenames and count would land in
		// Files/FilesTotal before the part pins refuse the outside files.
		// srcName stays the source's IDENTITY (the stored naming, the
		// ASIN fallback). The two are equal on the standalone path.
		// srcFile is the verified directory descriptor when the caller
		// pinned one (an indexed folder): discovery enumerates through
		// it, so a name swap cannot redirect the walk. nil on the
		// standalone path, which opens the name as before.
		paths, probePaths, probeFds, pinClosers, derr = discoverAndPinAudioFiles(passCtx, probePath, srcFile, snap, pinPart)
		if derr != nil {
			return degradedSnapshot(snap, derr.Error()), nil
		}
	} else {
		snap.SourceKind = "file"
		paths = []string{srcName}
		probePaths = []string{probePath}
		probeFds = []*os.File{srcFile}
	}
	snap.FilesTotal = len(paths)

	if len(paths) == 0 {
		return finalizeEmpty(snap, srcName), nil
	}

	merged, mergedTruncated, probedErrs := probeFiles(passCtx, ffprobe, paths, probePaths, probeFds, snap)
	if probedErrs == len(paths) {
		firstErr := ""
		if len(snap.Files) > 0 {
			firstErr = snap.Files[0].Error
		}
		// Filename extraction needs no successful probe; run it after the
		// degraded override so a found value is not written over by the
		// all-error marking.
		snap = degradedSnapshot(snap, fmt.Sprintf("all %d probed files failed: %s", len(paths), firstErr))
		applyASINFallback(snap, srcName)
		return snap, nil
	}

	mergeFields(snap, merged, mergedTruncated)
	applyASINFallback(snap, srcName)
	return finalize(snap), nil
}

// DegradedSourceMetadata builds the all-error snapshot written when the
// pass cannot run at all (missing ffprobe, failed extraction). It keeps
// the "every source has a row" contract in one place.
func DegradedSourceMetadata(cause string) *SourceMetadata {
	snap := &SourceMetadata{
		Schema:     SourceMetadataSchema,
		SourceKind: "unknown",
		Fields:     make(map[string]SourceField, len(tagPrecedence)),
	}
	return degradedSnapshot(snap, cause)
}

// degradedSnapshot marks every field as errored with cause, leaving a
// structurally complete document. Per-file data (including per-file probe
// errors) is retained: the degraded field message quotes the first file's
// error, and consumers can see which probes failed.
func degradedSnapshot(snap *SourceMetadata, cause string) *SourceMetadata {
	snap.Degraded = true
	for _, f := range fieldKeys {
		snap.Fields[f] = SourceField{Values: []string{}, Source: SourceDegraded, Status: StatusError, Error: cause}
	}
	if snap.Files == nil {
		snap.Files = []SourceFile{}
	}
	if snap.RawTags == nil {
		snap.RawTags = []SourceFileTags{}
	}
	snap.DurationSeconds = 0
	return snap
}

// finalizeEmpty writes a complete snapshot for a source with zero audio
// files. A clean scan marks every field explicitly missing; a truncated
// scan (bound hit before the directory was exhausted) cannot claim the
// unscanned entries held nothing, so the fields are errored instead.
func finalizeEmpty(snap *SourceMetadata, srcPath string) *SourceMetadata {
	snap.Files = []SourceFile{}
	snap.RawTags = []SourceFileTags{}
	for _, f := range fieldKeys {
		if snap.Truncated {
			snap.Fields[f] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusError,
				Error: "extraction incomplete: discovery truncated before audio files were found"}
			continue
		}
		snap.Fields[f] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusMissing}
	}
	// No audio to probe, but the source name can still carry an ASIN —
	// an empty book folder named "... [B0...]" is a real source, not a
	// dead end.
	applyASINFallback(snap, srcPath)
	return snap
}

// discoverAudioFiles walks a source folder incrementally (64-entry
// batches) keeping regular audio files, bounded by maxDiscoveredEntries
// scanned entries, maxProbedParts matched files, and the pass deadline.
// The kept paths are sorted so probe and merge order is deterministic.
// truncated reports that a bound (or the deadline) cut the walk short:
// the kept set is then a first-N projection, not the whole folder.
// dirFile is the verified directory descriptor to enumerate through
// (nil: open the name, the standalone pre-index behavior).
func discoverAudioFiles(ctx context.Context, dir string, dirFile *os.File) ([]string, bool, error) {
	// Enumerate THROUGH the verified directory descriptor when one is
	// available (an indexed folder): the entries come from the pinned fd,
	// so a swap of the directory's name cannot redirect the walk. With no
	// descriptor (the standalone path) we open the name, the documented
	// pre-index behavior, and own that open for the duration of the walk.
	d := dirFile
	if d == nil {
		opened, err := os.Open(dir)
		if err != nil {
			return nil, false, err
		}
		defer opened.Close()
		d = opened
	}

	var kept []string
	scanned := 0
	truncated := false
	for {
		batch, readErr := d.ReadDir(64)
		for _, e := range batch {
			scanned++
			if e.Type().IsRegular() && IsAudioFile(e.Name()) {
				kept = append(kept, filepath.Join(dir, e.Name()))
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, false, readErr
		}
		if ctx.Err() != nil || scanned >= maxDiscoveredEntries || len(kept) >= maxProbedParts {
			truncated = true
			break
		}
	}
	sort.Strings(kept)
	if len(kept) > maxProbedParts {
		kept = kept[:maxProbedParts]
	}
	return kept, truncated, nil
}

// discoverAndPinAudioFiles discovers the folder's audio parts and, when
// pinPart is set, pins EVERY part (same open-time containment rule the
// source's own open used) before any probe runs: a part swapped to an
// escaping (or special) file between discovery and probe would otherwise
// be probed by its name and persisted. probePaths[i] is what ffprobe
// reads for paths[i] (the pinned descriptor's path when pinned, the
// part's own name when pinPart is nil, and the EMPTY sentinel when the
// part failed to pin — a failed pin is recorded as one errored file and
// NOT probed, so one bad part degrades one file, not the folder).
// probeFds[i] is the verified descriptor for probePaths[i] (nil when the
// part is probed by name, so no descriptor can be handed to the child).
// The returned closers release the pinned descriptors; the caller owns
// them for the pass's duration. Truncation (a discovery/probe bound or
// the deadline) is derived from the kept set, so a pin that adds no
// discovery of its own cannot masquerade as one. dirFile is the
// verified directory descriptor to enumerate through (nil: the
// standalone path opens the name).
func discoverAndPinAudioFiles(ctx context.Context, dir string, dirFile *os.File, snap *SourceMetadata, pinPart func(part string) (string, *os.File, func(), bool)) ([]string, []string, []*os.File, []func(), error) {
	kept, truncated, err := discoverAudioFiles(ctx, dir, dirFile)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if truncated {
		snap.Truncated = true
	}
	probePaths := make([]string, len(kept))
	for i, part := range kept {
		probePaths[i] = part
	}
	if pinPart == nil {
		return kept, probePaths, nil, nil, nil
	}
	probeFds := make([]*os.File, len(kept))
	var closers []func()
	for i, part := range kept {
		p, f, closer, ok := pinPart(part)
		if !ok {
			// The pin refused this part: probe it by name would
			// re-follow the swap, so it is recorded as one errored
			// file (the empty probePath sentinel) instead.
			probePaths[i] = ""
			continue
		}
		probePaths[i] = p
		probeFds[i] = f
		closers = append(closers, closer)
	}
	return kept, probePaths, probeFds, closers, nil
}

// probeFiles runs ffprobe over every path in order, recording per-file
// duration and effective tags, and returns the merged per-field value
// lists plus the set of fields whose list the per-field cap cut short.
// Returns the number of files whose probe failed. paths are the
// source-identity names (stored in the snapshot's Files/RawTags);
// probePaths is what ffprobe actually reads — the pinned descriptor's
// path for an indexed part, the part's own name otherwise — and is
// parallel to paths (equal when nothing was pinned). An EMPTY probePath
// marks a part that could not be pinned (vanished, or swapped to an
// escaping/special file between discovery and pin): it is recorded as
// one errored file and NOT probed by name — probing the name would
// re-follow exactly the swap the pin refused. probeFds, when parallel
// to paths, carries each part's verified descriptor for the fd hand-off
// (bindProbe); a nil slot means the part is probed by name.
func probeFiles(ctx context.Context, ffprobe string, paths, probePaths []string, probeFds []*os.File, snap *SourceMetadata) (map[string][]string, map[string]bool, int) {
	merged := make(map[string][]string, len(tagPrecedence))
	seen := make(map[string]map[string]bool, len(tagPrecedence))
	truncated := make(map[string]bool, len(tagPrecedence))
	probedErrs := 0
	rawBytes := 0

	for i, path := range paths {
		if ctx.Err() != nil || rawBytes > maxRawTagBytes {
			snap.Truncated = true
			break
		}
		probePath := probePaths[i]
		snap.Files = append(snap.Files, SourceFile{File: filepath.Base(path)})
		if probePath == "" {
			// Refused pin: recorded as one errored file and NOT probed —
			// it must not count as probed, or a folder with one probed +
			// one refused part would report zero unprobed files,
			// contradicting the per-file error.
			snap.Files[len(snap.Files)-1].Error = "part not pinned (vanished or escaped the input root); not probed"
			probedErrs++
			continue
		}
		var fd *os.File
		if len(probeFds) == len(paths) {
			fd = probeFds[i]
		}
		if fd != nil {
			if info, err := fd.Stat(); err == nil {
				snap.Files[len(snap.Files)-1].SizeBytes = info.Size()
			}
		} else if info, err := os.Stat(path); err == nil {
			snap.Files[len(snap.Files)-1].SizeBytes = info.Size()
		}
		snap.FilesProbed++
		tags, duration, quality, probeErr := probeOne(ctx, ffprobe, probePath, fd)
		if probeErr != "" {
			snap.Files[len(snap.Files)-1].Error = probeErr
			probedErrs++
			continue
		}
		snap.Files[len(snap.Files)-1].DurationSeconds = duration
		applyProbeQuality(&snap.Files[len(snap.Files)-1], quality)
		snap.DurationSeconds += duration

		// Retention cap: stop adding raw entries, keep merged values.
		approx := len(filepath.Base(path))
		for k, v := range tags {
			approx += len(k) + len(v) + 8
		}
		if rawBytes+approx <= maxRawTagBytes {
			snap.RawTags = append(snap.RawTags, SourceFileTags{File: filepath.Base(path), Tags: tags})
			rawBytes += approx
		} else {
			snap.Truncated = true
		}

		// The per-file projection (FileSnapshotFromFolder) and the
		// folder merge both run against the same normalized map: the
		// scope-aware fold with stream scope winning, so a derived
		// child snapshot equals what a standalone probe would produce.
		mergeDoc(merged, seen, truncated, tags)
	}
	return merged, truncated, probedErrs
}

// mergeDoc folds one file's lowercased-key tags into the per-field value
// lists (distinct, first-seen order, capped per field).
func mergeDoc(merged map[string][]string, seen map[string]map[string]bool, truncated map[string]bool, doc map[string]string) {
	for field, keys := range tagPrecedence {
		for _, key := range keys {
			value, ok := doc[key]
			if !ok {
				continue
			}
			if field == FieldSeriesPart {
				if slash := strings.IndexByte(value, '/'); slash >= 0 {
					value = value[:slash]
				}
			}
			if value == "" {
				continue
			}
			addValue(merged, seen, truncated, field, value)
			break
		}
	}
}

// addValue appends one distinct value to a field's list and records a cap
// hit on that field. The cap is silent evidence-wise unless it is
// recorded here: a retained list of exactly maxDistinctValuesPerField
// entries is otherwise indistinguishable from an exactly-capped one, and
// a reader cannot tell a dropped differing value from a duplicate.
func addValue(merged map[string][]string, seen map[string]map[string]bool, truncated map[string]bool, field, value string) {
	if s, ok := seen[field]; ok {
		if s[value] {
			return
		}
		if len(merged[field]) >= maxDistinctValuesPerField {
			truncated[field] = true
			return
		}
		s[value] = true
	} else {
		seen[field] = map[string]bool{value: true}
	}
	merged[field] = append(merged[field], value)
}

// probeQuality contains optional measurements from every audio stream. A
// missing or invalid ffprobe field stays at its zero value and is not an
// extraction failure.
type probeQuality struct {
	Streams []SourceAudioStream
}

type probeStream struct {
	Index          int               `json:"index"`
	CodecType      string            `json:"codec_type"`
	CodecName      string            `json:"codec_name"`
	Profile        string            `json:"profile"`
	BitRate        string            `json:"bit_rate"`
	Channels       int               `json:"channels"`
	ChannelLayout  string            `json:"channel_layout"`
	SampleRate     string            `json:"sample_rate"`
	SampleFormat   string            `json:"sample_fmt"`
	BitsPerSample  int               `json:"bits_per_sample"`
	CodecTagString string            `json:"codec_tag_string"`
	Duration       string            `json:"duration"`
	Tags           map[string]string `json:"tags"`
}

// probeOne runs a single bounded ffprobe and returns the scope-aware
// normalized tag map, parsed duration, optional audio quality, and an error
// message ("" on success). f is the verified open descriptor for path
// (nil: probe by name); on darwin/BSD it is handed to the child via
// cmd.ExtraFiles so the child probes /dev/fd/3, the inherited descriptor,
// instead of reopening the mutable name.
func probeOne(ctx context.Context, ffprobe, path string, f *os.File) (map[string]string, float64, probeQuality, string) {
	probePath, extra := bindProbe(path, f)
	// ffprobe infers the format from file content, so a crafted playlist
	// or container can reference remote resources; restrict it to local
	// protocols. `file` is always needed: a pinned probe reads its
	// descriptor through a file-protocol path (/dev/fd/3 on darwin/BSD,
	// /proc/<pid>/fd/<n> on Linux, an NT device path on Windows), so
	// dropping `file` would break the primary open. The whitelist still
	// blocks remote protocols (http, tcp, udp, …), which is the main
	// risk a reference-bearing format (playlist) introduces.
	whitelist := "file,pipe,data"
	cmd := exec.CommandContext(ctx, ffprobe,
		"-protocol_whitelist", whitelist,
		"-v", "error", "-print_format", "json", "-show_format", "-show_streams", probePath)
	if extra != nil {
		cmd.ExtraFiles = []*os.File{extra}
	}
	stderr := &limitedWriter{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, probeQuality{}, fmt.Sprintf("probe pipe: %v", err)
	}
	// The whole tree: a deadline-cancelled probe must kill the ffprobe
	// wrapper AND everything it spawned (the process-tree pattern the
	// intake extractors already use). A wrapper whose descendant retains
	// the probe pipe would otherwise hold the write end open and block the
	// pipe read past the deadline, pinning the shared slot.
	tree, terr := newProcessTree(cmd)
	if terr != nil {
		return nil, 0, probeQuality{}, fmt.Sprintf("process tree: %v", terr)
	}
	cmd.Cancel = func() error { return tree.kill() }
	// Guard against any writer we could not kill: force Wait to return
	// shortly after cancel instead of blocking on inherited pipes.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		tree.finish()
		return nil, 0, probeQuality{}, fmt.Sprintf("start probe: %v", err)
	}
	// Constrain the child to the tree NOW, before it can spawn descendants
	// that would escape a cancel-time assignment.
	if serr := tree.start(cmd); serr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tree.finish()
		return nil, 0, probeQuality{}, fmt.Sprintf("start probe: %v", serr)
	}

	// reap kills the child and reaps it after closing stdout, so an early
	// return leaves no process blocked on the pipe.
	reap := func() {
		_ = stdout.Close()
		_ = tree.kill()
		_ = cmd.Wait()
		tree.finish()
	}

	var out []byte
	tmp := make([]byte, 32*1024)
	for {
		n, rerr := io.ReadFull(stdout, tmp)
		if n > 0 {
			out = append(out, tmp[:n]...)
		}
		if len(out) > maxProbeOutputBytes {
			reap()
			return nil, 0, probeQuality{}, "probe output exceeds 1 MiB"
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			reap()
			return nil, 0, probeQuality{}, fmt.Sprintf("read probe output: %v; stderr: %s", rerr, string(stderr.b))
		}
	}
	runErr := cmd.Wait()
	tree.finish()
	if runErr != nil {
		return nil, 0, probeQuality{}, fmt.Sprintf("ffprobe: %v; stderr: %s", runErr, string(stderr.b))
	}

	var doc struct {
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
		Streams []probeStream `json:"streams"`
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&doc); err != nil {
		return nil, 0, probeQuality{}, fmt.Sprintf("parse probe output: %v", err)
	}

	tags := foldProbeTags(doc.Format.Tags, firstAudioStreamTags(doc.Streams))
	quality := audioStreamQuality(doc.Streams)

	duration, _ := strconv.ParseFloat(doc.Format.Duration, 64)
	audioDurations := make([]float64, 0, len(quality.Streams))
	for _, s := range doc.Streams {
		if s.CodecType != "audio" {
			continue
		}
		streamDuration := duration
		if d, err := strconv.ParseFloat(strings.TrimSpace(s.Duration), 64); err == nil && d > 0 {
			streamDuration = d
		}
		audioDurations = append(audioDurations, streamDuration)
	}
	if duration <= 0 && len(audioDurations) > 0 {
		duration = audioDurations[0]
	}
	for i := range quality.Streams {
		if quality.Streams[i].AudioBitrateBPS > 0 {
			continue
		}
		bitrateDuration := duration
		if i < len(audioDurations) && audioDurations[i] > 0 {
			bitrateDuration = audioDurations[i]
		}
		if bitrateDuration > 0 {
			if bps := deriveAudioBitrateFromPackets(ctx, ffprobe, probePath, extra, i, bitrateDuration); bps > 0 {
				quality.Streams[i].AudioBitrateBPS = bps
			}
		}
	}
	return tags, duration, quality, ""
}

// firstAudioStreamTags returns the tags of the first audio stream, or nil.
func firstAudioStreamTags(streams []probeStream) map[string]string {
	for _, s := range streams {
		if s.CodecType == "audio" {
			return s.Tags
		}
	}
	return nil
}

// audioStreamQuality maps every audio stream in probe order. A missing or
// malformed optional field stays at its zero value; codec and profile are
// retained verbatim (trimmed) so USAC detection can use the xHE-AAC profile.
func audioStreamQuality(streams []probeStream) probeQuality {
	var quality probeQuality
	for _, s := range streams {
		if s.CodecType != "audio" {
			continue
		}
		stream := SourceAudioStream{
			Index:         s.Index,
			Codec:         strings.TrimSpace(s.CodecName),
			Profile:       strings.TrimSpace(s.Profile),
			Channels:      s.Channels,
			ChannelLayout: strings.TrimSpace(s.ChannelLayout),
			SampleFormat:  strings.TrimSpace(s.SampleFormat),
			BitsPerSample: s.BitsPerSample,
			CodecTag:      strings.TrimSpace(s.CodecTagString),
		}
		if bitrate, err := strconv.ParseInt(strings.TrimSpace(s.BitRate), 10, 64); err == nil && bitrate > 0 {
			stream.AudioBitrateBPS = bitrate
		} else if bitrate, ok := probeTagBitrate(s.Tags); ok {
			stream.AudioBitrateBPS = bitrate
		}
		if rate, err := strconv.Atoi(strings.TrimSpace(s.SampleRate)); err == nil && rate > 0 {
			stream.SampleRate = rate
		}
		stream.AudioConfiguration = audioConfigurationLabel(stream.Codec, stream.Profile)
		quality.Streams = append(quality.Streams, stream)
	}
	return quality
}

// probeTagBitrate reads the conventional per-stream BPS tag (case-insensitive)
// when ffprobe omits bit_rate. The tag is audio-only evidence; container
// bit_rate includes cover art and overhead and is deliberately not used.
func probeTagBitrate(tags map[string]string) (int64, bool) {
	for k, v := range tags {
		if !strings.EqualFold(strings.TrimSpace(k), "BPS") {
			continue
		}
		bitrate, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err == nil && bitrate > 0 {
			return bitrate, true
		}
	}
	return 0, false
}

// applyProbeQuality updates a file's summary fields and per-stream evidence
// from one probe result. The first audio stream stays the compatibility
// summary carried by older consumers.
func applyProbeQuality(file *SourceFile, quality probeQuality) {
	if len(quality.Streams) == 0 {
		return
	}
	file.AudioStreams = append([]SourceAudioStream(nil), quality.Streams...)
	first := quality.Streams[0]
	file.Codec = first.Codec
	file.Profile = first.Profile
	file.AudioBitrateBPS = first.AudioBitrateBPS
	file.Channels = first.Channels
	file.ChannelLayout = first.ChannelLayout
	file.SampleRate = first.SampleRate
	file.AudioConfiguration = first.AudioConfiguration
}

// deriveAudioBitrateFromPackets derives an audio-only bitrate from the audio
// packet sizes and the stream duration. The ffprobe output is streamed and
// summed without buffering, and the pass inherits the caller's deadline. Any
// failure yields 0 (evidence remains unavailable).
func deriveAudioBitrateFromPackets(ctx context.Context, ffprobe, probePath string, extra *os.File, audioOrdinal int, duration float64) int64 {
	if duration <= 0 {
		return 0
	}
	if extra != nil {
		// The initial metadata probe consumed this descriptor. Seek it before
		// handing the same open file description to the packet probe so darwin/BSD
		// /dev/fd readers start at byte zero instead of EOF.
		if _, err := extra.Seek(0, io.SeekStart); err != nil {
			return 0
		}
	}
	cmd := exec.CommandContext(ctx, ffprobe,
		"-protocol_whitelist", "file,pipe,data",
		"-v", "error", "-select_streams", fmt.Sprintf("a:%d", audioOrdinal),
		"-show_entries", "packet=size", "-of", "csv=p=0", probePath)
	if extra != nil {
		cmd.ExtraFiles = []*os.File{extra}
	}
	tree, err := newProcessTree(cmd)
	if err != nil {
		return 0
	}
	cmd.Cancel = func() error { return tree.kill() }
	cmd.WaitDelay = 5 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		tree.finish()
		return 0
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		tree.finish()
		return 0
	}
	if err := tree.start(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tree.finish()
		return 0
	}
	var totalBytes int64
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64), 64)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		size, parseErr := strconv.ParseInt(line, 10, 64)
		if parseErr == nil && size > 0 {
			totalBytes += size
		}
	}
	scanErr := scanner.Err()
	_ = stdout.Close()
	waitErr := cmd.Wait()
	tree.finish()
	if scanErr != nil || waitErr != nil || totalBytes <= 0 {
		return 0
	}
	return int64(float64(totalBytes) * 8.0 / duration)
}

// foldProbeTags case-folds the format/stream tag overlay into a lowercase
// key map. A same-key/different-case collision (TITLE vs title) is decided
// by scope (the narrower stream scope wins), and a collision WITHIN one
// scope is decided by lexicographic key order — never map iteration order
// (finding: nondeterministic extracted values). Collecting the source pairs
// first and inserting them in sorted (scope, key) order makes the winner of
// any collision deterministic. Values are capped at maxTagValueBytes.
func foldProbeTags(formatTags, streamTags map[string]string) map[string]string {
	type tagPair struct {
		scope int // 0 = format, 1 = stream
		key   string
		val   string
	}
	var pairs []tagPair
	for k, v := range formatTags {
		pairs = append(pairs, tagPair{scope: 0, key: k, val: v})
	}
	for k, v := range streamTags {
		pairs = append(pairs, tagPair{scope: 1, key: k, val: v})
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].scope != pairs[j].scope {
			return pairs[i].scope < pairs[j].scope
		}
		if pairs[i].key != pairs[j].key {
			return pairs[i].key < pairs[j].key
		}
		return false
	})
	lowered := make(map[string]string, len(pairs))
	for _, p := range pairs {
		lowered[strings.ToLower(p.key)] = p.val
	}
	for k, v := range lowered {
		if len(v) > maxTagValueBytes {
			lowered[k] = v[:maxTagValueBytes] + "…"
		}
	}
	return lowered
}

// mergeFields turns the accumulated value lists into per-field states.
// truncated carries the fields whose list the per-field cap cut short; the
// flag rides on the field so a reader never has to infer it from the
// retained length.
func mergeFields(snap *SourceMetadata, merged map[string][]string, truncated map[string]bool) {
	for _, f := range fieldKeys {
		values := merged[f]
		if len(values) > 0 {
			snap.Fields[f] = SourceField{Values: values, Source: SourceEmbedded, Status: StatusPresent,
				Truncated: truncated[f]}
			continue
		}
		if !snap.incomplete() {
			snap.Fields[f] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusMissing}
			continue
		}
		snap.Fields[f] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusError, Error: snap.incompleteMsg()}
	}
}

// incomplete reports whether the pass ended without a clean probe of
// every file: a degraded pass (unreadable source, discovery failure, or
// all probes failed), unprobed files, truncated discovery, or any probe
// error — in each case a field that came up empty cannot claim the
// source "has no such tag", and a surviving value is not complete
// evidence.
func (s *SourceMetadata) incomplete() bool {
	if s.Degraded || s.Truncated || s.FilesProbed < s.FilesTotal {
		return true
	}
	for _, file := range s.Files {
		if file.Error != "" {
			return true
		}
	}
	return false
}

// Complete reports whether the pass ended with a clean probe of every
// discovered file: not degraded, no truncation, no unprobed files, and
// no per-file probe errors. A field value that survived a partial pass
// is not complete evidence.
func (s *SourceMetadata) Complete() bool {
	return !s.incomplete()
}

// incompleteMsg is the shared message for fields that came up empty under
// an incomplete pass.
func (s *SourceMetadata) incompleteMsg() string {
	errored := 0
	for _, file := range s.Files {
		if file.Error != "" {
			errored++
		}
	}
	return fmt.Sprintf("extraction incomplete: %d errored, %d unprobed of %d files",
		errored, s.FilesTotal-s.FilesProbed, s.FilesTotal)
}

// stripAudioExt removes a trailing audio extension (case-insensitive) from
// name. It matches only the known container list, never filepath.Ext: a
// name that is not an audio file — a folder such as
// "M.R. Forbes - Book {B0GVPM58JP}" — must come through untouched, since
// filepath.Ext would cut at the first dot and destroy the ASIN.
func stripAudioExt(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range audioExtensions {
		if strings.HasSuffix(lower, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// findASINs scans basenames (audio extension stripped) for ASINs,
// returning the distinct matches normalized to uppercase in first-seen
// order.
func findASINs(names []string) []string {
	seen := map[string]bool{}
	var values []string
	for _, name := range names {
		stripped := stripAudioExt(name)
		for _, m := range asinPattern.FindAllString(stripped, -1) {
			upper := strings.ToUpper(m)
			if !seen[upper] {
				seen[upper] = true
				values = append(values, upper)
			}
		}
	}
	return values
}

// applyASINFallback scans basenames for an ASIN when no embedded value
// exists.
func applyASINFallback(snap *SourceMetadata, srcPath string) {
	if f, ok := snap.Fields[FieldASIN]; ok && len(f.Values) > 0 {
		return
	}

	names := []string{filepath.Base(srcPath)}
	for _, file := range snap.Files {
		names = append(names, file.File)
	}
	values := findASINs(names)
	if len(values) > 0 {
		snap.Fields[FieldASIN] = SourceField{Values: values, Source: SourceFilename, Status: StatusPresent}
		return
	}
	// A degraded all-error pass already wrote the ASIN field with its own
	// cause; without a filename value there is nothing to improve, so keep
	// the degraded field rather than re-deriving a narrower error message.
	if f, ok := snap.Fields[FieldASIN]; ok && f.Source == SourceDegraded {
		return
	}
	if !snap.incomplete() {
		snap.Fields[FieldASIN] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusMissing}
		return
	}
	snap.Fields[FieldASIN] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusError, Error: snap.incompleteMsg()}
}

// finalize guarantees JSON-serializable non-nil slices on a successful
// (non-degraded, non-empty) snapshot.
func finalize(snap *SourceMetadata) *SourceMetadata {
	if snap.Files == nil {
		snap.Files = []SourceFile{}
	}
	if snap.RawTags == nil {
		snap.RawTags = []SourceFileTags{}
	}
	for _, f := range fieldKeys {
		if sf, ok := snap.Fields[f]; ok && sf.Values == nil {
			sf.Values = []string{}
			snap.Fields[f] = sf
		}
	}
	return snap
}

// IsUSACProfile reports whether an ffprobe profile names USAC (xHE-AAC/AOT
// 42). A bare codec_name is never enough: FFprobe reports USAC as AAC.
func IsUSACProfile(profile string) bool {
	p := strings.ToLower(strings.TrimSpace(profile))
	switch p {
	case "usac", "xhe-aac", "xhe_aac", "xhe aac", "aot 42", "aot42", "aot-42":
		return true
	}
	return strings.Contains(p, "xhe-aac")
}

// IsUSAC reports whether a probed codec/profile pair names USAC.
func IsUSAC(codec, profile string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	if c == "usac" {
		return true
	}
	return c == "aac" && IsUSACProfile(profile)
}

// audioConfigurationLabel normalizes the probed codec/profile configuration.
// USAC gets its own label so display never falls back to the raw "aac".
func audioConfigurationLabel(codec, profile string) string {
	c := strings.ToLower(strings.TrimSpace(codec))
	if IsUSAC(c, profile) {
		return "USAC"
	}
	p := strings.TrimSpace(profile)
	if p == "" {
		return c
	}
	if c == "" {
		return p
	}
	return c + " " + p
}

// IsUSAC reports whether this stream's probed configuration is USAC.
func (s SourceAudioStream) IsUSAC() bool { return IsUSAC(s.Codec, s.Profile) }

// DisplayCodec returns the operator-facing codec label: USAC for an xHE-AAC
// stream, otherwise the probed codec name unchanged.
func (s SourceAudioStream) DisplayCodec() string {
	if s.IsUSAC() {
		return "USAC"
	}
	return strings.ToLower(strings.TrimSpace(s.Codec))
}

// AudioStreamRecords returns per-stream audio evidence, synthesizing one
// record from the first-stream summary fields for a legacy snapshot that
// predates schema 3's AudioStreams list. The synthesized record carries only
// what the legacy snapshot actually retained; it cannot classify USAC.
func (f SourceFile) AudioStreamRecords() []SourceAudioStream {
	if len(f.AudioStreams) > 0 {
		return append([]SourceAudioStream(nil), f.AudioStreams...)
	}
	if f.Codec == "" && f.AudioBitrateBPS == 0 && f.Profile == "" && f.Channels == 0 && f.SampleRate == 0 && f.ChannelLayout == "" {
		return nil
	}
	return []SourceAudioStream{{
		Codec:              f.Codec,
		Profile:            f.Profile,
		AudioBitrateBPS:    f.AudioBitrateBPS,
		Channels:           f.Channels,
		ChannelLayout:      f.ChannelLayout,
		SampleRate:         f.SampleRate,
		AudioConfiguration: f.AudioConfiguration,
	}}
}

// DisplayCodec returns the operator-facing codec label for the file's first
// audio stream (USAC for xHE-AAC), or "" when no codec was measured.
func (f SourceFile) DisplayCodec() string {
	streams := f.AudioStreamRecords()
	if len(streams) == 0 {
		return ""
	}
	return streams[0].DisplayCodec()
}

// PrimaryAudioBitrateBPS returns the first-stream audio bitrate, falling
// back to the stream evidence when only AudioStreams carries it.
func (f SourceFile) PrimaryAudioBitrateBPS() int64 {
	if f.AudioBitrateBPS > 0 {
		return f.AudioBitrateBPS
	}
	streams := f.AudioStreamRecords()
	if len(streams) == 0 {
		return 0
	}
	return streams[0].AudioBitrateBPS
}

// ExtractSourceFilesMetadata probes exactly the named audio files and
// returns a current-schema SourceMetadata carrying per-stream evidence for
// each. It is the queue path's re-probe for inputs whose stored snapshot
// predates the current schema or lacks an input. Per-file probe failures are
// recorded in Files; a nil error means the probe pass completed, not that
// every file succeeded.
func ExtractSourceFilesMetadata(ctx context.Context, ffprobe string, paths []string) (*SourceMetadata, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("no audio files to probe")
	}
	if ffprobe == "" {
		return nil, fmt.Errorf("ffprobe binary is not set")
	}
	passCtx, cancel := context.WithTimeout(ctx, sourceMetadataTimeout)
	defer cancel()

	kind := "file"
	if len(paths) > 1 {
		kind = "folder"
	}
	snap := &SourceMetadata{
		Schema:     SourceMetadataSchema,
		SourceKind: kind,
		FilesTotal: len(paths),
		Fields:     make(map[string]SourceField, len(tagPrecedence)),
	}
	probePaths := append([]string(nil), paths...)
	merged, truncated, _ := probeFiles(passCtx, ffprobe, paths, probePaths, nil, snap)
	mergeFields(snap, merged, truncated)
	return finalize(snap), nil
}

// FileSnapshotFromFolder builds the per-file SourceMetadata for one audio
// file from a COMPLETE folder snapshot, so the file is never probed a
// second time when its parent folder was probed in the same pass. The
// file's tags are the folder pass's RawTags entry for its basename — the
// same scope-aware normalized map probeOne computed (and the standalone
// single-file path projects from), so original-case precedence keys and
// format-vs-stream collisions resolve identically — its duration is the
// Files entry, and its fields/ASIN run the exact single-file projection a
// standalone probe would have produced (tag precedence, series_part
// slash-cut, embedded value with filename fallback).
//
// Callers MUST pass a snapshot for which this file's probe succeeded
// (snapshot Complete() and a RawTags entry for the basename): an absent
// file returns a degraded snapshot, which the index stores as the
// honest "extraction not run" marker and re-attempts on the next refresh.
func FileSnapshotFromFolder(folder *SourceMetadata, filePath string) *SourceMetadata {
	base := filepath.Base(filePath)
	snap := &SourceMetadata{
		Schema:      SourceMetadataSchema,
		SourceKind:  "file",
		FilesTotal:  1,
		FilesProbed: 1,
		Fields:      make(map[string]SourceField, len(fieldKeys)),
		Files:       []SourceFile{{File: base}},
	}
	var tags map[string]string
	for _, rt := range folder.RawTags {
		if rt.File == base {
			tags = rt.Tags
			break
		}
	}
	if tags == nil {
		return degradedSnapshot(snap, "not found in folder snapshot; extraction not run")
	}
	for _, f := range folder.Files {
		if f.File == base {
			snap.Files[0].DurationSeconds = f.DurationSeconds
			snap.Files[0].SizeBytes = f.SizeBytes
			snap.Files[0].Codec = f.Codec
			snap.Files[0].Profile = f.Profile
			snap.Files[0].AudioBitrateBPS = f.AudioBitrateBPS
			snap.Files[0].Channels = f.Channels
			snap.Files[0].ChannelLayout = f.ChannelLayout
			snap.Files[0].SampleRate = f.SampleRate
			snap.Files[0].AudioConfiguration = f.AudioConfiguration
			snap.Files[0].AudioStreams = append([]SourceAudioStream(nil), f.AudioStreams...)
			snap.DurationSeconds = f.DurationSeconds
			break
		}
	}
	// Per-file projection: one value per field (no cross-file merge, no
	// per-field cap), mirroring mergeDoc/mergeFields for a single file.
	for _, field := range fieldKeys {
		value := ""
		found := false
		for _, key := range tagPrecedence[field] {
			v, ok := tags[key]
			if !ok {
				continue
			}
			if field == FieldSeriesPart {
				if slash := strings.IndexByte(v, '/'); slash >= 0 {
					v = v[:slash]
				}
			}
			if v == "" {
				continue
			}
			value, found = v, true
			break
		}
		if found {
			snap.Fields[field] = SourceField{Values: []string{value}, Source: SourceEmbedded, Status: StatusPresent}
		} else {
			snap.Fields[field] = SourceField{Values: []string{}, Source: SourceEmbedded, Status: StatusMissing}
		}
	}
	snap.RawTags = []SourceFileTags{{File: base, Tags: tags}}
	applyASINFallback(snap, filePath)
	return finalize(snap)
}
