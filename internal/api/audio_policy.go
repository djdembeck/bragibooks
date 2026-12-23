package api

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
)

// frozenAudioStream is one input stream's queue-time evidence captured in
// jobArgs so a queued job never depends on a later re-probe or settings save.
type frozenAudioStream struct {
	File               string `json:"file,omitempty"`
	Codec              string `json:"codec,omitempty"`
	Profile            string `json:"profile,omitempty"`
	AudioBitrateBPS    int64  `json:"audio_bitrate_bps,omitempty"`
	Channels           int    `json:"channels,omitempty"`
	ChannelLayout      string `json:"channel_layout,omitempty"`
	SampleRate         int    `json:"sample_rate,omitempty"`
	AudioConfiguration string `json:"audio_configuration,omitempty"`
}

// frozenAudioPlan is the complete audio-output decision frozen at enqueue
// time: selected policy, target codec, copy-vs-transcode decision, requested
// and resolved bitrate, rate-control rule, output layout/rate, and per-stream
// source evidence.
type frozenAudioPlan struct {
	Policy               string              `json:"policy"`
	TargetCodec          string              `json:"target_codec,omitempty"`
	StreamCopy           bool                `json:"stream_copy,omitempty"`
	RequestedBitrateKbps *int                `json:"requested_bitrate_kbps,omitempty"`
	EffectiveBitrateKbps *int                `json:"effective_bitrate_kbps,omitempty"`
	RateControl          string              `json:"rate_control,omitempty"`
	Channels             int                 `json:"channels,omitempty"`
	SampleRate           int                 `json:"sample_rate,omitempty"`
	Streams              []frozenAudioStream `json:"streams,omitempty"`
}

// queueAudioEvidence is one input file's resolved stream evidence in the
// same order as the queued srcPaths.
type queueAudioEvidence struct {
	Path    string
	File    audio.SourceFile
	Streams []audio.SourceAudioStream
}

