package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

// Capabilities is the engine's --capabilities document: the token vocabulary
// the path resolver accepts (with human labels and examples for the UI
// picker) plus the supported field/cover/chapter policy values. Bragi owns
// NO token registry of its own: the picker, the examples, and the
// save-time format validation all derive from this. A stale local registry
// was the source of the {asin} drift this cutover removes.
type Capabilities struct {
	SchemaVersion     int              `json:"schema_version"`
	ResolverVersion   string           `json:"resolver_version"`
	DefaultPathFormat string           `json:"default_path_format"`
	PathTokens        []PathToken      `json:"path_tokens"`
	FieldPolicies     FieldPolicies    `json:"field_policies"`
	CoverPolicies     PolicyVariantSet `json:"cover_policies"`
	ChapterPolicies   PolicyVariantSet `json:"chapter_policies"`
	ExtraAtomPolicies PolicyVariantSet `json:"extra_atom_policies"`
	EngineStamp       bool             `json:"engine_stamp"`
	CustomStamps      bool             `json:"custom_stamps"`
	ProcessingStamps  []string         `json:"processing_stamps"`
	// OutputCodecs advertises the USAC-era audio output contract: codec
	// modes, encoder availability, USAC CBR/sample-rate/layout support, and
	// bitrate bounds per codec/channel count/sample rate. Nil is a legacy
	// engine that accepts only the pre-USAC job shape.
	OutputCodecs *OutputCodecCapabilities `json:"output_codecs,omitempty"`
}

// OutputCodecCapabilities is the engine's advertised audio-output contract.
type OutputCodecCapabilities struct {
	Modes         []string                     `json:"modes"`
	Encoders      map[string]EncoderCapability `json:"encoders"`
	USAC          *USACCodecCapabilities       `json:"usac,omitempty"`
	BitrateBounds []AudioBitrateBound          `json:"bitrate_bounds"`
}

// EncoderCapability reports one output encoder's identity and availability.
// Available is false (with Diagnostics non-empty when the engine supplies
// one) when media-tool discovery or encoder detection failed.
type EncoderCapability struct {
	Name        string `json:"name"`
	Available   bool   `json:"available"`
	Diagnostics string `json:"diagnostics,omitempty"`
	// Diagnostic is accepted as the singular spelling an engine may use.
	Diagnostic string `json:"diagnostic,omitempty"`
}

func (e EncoderCapability) diagnostic() string {
	if strings.TrimSpace(e.Diagnostics) != "" {
		return strings.TrimSpace(e.Diagnostics)
	}
	return strings.TrimSpace(e.Diagnostic)
}

// USACCodecCapabilities reports the USAC encoder's supported rate control,
// sample rates, channel layouts, and bitrate grid.
type USACCodecCapabilities struct {
	RateControl     string   `json:"rate_control"`
	SampleRates     []int    `json:"sample_rates"`
	ChannelLayouts  []string `json:"channel_layouts"`
	BitrateStepKbps int      `json:"bitrate_step_kbps"`
}

// AudioBitrateBound is one supported bitrate range (kbit/s) for a codec at a
// channel count and sample rate.
type AudioBitrateBound struct {
	Codec      string `json:"codec"`
	Channels   int    `json:"channels"`
	SampleRate int    `json:"sample_rate"`
	MinKbps    int    `json:"min_kbps"`
	MaxKbps    int    `json:"max_kbps"`
}

// PathToken is one supported path placeholder with the text Bragi shows for
// it. Name is the token (without braces); Value/Example are the engine's own
// description and sample.
type PathToken struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Example string `json:"example"`
}

// FieldPolicies reports the scalar write-policy vocabulary and the writable
// scalar fields.
type FieldPolicies struct {
	Values       []string `json:"values"`
	ScalarFields []string `json:"scalar_fields"`
}

// PolicyVariantSet reports the allowed variant strings for the cover and
// chapter policies (the object forms are additional engine features not
// surfaced as a vocabulary).
type PolicyVariantSet struct {
	Constraint string   `json:"constraint"`
	Variants   []string `json:"variants"`
}

// pathTokenSet returns the set of accepted token names.
func (c *Capabilities) pathTokenSet() map[string]bool {
	set := make(map[string]bool, len(c.PathTokens))
	for _, t := range c.PathTokens {
		set[t.Name] = true
	}
	return set
}

