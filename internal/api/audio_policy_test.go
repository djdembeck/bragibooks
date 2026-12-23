package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

func usacTestCapabilities() *audio.Capabilities {
	bounds := make([]audio.AudioBitrateBound, 0, 8)
	for _, spec := range []struct {
		codec   string
		minKbps int
		maxKbps int
	}{{"aac", 8, 320}, {"usac", 40, 160}} {
		for _, channels := range []int{1, 2} {
			for _, rate := range []int{44100, 48000} {
				bounds = append(bounds, audio.AudioBitrateBound{
					Codec: spec.codec, Channels: channels, SampleRate: rate,
					MinKbps: spec.minKbps, MaxKbps: spec.maxKbps,
				})
			}
		}
	}
	return &audio.Capabilities{
		SchemaVersion:   audio.AcceptedEngineSchemaVersion,
		ResolverVersion: audio.PinnedEngineResolverVersion,
		OutputCodecs: &audio.OutputCodecCapabilities{
			Modes: []string{"auto", "match", "usac"},
			Encoders: map[string]audio.EncoderCapability{
				"aac":  {Name: "aac", Available: true},
				"usac": {Name: "libfdk_xhe_aac", Available: true},
			},
			USAC: &audio.USACCodecCapabilities{
				RateControl:     "cbr",
				SampleRates:     []int{44100, 48000},
				ChannelLayouts:  []string{"mono", "stereo"},
				BitrateStepKbps: 2,
			},
			BitrateBounds: bounds,
		},
	}
}

func streamFile(name string, duration float64, streams ...audio.SourceAudioStream) audio.SourceFile {
	file := audio.SourceFile{File: name, DurationSeconds: duration, AudioStreams: streams}
	if len(streams) > 0 {
		first := streams[0]
		file.Codec = first.Codec
		file.Profile = first.Profile
		file.AudioBitrateBPS = first.AudioBitrateBPS
		file.Channels = first.Channels
		file.ChannelLayout = first.ChannelLayout
		file.SampleRate = first.SampleRate
		file.AudioConfiguration = first.AudioConfiguration
	}
	return file
}

func seedQueueBookWithSource(t *testing.T, h *Handler, bookID int64, files ...audio.SourceFile) {
	t.Helper()
	if _, err := h.svc.DB.Exec("INSERT OR REPLACE INTO books (id, title, status) VALUES (?, 'Book', 'matched')", bookID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec("INSERT OR REPLACE INTO book_snapshots (book_id, title, authors, narrators) VALUES (?, 'Book', '[\"Author\"]', '[\"Narrator\"]')", bookID); err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		return
	}
	kind := "file"
	if len(files) > 1 {
		kind = "folder"
	}
	snap := audio.SourceMetadata{
		Schema:      audio.SourceMetadataSchema,
		SourceKind:  kind,
		FilesTotal:  len(files),
		FilesProbed: len(files),
		Files:       files,
		Fields:      map[string]audio.SourceField{},
	}
	for _, f := range files {
		snap.DurationSeconds += f.DurationSeconds
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec("INSERT OR REPLACE INTO book_source_metadata (book_id, payload) VALUES (?, ?)", bookID, payload); err != nil {
		t.Fatal(err)
	}
}

func configureQueueAudio(t *testing.T, svc *ProcessingService, codec string, bitrate *int) {
	t.Helper()
	que := svc.proc.QueueSnapshot()
	cm := config.NewConfigManager()
	cfg := cm.Config()
	cfg.Directories.OutputDir = que.OutputDir
	cfg.Processing.PathFormat = que.PathFormat
	cfg.Processing.OutputCodec = codec
	cfg.Processing.OutputBitrateKbps = bitrate
	svc.proc.ApplyConfig(cfg)
}

func queueAudioJob(t *testing.T, h *Handler, svc *ProcessingService, srcPaths []string) (string, jobArgs, audio.JobFile) {
	t.Helper()
	id, err := svc.QueueJob(t.Context(), 1, srcPaths, queueDestination{}, "")
	if err != nil {
		t.Fatalf("QueueJob: %v", err)
	}
	var stored string
	if err := h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatalf("read stored job args: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil {
		t.Fatalf("decode job args: %v", err)
	}
	jf, _, err := buildEngineJob(context.Background(), args, id, args.Snapshot.Snapshot, t.TempDir(), args.OutputScheme)
	if err != nil {
		t.Fatalf("buildEngineJob: %v", err)
	}
	return id, args, jf
}

func TestQueueAudioPlanLegacyAutoLeavesJobShapeUnchanged(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc.StoreCapabilities(usacTestCapabilities())
	seedQueueBookWithSource(t, h, 1)

	id, args, jf := queueAudioJob(t, h, svc, []string{"/in/a.m4b"})
	if args.OutputCodec != "" || args.OutputBitrateKbps != nil || args.AudioPlan != nil {
		t.Fatalf("legacy auto job froze new audio fields: codec=%q bitrate=%v plan=%+v", args.OutputCodec, args.OutputBitrateKbps, args.AudioPlan)
	}
	if jf.OutputCodec != "" || jf.OutputBitrateKbps != nil {
		t.Fatalf("legacy auto JobFile gained audio fields: codec=%q bitrate=%v", jf.OutputCodec, jf.OutputBitrateKbps)
	}
	raw, err := audio.JobFileJSON(jf)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"output_codec", "output_bitrate_kbps"} {
		if _, ok := doc[key]; ok {
			t.Fatalf("legacy job %s carries %q: %s", id, key, raw)
		}
	}
	var stored string
	if err := h.svc.DB.QueryRow("SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"output_codec", "output_bitrate_kbps", "audio_plan"} {
		if strings.Contains(stored, `"`+key+`"`) {
			t.Fatalf("legacy stored args carry %q: %s", key, stored)
		}
	}
}