// resolveAudioPlan computes and freezes the queue-time audio policy from the
// one settings snapshot. Legacy blank-target auto returns empty fields so
// old jobs keep their exact shape and an older engine remains compatible.
func (s *ProcessingService) resolveAudioPlan(ctx context.Context, bookID int64, srcPaths []string, que audio.QueueSnapshot) (string, *int, *frozenAudioPlan, error) {
	policy := config.NormalizeOutputCodec(que.OutputCodec)
	var requested *int
	if que.OutputBitrateKbps != nil {
		v := *que.OutputBitrateKbps
		if v <= 0 {
			return "", nil, nil, fmt.Errorf("output bitrate must be a positive whole number of kbit/s")
		}
		requested = &v
	}
	if policy == config.OutputCodecAuto && requested == nil {
		return "", nil, nil, nil
	}
	caps := s.proc.Capabilities()
	if err := caps.SupportsNewAudioJob(policy); err != nil {
		return "", nil, nil, fmt.Errorf("audio output policy %q: %w", policy, err)
	}
	oc := caps.OutputCodecs

	if policy == config.OutputCodecAuto {
		return s.resolveAutoWithTarget(ctx, bookID, srcPaths, requested, oc)
	}
	evidence, err := s.resolveQueueAudioEvidence(ctx, bookID, srcPaths)
	if err != nil {
		return "", nil, nil, err
	}
	if len(evidence) == 0 {
		return "", nil, nil, fmt.Errorf("audio output policy %q requires source audio evidence", policy)
	}
	for _, ev := range evidence {
		if len(ev.Streams) == 0 {
			return "", nil, nil, fmt.Errorf("source %s has no audio stream evidence; cannot determine output codec", filepath.Base(ev.Path))
		}
		if len(ev.Streams) != 1 {
			return "", nil, nil, fmt.Errorf("source %s has %d audio streams; the engine requires exactly one audio stream per input", filepath.Base(ev.Path), len(ev.Streams))
		}
	}

	targetCodec := "aac"
	copyCompatible := false
	switch policy {
	case config.OutputCodecMatch:
		targetCodec = matchTargetCodec(evidence)
		copyCompatible = matchCopyCompatible(evidence)
	case config.OutputCodecUsac:
		targetCodec = "usac"
		copyCompatible = usacCopyCompatible(evidence)
	}

	streamCopy := false
	if copyCompatible {
		if requested == nil {
			streamCopy = true
		} else {
			// An explicit target equal to the resolved preserved bitrate lets
			// a compatible stream copy stand; a different target forces a
			// re-encode. USAC compares on the same 2 kbit/s grid the engine
			// uses for the preserved value.
			requestedKbps := *requested
			if targetCodec == "usac" {
				requestedKbps = roundUSACTargetKbps(requestedKbps, oc)
			}
			if bps, berr := resolvePreservedBitrateBps(evidence); berr == nil {
				kbps := resolvedKbpsForCodec(bps, targetCodec)
				if kbps == requestedKbps {
					streamCopy = true
				}
			}
		}
	}

	streams := freezeAudioStreams(evidence)
	if streamCopy {
		channels, rate := copyOutputParams(evidence)
		plan := &frozenAudioPlan{
			Policy:               policy,
			TargetCodec:          targetCodec,
			StreamCopy:           true,
			RequestedBitrateKbps: requested,
			RateControl:          "stream-copy",
			Channels:             channels,
			SampleRate:           rate,
			Streams:              streams,
		}
		return policy, nil, plan, nil
	}

	// Transcode path: check only the encoder required by the resolved
	// operation. A verified stream copy above needs neither encoder.
	if err := oc.EncoderUsable(targetCodec); err != nil {
		return "", nil, nil, fmt.Errorf("audio output policy %q: %w", policy, err)
	}
	channels, sampleRate := 0, 0
	if targetCodec == "usac" {
		var lerr error
		channels, _, lerr = usacOutputLayout(evidence, oc)
		if lerr != nil {
			return "", nil, nil, lerr
		}
		sampleRate, lerr = usacOutputSampleRate(evidence, oc)
		if lerr != nil {
			return "", nil, nil, lerr
		}
	} else {
		channels, sampleRate = aacOutputParams(evidence)
	}

	var effective int
	if requested != nil {
		effective = *requested
		if targetCodec == "usac" {
			effective = roundUSACTargetKbps(effective, oc)
		}
		if err := validateTargetBitrate(oc, targetCodec, channels, sampleRate, effective); err != nil {
			return "", nil, nil, err
		}
	} else {
		bps, berr := resolvePreservedBitrateBps(evidence)
		if berr != nil {
			return "", nil, nil, berr
		}
		effective = resolvedKbpsForCodec(bps, targetCodec)
		if effective <= 0 {
			return "", nil, nil, fmt.Errorf("input audio bitrate evidence is missing; set Output bitrate")
		}
		if err := validatePreservedBitrate(oc, targetCodec, channels, sampleRate, effective); err != nil {
			return "", nil, nil, fmt.Errorf("input audio bitrate %d kbit/s is not supported for %s output (%d channel(s), %d Hz): %v; set Output bitrate",
				effective, targetCodec, channels, sampleRate, err)
		}
	}
	rc := rateControlFor(targetCodec, "transcode")
	plan := &frozenAudioPlan{
		Policy:               policy,
		TargetCodec:          targetCodec,
		StreamCopy:           false,
		RequestedBitrateKbps: requested,
		EffectiveBitrateKbps: &effective,
		RateControl:          rc,
		Channels:             channels,
		SampleRate:           sampleRate,
		Streams:              streams,
	}
	return policy, &effective, plan, nil
}

// sourceCopySingleInput reports whether this queued job is a single verified
// stream-copy input whose source bytes (and preserve policies) may be
// honored. Legacy jobs use the extension-only native-copy rule.
func (a jobArgs) sourceCopySingleInput() bool {
	if len(a.SrcPaths) != 1 {
		return false
	}
	if a.AudioPlan != nil {
		return a.AudioPlan.StreamCopy
	}
	if a.OutputCodec == "" && a.OutputBitrateKbps == nil {
		return audio.NativeCopySingleInput(a.SrcPaths)
	}
	return false
}

