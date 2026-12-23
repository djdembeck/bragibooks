package audio

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExtractSourceMetadataRetainsEveryAudioStreamAndClassifiesUSAC(t *testing.T) {
	respDir := t.TempDir()
	ffprobe := stubFFprobe(t, respDir, filepath.Join(t.TempDir(), "ran"))
	writeProbeResponse(t, respDir, "book", `{
  "format": {"duration": "12.5", "tags": {"title": "USAC Book"}},
  "streams": [
    {"index": 0, "codec_type": "audio", "codec_name": "aac", "profile": "LC",
     "bit_rate": "128000", "channels": 2, "channel_layout": "stereo",
     "sample_rate": "44100", "sample_fmt": "fltp", "codec_tag_string": "mp4a", "tags": {}},
    {"index": 1, "codec_type": "audio", "codec_name": "aac", "profile": "xHE-AAC",
     "bit_rate": "64000", "channels": 1, "channel_layout": "mono",
     "sample_rate": "48000", "tags": {}}
  ]
}`)
	src := filepath.Join(t.TempDir(), "book.m4b")
	if err := os.WriteFile(src, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	snap := runExtraction(t, ffprobe, src)
	if snap.Schema != SourceMetadataSchema || SourceMetadataSchema != 3 {
		t.Fatalf("schema = %d (want constant %d == 3)", snap.Schema, SourceMetadataSchema)
	}
	if len(snap.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(snap.Files))
	}
	file := snap.Files[0]
	if len(file.AudioStreams) != 2 {
		t.Fatalf("audio_streams = %+v, want 2 streams", file.AudioStreams)
	}
	first, second := file.AudioStreams[0], file.AudioStreams[1]
	if first.Codec != "aac" || first.Profile != "LC" || first.AudioBitrateBPS != 128000 ||
		first.Channels != 2 || first.ChannelLayout != "stereo" || first.SampleRate != 44100 ||
		first.IsUSAC() || first.DisplayCodec() != "aac" {
		t.Fatalf("first stream = %+v", first)
	}
	if !second.IsUSAC() || second.DisplayCodec() != "USAC" || second.AudioConfiguration != "USAC" ||
		second.Profile != "xHE-AAC" || second.Channels != 1 || second.ChannelLayout != "mono" ||
		second.SampleRate != 48000 || second.AudioBitrateBPS != 64000 {
		t.Fatalf("second stream = %+v, want USAC mono 48k 64000", second)
	}
	if file.Codec != "aac" || file.Profile != "LC" || file.AudioBitrateBPS != 128000 ||
		file.Channels != 2 || file.SampleRate != 44100 || file.DisplayCodec() != "aac" {
		t.Fatalf("first-stream summary = %+v", file)
	}
	// USAC requires the xHE-AAC/AOT 42 profile: an AAC codec name or .m4b
	// suffix alone must not classify as USAC.
	if IsUSAC("aac", "LC") || IsUSAC("mp3", "xHE-AAC") || IsUSACProfile("HE-AAC") {
		t.Fatal("non-USAC codec/profile classified as USAC")
	}
	for _, profile := range []string{"xHE-AAC", "xhe-aac", "AOT 42", "USAC"} {
		if !IsUSAC("aac", profile) {
			t.Errorf("profile %q did not classify as USAC", profile)
		}
	}
}

