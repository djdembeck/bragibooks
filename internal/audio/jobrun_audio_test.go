package audio

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const baseJobProtocolCapabilities = `{"schema_version":2,"resolver_version":"4","default_path_format":"{author}/{title}",` +
	`"path_tokens":[{"name":"metadata_id","value":"m","example":"M"},{"name":"book_id","value":"b","example":"B"},{"name":"authors","value":"a","example":"A"},{"name":"narrators","value":"n","example":"N"},{"name":"asin","value":"s","example":"S"},{"name":"release_id","value":"r","example":"R"},{"name":"title","value":"t","example":"T"}],` +
	`"field_policies":{"values":["write","preserve","clear"],"scalar_fields":["title","subtitle","authors","narrators","series","description","genres","year","publisher","language","isbn"]},` +
	`"cover_policies":{"constraint":"str","variants":["write_url","preserve","clear"]},` +
	`"chapter_policies":{"constraint":"str","variants":["write","preserve","clear"]},` +
	`"extra_atom_policies":{"constraint":"str","variants":["preserve","clear"]}`

const usacJobProtocolCapabilities = `,"output_codecs":{"modes":["auto","match","usac"],` +
	`"encoders":{"aac":{"name":"aac","available":true},"usac":{"name":"libfdk_xhe_aac","available":true}},` +
	`"usac":{"rate_control":"cbr","sample_rates":[44100,48000],"channel_layouts":["mono","stereo"],"bitrate_step_kbps":2},` +
	`"bitrate_bounds":[{"codec":"aac","channels":1,"sample_rate":44100,"min_kbps":8,"max_kbps":320},{"codec":"aac","channels":2,"sample_rate":44100,"min_kbps":8,"max_kbps":320},{"codec":"aac","channels":1,"sample_rate":48000,"min_kbps":8,"max_kbps":320},{"codec":"aac","channels":2,"sample_rate":48000,"min_kbps":8,"max_kbps":320},{"codec":"usac","channels":1,"sample_rate":44100,"min_kbps":40,"max_kbps":160},{"codec":"usac","channels":2,"sample_rate":44100,"min_kbps":40,"max_kbps":160},{"codec":"usac","channels":1,"sample_rate":48000,"min_kbps":40,"max_kbps":160},{"codec":"usac","channels":2,"sample_rate":48000,"min_kbps":40,"max_kbps":160}]}`

func TestRunJobRefusesNewAudioFieldsOnLegacyEngineBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	bin := writeJobProtocolBinary(t, dir, "4")
	proc := NewProcessor(bin, t.TempDir(), "", 1, "{author}/{title}", "info", "")
	root := t.TempDir()
	argv := filepath.Join(dir, "argv.txt")
	t.Setenv("BRAGI_TEST_ARGV", argv)
	t.Setenv("BRAGI_TEST_CAPABILITIES_JSON", baseJobProtocolCapabilities+`}`)

	bitrate := 64
	jf := jobFileForRunTest()
	jf.OutputCodec = "usac"
	jf.OutputBitrateKbps = &bitrate
	res, err := proc.RunJob(context.Background(), "audio-gate-legacy", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	})
	if res != nil {
		t.Fatalf("RunJob returned result %v on unsupported engine", res)
	}
	if err == nil || !strings.Contains(err.Error(), "pre-launch engine gate") {
		t.Fatalf("RunJob = %v; want pre-launch audio capability refusal", err)
	}
	if _, statErr := os.Stat(argv); !os.IsNotExist(statErr) {
		t.Fatalf("engine launched despite missing audio capability support: %v", statErr)
	}
	if entries, _ := os.ReadDir(root); len(entries) > 0 {
		t.Fatalf("engine mutated output root despite audio capability gate: %v", entries)
	}
}

func TestRunJobSerializesAudioFieldsOnlyWhenCapabilitiesAdvertiseThem(t *testing.T) {
	dir := t.TempDir()
	bin := writeJobProtocolBinary(t, dir, "4")
	proc := NewProcessor(bin, t.TempDir(), "", 1, "{author}/{title}", "info", "")
	root := t.TempDir()
	envelope := filepath.Join(dir, "job.json")
	t.Setenv("BRAGI_TEST_JOB", envelope)
	t.Setenv("BRAGI_TEST_CAPABILITIES_JSON", baseJobProtocolCapabilities+usacJobProtocolCapabilities+`}`)

	bitrate := 64
	jf := jobFileForRunTest()
	jf.Inputs = []string{"/tmp/x/a.m4b"}
	jf.OutputRoot = root
	jf.OutputCodec = "usac"
	jf.OutputBitrateKbps = &bitrate
	if _, err := proc.RunJob(context.Background(), "audio-gate-usac", jf, JobRunOptions{
		OutputRoot: root,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	}); err != nil {
		t.Fatalf("RunJob with advertised audio capabilities: %v", err)
	}
	data, err := os.ReadFile(envelope)
	if err != nil {
		t.Fatalf("read captured job envelope: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode captured envelope: %v", err)
	}
	if got["output_codec"] != "usac" || got["output_bitrate_kbps"] != float64(64) {
		t.Fatalf("captured job audio fields = %v / %v", got["output_codec"], got["output_bitrate_kbps"])
	}

	// A legacy job against the same engine still omits the new keys.
	legacyEnvelope := filepath.Join(dir, "legacy-job.json")
	t.Setenv("BRAGI_TEST_JOB", legacyEnvelope)
	legacyRoot := t.TempDir()
	legacy := jobFileForRunTest()
	legacy.OutputRoot = legacyRoot
	if _, err := proc.RunJob(context.Background(), "audio-gate-legacy-job", legacy, JobRunOptions{
		OutputRoot: legacyRoot,
		Identity:   EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
	}); err != nil {
		t.Fatalf("legacy RunJob: %v", err)
	}
	legacyData, err := os.ReadFile(legacyEnvelope)
	if err != nil {
		t.Fatalf("read legacy envelope: %v", err)
	}
	var legacyGot map[string]any
	if err := json.Unmarshal(legacyData, &legacyGot); err != nil {
		t.Fatalf("decode legacy envelope: %v", err)
	}
	if _, ok := legacyGot["output_codec"]; ok {
		t.Fatalf("legacy job envelope gained output_codec: %s", legacyData)
	}
	if _, ok := legacyGot["output_bitrate_kbps"]; ok {
		t.Fatalf("legacy job envelope gained output_bitrate_kbps: %s", legacyData)
	}
}

func TestFileModeDoesNotReplaceAUSACTranscodedM4B(t *testing.T) {
	dir := t.TempDir()
	bin := writeJobProtocolBinary(t, dir, "4")
	proc := NewProcessor(bin, "", "", 1, "{author}/{title}", "info", "move")
	t.Setenv("BRAGI_TEST_CAPABILITIES_JSON", baseJobProtocolCapabilities+usacJobProtocolCapabilities+`}`)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "a.m4b")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bitrate := 64
	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	jf.OutputRoot = root
	jf.OutputCodec = "usac"
	jf.OutputBitrateKbps = &bitrate
	res, err := proc.RunJob(context.Background(), "usac-transcode-move", jf, JobRunOptions{
		OutputRoot:  root,
		Identity:    EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots: []string{srcDir},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if res.MovedSourcePath != "" {
		t.Fatalf("USAC transcode was treated as a native source move: %+v", res)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Fatalf("published bytes = %q, want engine output (not source bytes)", got)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source was consumed by file mode though the job transcodes: %v", err)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "not a native copy candidate") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want native-copy-candidate notice", res.Warnings)
	}
}