// applyJobAudioPolicy writes the frozen queue-time audio policy into the
// engine job. Legacy jobs (no new fields) stay byte-shape unchanged. A
// match/usac transcode with no resolved bitrate is a diagnosed contract
// error, never a silent fallback to legacy Auto detection; a verified
// stream-copy job omits the bitrate.
func applyJobAudioPolicy(jf *audio.JobFile, args jobArgs) error {
	policy := strings.TrimSpace(args.OutputCodec)
	plan := args.AudioPlan
	bitrate := args.OutputBitrateKbps
	if policy == "" && plan == nil && bitrate == nil {
		return nil
	}
	if policy == "" {
		policy = config.OutputCodecAuto
	}
	if !config.IsValidOutputCodec(policy) {
		return fmt.Errorf("stored audio output policy %q is not auto/match/usac", policy)
	}
	if plan != nil && plan.Policy != "" && plan.Policy != policy {
		return fmt.Errorf("stored audio plan policy %q does not match output_codec %q", plan.Policy, policy)
	}
	if bitrate != nil && *bitrate <= 0 {
		return fmt.Errorf("stored output_bitrate_kbps %d is not positive", *bitrate)
	}
	streamCopy := plan != nil && plan.StreamCopy
	if plan == nil && policy == config.OutputCodecAuto && bitrate != nil && allLegacyCopyInputs(args.SrcPaths) {
		// Auto with an explicit target keeps a legacy copy candidate as a
		// copy; the target applies only on the transcode path.
		streamCopy = true
	}
	switch {
	case streamCopy:
		jf.OutputCodec = policy
		jf.OutputBitrateKbps = nil
		return nil
	case policy == config.OutputCodecAuto:
		if bitrate == nil {
			// Blank-target auto without a frozen plan keeps the legacy shape.
			return nil
		}
		jf.OutputCodec = policy
		cp := *bitrate
		jf.OutputBitrateKbps = &cp
		return nil
	default: // match / usac
		if bitrate == nil {
			return fmt.Errorf("audio policy %q requires a resolved output_bitrate_kbps for a transcode; set Output bitrate and requeue the book", policy)
		}
		jf.OutputCodec = policy
		cp := *bitrate
		jf.OutputBitrateKbps = &cp
		return nil
	}
}

// resolveAutoWithTarget keeps the legacy extension-based copy/transcode
// decision. A copy candidate remains a copy and omits the target; a legacy
// transcode sends the explicit target.
func (s *ProcessingService) resolveAutoWithTarget(ctx context.Context, bookID int64, srcPaths []string, requested *int, oc *audio.OutputCodecCapabilities) (string, *int, *frozenAudioPlan, error) {
	plan := &frozenAudioPlan{
		Policy:               config.OutputCodecAuto,
		RequestedBitrateKbps: requested,
	}
	if allLegacyCopyInputs(srcPaths) {
		plan.StreamCopy = true
		plan.TargetCodec = ""
		plan.RateControl = "legacy-copy"
		return config.OutputCodecAuto, nil, plan, nil
	}
	if err := oc.EncoderUsable("aac"); err != nil {
		return "", nil, nil, fmt.Errorf("audio output policy \"auto\": %w", err)
	}
	effective := *requested
	evidence, err := s.resolveQueueAudioEvidence(ctx, bookID, srcPaths)
	if err != nil {
		return "", nil, nil, fmt.Errorf("probe source audio for Auto output layout: %w", err)
	}
	if len(evidence) == 0 {
		return "", nil, nil, fmt.Errorf("audio output policy %q requires source audio evidence", config.OutputCodecAuto)
	}
	channels, sampleRate := aacOutputParams(evidence)
	plan.Streams = freezeAudioStreams(evidence)
	if err := validateTargetBitrate(oc, "aac", channels, sampleRate, effective); err != nil {
		return "", nil, nil, fmt.Errorf("output bitrate: %w", err)
	}
	plan.TargetCodec = "aac"
	plan.StreamCopy = false
	plan.Channels = channels
	plan.SampleRate = sampleRate
	plan.EffectiveBitrateKbps = &effective
	plan.RateControl = "legacy-transcode"
	return config.OutputCodecAuto, &effective, plan, nil
}

func allLegacyCopyInputs(srcPaths []string) bool {
	if len(srcPaths) == 0 {
		return false
	}
	for _, p := range srcPaths {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".m4a", ".m4b":
		default:
			return false
		}
	}
	return true
}

// audioOutputCodec returns the frozen target codec used by launch-time
// encoder validation. It does not alter the schema-2 engine job document.
func audioOutputCodec(args jobArgs) string {
	if args.AudioPlan != nil && !args.AudioPlan.StreamCopy {
		return args.AudioPlan.TargetCodec
	}
	return ""
}

func rateControlFor(codec, mode string) string {
	if codec == "usac" {
		return "cbr"
	}
	if mode == "" {
		return "copy"
	}
	return "engine-default"
}

func roundUSACTargetKbps(kbps int, oc *audio.OutputCodecCapabilities) int {
	step := 0
	if oc != nil && oc.USAC != nil {
		step = oc.USAC.BitrateStepKbps
	}
	if step <= 0 {
		step = 2
	}
	rem := kbps % step
	if rem == 0 {
		return kbps
	}
	// Odd/off-grid explicit values round upward to the next supported value
	// rather than being silently clamped into the range.
	return kbps + (step - rem)
}