// capabilitiesProbeTimeout bounds a single --capabilities probe like the
// version probe: a hanging binary must not stall the caller.
const capabilitiesProbeTimeout = 5 * time.Second

// ProbeCapabilities runs the engine's --capabilities and parses the
// document. It reuses the binary-snapshot discipline of the version probe
// (executed outside the write lock, compared back against the binary it ran).
// Returns the parsed capabilities plus the reported version is NOT included
// here; callers pair it with the version check. A probe failure returns an
// error naming why, so a misconfigured or too-old binary is visible at
// startup rather than failing the first job.
func (p *Processor) ProbeCapabilities(ctx context.Context) (*Capabilities, error) {
	p.mu.RLock()
	binary := p.Binary
	p.mu.RUnlock()
	return p.ProbeCapabilitiesFor(ctx, binary)
}

// ProbeCapabilitiesFor runs --capabilities against the EXACT binary path
// named, so a caller can probe a candidate binary before it becomes live.
func (p *Processor) ProbeCapabilitiesFor(ctx context.Context, binary string) (*Capabilities, error) {
	if binary == "" {
		return nil, fmt.Errorf("m4b-merge binary is not set")
	}

	// A documented probe timeout is only real if it is applied here: a
	// hanging --capabilities must die on its own clock, not keep the caller
	// (settings save, pre-launch gate) blocked for the caller's whole context.
	ctx, cancel := context.WithTimeout(ctx, capabilitiesProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, binary, "--capabilities")
	tree, err := newProcessTree(cmd)
	if err != nil {
		return nil, fmt.Errorf("confine process tree: %w", err)
	}
	cmd.Cancel = func() error {
		return tree.kill()
	}
	cmd.WaitDelay = 5 * time.Second

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		tree.finish()
		return nil, fmt.Errorf("m4b-merge --capabilities start: %w", err)
	}
	// Constrain the child to the tree NOW, before it can spawn
	// descendants that would escape a cancel-time assignment.
	if err := tree.start(cmd); err != nil {
		tree.finish()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("confine process tree: %w", err)
	}
	waitErr := cmd.Wait()
	tree.finish()
	if waitErr != nil {
		return nil, fmt.Errorf("m4b-merge --capabilities: %w%s", waitErr, formattedStderr(stripEscapeSequences(stderrBuf.String())))
	}

	var caps Capabilities
	if err := json.Unmarshal(stdoutBuf.Bytes(), &caps); err != nil {
		return nil, fmt.Errorf("parse capabilities: %w", err)
	}
	if len(caps.PathTokens) == 0 {
		return nil, fmt.Errorf("capabilities reported no path tokens (engine too old?)")
	}
	return &caps, nil
}

// CheckCapabilities runs the engine version gate and the capabilities probe
// together and verifies the protocol Bragi depends on: the accepted schema
// version, a non-empty token vocabulary, the canonical {book_id} token in
// supplied mode (#480), and the plural people tokens (#479). Version output
// alone is not enough to assume protocol support, so the capabilities are
// asserted explicitly. Returns the parsed capabilities on success.
func (p *Processor) CheckCapabilities(ctx context.Context) (*Capabilities, error) {
	if _, err := p.CheckVersion(); err != nil {
		return nil, err
	}
	caps, err := p.ProbeCapabilities(ctx)
	if err != nil {
		return nil, err
	}
	return p.validateCapabilities(caps)
}

// CheckCapabilitiesFor runs the same version + capabilities + protocol gate
// as CheckCapabilities, but against the EXACT binary path named. The settings
// save uses it before accepting a re-pointed engine binary: the path being
// saved is the one that must pass, not whatever p.Binary holds today.
func (p *Processor) CheckCapabilitiesFor(ctx context.Context, binary string) (*Capabilities, error) {
	if _, err := p.CheckVersionFor(ctx, binary); err != nil {
		return nil, err
	}
	caps, err := p.ProbeCapabilitiesFor(ctx, binary)
	if err != nil {
		return nil, err
	}
	return p.validateCapabilities(caps)
}