func TestExtractSourceMetadataDerivesMissingStreamBitrateFromPackets(t *testing.T) {
	respFile := filepath.Join(t.TempDir(), "probe.json")
	if err := os.WriteFile(respFile, []byte(`{"format":{"duration":"4.0","tags":{}},"streams":[{"codec_type":"audio","codec_name":"aac","profile":"LC","channels":2,"channel_layout":"stereo","sample_rate":"48000","tags":{}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
case "$*" in
  *-show_entries*packet=size*)
    printf '100\n200\n300\n'
    ;;
  *)
    cat ` + respFile + `
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "packets.m4b")
	if err := os.WriteFile(src, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := runExtraction(t, bin, src)
	if len(snap.Files) != 1 || len(snap.Files[0].AudioStreams) != 1 {
		t.Fatalf("snapshot files = %+v, want one stream", snap.Files)
	}
	// 600 packet bytes over 4.0s = 1200 bit/s.
	if got := snap.Files[0].AudioStreams[0].AudioBitrateBPS; got != 1200 {
		t.Fatalf("derived audio bitrate = %d, want 1200", got)
	}
}

func TestDeriveAudioBitrateFromPacketsRewindsPinnedDescriptor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("descriptor inheritance uses Unix /dev/fd")
	}
	bin := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
case "$*" in
  *-show_entries*packet=size*)
    cat /dev/fd/3
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	input, err := os.CreateTemp(t.TempDir(), "packets-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if _, err := input.WriteString("100\n200\n300\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, 2); err != nil {
		t.Fatal(err)
	}

	if got := deriveAudioBitrateFromPackets(context.Background(), bin, "unused.m4b", input, 0, 4); got != 1200 {
		t.Fatalf("bitrate from reused descriptor = %d, want 1200", got)
	}
}

func TestDeriveAudioBitrateFromPacketsRejectsScannerErrors(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ffprobe")
	script := `#!/bin/sh
case "$*" in
  *-show_entries*packet=size*)
    printf '100\n200\n300\n'
    # A token larger than the scanner's 64-byte buffer makes Scan stop
    # with ErrTooLong even though ffprobe exits successfully.
    printf '12345678901234567890123456789012345678901234567890123456789012345\n'
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := deriveAudioBitrateFromPackets(context.Background(), bin, "unused.m4b", nil, 0, 4); got != 0 {
		t.Fatalf("bitrate after scanner error = %d, want 0", got)
	}
}

func TestOutputCodecCapabilitiesDecodeValidateAndBounds(t *testing.T) {
	const doc = `{
  "modes": ["auto", "match", "usac"],
  "encoders": {
    "aac": {"name": "aac", "available": true},
    "usac": {"name": "libfdk_xhe_aac", "available": true}
  },
  "usac": {
    "rate_control": "cbr",
    "sample_rates": [44100, 48000],
    "channel_layouts": ["mono", "stereo"],
    "bitrate_step_kbps": 2
  },
  "bitrate_bounds": [
    {"codec": "aac", "channels": 1, "sample_rate": 44100, "min_kbps": 8, "max_kbps": 320},
    {"codec": "aac", "channels": 2, "sample_rate": 44100, "min_kbps": 8, "max_kbps": 320},
    {"codec": "usac", "channels": 1, "sample_rate": 48000, "min_kbps": 40, "max_kbps": 160},
    {"codec": "usac", "channels": 2, "sample_rate": 48000, "min_kbps": 40, "max_kbps": 160}
  ]
}`
	var oc OutputCodecCapabilities
	if err := json.Unmarshal([]byte(doc), &oc); err != nil {
		t.Fatalf("unmarshal output_codecs: %v", err)
	}
	if err := oc.validate(); err != nil {
		t.Fatalf("valid output_codecs rejected: %v", err)
	}
	caps := &Capabilities{SchemaVersion: 2, ResolverVersion: "4", OutputCodecs: &oc}
	for _, mode := range []string{"auto", "match", "usac"} {
		if err := caps.SupportsNewAudioJob(mode); err != nil {
			t.Errorf("SupportsNewAudioJob(%q) = %v", mode, err)
		}
	}
	if err := oc.ValidateBitrate("usac", 2, 48000, 64); err != nil {
		t.Errorf("64 kbit/s USAC rejected: %v", err)
	}
	if err := oc.ValidateBitrate("usac", 2, 48000, 63); err == nil {
		t.Error("off-grid USAC 63 kbit/s accepted")
	}
	if err := oc.ValidateBitrate("usac", 2, 48000, 162); err == nil {
		t.Error("out-of-range USAC 162 kbit/s accepted")
	}
	if err := oc.ValidateBitrate("usac", 2, 44100, 64); err == nil {
		// 44100 row is not present in this fixture: the exact lookup must
		// refuse it rather than borrowing the 48000 row.
		t.Fatal("missing USAC 2ch/44100 bound was accepted")
	}
	if err := oc.ValidateBitrate("aac", 2, 44100, 400); err == nil {
		t.Error("out-of-range AAC 400 kbit/s accepted")
	}
	if err := oc.ValidateBitrateAnyLayout("usac", 128); err != nil {
		t.Errorf("union USAC 128 kbit/s rejected: %v", err)
	}
	for _, tc := range []struct {
		input int
		want  int
	}{{40, 40}, {63, 64}, {159, 160}} {
		rounded, err := oc.RoundUSACBitrate(tc.input)
		if err != nil || rounded != tc.want {
			t.Errorf("USAC %d kbit/s rounding = %d, %v; want %d, nil", tc.input, rounded, err, tc.want)
		}
	}
	for _, value := range []int{39, 161} {
		if _, err := oc.RoundUSACBitrate(value); err == nil {
			t.Errorf("USAC %d kbit/s unexpectedly accepted outside the 40-160 kbit/s range", value)
		}
	}

	bad := oc
	bad.USAC = nil
	if err := bad.validate(); err == nil {
		t.Error("capabilities without USAC support accepted")
	}
	badStep := oc
	usacCopy := *oc.USAC
	usacCopy.BitrateStepKbps = 1
	badStep.USAC = &usacCopy
	if err := badStep.validate(); err == nil {
		t.Error("USAC bitrate_step_kbps 1 accepted")
	}
	badBounds := oc
	badBounds.BitrateBounds = []AudioBitrateBound{{Codec: "aac", Channels: 2, SampleRate: 44100, MinKbps: 16, MaxKbps: 8}}
	if err := badBounds.validate(); err == nil {
		t.Error("inverted bitrate bounds accepted")
	}
}

func TestValidateJobAudioCapabilitiesLegacyAndUnavailableEncoders(t *testing.T) {
	legacyCaps := &Capabilities{SchemaVersion: 2, ResolverVersion: "4"}
	legacyJob := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}}
	if err := ValidateJobAudioCapabilities(legacyJob, legacyCaps); err != nil {
		t.Fatalf("legacy job rejected by legacy capability gate: %v", err)
	}
	bitrate := 64
	newJob := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}, OutputCodec: "usac", OutputBitrateKbps: &bitrate}
	if err := ValidateJobAudioCapabilities(newJob, legacyCaps); err == nil {
		t.Fatal("new audio job accepted by a legacy capability document")
	}
	if err := legacyCaps.SupportsNewAudioJob("usac"); err == nil {
		t.Fatal("usac mode accepted without output_codecs capabilities")
	}

	caps := &Capabilities{
		SchemaVersion: 2, ResolverVersion: "4",
		OutputCodecs: &OutputCodecCapabilities{
			Modes: []string{"auto", "match", "usac"},
			Encoders: map[string]EncoderCapability{
				"aac":  {Name: "aac", Available: true},
				"usac": {Name: "libfdk_xhe_aac", Available: false, Diagnostics: "encoder missing"},
			},
			USAC: &USACCodecCapabilities{
				RateControl: "cbr", SampleRates: []int{44100, 48000},
				ChannelLayouts: []string{"mono", "stereo"}, BitrateStepKbps: 2,
			},
			BitrateBounds: []AudioBitrateBound{
				{Codec: "aac", Channels: 2, SampleRate: 44100, MinKbps: 8, MaxKbps: 320},
				{Codec: "usac", Channels: 2, SampleRate: 44100, MinKbps: 40, MaxKbps: 160},
			},
		},
	}
	badIdentity := *caps
	badIdentity.SchemaVersion = 1
	badIdentity.ResolverVersion = "3"
	if err := badIdentity.SupportsNewAudioJob("usac"); err == nil {
		t.Fatal("new audio mode accepted without schema 2 / resolver 4 identity")
	}
	if err := ValidateJobAudioCapabilities(newJob, caps); err == nil || !strings.Contains(err.Error(), "encoder missing") {
		t.Fatalf("unavailable USAC encoder gate = %v, want named diagnostic", err)
	}
}