func TestQueueAudioPlanAutoExplicitTargetKeepsCopyAndAppliesToTranscode(t *testing.T) {
	t.Run("copy candidate stays copy", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		seedQueueBookWithSource(t, h, 1)
		target := 96
		configureQueueAudio(t, svc, "auto", &target)
		_, args, jf := queueAudioJob(t, h, svc, []string{"/in/a.m4b"})
		if args.OutputCodec != "auto" || args.OutputBitrateKbps != nil || args.AudioPlan == nil || !args.AudioPlan.StreamCopy {
			t.Fatalf("auto explicit-target copy plan = codec %q bitrate %v plan %+v", args.OutputCodec, args.OutputBitrateKbps, args.AudioPlan)
		}
		if args.AudioPlan.RequestedBitrateKbps == nil || *args.AudioPlan.RequestedBitrateKbps != 96 {
			t.Fatalf("requested target not frozen: %+v", args.AudioPlan.RequestedBitrateKbps)
		}
		if jf.OutputCodec != "auto" || jf.OutputBitrateKbps != nil {
			t.Fatalf("auto copy JobFile = codec %q bitrate %v; want auto and no bitrate", jf.OutputCodec, jf.OutputBitrateKbps)
		}
	})
	t.Run("transcode sends target", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		mp3 := audio.SourceAudioStream{Codec: "mp3", AudioBitrateBPS: 96000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.mp3", 10, mp3))
		target := 96
		configureQueueAudio(t, svc, "auto", &target)
		_, args, jf := queueAudioJob(t, h, svc, []string{"/in/a.mp3"})
		if args.OutputCodec != "auto" || args.OutputBitrateKbps == nil || *args.OutputBitrateKbps != 96 ||
			args.AudioPlan == nil || args.AudioPlan.StreamCopy || args.AudioPlan.TargetCodec != "aac" {
			t.Fatalf("auto explicit-target transcode args = %+v", args)
		}
		if jf.OutputCodec != "auto" || jf.OutputBitrateKbps == nil || *jf.OutputBitrateKbps != 96 {
			t.Fatalf("auto transcode JobFile = codec %q bitrate %v; want auto and 96", jf.OutputCodec, jf.OutputBitrateKbps)
		}
	})
	t.Run("probe failure is diagnosed", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		seedQueueBookWithSource(t, h, 1)
		target := 96
		configureQueueAudio(t, svc, "auto", &target)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.mp3"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "probe source audio for Auto output layout") ||
			!strings.Contains(err.Error(), "ffprobe is unavailable") {
			t.Fatalf("Auto probe failure = %v, want named ffprobe diagnosis", err)
		}
	})
}