func validateTargetBitrate(oc *audio.OutputCodecCapabilities, codec string, channels, sampleRate, kbps int) error {
	if channels > 0 && sampleRate > 0 {
		return oc.ValidateBitrate(codec, channels, sampleRate, kbps)
	}
	return oc.ValidateBitrateAnyLayout(codec, kbps)
}

func validatePreservedBitrate(oc *audio.OutputCodecCapabilities, codec string, channels, sampleRate, kbps int) error {
	if channels > 0 && sampleRate > 0 {
		return oc.ValidateBitrate(codec, channels, sampleRate, kbps)
	}
	return oc.ValidateBitrateAnyLayout(codec, kbps)
}

// matchTargetCodec chooses the codec for a match transcode: USAC for an
// all-USAC MP4 set, AAC for AAC, mixed-codec sets, and non-MP4 inputs.
func matchTargetCodec(evidence []queueAudioEvidence) string {
	allMP4 := true
	allUSAC := true
	for _, ev := range evidence {
		if !isMP4Container(ev.Path) {
			allMP4 = false
		}
		for _, st := range ev.Streams {
			if !st.IsUSAC() {
				allUSAC = false
			}
		}
	}
	if allMP4 && allUSAC {
		return "usac"
	}
	return "aac"
}

func isMP4Container(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4a", ".m4b":
		return true
	}
	return false
}

func streamIsUSAC(st audio.SourceAudioStream) bool { return st.IsUSAC() }

func streamIsOrdinaryAAC(st audio.SourceAudioStream) bool {
	return strings.EqualFold(strings.TrimSpace(st.Codec), "aac") && !st.IsUSAC()
}

func streamLayoutKey(st audio.SourceAudioStream) string {
	if layout := strings.ToLower(strings.TrimSpace(st.ChannelLayout)); layout != "" {
		return layout
	}
	if st.Channels > 0 {
		return fmt.Sprintf("%dch", st.Channels)
	}
	return ""
}

// matchCopyCompatible reports whether every input is an MP4/M4A/M4B file
// with one audio stream and the same AAC or USAC codec/profile, sample rate,
// and channel layout.
func matchCopyCompatible(evidence []queueAudioEvidence) bool {
	if len(evidence) == 0 {
		return false
	}
	var (
		haveFirst bool
		usac      bool
		profile   string
		rate      int
		layout    string
	)
	for _, ev := range evidence {
		if !isMP4Container(ev.Path) || len(ev.Streams) != 1 {
			return false
		}
		st := ev.Streams[0]
		if !streamIsUSAC(st) && !streamIsOrdinaryAAC(st) {
			return false
		}
		stUSAC := streamIsUSAC(st)
		stProfile := strings.ToLower(strings.TrimSpace(st.Profile))
		stRate := st.SampleRate
		stLayout := streamLayoutKey(st)
		if stRate <= 0 || stLayout == "" {
			return false
		}
		if !haveFirst {
			haveFirst = true
			usac = stUSAC
			profile = stProfile
			rate = stRate
			layout = stLayout
			continue
		}
		if stUSAC != usac || stProfile != profile || stRate != rate || stLayout != layout {
			return false
		}
	}
	return haveFirst
}

// usacCopyCompatible reports whether a single USAC-in-MP4 input may be
// stream-copied (when no explicit target requires re-encoding).
func usacCopyCompatible(evidence []queueAudioEvidence) bool {
	if len(evidence) != 1 || !isMP4Container(evidence[0].Path) || len(evidence[0].Streams) == 0 {
		return false
	}
	for _, st := range evidence[0].Streams {
		if !streamIsUSAC(st) {
			return false
		}
	}
	return true
}