// validateCapabilities asserts the protocol Bragi depends on: the accepted
// schema version, a non-empty token vocabulary, the canonical {book_id}
// token in supplied mode (#480), and the plural people tokens (#479).
func (p *Processor) validateCapabilities(caps *Capabilities) (*Capabilities, error) {
	if caps.SchemaVersion != AcceptedEngineSchemaVersion {
		return nil, fmt.Errorf("engine schema_version %d is unsupported, need %d", caps.SchemaVersion, AcceptedEngineSchemaVersion)
	}
	// The resolver identity is part of the protocol: an empty (missing)
	// resolver_version decodes as "" and would pass every identity
	// comparison against a job captured under a later resolver, so the
	// gate must require the pinned identity explicitly. A mismatch means
	// the binary speaks different naming semantics than the snapshots
	// already in the queue — refuse startup, do not guess.
	if caps.ResolverVersion != PinnedEngineResolverVersion {
		return nil, fmt.Errorf("engine resolver_version %q is unsupported, need %q", caps.ResolverVersion, PinnedEngineResolverVersion)
	}
	tokens := caps.pathTokenSet()
	if !tokens["book_id"] {
		return nil, fmt.Errorf("engine capabilities lack the {book_id} token; an m4b-merge >= 2.2.0 is required for the canonical book-id naming token in supplied mode")
	}
	if !tokens["authors"] || !tokens["narrators"] {
		return nil, fmt.Errorf("engine capabilities lack plural people tokens; an m4b-merge >= 2.1.1 is required")
	}
	// The resolver-2 naming tokens: a job can carry asin/release_id only
	// when the engine's path resolver accepts the tokens they feed, so an
	// engine that dropped either (resolver "1" or a regression) must not
	// boot — a {asin} or {release_id} format would then fail per job.
	if !tokens["asin"] || !tokens["release_id"] {
		return nil, fmt.Errorf("engine capabilities lack the {asin} and {release_id} tokens; an m4b-merge >= 2.3.0 (resolver_version 2) is required for the ASIN and release-id naming tokens")
	}
	// The resolver-3 supplied {metadata_id}: Bragi forwards the captured
	// AudiobookDB id into the token, so an engine that dropped it (or
	// predates the resolver) would silently write it empty for every job.
	if !tokens["metadata_id"] {
		return nil, fmt.Errorf("engine capabilities lack the {metadata_id} token; an m4b-merge >= 2.3.1 (resolver_version 3) is required for the supplied-mode metadata-id naming token")
	}
	// The per-field write selection (#518) renders its checkbox list from
	// this vocabulary: a supported field the engine dropped from
	// scalar_fields would be saved into the settings and silently ignored
	// by every job, so the boot gate asserts every Bragi-supported field
	// is a capability. An engine without the scalar policy document at all
	// is the same regression: a selection could not be honored.
	if len(caps.FieldPolicies.ScalarFields) == 0 {
		return nil, fmt.Errorf("engine capabilities carry no scalar_fields; an m4b-merge >= 2.2.0 is required for the per-field metadata write selection")
	}
	// The scalar policy vocabulary must include every value Bragi emits
	// into a job's write policies: write (selected fields with values),
	// preserve (deselected / unavailable), and clear (the per-book
	// editor's explicit clears). Listing scalar fields alone is not
	// enough: an engine that advertised the fields but dropped one of
	// these values would pass this gate and only reject the job at run
	// time.
	for _, v := range []string{WritePolicyValueWrite, WritePolicyValuePreserve, WritePolicyValueClear} {
		if !policyVariant(caps.FieldPolicies.Values, v) {
			return nil, fmt.Errorf("engine field_policies do not advertise %q; a job with that write policy cannot be honored (field policy values: %s)", v, strings.Join(caps.FieldPolicies.Values, ", "))
		}
	}
	for _, f := range SupportedWriteFields {
		found := false
		for _, sf := range caps.FieldPolicies.ScalarFields {
			if sf == f {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("engine capabilities lack scalar field %q; the per-field metadata write selection cannot be honored (engine scalar fields: %s)", f, strings.Join(caps.FieldPolicies.ScalarFields, ", "))
		}
	}
	// Every cover policy string Bragi serializes into a job file must be
	// advertised, or an engine that dropped one would boot cleanly (and
	// accept a binary swap) only to reject the job at run time:
	//
	//   - "write_url" for a URL pin with no staged file (snapshot.go emits
	//     the bare string);
	//   - "preserve" and "clear" for the preserved and cleared covers.
	//
	// A written cover backed by a local file is the exception: Bragi emits
	// the object form {"write": "/absolute/path"}, which the engine names
	// only in cover_policies.constraint, not in variants. The variant list
	// therefore has no bare "write" to assert (requiring one rejected every
	// boot on the pinned m4b-merge v2.2.x), but "write_url" is advertised
	// and Bragi can emit it, so the gate requires it.
	for _, v := range []string{"write_url", WritePolicyValuePreserve, WritePolicyValueClear} {
		if !policyVariant(caps.CoverPolicies.Variants, v) {
			return nil, fmt.Errorf("engine cover_policies do not advertise %q; a job with that cover policy cannot be honored (cover variants: %s)", v, strings.Join(caps.CoverPolicies.Variants, ", "))
		}
	}
	for _, v := range []string{WritePolicyValueWrite, WritePolicyValuePreserve} {
		if !policyVariant(caps.ChapterPolicies.Variants, v) {
			return nil, fmt.Errorf("engine chapter_policies do not advertise %q; a job with that chapter policy cannot be honored (chapter variants: %s)", v, strings.Join(caps.ChapterPolicies.Variants, ", "))
		}
	}
	for _, v := range []string{WritePolicyValuePreserve, WritePolicyValueClear} {
		if !policyVariant(caps.ExtraAtomPolicies.Variants, v) {
			return nil, fmt.Errorf("engine extra_atom_policies do not advertise %q; a job with that extra-atom policy cannot be honored (extra-atom variants: %s)", v, strings.Join(caps.ExtraAtomPolicies.Variants, ", "))
		}
	}
	if caps.OutputCodecs != nil {
		if err := caps.OutputCodecs.validate(); err != nil {
			return nil, fmt.Errorf("engine output_codecs capabilities are invalid: %w", err)
		}
	}
	// A missing probe must never be silently swallowed into a start: log so
	// an operator sees a capability that regressed at boot.
	log.Printf("engine capabilities verified: schema %d, resolver %s, %d tokens, %d scalar fields", caps.SchemaVersion, caps.ResolverVersion, len(caps.PathTokens), len(caps.FieldPolicies.ScalarFields))
	return caps, nil
}

// validate checks the shape of an advertised output-codec capability
// document. Encoder availability is deliberately NOT required here: an
// engine with missing media tools still returns a valid document with
// Available=false so the caller can refuse the affected job with a named
// diagnosis instead of failing every boot.
func (o *OutputCodecCapabilities) validate() error {
	if o == nil {
		return nil
	}
	if len(o.Modes) == 0 {
		return fmt.Errorf("no output codec modes advertised")
	}
	seenModes := make(map[string]bool, len(o.Modes))
	for _, mode := range o.Modes {
		switch mode {
		case "auto", "match", "usac":
		default:
			return fmt.Errorf("unsupported output codec mode %q", mode)
		}
		if seenModes[mode] {
			return fmt.Errorf("duplicate output codec mode %q", mode)
		}
		seenModes[mode] = true
	}
	if len(o.BitrateBounds) == 0 {
		return fmt.Errorf("no bitrate bounds advertised")
	}
	seenBounds := map[string]bool{}
	for i, b := range o.BitrateBounds {
		if b.Codec != "aac" && b.Codec != "usac" {
			return fmt.Errorf("bitrate_bounds[%d] names unsupported codec %q", i, b.Codec)
		}
		if b.Channels <= 0 || b.SampleRate <= 0 {
			return fmt.Errorf("bitrate_bounds[%d] needs positive channels and sample_rate", i)
		}
		if b.MinKbps <= 0 || b.MaxKbps < b.MinKbps {
			return fmt.Errorf("bitrate_bounds[%d] has invalid range %d-%d", i, b.MinKbps, b.MaxKbps)
		}
		key := fmt.Sprintf("%s/%d/%d", b.Codec, b.Channels, b.SampleRate)
		if seenBounds[key] {
			return fmt.Errorf("duplicate bitrate bounds for %s", key)
		}
		seenBounds[key] = true
	}
	if seenModes["usac"] || seenModes["match"] {
		if err := o.validateUSAC(); err != nil {
			return err
		}
	}
	for _, codec := range []string{"aac", "usac"} {
		if seenModes["usac"] || seenModes["match"] {
			enc, ok := o.Encoders[codec]
			if !ok || strings.TrimSpace(enc.Name) == "" {
				return fmt.Errorf("encoders.%s is not advertised", codec)
			}
		}
	}
	return nil
}

func (o *OutputCodecCapabilities) validateUSAC() error {
	if o.USAC == nil {
		return fmt.Errorf("usac capabilities are missing")
	}
	if !strings.EqualFold(strings.TrimSpace(o.USAC.RateControl), "cbr") {
		return fmt.Errorf("usac rate_control %q is not cbr", o.USAC.RateControl)
	}
	if !containsInt(o.USAC.SampleRates, 44100) || !containsInt(o.USAC.SampleRates, 48000) {
		return fmt.Errorf("usac sample_rates must include 44100 and 48000")
	}
	if !containsStringFold(o.USAC.ChannelLayouts, "mono") || !containsStringFold(o.USAC.ChannelLayouts, "stereo") {
		return fmt.Errorf("usac channel_layouts must include mono and stereo")
	}
	if o.USAC.BitrateStepKbps != 2 {
		return fmt.Errorf("usac bitrate_step_kbps is %d, want 2", o.USAC.BitrateStepKbps)
	}
	return nil
}

func containsInt(values []int, want int) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func containsStringFold(values []string, want string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), want) {
			return true
		}
	}
	return false
}