func TestQueueAudioPlanEveryCodecModeAndMixedInputs(t *testing.T) {
	mono441 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 1, ChannelLayout: "mono", SampleRate: 44100, AudioConfiguration: "aac LC"}
	stereo441 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100, AudioConfiguration: "aac LC"}
	usacStereo48 := audio.SourceAudioStream{Codec: "aac", Profile: "xHE-AAC", AudioBitrateBPS: 64000, Channels: 2, ChannelLayout: "stereo", SampleRate: 48000, AudioConfiguration: "USAC"}
	usacStereo44 := audio.SourceAudioStream{Codec: "aac", Profile: "xHE-AAC", AudioBitrateBPS: 64000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100, AudioConfiguration: "USAC"}
	mp3Stereo := audio.SourceAudioStream{Codec: "mp3", AudioBitrateBPS: 96000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100, AudioConfiguration: "mp3"}

	matchCopyTarget := 128
	usacCopyTarget := 64
	tests := []struct {
		name            string
		policy          string
		target          *int
		files           []audio.SourceFile
		paths           []string
		wantCopy        bool
		wantTargetCodec string
		wantBitrate     int // 0 means omitted
		wantChannels    int
		wantSampleRate  int
	}{
		{
			name: "match AAC MP4 copy", policy: "match",
			files: []audio.SourceFile{streamFile("a.m4b", 10, stereo441)}, paths: []string{"/in/a.m4b"},
			wantCopy: true, wantTargetCodec: "aac", wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "match USAC MP4 copy", policy: "match",
			files: []audio.SourceFile{streamFile("a.m4b", 10, usacStereo48)}, paths: []string{"/in/a.m4b"},
			wantCopy: true, wantTargetCodec: "usac", wantChannels: 2, wantSampleRate: 48000,
		},
		{
			name: "match AAC explicit target differs", policy: "match", target: new(96),
			files: []audio.SourceFile{streamFile("a.m4b", 10, stereo441)}, paths: []string{"/in/a.m4b"},
			wantTargetCodec: "aac", wantBitrate: 96, wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "match AAC explicit target equals preserved keeps copy", policy: "match", target: &matchCopyTarget,
			files: []audio.SourceFile{streamFile("a.m4b", 10, stereo441)}, paths: []string{"/in/a.m4b"},
			wantCopy: true, wantTargetCodec: "aac", wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "match mixed AAC USAC uses AAC and weighted bitrate", policy: "match",
			files: []audio.SourceFile{
				streamFile("a.m4b", 20, stereo441),
				streamFile("b.m4b", 40, usacStereo44),
			},
			paths:           []string{"/in/a.m4b", "/in/b.m4b"},
			wantTargetCodec: "aac", wantBitrate: 85, wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "match MP3 transcodes to AAC", policy: "match",
			files: []audio.SourceFile{streamFile("a.mp3", 10, mp3Stereo)}, paths: []string{"/in/a.mp3"},
			wantTargetCodec: "aac", wantBitrate: 96, wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "usac from AAC converts with layout and rate", policy: "usac",
			files: []audio.SourceFile{streamFile("a.m4b", 10, mono441)}, paths: []string{"/in/a.m4b"},
			wantTargetCodec: "usac", wantBitrate: 128, wantChannels: 1, wantSampleRate: 44100,
		},
		{
			name: "usac already USAC copy", policy: "usac",
			files: []audio.SourceFile{streamFile("a.m4b", 10, usacStereo48)}, paths: []string{"/in/a.m4b"},
			wantCopy: true, wantTargetCodec: "usac", wantChannels: 2, wantSampleRate: 48000,
		},
		{
			name: "usac explicit odd target rounds upward", policy: "usac", target: new(63),
			files: []audio.SourceFile{streamFile("a.m4b", 10, stereo441)}, paths: []string{"/in/a.m4b"},
			wantTargetCodec: "usac", wantBitrate: 64, wantChannels: 2, wantSampleRate: 44100,
		},
		{
			name: "usac explicit target equals preserved keeps copy", policy: "usac", target: &usacCopyTarget,
			files: []audio.SourceFile{streamFile("a.m4b", 10, usacStereo48)}, paths: []string{"/in/a.m4b"},
			wantCopy: true, wantTargetCodec: "usac", wantChannels: 2, wantSampleRate: 48000,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, svc := newTestJobsHandler(t)
			svc.proc.StoreCapabilities(usacTestCapabilities())
			seedQueueBookWithSource(t, h, 1, tc.files...)
			configureQueueAudio(t, svc, tc.policy, tc.target)
			_, args, jf := queueAudioJob(t, h, svc, tc.paths)
			plan := args.AudioPlan
			if plan == nil {
				t.Fatal("queued job has no frozen audio plan")
			}
			if args.OutputCodec != tc.policy || plan.Policy != tc.policy || plan.TargetCodec != tc.wantTargetCodec {
				t.Fatalf("codec decision = args %q plan %q target %q; want %q/%q", args.OutputCodec, plan.Policy, plan.TargetCodec, tc.policy, tc.wantTargetCodec)
			}
			if plan.StreamCopy != tc.wantCopy {
				t.Fatalf("stream copy = %v, want %v (plan %+v)", plan.StreamCopy, tc.wantCopy, plan)
			}
			if plan.Channels != tc.wantChannels || plan.SampleRate != tc.wantSampleRate {
				t.Fatalf("output layout = %dch/%dHz, want %dch/%dHz", plan.Channels, plan.SampleRate, tc.wantChannels, tc.wantSampleRate)
			}
			if tc.wantBitrate == 0 {
				if args.OutputBitrateKbps != nil || plan.EffectiveBitrateKbps != nil || jf.OutputBitrateKbps != nil {
					t.Fatalf("stream-copy/omitted job carries bitrate: args=%v plan=%v jf=%v", args.OutputBitrateKbps, plan.EffectiveBitrateKbps, jf.OutputBitrateKbps)
				}
			} else {
				if args.OutputBitrateKbps == nil || *args.OutputBitrateKbps != tc.wantBitrate ||
					plan.EffectiveBitrateKbps == nil || *plan.EffectiveBitrateKbps != tc.wantBitrate ||
					jf.OutputBitrateKbps == nil || *jf.OutputBitrateKbps != tc.wantBitrate {
					t.Fatalf("effective bitrate = args %v plan %v jf %v, want %d", args.OutputBitrateKbps, plan.EffectiveBitrateKbps, jf.OutputBitrateKbps, tc.wantBitrate)
				}
			}
			if jf.OutputCodec != tc.policy {
				t.Fatalf("JobFile output_codec = %q, want %q", jf.OutputCodec, tc.policy)
			}
			if tc.wantTargetCodec == "usac" && !tc.wantCopy && plan.RateControl != "cbr" {
				t.Fatalf("USAC transcode rate control = %q, want cbr", plan.RateControl)
			}
			if len(plan.Streams) == 0 {
				t.Fatal("frozen plan carries no per-stream evidence")
			}
		})
	}
}