// resolvePreservedBitrateBps returns the measured audio bitrate for one
// input, or the duration-weighted average across multiple inputs. Missing
// per-file bitrate or duration evidence is a diagnosed refusal, never a
// substituted quality target.
func resolvePreservedBitrateBps(evidence []queueAudioEvidence) (float64, error) {
	if len(evidence) == 1 {
		bps := evidence[0].Streams[0].AudioBitrateBPS
		if bps <= 0 {
			bps = evidence[0].File.PrimaryAudioBitrateBPS()
		}
		if bps <= 0 {
			return 0, fmt.Errorf("audio bitrate evidence is missing for %s; set Output bitrate", filepath.Base(evidence[0].Path))
		}
		return float64(bps), nil
	}
	var weighted, durationTotal float64
	for _, ev := range evidence {
		bps := ev.Streams[0].AudioBitrateBPS
		if bps <= 0 {
			bps = ev.File.PrimaryAudioBitrateBPS()
		}
		if bps <= 0 {
			return 0, fmt.Errorf("audio bitrate evidence is missing for %s; set Output bitrate", filepath.Base(ev.Path))
		}
		if ev.File.DurationSeconds <= 0 {
			return 0, fmt.Errorf("audio duration evidence is missing for %s; set Output bitrate", filepath.Base(ev.Path))
		}
		weighted += float64(bps) * ev.File.DurationSeconds
		durationTotal += ev.File.DurationSeconds
	}
	if durationTotal <= 0 {
		return 0, fmt.Errorf("audio duration evidence is missing; set Output bitrate")
	}
	return weighted / durationTotal, nil
}

// resolvedKbpsForCodec converts a measured bitrate (bps) to the integer
// output kbit/s the engine job carries: nearest integer kbps first
// ((bps+500)/1000), then for USAC the nearest 2 kbit/s grid with odd kbps
// values rounded upward. The engine matches this conversion for preserved
// bitrates and explicit-target comparison.
func resolvedKbpsForCodec(bps float64, codec string) int {
	if bps <= 0 {
		return 0
	}
	kbps := int(math.Floor(bps/1000.0 + 0.5 + 1e-9))
	if codec == "usac" && kbps%2 != 0 {
		kbps++
	}
	return kbps
}

// usacOutputLayout selects the USAC channel layout: mono when every input
// stream is mono, stereo when any input is stereo, and stereo after an
// explicit downmix for multichannel inputs. Unknown layouts are rejected.
func usacOutputLayout(evidence []queueAudioEvidence, oc *audio.OutputCodecCapabilities) (int, string, error) {
	allMono := true
	channelsSeen := 0
	for _, ev := range evidence {
		for _, st := range ev.Streams {
			ch := streamChannelCount(st)
			if ch <= 0 {
				return 0, "", fmt.Errorf("source %s has an unsupported audio channel layout (%q); cannot select USAC output layout", filepath.Base(ev.Path), st.ChannelLayout)
			}
			channelsSeen++
			if ch != 1 {
				allMono = false
			}
		}
	}
	if channelsSeen == 0 {
		return 0, "", fmt.Errorf("source audio has no channel-layout evidence; cannot select USAC output layout")
	}
	if allMono {
		if !oc.SupportsUSACLayout("mono") {
			return 0, "", fmt.Errorf("engine does not support mono USAC output")
		}
		return 1, "mono", nil
	}
	if !oc.SupportsUSACLayout("stereo") {
		return 0, "", fmt.Errorf("engine does not support stereo USAC output")
	}
	return 2, "stereo", nil
}

func streamChannelCount(st audio.SourceAudioStream) int {
	if st.Channels > 0 {
		return st.Channels
	}
	switch strings.ToLower(strings.TrimSpace(st.ChannelLayout)) {
	case "mono":
		return 1
	case "stereo":
		return 2
	}
	return 0
}

// usacOutputSampleRate selects 48 kHz when every input stream natively uses
// 48 kHz; otherwise 44.1 kHz.
func usacOutputSampleRate(evidence []queueAudioEvidence, oc *audio.OutputCodecCapabilities) (int, error) {
	all48 := true
	for _, ev := range evidence {
		for _, st := range ev.Streams {
			if st.SampleRate != 48000 {
				all48 = false
			}
		}
	}
	rate := 44100
	if all48 {
		rate = 48000
	}
	if !oc.SupportsUSACSampleRate(rate) {
		return 0, fmt.Errorf("engine does not support USAC output at %d Hz", rate)
	}
	return rate, nil
}

// aacOutputParams keeps the existing AAC channel/sample-rate handling: the
// engine's FFmpeg transcode follows the first input's stream parameters.
func aacOutputParams(evidence []queueAudioEvidence) (channels, sampleRate int) {
	if len(evidence) == 0 || len(evidence[0].Streams) == 0 {
		return 0, 0
	}
	first := evidence[0].Streams[0]
	return streamChannelCount(first), first.SampleRate
}

func copyOutputParams(evidence []queueAudioEvidence) (channels, sampleRate int) {
	if len(evidence) == 0 || len(evidence[0].Streams) == 0 {
		return 0, 0
	}
	first := evidence[0].Streams[0]
	return streamChannelCount(first), first.SampleRate
}