// SupportsMode reports whether the engine advertises the named output codec
// mode.
func (o *OutputCodecCapabilities) SupportsMode(mode string) bool {
	if o == nil {
		return false
	}
	for _, m := range o.Modes {
		if m == mode {
			return true
		}
	}
	return false
}

// EncoderUsable reports whether the named codec encoder is advertised and
// available. The error names the engine's diagnostic when it is not.
func (o *OutputCodecCapabilities) EncoderUsable(codec string) error {
	if o == nil {
		return fmt.Errorf("engine does not advertise output codec capabilities")
	}
	enc, ok := o.Encoders[codec]
	if !ok {
		return fmt.Errorf("engine does not advertise the %s output encoder", codec)
	}
	if !enc.Available {
		if diag := enc.diagnostic(); diag != "" {
			return fmt.Errorf("engine %s encoder %q is unavailable: %s", codec, enc.Name, diag)
		}
		return fmt.Errorf("engine %s encoder %q is unavailable", codec, enc.Name)
	}
	return nil
}

// BitrateBound returns the advertised range for a codec at an exact channel
// count and sample rate.
func (o *OutputCodecCapabilities) BitrateBound(codec string, channels, sampleRate int) (AudioBitrateBound, bool) {
	if o == nil {
		return AudioBitrateBound{}, false
	}
	for _, b := range o.BitrateBounds {
		if b.Codec == codec && b.Channels == channels && b.SampleRate == sampleRate {
			return b, true
		}
	}
	return AudioBitrateBound{}, false
}