func TestQueueAudioPlanRejectsMultipleAudioStreams(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc.StoreCapabilities(usacTestCapabilities())
	first := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
	second := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 64000, Channels: 1, ChannelLayout: "mono", SampleRate: 44100}
	seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, first, second))
	configureQueueAudio(t, svc, "match", nil)

	if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
		!strings.Contains(err.Error(), "2 audio streams") ||
		!strings.Contains(err.Error(), "requires exactly one audio stream per input") {
		t.Fatalf("multi-stream input error = %v, want the engine's one-stream contract", err)
	}
}

func TestQueueAudioPlanMissingBitrateEvidenceAndContractError(t *testing.T) {
	t.Run("match transcode without bitrate refuses", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		missing := audio.SourceAudioStream{Codec: "mp3", AudioBitrateBPS: 0, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.mp3", 10, missing))
		configureQueueAudio(t, svc, "match", nil)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.mp3"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "bitrate evidence is missing") || !strings.Contains(err.Error(), "Output bitrate") {
			t.Fatalf("missing bitrate error = %v", err)
		}
	})
	t.Run("usac transcode without bitrate refuses", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		missing := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 0, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, missing))
		configureQueueAudio(t, svc, "usac", nil)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "bitrate evidence is missing") || !strings.Contains(err.Error(), "Output bitrate") {
			t.Fatalf("usac missing bitrate error = %v", err)
		}
	})
	t.Run("explicit target overrides missing preserved bitrate", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		missing := audio.SourceAudioStream{Codec: "mp3", AudioBitrateBPS: 0, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.mp3", 10, missing))
		target := 64
		configureQueueAudio(t, svc, "match", &target)
		_, args, jf := queueAudioJob(t, h, svc, []string{"/in/a.mp3"})
		if args.OutputBitrateKbps == nil || *args.OutputBitrateKbps != 64 ||
			jf.OutputBitrateKbps == nil || *jf.OutputBitrateKbps != 64 {
			t.Fatalf("explicit target with missing source bitrate = args %v jf %v", args.OutputBitrateKbps, jf.OutputBitrateKbps)
		}
	})
	t.Run("buildEngineJob rejects match without bitrate", func(t *testing.T) {
		snap := BookSnapshot{BookID: 1, Title: "Book"}
		args := jobArgs{
			SrcPaths:     []string{"/in/a.m4b"},
			OutputDir:    t.TempDir(),
			OutputScheme: "{title}",
			OutputCodec:  "match",
			Snapshot:     &snapshotJSON{Version: snapshotVersionCurrent, Snapshot: snap},
		}
		if _, _, err := buildEngineJob(context.Background(), args, "job-no-bitrate", snap, t.TempDir(), "{title}"); err == nil ||
			!strings.Contains(err.Error(), "requires a resolved output_bitrate_kbps") {
			t.Fatalf("buildEngineJob match without bitrate = %v", err)
		}
	})
}

