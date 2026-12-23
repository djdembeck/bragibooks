package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestManager builds a manager pointed at a file in t.TempDir with the
// given seed (empty seed = no file). The resolved path is returned so the
// test can assert on file content.
func newTestManager(t *testing.T, seed string) (*ConfigManager, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if seed != "" {
		if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewConfigManager()
	m.SetConfigPath(path)
	if seed != "" {
		if _, err := m.LoadFrom(path); err != nil {
			t.Fatalf("LoadFrom: %v", err)
		}
	}
	return m, path
}

func TestAllowedHostsConfigPrecedence(t *testing.T) {
	t.Setenv("SERVER_ALLOWED_HOSTS", "")
	m, path := newTestManager(t, "server:\n  allowed_hosts: books.lan,books.example\n")
	if got := m.Config().Server.AllowedHosts; got != "books.lan,books.example" {
		t.Fatalf("YAML hosts = %q", got)
	}
	if err := m.SaveKeys(map[string]any{"processing": map[string]any{"num_cpus": 2}}); err != nil {
		t.Fatal(err)
	}
	assertContains(t, readFile(t, path), "allowed_hosts: books.lan,books.example", "hosts lost on settings save")
	t.Setenv("SERVER_ALLOWED_HOSTS", "env.example")
	if _, err := m.LoadFrom(path); err != nil {
		t.Fatal(err)
	}
	if got := m.Config().Server.AllowedHosts; got != "env.example" {
		t.Fatalf("env hosts = %q", got)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("readfile: %v", err)
	}
	return string(b)
}

func assertContains(t *testing.T, s, sub, label string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Errorf("%s: %q not in\n%s", label, sub, s)
	}
}

// TestOutputCodecAndBitrateConfigPrecedence covers the defaults, YAML load,
// env pin precedence, partial-save preservation, and pin re-assertion for the
// native-USAC output settings.
func TestOutputCodecAndBitrateConfigPrecedence(t *testing.T) {
	t.Setenv("PROCESSING_OUTPUT_CODEC", "")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "")
	m, path := newTestManager(t, "")
	if got := m.Config().Processing.OutputCodec; got != OutputCodecAuto {
		t.Fatalf("default output codec = %q, want auto", got)
	}
	if got := m.Config().Processing.OutputBitrateKbps; got != nil {
		t.Fatalf("default output bitrate = %v, want nil", got)
	}

	if err := os.WriteFile(path, []byte("processing:\n  output_codec: usac\n  output_bitrate_kbps: 96\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.LoadFrom(path); err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if got := m.Config().Processing.OutputCodec; got != "usac" {
		t.Fatalf("YAML output codec = %q, want usac", got)
	}
	if got := m.Config().Processing.OutputBitrateKbps; got == nil || *got != 96 {
		t.Fatalf("YAML output bitrate = %v, want 96", got)
	}

	// An unrelated partial save keeps both keys in the file.
	if err := m.SaveKeys(map[string]any{"processing": map[string]any{"num_cpus": 2}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	content := readFile(t, path)
	assertContains(t, content, "output_codec: usac", "output codec lost on partial save")
	assertContains(t, content, "output_bitrate_kbps: 96", "output bitrate lost on partial save")

	// Env wins over the YAML file.
	t.Setenv("PROCESSING_OUTPUT_CODEC", "match")
	t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", "128")
	if _, err := m.LoadFrom(path); err != nil {
		t.Fatalf("LoadFrom with env: %v", err)
	}
	if got := m.Config().Processing.OutputCodec; got != "match" {
		t.Fatalf("env output codec = %q, want match", got)
	}
	if got := m.Config().Processing.OutputBitrateKbps; got == nil || *got != 128 {
		t.Fatalf("env output bitrate = %v, want 128", got)
	}

	cfg := *m.Config()
	cfg.Processing.OutputCodec = "auto"
	cfg.Processing.OutputBitrateKbps = nil
	ReassertOutputCodecPin(&cfg)
	ReassertOutputBitratePin(&cfg)
	if cfg.Processing.OutputCodec != "match" {
		t.Errorf("ReassertOutputCodecPin = %q, want match", cfg.Processing.OutputCodec)
	}
	if cfg.Processing.OutputBitrateKbps == nil || *cfg.Processing.OutputBitrateKbps != 128 {
		t.Errorf("ReassertOutputBitratePin = %v, want 128", cfg.Processing.OutputBitrateKbps)
	}
}

// TestSaveKeysPartialPreservesExternalKeys covers row 12: a settings save
// writes ONLY the explicitly changed keys into the existing file, so
// external keys and unchanged values survive (a full-struct save would
// freeze every key's in-memory value over its env/file value).
func TestOutputBitrateConfigZeroAndInvalidEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		seed string
	}{
		{name: "YAML zero", seed: "processing:\n  output_bitrate_kbps: 0\n  num_cpus: 3\n"},
		{name: "environment zero", env: "0", seed: "processing:\n  num_cpus: 3\n"},
		{name: "invalid environment", env: "not-a-number", seed: "processing:\n  output_codec: usac\n  num_cpus: 3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", tc.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.seed), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := loadWith(path)
			if err != nil {
				t.Fatalf("loadWith: %v", err)
			}
			if cfg.Processing.OutputBitrateKbps != nil {
				t.Fatalf("output bitrate = %v, want no explicit target", *cfg.Processing.OutputBitrateKbps)
			}
			if tc.env != "" && tc.name == "invalid environment" && (cfg.Processing.OutputCodec != "usac" || cfg.Processing.NumCPUs != 3) {
				t.Fatalf("invalid environment collapsed YAML: codec=%q CPUs=%d", cfg.Processing.OutputCodec, cfg.Processing.NumCPUs)
			}
			if tc.env == "" && tc.name == "YAML zero" && cfg.Processing.NumCPUs != 3 {
				t.Fatalf("CPUs = %d, want YAML value 3", cfg.Processing.NumCPUs)
			}
		})
	}
}