// BitrateRange returns the overall advertised min/max range for a codec.
func (o *OutputCodecCapabilities) BitrateRange(codec string) (minKbps, maxKbps int, ok bool) {
	if o == nil {
		return 0, 0, false
	}
	for _, b := range o.BitrateBounds {
		if b.Codec != codec {
			continue
		}
		if !ok {
			minKbps, maxKbps = b.MinKbps, b.MaxKbps
			ok = true
			continue
		}
		if b.MinKbps < minKbps {
			minKbps = b.MinKbps
		}
		if b.MaxKbps > maxKbps {
			maxKbps = b.MaxKbps
		}
	}
	return minKbps, maxKbps, ok
}

// SupportsUSACLayout reports whether the engine's USAC output supports the
// named layout (mono/stereo).
func (o *OutputCodecCapabilities) SupportsUSACLayout(layout string) bool {
	if o == nil || o.USAC == nil {
		return false
	}
	return containsStringFold(o.USAC.ChannelLayouts, layout)
}

// SupportsUSACSampleRate reports whether the engine's USAC output supports
// the sample rate.
func (o *OutputCodecCapabilities) SupportsUSACSampleRate(rate int) bool {
	if o == nil || o.USAC == nil {
		return false
	}
	return containsInt(o.USAC.SampleRates, rate)
}