func TestQueueAudioPlanBitrateBoundsAndUSACGrid(t *testing.T) {
	t.Run("unsupported preserved bitrate names input and asks for target", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		high := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 200000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, high))
		configureQueueAudio(t, svc, "usac", nil)
		_, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, "")
		if err == nil || !strings.Contains(err.Error(), "input audio bitrate 200 kbit/s") || !strings.Contains(err.Error(), "set Output bitrate") {
			t.Fatalf("unsupported preserved bitrate error = %v", err)
		}
	})
	t.Run("explicit target outside engine bounds rejected", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		stereo := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, stereo))
		target := 200
		configureQueueAudio(t, svc, "usac", &target)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "outside the engine's supported usac range") {
			t.Fatalf("out-of-range USAC target error = %v", err)
		}
	})
	t.Run("AAC target above max rejected", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(usacTestCapabilities())
		stereo := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, stereo))
		target := 400
		configureQueueAudio(t, svc, "match", &target)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "outside the engine's supported aac range") {
			t.Fatalf("out-of-range AAC target error = %v", err)
		}
	})
}

func TestUSACBitrateRoundingAndLayoutSelection(t *testing.T) {
	// Measured bps converts to the resolved integer kbit/s; USAC rounds to the
	// nearest 2 kbit/s with odd values upward.
	for _, tc := range []struct {
		bps   float64
		codec string
		want  int
	}{
		{62794, "usac", 64},
		{63000, "usac", 64},
		{125588, "usac", 126},
		{128000, "usac", 128},
		{62794, "aac", 63},
	} {
		if got := resolvedKbpsForCodec(tc.bps, tc.codec); got != tc.want {
			t.Errorf("resolvedKbpsForCodec(%v, %q) = %d, want %d", tc.bps, tc.codec, got, tc.want)
		}
	}

	oc := usacTestCapabilities().OutputCodecs
	ev := func(streams ...audio.SourceAudioStream) []queueAudioEvidence {
		return []queueAudioEvidence{{Path: "/in/a.m4b", Streams: streams}}
	}
	mono44 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", Channels: 1, ChannelLayout: "mono", SampleRate: 44100, AudioBitrateBPS: 128000}
	mono48 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", Channels: 1, ChannelLayout: "mono", SampleRate: 48000, AudioBitrateBPS: 128000}
	stereo48 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", Channels: 2, ChannelLayout: "stereo", SampleRate: 48000, AudioBitrateBPS: 128000}
	surround48 := audio.SourceAudioStream{Codec: "aac", Profile: "LC", Channels: 6, ChannelLayout: "5.1", SampleRate: 48000, AudioBitrateBPS: 128000}

	ch, layout, err := usacOutputLayout(ev(mono44), oc)
	if err != nil || ch != 1 || layout != "mono" {
		t.Fatalf("mono-only layout = %d/%q err %v", ch, layout, err)
	}
	ch, layout, err = usacOutputLayout([]queueAudioEvidence{
		{Path: "/in/a.m4b", Streams: []audio.SourceAudioStream{mono48}},
		{Path: "/in/b.m4b", Streams: []audio.SourceAudioStream{stereo48}},
	}, oc)
	if err != nil || ch != 2 || layout != "stereo" {
		t.Fatalf("mixed mono/stereo layout = %d/%q err %v", ch, layout, err)
	}
	ch, layout, err = usacOutputLayout(ev(surround48), oc)
	if err != nil || ch != 2 || layout != "stereo" {
		t.Fatalf("multichannel downmix layout = %d/%q err %v", ch, layout, err)
	}
	if _, _, err := usacOutputLayout(ev(audio.SourceAudioStream{Codec: "aac", Channels: 0}), oc); err == nil {
		t.Fatal("unknown channel layout accepted")
	}
	rate, err := usacOutputSampleRate(ev(mono48, stereo48), oc)
	if err != nil || rate != 48000 {
		t.Fatalf("all-48k sample rate = %d err %v", rate, err)
	}
	rate, err = usacOutputSampleRate([]queueAudioEvidence{
		{Path: "/in/a.m4b", Streams: []audio.SourceAudioStream{mono44}},
		{Path: "/in/b.m4b", Streams: []audio.SourceAudioStream{mono48}},
	}, oc)
	if err != nil || rate != 44100 {
		t.Fatalf("mixed-rate sample rate = %d err %v", rate, err)
	}
}