func TestSaveKeysPartialPreservesExternalKeys(t *testing.T) {
	seed := "server:\n  port: 9999\ndatabase:\n  path: /data/x.db\nkeeper_key: /data/keep\n"
	m, path := newTestManager(t, seed)

	if err := m.SaveKeys(map[string]any{"server": map[string]any{"port": 8123}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	s := readFile(t, path)
	assertContains(t, s, "port: 8123", "changed key lost")
	assertContains(t, s, "keeper_key:", "external key lost")
	assertContains(t, s, "path: /data/x.db", "unchanged key value lost")
}

// TestSaveKeysCreatesMissingSections covers partial saves that introduce a
// whole section the file did not have.
func TestSaveKeysCreatesMissingSections(t *testing.T) {
	m, path := newTestManager(t, "")
	if err := m.SaveKeys(map[string]any{"api_key": map[string]any{"base_url": "https://audiobookdb.org/api"}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	assertContains(t, readFile(t, path), "base_url: https://audiobookdb.org/api", "section create lost")
}

// TestSaveKeysParseErrorIsPropagated covers the load/save error
// propagation requirement: an unreadable existing file must surface as an
// error, not silently produce a fresh all-defaults file.
func TestSaveKeysParseErrorIsPropagated(t *testing.T) {
	m, path := newTestManager(t, "")
	if err := os.WriteFile(path, []byte(":\n not [ yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveKeys(map[string]any{"server": map[string]any{"port": 1}}); err == nil {
		t.Fatal("SaveKeys on unparseable existing file must return an error")
	}
}

// TestSaveWritesConfigFilePrivate covers the secret-bearing-file rule: the
// config file may contain the API key, so both Save and SaveKeys must write
// it 0600 — and must never widen the mode of an existing file.
func TestSaveWritesConfigFilePrivate(t *testing.T) {
	m, path := newTestManager(t, "server:\n  port: 8080\n")

	if err := m.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	assertMode(t, path, 0o600)
	if err := m.SaveKeys(map[string]any{"server": map[string]any{"port": 9999}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	assertMode(t, path, 0o600)

	// A pre-existing world-readable file must be chmodded down on rewrite.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Save(); err != nil {
		t.Fatalf("Save over 0644 file: %v", err)
	}
	assertMode(t, path, 0o600)

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigFallback(path, []byte("server:\n  port: 7777\n"), 0o600); err != nil {
		t.Fatalf("writeConfigFallback over 0644 file: %v", err)
	}
	assertMode(t, path, 0o600)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := st.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %o, want %o", path, got, want)
	}
}

// TestStoreAtomicSwapVisible covers row 24: Config/Store use
// atomic.Pointer, so live readers never see a torn struct. The race
// detector is the real check; this pins the visible semantic: the new
// value appears atomically and consistently.
func TestStoreAtomicSwapVisible(t *testing.T) {
	m, _ := newTestManager(t, "")

	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.Config().Processing.NumCPUs
				_ = m.Config().Server.Port
			}
		}
	}()

	for i := range 200 {
		c := *m.Config()
		c.Processing.NumCPUs = i
		c.Server.Port = 8000 + i
		m.Store(&c)
	}
	close(stop)

	if got := m.Config().Processing.NumCPUs; got != 199 {
		t.Errorf("final NumCPUs = %d, want 199", got)
	}
}

// TestLoadEnvPriorityOverFile covers row 13: when both the env var and the
// YAML file set the same key, the env var wins in the live config.
func TestLoadEnvPriorityOverFile(t *testing.T) {
	seed := "server:\n  port: 9999\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SERVER_PORT", "7777")
	cfg, resolved, err := loadWith(path)
	if err != nil {
		t.Fatalf("loadWith: %v", err)
	}
	if resolved == "" {
		t.Fatal("no resolved path")
	}
	if cfg.Server.Port != 7777 {
		t.Errorf("env-over-file port = %d, want 7777", cfg.Server.Port)
	}
}

// TestLoadMetadataFieldsMalformedReadsAsUnset guards the sanitize pass: a
// present-but-malformed processing.metadata_fields (null, a scalar, or a
// list with a non-string member) must read as "the file did not set the
// selection" so the durable stored row is honored — never silently
// collapsed to the default (nil) that a later save would overwrite.
func TestLoadMetadataFieldsMalformedReadsAsUnset(t *testing.T) {
	cases := map[string]string{
		"null":       "processing:\n  metadata_fields: null\n",
		"scalar":     "processing:\n  metadata_fields: title\n",
		"mixed list": "processing:\n  metadata_fields: [title, 7]\n",
	}
	for name, seed := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := loadWith(path)
			if err != nil {
				t.Fatalf("loadWith: %v", err)
			}
			if cfg.Processing.MetadataFields != nil {
				t.Errorf("malformed metadata_fields = %v, want nil (treated as unset)", *cfg.Processing.MetadataFields)
			}
			if _, present := yamlKeysFromFile(path)["processing.metadata_fields"]; present {
				t.Errorf("malformed key still present in the key set; it must be dropped so the row is honored")
			}
		})
	}
	// An explicit EMPTY list is valid (the "write nothing" selection) and
	// stays a non-nil empty slice, distinct from nil.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("processing:\n  metadata_fields: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := loadWith(path)
	if err != nil {
		t.Fatalf("loadWith: %v", err)
	}
	if cfg.Processing.MetadataFields == nil || len(*cfg.Processing.MetadataFields) != 0 {
		t.Errorf("explicit empty list = %v, want a non-nil empty slice", cfg.Processing.MetadataFields)
	}
	if _, present := yamlKeysFromFile(path)["processing.metadata_fields"]; !present {
		t.Errorf("explicit empty list dropped from the key set; it must stay present")
	}
}