// ValidateUSACBitrateGrid rejects an off-grid USAC bitrate. The grid step is
// the engine-advertised value (2 kbit/s).
func (o *OutputCodecCapabilities) ValidateUSACBitrateGrid(kbps int) error {
	step := 0
	if o != nil && o.USAC != nil {
		step = o.USAC.BitrateStepKbps
	}
	if step <= 0 {
		return fmt.Errorf("engine does not advertise a USAC bitrate grid")
	}
	if kbps <= 0 || kbps%step != 0 {
		return fmt.Errorf("USAC bitrate %d kbit/s is not on the %d kbit/s grid", kbps, step)
	}
	return nil
}

// RoundUSACBitrate validates the requested value against the advertised
// USAC range, then applies the upward grid used by queue-time resolution.
// Values outside the range are rejected instead of being clamped into it.
func (o *OutputCodecCapabilities) RoundUSACBitrate(kbps int) (int, error) {
	if o == nil || o.USAC == nil {
		return 0, fmt.Errorf("engine does not advertise USAC bitrate capabilities")
	}
	step := o.USAC.BitrateStepKbps
	if step <= 0 {
		return 0, fmt.Errorf("engine does not advertise a USAC bitrate grid")
	}
	minKbps, maxKbps, ok := o.BitrateRange("usac")
	if !ok {
		return 0, fmt.Errorf("engine does not advertise a usac bitrate range")
	}
	rounded := kbps
	if remainder := rounded % step; remainder != 0 {
		rounded += step - remainder
	}
	if kbps <= 0 || kbps < minKbps || kbps > maxKbps {
		return 0, fmt.Errorf("USAC bitrate %d kbit/s is outside the engine's supported range %d-%d kbit/s", kbps, minKbps, maxKbps)
	}
	return rounded, nil
}

// ValidateBitrate validates kbps against the advertised range for codec,
// channels, and sampleRate. A zero channels/sampleRate validates against the
// codec-wide range (used for auto transcodes whose output layout is decided
// by the engine). USAC values are also checked against the 2 kbit/s grid.
func (o *OutputCodecCapabilities) ValidateBitrate(codec string, channels, sampleRate, kbps int) error {
	if o == nil {
		return fmt.Errorf("engine does not advertise output codec capabilities")
	}
	if kbps <= 0 {
		return fmt.Errorf("output bitrate %d kbit/s is not positive", kbps)
	}
	if codec == "usac" {
		if err := o.ValidateUSACBitrateGrid(kbps); err != nil {
			return err
		}
	}
	var bound AudioBitrateBound
	var ok bool
	if channels > 0 && sampleRate > 0 {
		bound, ok = o.BitrateBound(codec, channels, sampleRate)
		if !ok {
			return fmt.Errorf("engine does not advertise a %s bitrate range for %d channel(s) at %d Hz", codec, channels, sampleRate)
		}
	} else {
		var minKbps, maxKbps int
		minKbps, maxKbps, ok = o.BitrateRange(codec)
		if !ok {
			return fmt.Errorf("engine does not advertise a %s bitrate range", codec)
		}
		bound = AudioBitrateBound{Codec: codec, MinKbps: minKbps, MaxKbps: maxKbps}
	}
	if kbps < bound.MinKbps || kbps > bound.MaxKbps {
		return fmt.Errorf("bitrate %d kbit/s is outside the engine's supported %s range %d-%d kbit/s", kbps, codec, bound.MinKbps, bound.MaxKbps)
	}
	return nil
}

// SupportsNewAudioJob validates that the engine can accept a job using the
// new output_codec/output_bitrate contract in the named mode. Legacy engines
// (no output_codecs document) are refused for every new-mode job; match and
// usac additionally require the USAC capability set.
func (c *Capabilities) SupportsNewAudioJob(mode string) error {
	if c == nil {
		return fmt.Errorf("engine capabilities not verified")
	}
	if c.SchemaVersion != AcceptedEngineSchemaVersion {
		return fmt.Errorf("engine schema_version %d is unsupported for audio output jobs, need %d", c.SchemaVersion, AcceptedEngineSchemaVersion)
	}
	if c.ResolverVersion != PinnedEngineResolverVersion {
		return fmt.Errorf("engine resolver_version %q is unsupported for audio output jobs, need %q", c.ResolverVersion, PinnedEngineResolverVersion)
	}
	o := c.OutputCodecs
	if o == nil {
		return fmt.Errorf("engine does not advertise output codec capabilities; update m4b-merge to a USAC-capable build")
	}
	if err := o.validate(); err != nil {
		return fmt.Errorf("engine output_codecs capabilities are invalid: %w", err)
	}
	if !o.SupportsMode(mode) {
		return fmt.Errorf("engine does not advertise output codec mode %q", mode)
	}
	if mode == "match" || mode == "usac" {
		if err := o.validateUSAC(); err != nil {
			return fmt.Errorf("engine lacks required USAC output capabilities: %w", err)
		}
	}
	return nil
}