func TestQueueAudioPlanReprobesOlderStoredSnapshot(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc.StoreCapabilities(usacTestCapabilities())
	legacy := audio.SourceMetadata{
		Schema: 2, SourceKind: "file", FilesTotal: 1, FilesProbed: 1, DurationSeconds: 10,
		Files:  []audio.SourceFile{{File: "a.m4b", DurationSeconds: 10, Codec: "aac", AudioBitrateBPS: 128000}},
		Fields: map[string]audio.SourceField{},
	}
	seedQueueBookWithSource(t, h, 1)
	payload, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec("INSERT OR REPLACE INTO book_source_metadata (book_id, payload) VALUES (1, ?)", payload); err != nil {
		t.Fatal(err)
	}
	ffprobe, respDir := stubFFprobeForMetadata(t)
	writeProbeSidecar(t, respDir, "a.m4b", `{"format":{"duration":"10","tags":{}},"streams":[{"codec_type":"audio","codec_name":"aac","profile":"xHE-AAC","bit_rate":"64000","channels":2,"channel_layout":"stereo","sample_rate":"48000","tags":{}}]}`)
	svc.setFFprobe(ffprobe)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "a.m4b")
	if err := os.WriteFile(src, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	configureQueueAudio(t, svc, "usac", nil)
	_, args, jf := queueAudioJob(t, h, svc, []string{src})
	if args.AudioPlan == nil || !args.AudioPlan.StreamCopy || args.AudioPlan.TargetCodec != "usac" {
		t.Fatalf("legacy snapshot was not re-probed before codec decision: %+v", args.AudioPlan)
	}
	if args.OutputBitrateKbps != nil || jf.OutputBitrateKbps != nil {
		t.Fatalf("re-probed USAC copy carries bitrate: %v / %v", args.OutputBitrateKbps, jf.OutputBitrateKbps)
	}
}