// TestLoadParseErrorIsNotSilent covers row 23: a genuine parse error must
// propagate from loadWith, while a purely missing file is the silent
// "no file" case (defaults, no error).
func TestLoadParseErrorIsNotSilent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("%%%: [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadWith(path); err == nil {
		t.Fatal("parse error must propagate from loadWith")
	}
	if _, _, err := loadWith(filepath.Join(dir, "nope.yaml")); err != nil {
		t.Errorf("missing file must not be an error: %v", err)
	}
}

// TestSaveAndSaveKeysUseDefaultConfigPath covers the container default-path
// fallback: with no config file loaded (ConfigPath == ""), Save and
// SaveKeys must fall back to defaultConfigPath() — /config/config.yaml
// when the app-owned /config volume exists, config/config.yaml (relative
// to the working directory) elsewhere.
func TestSaveAndSaveKeysUseDefaultConfigPath(t *testing.T) {
	tests := []struct {
		name      string
		container bool // /config volume present
	}{
		{name: "config-volume-present", container: true},
		{name: "config-volume-absent", container: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			oldWd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(base); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(oldWd) })

			// The test writes real config data to the resolved default path,
			// so it may only target a /config volume it created itself. A
			// pre-existing /config (a dev-machine bind mount) can carry
			// operator config and must never be overwritten; in that
			// environment the case is skipped instead.
			if st, statErr := os.Stat("/config"); statErr == nil && st.IsDir() {
				if !tc.container {
					t.Skipf("/config volume exists; the volume-absent default cannot be exercised")
				}
				t.Skipf("/config volume exists; not writing test data to a real volume")
			} else if tc.container {
				// No volume in this environment; only a root test harness
				// can create it, so skip the case elsewhere.
				if err := os.MkdirAll("/config", 0o755); err != nil {
					t.Skipf("cannot create /config volume for this case: %v", err)
				}
				t.Cleanup(func() { _ = os.RemoveAll("/config") })
			}

			// No explicit path: built the same way NewConfigManager()
			// resolves at startup (conventional search paths only).
			m := NewConfigManager()
			if p := m.ConfigPath(); p != "" && p != "/config/config.yaml" {
				t.Skipf("unexpected config file %q found in this environment; cannot exercise the fallback", p)
			}

			target := filepath.Join(base, "config", "config.yaml")
			if tc.container {
				target = "/config/config.yaml"
			}

			if err := m.Save(); err != nil {
				t.Fatalf("Save: %v", err)
			}
			st, statErr := os.Stat(target)
			if statErr != nil || !st.Mode().IsRegular() {
				t.Errorf("Save did not write %s (stat err = %v)", target, statErr)
			}

			if err := m.SaveKeys(map[string]any{"api_key": map[string]any{"api_key": "k1"}}); err != nil {
				t.Fatalf("SaveKeys: %v", err)
			}
			assertContains(t, readFile(t, target), "api_key: k1", "SaveKeys missed the default-path file")
		})
	}
}