// ValidateJobAudioCapabilities re-asserts the audio-output contract against
// the exact binary about to run. A legacy job (neither new field set) passes
// unchanged so old engines and old queued jobs remain runnable. outputCodec
// carries the frozen queue-time target codec when one is available; an empty
// value retains the legacy job-only fallback.
func ValidateJobAudioCapabilities(jf JobFile, caps *Capabilities, outputCodec ...string) error {
	if !jf.HasAudioOutputPolicy() {
		return nil
	}
	mode := strings.TrimSpace(jf.OutputCodec)
	if mode == "" {
		mode = "auto"
	}
	if err := caps.SupportsNewAudioJob(mode); err != nil {
		return err
	}
	o := caps.OutputCodecs
	codec := ""
	if len(outputCodec) > 0 {
		codec = strings.TrimSpace(outputCodec[0])
	}
	if codec == "" && jf.OutputBitrateKbps != nil {
		switch mode {
		case "usac":
			codec = "usac"
		case "auto":
			codec = "aac"
		}
	}
	if codec != "" {
		if err := o.EncoderUsable(codec); err != nil {
			return err
		}
	} else if jf.OutputBitrateKbps != nil && mode == "match" {
		// Older Match jobs did not freeze the resolved target codec. Keep
		// checking both possible transcode encoders for that legacy shape.
		for _, legacyCodec := range []string{"usac", "aac"} {
			if err := o.EncoderUsable(legacyCodec); err != nil {
				return err
			}
		}
	}
	if jf.OutputBitrateKbps != nil {
		kbps := *jf.OutputBitrateKbps
		if kbps <= 0 {
			return fmt.Errorf("output_bitrate_kbps %d is not positive", kbps)
		}
		codecsToCheck := []string{"usac", "aac"}
		if codec != "" {
			codecsToCheck = []string{codec}
		} else if mode == "usac" {
			codecsToCheck = []string{"usac"}
		} else if mode == "auto" {
			codecsToCheck = []string{"aac"}
		}
		validated := false
		var lastErr error
		for _, codec := range codecsToCheck {
			// The JobFile does not carry the frozen layout/rate; validate
			// against the codec-wide advertised range here. Queue-time
			// validation already checked the exact layout/rate bounds.
			if err := o.ValidateBitrateAnyLayout(codec, kbps); err != nil {
				lastErr = err
				continue
			}
			validated = true
		}
		if !validated && lastErr != nil {
			return lastErr
		}
	}
	return nil
}

// ValidateBitrateAnyLayout validates kbps against the advertised bounds for
// a codec regardless of channel count/sample rate. It still enforces the
// USAC grid.
func (o *OutputCodecCapabilities) ValidateBitrateAnyLayout(codec string, kbps int) error {
	if o == nil {
		return fmt.Errorf("engine does not advertise output codec capabilities")
	}
	if kbps <= 0 {
		return fmt.Errorf("output bitrate %d kbit/s is not positive", kbps)
	}
	if codec == "usac" {
		if err := o.ValidateUSACBitrateGrid(kbps); err != nil {
			return err
		}
	}
	minKbps, maxKbps, ok := o.BitrateRange(codec)
	if !ok {
		return fmt.Errorf("engine does not advertise a %s bitrate range", codec)
	}
	if kbps < minKbps || kbps > maxKbps {
		return fmt.Errorf("bitrate %d kbit/s is outside the engine's supported %s range %d-%d kbit/s", kbps, codec, minKbps, maxKbps)
	}
	return nil
}

// policyVariant reports whether the engine's advertised variant list for a
// policy path includes the named policy string.
func policyVariant(variants []string, want string) bool {
	for _, v := range variants {
		if v == want {
			return true
		}
	}
	return false
}