func TestQueueAudioPlanFreezesSettingsSnapshot(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	svc.proc.StoreCapabilities(usacTestCapabilities())
	stereo := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
	seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, stereo))
	configureQueueAudio(t, svc, "match", nil)
	_, args, jf := queueAudioJob(t, h, svc, []string{"/in/a.m4b"})
	if args.OutputCodec != "match" || args.AudioPlan == nil || !args.AudioPlan.StreamCopy {
		t.Fatalf("frozen match job = codec %q plan %+v", args.OutputCodec, args.AudioPlan)
	}
	// A settings save after enqueue must not alter the queued job's policy.
	target := 64
	configureQueueAudio(t, svc, "usac", &target)
	if jf.OutputCodec != "match" || jf.OutputBitrateKbps != nil {
		t.Fatalf("queued job mutated after settings save: codec %q bitrate %v", jf.OutputCodec, jf.OutputBitrateKbps)
	}
	// QueueSnapshot is the one atomic read: codec and bitrate travel together
	// and the returned bitrate pointer is a copy.
	proc := audio.NewProcessor("m4b-merge", t.TempDir(), "", 1, "{title}", "info", "")
	cm := config.NewConfigManager()
	cfg := cm.Config()
	cfg.Processing.OutputCodec = "usac"
	cfg.Processing.OutputBitrateKbps = &target
	proc.ApplyConfigAndSelection(cfg)
	que := proc.QueueSnapshot()
	if que.OutputCodec != "usac" || que.OutputBitrateKbps == nil || *que.OutputBitrateKbps != 64 {
		t.Fatalf("QueueSnapshot audio settings = %q / %v", que.OutputCodec, que.OutputBitrateKbps)
	}
	target = 96
	if que.OutputBitrateKbps == nil || *que.OutputBitrateKbps != 64 {
		t.Fatal("QueueSnapshot aliases the config bitrate pointer")
	}
}

func TestQueueAudioPlanUnsupportedEngineRefusals(t *testing.T) {
	t.Run("legacy capabilities refuse new modes but keep auto legacy", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		svc.proc.StoreCapabilities(&audio.Capabilities{SchemaVersion: 2, ResolverVersion: "4"})
		seedQueueBookWithSource(t, h, 1)
		configureQueueAudio(t, svc, "match", nil)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "output codec capabilities") {
			t.Fatalf("match on legacy engine = %v", err)
		}
		target := 64
		configureQueueAudio(t, svc, "auto", &target)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.mp3"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "output codec capabilities") {
			t.Fatalf("auto explicit target on legacy engine = %v", err)
		}
		configureQueueAudio(t, svc, "auto", nil)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err != nil {
			t.Fatalf("legacy auto blank target refused: %v", err)
		}
	})
	t.Run("unavailable USAC encoder refused", func(t *testing.T) {
		h, svc := newTestJobsHandler(t)
		caps := usacTestCapabilities()
		caps.OutputCodecs.Encoders["usac"] = audio.EncoderCapability{Name: "libfdk_xhe_aac", Available: false, Diagnostics: "encoder missing"}
		svc.proc.StoreCapabilities(caps)
		aac := audio.SourceAudioStream{Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100}
		seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, aac))
		configureQueueAudio(t, svc, "usac", nil)
		if _, err := svc.QueueJob(t.Context(), 1, []string{"/in/a.m4b"}, queueDestination{}, ""); err == nil ||
			!strings.Contains(err.Error(), "encoder missing") {
			t.Fatalf("usac with unavailable encoder = %v", err)
		}
	})
}

func TestQueueAudioPlanStreamCopyDoesNotRequireTranscodeEncoder(t *testing.T) {
	h, svc := newTestJobsHandler(t)
	caps := usacTestCapabilities()
	caps.OutputCodecs.Encoders["aac"] = audio.EncoderCapability{Name: "aac", Available: false, Diagnostics: "AAC encoder missing"}
	svc.proc.StoreCapabilities(caps)
	usac := audio.SourceAudioStream{Codec: "aac", Profile: "xHE-AAC", AudioBitrateBPS: 64000, Channels: 2, ChannelLayout: "stereo", SampleRate: 48000}
	seedQueueBookWithSource(t, h, 1, streamFile("a.m4b", 10, usac))
	configureQueueAudio(t, svc, "usac", nil)
	_, args, _ := queueAudioJob(t, h, svc, []string{"/in/a.m4b"})
	if args.AudioPlan == nil || !args.AudioPlan.StreamCopy || args.AudioPlan.TargetCodec != "usac" {
		t.Fatalf("stream-copy plan = %+v, want verified USAC copy", args.AudioPlan)
	}
}