// TestLoadYAMLIndexingEnabledPrecedence pins the overrideKey path for
// directories.indexing_enabled: a YAML file containing the key is
// authoritative when no env var is set, and the env var wins only with
// the EXACT value "true" (any other value leaves the YAML preference in
// effect — the on-only, exact-true contract, unlike the true-ish values
// SERVER_API_ENDPOINT_ENABLED accepts).
func TestLoadYAMLIndexingEnabledPrecedence(t *testing.T) {
	tests := []struct {
		name string
		seed string
		env  string // "" = unset
		want bool
	}{
		{"yaml-true-no-env-enabled", "directories:\n  indexing_enabled: true\n", "", true},
		{"yaml-false-no-env-disabled", "directories:\n  indexing_enabled: false\n", "", false},
		{"yaml-false-env-true-enables", "directories:\n  indexing_enabled: false\n", "true", true},
		// Non-exact env values are NOT pins (Viper env-layering must not
		// win at Unmarshal time): the YAML preference stays in effect.
		{"yaml-true-env-false-preserved", "directories:\n  indexing_enabled: true\n", "false", true},
		{"yaml-true-env-TRUE-preserved", "directories:\n  indexing_enabled: true\n", "TRUE", true},
		{"yaml-true-env-1-preserved", "directories:\n  indexing_enabled: true\n", "1", true},
		{"yaml-true-env-on-preserved", "directories:\n  indexing_enabled: true\n", "on", true},
		{"yaml-true-env-yes-preserved", "directories:\n  indexing_enabled: true\n", "yes", true},
		// Default (no YAML key) is equally protected from non-exact env.
		{"no-yaml-env-false-disabled", "", "false", false},
		{"no-yaml-env-TRUE-disabled", "", "TRUE", false},
		{"no-yaml-env-1-disabled", "", "1", false},
		{"no-yaml-env-on-disabled", "", "on", false},
		{"no-yaml-env-yes-disabled", "", "yes", false},
		{"no-yaml-env-true-enables", "", "true", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == "" {
				t.Setenv("DIRECTORIES_INDEXING_ENABLED", "")
			} else {
				t.Setenv("DIRECTORIES_INDEXING_ENABLED", tc.env)
			}
			m, _ := newTestManager(t, tc.seed)
			if got := m.Config().Directories.IndexingEnabled; got != tc.want {
				t.Fatalf("IndexingEnabled = %v, want %v (YAML key is authoritative; only exact env \"true\" overrides)", got, tc.want)
			}
		})
	}
}