func TestValidateJobAudioCapabilitiesChecksResolvedOperation(t *testing.T) {
	base := func() *Capabilities {
		return &Capabilities{
			SchemaVersion: 2, ResolverVersion: "4",
			OutputCodecs: &OutputCodecCapabilities{
				Modes: []string{"auto", "match", "usac"},
				Encoders: map[string]EncoderCapability{
					"aac":  {Name: "aac", Available: false, Diagnostics: "AAC encoder missing"},
					"usac": {Name: "libfdk_xhe_aac", Available: true},
				},
				USAC: &USACCodecCapabilities{
					RateControl: "cbr", SampleRates: []int{44100, 48000},
					ChannelLayouts: []string{"mono", "stereo"}, BitrateStepKbps: 2,
				},
				BitrateBounds: []AudioBitrateBound{
					{Codec: "aac", Channels: 2, SampleRate: 44100, MinKbps: 8, MaxKbps: 320},
					{Codec: "usac", Channels: 2, SampleRate: 44100, MinKbps: 40, MaxKbps: 160},
				},
			},
		}
	}

	for _, tc := range []struct {
		name  string
		job   JobFile
		codec string
		want  string
	}{
		{name: "verified USAC copy needs no AAC encoder", job: JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}, OutputCodec: "usac"}, want: ""},
		{name: "USAC transcode needs USAC encoder", job: JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.mp3"}, OutputCodec: "usac", OutputBitrateKbps: new(64)}, codec: "usac", want: ""},
		{name: "match USAC transcode needs only USAC encoder", job: JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}, OutputCodec: "match", OutputBitrateKbps: new(64)}, codec: "usac", want: ""},
		{name: "match AAC transcode needs AAC encoder", job: JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.mp3"}, OutputCodec: "match", OutputBitrateKbps: new(96)}, codec: "aac", want: "AAC encoder missing"},
		{name: "auto transcode needs AAC encoder", job: JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.mp3"}, OutputCodec: "auto", OutputBitrateKbps: new(96)}, codec: "aac", want: "AAC encoder missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJobAudioCapabilities(tc.job, base(), tc.codec)
			if tc.want == "" && err != nil {
				t.Fatalf("resolved operation rejected unrelated encoder: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("resolved operation error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestJobFileJSONOptionalAudioFieldsAndNativeCopyEligibility(t *testing.T) {
	legacy := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}}
	raw, err := JobFileJSON(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["output_codec"]; ok {
		t.Fatalf("legacy job JSON carries output_codec: %s", raw)
	}
	if _, ok := decoded["output_bitrate_kbps"]; ok {
		t.Fatalf("legacy job JSON carries output_bitrate_kbps: %s", raw)
	}
	if legacy.HasAudioOutputPolicy() {
		t.Fatal("legacy job reports audio output policy")
	}
	if !legacy.NativeCopySingleInput() {
		t.Fatal("legacy single .m4b is not a native copy candidate")
	}

	bitrate := 64
	newJob := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}, OutputCodec: "usac", OutputBitrateKbps: &bitrate}
	raw, err = JobFileJSON(newJob)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["output_codec"] != "usac" || decoded["output_bitrate_kbps"] != float64(64) {
		t.Fatalf("new job JSON audio fields = %s", raw)
	}
	if !newJob.HasAudioOutputPolicy() {
		t.Fatal("new job does not report audio output policy")
	}
	if newJob.NativeCopySingleInput() {
		t.Fatal("USAC transcode with a bitrate treated as a native copy by suffix alone")
	}
	copyJob := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.m4b"}, OutputCodec: "match"}
	if !copyJob.NativeCopySingleInput() {
		t.Fatal("verified copy job with no bitrate should be a native copy candidate")
	}
}

func TestValidateJobAudioContractWithoutBitrate(t *testing.T) {
	// Direct engine-job validation lives in API buildEngineJob; this test
	// pins the capability gate refusing a mode the engine does not advertise.
	caps := &Capabilities{
		SchemaVersion: 2, ResolverVersion: "4",
		OutputCodecs: &OutputCodecCapabilities{
			Modes:    []string{"auto"},
			Encoders: map[string]EncoderCapability{"aac": {Name: "aac", Available: true}},
			BitrateBounds: []AudioBitrateBound{
				{Codec: "aac", Channels: 2, SampleRate: 44100, MinKbps: 8, MaxKbps: 320},
			},
		},
	}
	bitrate := 96
	job := JobFile{SchemaVersion: 2, Inputs: []string{"/x/a.mp3"}, OutputCodec: "match", OutputBitrateKbps: &bitrate}
	if err := ValidateJobAudioCapabilities(job, caps); err == nil {
		t.Fatal("match mode accepted when engine advertises only auto")
	}
}

func TestProbeSourceFilesReportsPerStreamEvidenceAndErrors(t *testing.T) {
	respDir := t.TempDir()
	ffprobe := stubFFprobe(t, respDir, filepath.Join(t.TempDir(), "ran"))
	writeProbeResponse(t, respDir, "a", `{"format":{"duration":"5","tags":{}},"streams":[{"codec_type":"audio","codec_name":"aac","profile":"xHE-AAC","bit_rate":"64000","channels":2,"channel_layout":"stereo","sample_rate":"48000","tags":{}}]}`)
	path := filepath.Join(t.TempDir(), "a.m4b")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := ExtractSourceFilesMetadata(context.Background(), ffprobe, []string{path})
	if err != nil {
		t.Fatalf("ExtractSourceFilesMetadata: %v", err)
	}
	if snap.Schema != SourceMetadataSchema || len(snap.Files) != 1 || snap.Files[0].Error != "" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Files[0].AudioStreams) != 1 || !snap.Files[0].AudioStreams[0].IsUSAC() {
		t.Fatalf("stream evidence = %+v, want USAC", snap.Files[0].AudioStreams)
	}
	if _, err := ExtractSourceFilesMetadata(context.Background(), "", []string{path}); err == nil {
		t.Fatal("empty ffprobe accepted")
	}
}