func TestRawUSACQueueInputRejection(t *testing.T) {
	_, svc := newTestJobsHandler(t)
	svc.proc.StoreCapabilities(usacTestCapabilities())
	raw := filepath.Join(t.TempDir(), "book.usac")
	if err := os.WriteFile(raw, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sourceAudioPaths(raw); err == nil || !strings.Contains(err.Error(), "raw .usac/.xhe") || !strings.Contains(err.Error(), "MP4/M4B") {
		t.Fatalf("raw .usac sourceAudioPaths error = %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "book.xhe"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sourceAudioPaths(dir); err == nil || !strings.Contains(err.Error(), "raw .usac/.xhe") {
		t.Fatalf("raw .xhe directory error = %v", err)
	}
	if err := validateMergeInputPaths([]string{"/in/book.m4b"}); err != nil {
		t.Fatalf("USAC-in-M4B input rejected: %v", err)
	}
	if err := validateMergeInputPaths([]string{"/in/book.m4b", "/in/raw.xhe"}); err == nil ||
		!strings.Contains(err.Error(), "raw .usac/.xhe") {
		t.Fatalf("raw queue input error = %v", err)
	}
	if _, err := svc.QueueJob(t.Context(), 0, []string{raw}, queueDestination{}, ""); err == nil ||
		!strings.Contains(err.Error(), "raw .usac/.xhe") {
		t.Fatalf("queue raw .usac error = %v", err)
	}
}

func TestAttachSourceFormatProjectsDuplicateBookIDs(t *testing.T) {
	h := newTestHandler(t)
	if _, err := h.svc.DB.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'Book', 'pending')`); err != nil {
		t.Fatal(err)
	}
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema, FilesTotal: 1, FilesProbed: 1,
		Files: []audio.SourceFile{{File: "book.m4b", Codec: "aac", AudioBitrateBPS: 128000}},
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DB.Exec(`INSERT INTO book_source_metadata (book_id, payload) VALUES (1, ?)`, payload); err != nil {
		t.Fatal(err)
	}
	books := []models.BookWithPeople{{Book: models.Book{ID: 1}}, {Book: models.Book{ID: 1}}}
	h.attachSourceFormat(books)
	for i, book := range books {
		if book.SourceFormat == nil || book.SourceFormat.Codec != "aac" {
			t.Fatalf("book %d source format = %+v, want the stored AAC projection", i, book.SourceFormat)
		}
	}
}

func TestSourceFormatProjectionDisplaysUSACAndContainerSeparately(t *testing.T) {
	usac := audio.SourceAudioStream{
		Codec: "aac", Profile: "xHE-AAC", AudioBitrateBPS: 64000, Channels: 2,
		ChannelLayout: "stereo", SampleRate: 48000, AudioConfiguration: "USAC",
	}
	snap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema, SourceKind: "file", FilesTotal: 1, FilesProbed: 1,
		DurationSeconds: 10,
		Files:           []audio.SourceFile{streamFile("book.m4b", 10, usac)},
		Fields: map[string]audio.SourceField{
			audio.FieldTitle: {Values: []string{"Book"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
		},
	}
	format := deriveSourceFormat(snap)
	if format == nil || format.Codec != "USAC" || format.Container != "m4b" ||
		format.Profile != "xHE-AAC" || format.AudioBitrateBPS != 64000 ||
		format.Channels != 2 || format.ChannelLayout != "stereo" || format.SampleRate != 48000 {
		t.Fatalf("USAC source format = %+v", format)
	}
	report := buildMatchEvidence(snap, nil, false, models.MatchEvidenceSelection{BookID: "b1"}, "")
	if report.SourceFormat == nil || report.SourceFormat.Codec != "USAC" {
		t.Fatalf("match evidence source format = %+v", report.SourceFormat)
	}
	payload, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	evidence := deriveIndexEvidence(string(payload), "/in/book.m4b")
	if evidence == nil || evidence.Format == nil || evidence.Format.Codec != "USAC" {
		t.Fatalf("import index evidence format = %+v", evidence)
	}
	aacSnap := &audio.SourceMetadata{
		Schema: audio.SourceMetadataSchema, SourceKind: "file", FilesTotal: 1, FilesProbed: 1, DurationSeconds: 10,
		Files: []audio.SourceFile{streamFile("book.m4b", 10, audio.SourceAudioStream{
			Codec: "aac", Profile: "LC", AudioBitrateBPS: 128000, Channels: 2, ChannelLayout: "stereo", SampleRate: 44100,
		})},
		Fields: map[string]audio.SourceField{},
	}
	if got := deriveSourceFormat(aacSnap); got == nil || got.Codec != "aac" || got.Container != "m4b" {
		t.Fatalf("ordinary AAC source format = %+v", got)
	}
}