// TestLoadYAMLOutputIndexingEnabledPrecedence keeps the output-media index
// opt-in independent and on-only: only an exact "true" env value can
// override its YAML or default value.
func TestLoadYAMLOutputIndexingEnabledPrecedence(t *testing.T) {
	tests := []struct {
		name string
		seed string
		env  string
		want bool
	}{
		{"yaml-enabled", "directories:\n  output_indexing_enabled: true\n", "", true},
		{"yaml-disabled", "directories:\n  output_indexing_enabled: false\n", "", false},
		{"exact-env-enables", "directories:\n  output_indexing_enabled: false\n", "true", true},
		{"non-exact-env-keeps-yaml", "directories:\n  output_indexing_enabled: true\n", "false", true},
		{"default-off", "", "on", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DIRECTORIES_OUTPUT_INDEXING_ENABLED", tc.env)
			m, _ := newTestManager(t, tc.seed)
			if got := m.Config().Directories.OutputIndexingEnabled; got != tc.want {
				t.Fatalf("OutputIndexingEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestMetadataFieldsEmptyListSurvivesFileReload pins the #518 none-selected
// distinction across the YAML round trip: an explicit empty list in the file
// (the operator's "write nothing" selection) must reload as a non-nil empty
// slice, not collapse to nil (the default all-supported-available baseline).
// yaml.Unmarshal decodes an empty list to a nil slice, so the load path must
// restore it from the parsed map.
func TestMetadataFieldsEmptyListSurvivesFileReload(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	cm := NewConfigManager()
	cm.SetConfigPath(p)
	cfg := cm.Config()
	empty := []string{}
	cfg.Processing.MetadataFields = &empty
	cm.Store(cfg)
	if err := cm.SaveKeys(map[string]any{"processing": map[string]any{"metadata_fields": []string{}}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	cm2 := NewConfigManager()
	if _, err := cm2.LoadFrom(p); err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	got := cm2.Config().Processing.MetadataFields
	if got == nil {
		t.Fatal("metadata_fields collapsed to nil after save+reload; want non-nil empty")
	}
	if len(*got) != 0 {
		t.Fatalf("empty selection reloaded with %d fields: %v", len(*got), *got)
	}
}

// TestMetadataFieldsAbsentFromFileStaysNil pins the other side of the
// distinction: a config file with NO metadata_fields key must leave the
// default nil baseline intact, not invent an explicit empty selection.
func TestMetadataFieldsAbsentFromFileStaysNil(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	body := "processing:\n    path_format: '{author}/{title}'\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cm := NewConfigManager()
	if _, err := cm.LoadFrom(p); err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if got := cm.Config().Processing.MetadataFields; got != nil {
		t.Fatalf("absent metadata_fields must stay nil (default), got %v", *got)
	}
}

// TestMetadataFieldsNonEmptyListSurvivesFileReload pins that a saved
// non-empty selection survives the YAML round trip unchanged.
func TestMetadataFieldsNonEmptyListSurvivesFileReload(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	cm := NewConfigManager()
	cm.SetConfigPath(p)
	cfg := cm.Config()
	want := []string{"title", "subtitle"}
	cfg.Processing.MetadataFields = &want
	cm.Store(cfg)
	if err := cm.SaveKeys(map[string]any{"processing": map[string]any{"metadata_fields": []string{"title", "subtitle"}}}); err != nil {
		t.Fatalf("SaveKeys: %v", err)
	}
	cm2 := NewConfigManager()
	if _, err := cm2.LoadFrom(p); err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	got := cm2.Config().Processing.MetadataFields
	if got == nil || len(*got) != 2 || (*got)[0] != "title" || (*got)[1] != "subtitle" {
		t.Fatalf("non-empty selection not preserved: %v", got)
	}
}

// TestStoredMetadataSelectionShapes pins the reader's nil-vs-empty-vs-
// malformed distinction, which the settings save's pin freeze relies on:
// nil pointer = unset (default all), present empty list = none-selected,
// non-list = malformed (fieldsOK false, so a freeze must skip the key).
// An ABSENT key is a valid default for BOTH keys (chaptersOK stays true);
// only a present non-string chapters value is unreadable.
func TestStoredMetadataSelectionShapes(t *testing.T) {
	cases := []struct {
		name       string
		seed       string
		validLoad  bool
		wantFields []string // nil = unset
		wantOK     bool
		wantChap   string
		wantChapOK bool
	}{
		{"missing file", "", true, nil, true, "write", true},
		{"absent keys", "processing:\n  num_cpus: 1\n", true, nil, true, "write", true},
		{"explicit empty list", "processing:\n  metadata_fields: []\n", true, []string{}, true, "write", true},
		{"saved selection", "processing:\n  metadata_fields:\n    - title\n    - cover\n  metadata_chapters: preserve\n", true, []string{"title", "cover"}, true, "preserve", true},
		{"malformed non-list", "processing:\n  metadata_fields: title,cover\n", false, nil, false, "write", true},
		{"malformed string", "processing:\n  metadata_fields: \"title\"\n", false, nil, false, "write", true},
		{"malformed chapters", "processing:\n  metadata_fields:\n    - title\n  metadata_chapters: [write]\n", false, []string{"title"}, true, "write", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The malformed seeds fail the TYPED LoadFrom (which is why a
			// bad pin is caught at boot), so only the valid shapes go
			// through the full manager; the reader itself is exercised on
			// the raw file for every shape.
			var m *ConfigManager
			if tc.validLoad {
				m, _ = newTestManager(t, tc.seed)
			} else {
				dir := t.TempDir()
				p := filepath.Join(dir, "config.yaml")
				if err := os.WriteFile(p, []byte(tc.seed), 0o644); err != nil {
					t.Fatal(err)
				}
				m = NewConfigManager()
				m.SetConfigPath(p)
			}
			fields, chapters, ok, chapOK := m.StoredMetadataSelection()
			if ok != tc.wantOK {
				t.Fatalf("fieldsOK: want %v, got %v", tc.wantOK, ok)
			}
			if chapOK != tc.wantChapOK {
				t.Errorf("chaptersOK: want %v, got %v", tc.wantChapOK, chapOK)
			}
			if chapters != tc.wantChap {
				t.Errorf("chapters: want %q, got %q", tc.wantChap, chapters)
			}
			switch {
			case tc.wantFields == nil:
				if fields != nil {
					t.Errorf("fields: want nil (unset), got %v", *fields)
				}
			case len(tc.wantFields) == 0:
				if fields == nil || len(*fields) != 0 {
					t.Fatalf("fields: want present empty list, got %v", fields)
				}
			default:
				if fields == nil || len(*fields) != len(tc.wantFields) {
					t.Fatalf("fields: want %v, got %v", tc.wantFields, fields)
				}
				for i, s := range tc.wantFields {
					if (*fields)[i] != s {
						t.Errorf("fields[%d]: want %q, got %q", i, s, (*fields)[i])
						break
					}
				}
			}
		})
	}
}

func TestAPIKeyEnvManaged(t *testing.T) {
	cm := NewConfigManager()
	t.Setenv("API_KEY_API_KEY", "")
	t.Setenv("AUDIOBOOKDB_API_KEY", "")
	for _, tc := range []struct {
		newEnv, legacyEnv string
		want              bool
	}{
		{"", "", false},
		{"   ", "", true}, // legacy-only: literal whitespace is a non-empty pin
		{"key", "", true},
		{"", "legacy-key", true}, // new empty: the legacy fallback wins
		{"new-key", "legacy-key", true},
	} {
		t.Run("new="+tc.newEnv+",legacy="+tc.legacyEnv, func(t *testing.T) {
			t.Setenv("API_KEY_API_KEY", tc.legacyEnv)
			t.Setenv("AUDIOBOOKDB_API_KEY", tc.newEnv)
			if got, want := cm.APIKeyEnvManaged(), tc.want; got != want {
				t.Errorf("APIKeyEnvManaged() with AUDIOBOOKDB_API_KEY=%q, API_KEY_API_KEY=%q = %v, want %v", tc.newEnv, tc.legacyEnv, got, want)
			}
		})
	}
}

// TestLoadAudiobookdbKeyEnvPrecedence pins the load-time precedence for the
// AudiobookDB key pin: the preferred AUDIOBOOKDB_API_KEY wins when both are
// set, the legacy API_KEY_API_KEY stands alone when the preferred one is
// empty, and a pin (either var) outranks the YAML key so a saved file copy
// never freezes over the deployment value.
func TestLoadAudiobookdbKeyEnvPrecedence(t *testing.T) {
	const yamlSeed = "api_key:\n  api_key: yaml-saved-key\n"
	for _, tc := range []struct {
		name    string
		newEnv  string
		legacy  string
		want    string
		managed bool
	}{
		{"new-only", "new-env-key", "", "new-env-key", true},
		{"legacy-only", "", "legacy-env-key", "legacy-env-key", true},
		{"both-set-new-wins", "new-env-key", "legacy-env-key", "new-env-key", true},
		{"new-empty-falls-back-to-legacy", "", "legacy-env-key", "legacy-env-key", true},
		{"no-env", "", "", "yaml-saved-key", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUDIOBOOKDB_API_KEY", tc.newEnv)
			t.Setenv("API_KEY_API_KEY", tc.legacy)
			m, _ := newTestManager(t, yamlSeed)
			if got := m.Config().APIKey.APIKey; got != tc.want {
				t.Errorf("loaded API key = %q, want %q", got, tc.want)
			}
			if got := m.APIKeyEnvManaged(); got != tc.managed {
				t.Errorf("APIKeyEnvManaged() = %v, want %v", got, tc.managed)
			}
		})
	}
}