func freezeAudioStreams(evidence []queueAudioEvidence) []frozenAudioStream {
	var out []frozenAudioStream
	for _, ev := range evidence {
		base := filepath.Base(ev.Path)
		for _, st := range ev.Streams {
			out = append(out, frozenAudioStream{
				File:               base,
				Codec:              st.Codec,
				Profile:            st.Profile,
				AudioBitrateBPS:    st.AudioBitrateBPS,
				Channels:           st.Channels,
				ChannelLayout:      st.ChannelLayout,
				SampleRate:         st.SampleRate,
				AudioConfiguration: st.AudioConfiguration,
			})
		}
	}
	return out
}

// resolveQueueAudioEvidence loads the book's stored source snapshot when it
// is current-schema and complete, otherwise re-probes the exact queued
// inputs. A stored snapshot predating SourceMetadataSchema is never used for
// codec or bitrate decisions.
func (s *ProcessingService) resolveQueueAudioEvidence(ctx context.Context, bookID int64, srcPaths []string) ([]queueAudioEvidence, error) {
	if len(srcPaths) == 0 {
		return nil, fmt.Errorf("no audio inputs")
	}
	if bookID > 0 {
		if snap, malformed := loadSourceMetadataSnapshot(s.db, bookID); !malformed && sourceAudioMetadataCurrent(snap) {
			if evidence, ok := evidenceFromSnapshot(snap, srcPaths); ok {
				// A current-schema snapshot whose bitrate evidence is missing
				// may still be derivable from audio packet sizes and duration;
				// try a live re-probe when ffprobe is available and keep the
				// stored evidence if the probe is unavailable or fails.
				if !audioEvidenceMissingBitrate(evidence) {
					return evidence, nil
				}
				if ffprobe := s.ffprobePath(); ffprobe != "" {
					if probed, err := probeQueueAudioEvidence(ctx, ffprobe, srcPaths); err == nil {
						return probed, nil
					}
				}
				return evidence, nil
			}
		}
	}
	ffprobe := s.ffprobePath()
	if ffprobe == "" {
		return nil, fmt.Errorf("source audio metadata must be refreshed before queueing this codec policy, but ffprobe is unavailable; re-index or re-match the source")
	}
	evidence, err := probeQueueAudioEvidence(ctx, ffprobe, srcPaths)
	if err != nil {
		return nil, fmt.Errorf("probe source audio for codec decision: %w", err)
	}
	return evidence, nil
}

func audioEvidenceMissingBitrate(evidence []queueAudioEvidence) bool {
	for _, ev := range evidence {
		for _, st := range ev.Streams {
			if st.AudioBitrateBPS <= 0 {
				return true
			}
		}
	}
	return false
}

func probeQueueAudioEvidence(ctx context.Context, ffprobe string, srcPaths []string) ([]queueAudioEvidence, error) {
	snap, err := audio.ExtractSourceFilesMetadata(ctx, ffprobe, srcPaths)
	if err != nil {
		return nil, err
	}
	if len(snap.Files) != len(srcPaths) {
		return nil, fmt.Errorf("probe source audio: expected %d file(s), got %d", len(srcPaths), len(snap.Files))
	}
	evidence := make([]queueAudioEvidence, 0, len(srcPaths))
	for i, path := range srcPaths {
		file := snap.Files[i]
		if file.Error != "" {
			return nil, fmt.Errorf("source audio probe failed for %s: %s", filepath.Base(path), file.Error)
		}
		streams := file.AudioStreamRecords()
		if len(streams) == 0 {
			return nil, fmt.Errorf("source %s has no audio stream evidence", filepath.Base(path))
		}
		evidence = append(evidence, queueAudioEvidence{Path: path, File: file, Streams: streams})
	}
	return evidence, nil
}

func evidenceFromSnapshot(snap *audio.SourceMetadata, srcPaths []string) ([]queueAudioEvidence, bool) {
	byBase := make(map[string][]audio.SourceFile, len(snap.Files))
	for _, f := range snap.Files {
		if f.Error != "" {
			continue
		}
		byBase[f.File] = append(byBase[f.File], f)
	}
	out := make([]queueAudioEvidence, 0, len(srcPaths))
	for _, path := range srcPaths {
		matches := byBase[filepath.Base(path)]
		if len(matches) != 1 {
			return nil, false
		}
		streams := matches[0].AudioStreamRecords()
		if len(streams) == 0 {
			return nil, false
		}
		out = append(out, queueAudioEvidence{Path: path, File: matches[0], Streams: streams})
	}
	return out, true
}
