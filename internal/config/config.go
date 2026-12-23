package config

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// Config holds the application configuration.
type Config struct {
	Server              ServerConfig              `mapstructure:"server" yaml:"server" json:"server"`
	Database            DatabaseConfig            `mapstructure:"database" yaml:"database" json:"database"`
	M4bMerge            M4bMergeConfig            `mapstructure:"m4b_merge" yaml:"m4b_merge" json:"m4b_merge"`
	APIKey              APIKeyConfig              `mapstructure:"api_key" yaml:"api_key" json:"api_key"`
	Directories         DirectoriesConfig         `mapstructure:"directories" yaml:"directories" json:"directories"`
	Processing          ProcessingConfig          `mapstructure:"processing" yaml:"processing" json:"processing"`
	RegionNormalization RegionNormalizationConfig `mapstructure:"region_normalization" yaml:"region_normalization" json:"region_normalization"`
}

// RegionNormalizationConfig holds the ASIN region normalization settings.
type RegionNormalizationConfig struct {
	// Enabled turns on the background ASIN region normalization service.
	Enabled bool `mapstructure:"enabled" yaml:"enabled" json:"enabled"`
	// AudnexusBaseURL is the audnexus registry endpoint the service probes.
	AudnexusBaseURL string `mapstructure:"audnexus_base_url" yaml:"audnexus_base_url" json:"audnexus_base_url"`
}

// ServerConfig holds server-related configuration.
type ServerConfig struct {
	AllowedHosts string            `mapstructure:"allowed_hosts" yaml:"allowed_hosts" json:"allowed_hosts"`
	Host         string            `mapstructure:"host" yaml:"host" json:"host"`
	Port         int               `mapstructure:"port" yaml:"port" json:"port"`
	APIEndpoint  APIEndpointConfig `mapstructure:"api_endpoint" yaml:"api_endpoint" json:"api_endpoint"`
}

// APIEndpointConfig holds the external-API (remote key auth) state.
type APIEndpointConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled" json:"enabled"`
	// KeyDigest is the SHA-256 hex of the raw API key. It is populated from
	// the settings DB row only and is deliberately excluded from every
	// serialized/config-file path (the `-` tags keep it out of the full
	// config YAML Save and viper/mapstructure decoding).
	KeyDigest string `mapstructure:"-" yaml:"-" json:"-"`
}

// DatabaseConfig holds SQLite database configuration.
type DatabaseConfig struct {
	Path string `mapstructure:"path" yaml:"path" json:"path"`
}

// M4bMergeConfig holds m4b-merge CLI configuration.
type M4bMergeConfig struct {
	Binary string `mapstructure:"binary" yaml:"binary" json:"binary"`
}

// APIKeyConfig holds the audiobookdb API key.
type APIKeyConfig struct {
	APIKey  string `mapstructure:"api_key" yaml:"api_key" json:"-"`
	BaseURL string `mapstructure:"base_url" yaml:"base_url" json:"base_url"`
}

// DirectoriesConfig holds directory paths for input, output, and completed files.
type DirectoriesConfig struct {
	InputDir     string `mapstructure:"input_dir" yaml:"input_dir" json:"input_dir"`
	OutputDir    string `mapstructure:"output_dir" yaml:"output_dir" json:"output_dir"`
	CompletedDir string `mapstructure:"completed_dir" yaml:"completed_dir" json:"completed_dir"`
	// IndexingEnabled turns on the input-directory index (pre-extracted
	// source evidence served by the Import page). Default off; the DB
	// settings row is the runtime preference, env/YAML pin the deployment.
	IndexingEnabled bool `mapstructure:"indexing_enabled" yaml:"indexing_enabled" json:"indexing_enabled"`
	// OutputIndexingEnabled independently opts into indexing finished media
	// for Queue's existing-output review. Default off.
	OutputIndexingEnabled bool `mapstructure:"output_indexing_enabled" yaml:"output_indexing_enabled" json:"output_indexing_enabled"`
}

// ProcessingConfig holds audiobook processing configuration.
type ProcessingConfig struct {
	NumCPUs int `mapstructure:"num_cpus" yaml:"num_cpus" json:"num_cpus"`
	// PathFormat is the global output path template.
	PathFormat string `mapstructure:"path_format" yaml:"path_format" json:"path_format"`
	Region     string `mapstructure:"region" yaml:"region" json:"region"`
	LogLevel   string `mapstructure:"log_level" yaml:"log_level" json:"log_level"`
	// MetadataFields is the per-field embedded-metadata write selection
	// (#518): which supported logical fields processing may write into the
	// output file. Nil means the DEFAULT behavior — write every supported
	// field that has an available value (all-supported-available). An
	// explicit list (possibly EMPTY, meaning write nothing) writes exactly
	// the selected fields and preserves the rest. The selection is a WRITE
	// permission, not a value source: output naming always uses the full
	// effective metadata, and an unselected field is preserved, never
	// cleared.
	MetadataFields *[]string `mapstructure:"metadata_fields" yaml:"metadata_fields" json:"metadata_fields"`
	// MetadataChapters is the chapter write policy (#518): "write" (the
	// default; embed the release's chapters + the chapter sidecar) or
	// "preserve" (no chapter mutation; the engine enforces the single
	// natively-copyable input requirement with a diagnosed error).
	MetadataChapters string `mapstructure:"metadata_chapters" yaml:"metadata_chapters" json:"metadata_chapters"`
	// MetadataUpstreamOnly makes the matched AudiobookDB metadata
	// authoritative: the finished file carries the upstream metadata and
	// any embedded tag the upstream record does not carry is removed.
	// Nil is the documented default (ON); a present false is OFF; a
	// present true is ON. When ON, the per-field selection (MetadataFields)
	// is inactive.
	MetadataUpstreamOnly *bool `mapstructure:"metadata_upstream_only" yaml:"metadata_upstream_only" json:"metadata_upstream_only"`
	// MetadataExtraAtoms is the engine's non-core atom policy: "" or
	// "preserve" (the default; every mp4ameta-named atom the engine does
	// not own is untouched) or "clear" (remove them all, keeping the
	// freeform processing stamps).
	MetadataExtraAtoms string `mapstructure:"metadata_extra_atoms" yaml:"metadata_extra_atoms" json:"metadata_extra_atoms"`
	// FileMode is the output file mode (#523): how the finished .m4b
	// relates to the source file. "copy" (default) — fresh file, source
	// kept; "move" — source consumed, no duplicate data; "hardlink" —
	// output and source share one inode; "symlink" — output points at
	// the source. Non-copy modes apply only to single native-copy runs
	// (one .m4a/.m4b input); multi-input and transcoding runs fall back
	// to copy.
	FileMode string `mapstructure:"file_mode" yaml:"file_mode" json:"file_mode"`
	// CoverResolution is the resolution of the catalog cover embedded
	// into the output. "original" (default) embeds the full-resolution
	// AudiobookDB original (sourceUrl); "detail"/"large"/"medium"/"small"
	// embed the matching AudiobookDB derivative (1200/768/384/192px).
	// The empty value is the documented default ("original").
	CoverResolution string `mapstructure:"cover_resolution" yaml:"cover_resolution" json:"cover_resolution"`
	// OutputCodec selects the output audio codec policy: "auto" (default)
	// keeps the legacy copy/transcode and bitrate behavior, "match" keeps
	// AAC or USAC and transcode as needed, and "usac" converts to USAC.
	OutputCodec string `mapstructure:"output_codec" yaml:"output_codec" json:"output_codec"`
	// OutputBitrateKbps is an optional fixed total audio-stream bitrate in
	// kbit/s. Nil means no explicit target: match/usac preserve the input
	// audio bitrate when transcoding, and auto keeps the legacy bitrate
	// resolver. A positive value applies when re-encoding.
	OutputBitrateKbps *int `mapstructure:"output_bitrate_kbps" yaml:"output_bitrate_kbps" json:"output_bitrate_kbps"`
}

const (
	OutputCodecAuto  = "auto"
	OutputCodecMatch = "match"
	OutputCodecUsac  = "usac"
)

// NormalizeOutputCodec renders the effective output codec policy: an empty
// value is the documented default ("auto").
func NormalizeOutputCodec(codec string) string {
	codec = strings.TrimSpace(codec)
	if codec == "" {
		return OutputCodecAuto
	}
	return codec
}

// IsValidOutputCodec reports whether codec names a supported output codec
// policy (auto, match, or usac).
func IsValidOutputCodec(codec string) bool {
	switch NormalizeOutputCodec(codec) {
	case OutputCodecAuto, OutputCodecMatch, OutputCodecUsac:
		return true
	}
	return false
}

// ConfigManager manages thread-safe config updates and persistence.
// The live config is stored in an atomic.Pointer: Config() returns the
// current immutable snapshot and UpdateSettings swaps in a new one, so
// readers and writers never observe a half-mutated struct.
type ConfigManager struct {
	mu         *sync.Mutex
	configPath string
	cfg        atomic.Pointer[Config]
	yamlKeys   map[string]bool
}

// NewConfigManager creates a ConfigManager with default configuration.
// If config/config.yaml exists, it loads values from there.
// A load failure is logged (with the reason) and the manager degrades to
// defaults gracefully; it never aborts startup.
func NewConfigManager() *ConfigManager {
	cfg, configPath, _ := loadWith("")
	var yamlKeys map[string]bool
	if configPath == "" {
		// No file read (defaults or silent not-found): log once if there
		// was a real parse error.
		if err := checkLoadError(); err != nil {
			log.Printf("Warning: failed to load configuration (%v); falling back to built-in defaults, no YAML config keys trusted", err)
			setDefaultsOnConfig(&cfg)
		}
		yamlKeys = make(map[string]bool)
	} else {
		// Compute yamlKeys from the config file.
		yamlKeys = yamlKeysFromFile(configPath)
	}

	cm := &ConfigManager{
		mu:         &sync.Mutex{},
		configPath: configPath,
		yamlKeys:   yamlKeys,
	}
	cm.cfg.Store(&cfg)
	return cm
}

// lastLoadError holds the reason the most recent loadWith failed to
// resolve a file, so degraded mode can be reported with the cause.
var lastLoadErrorMu sync.Mutex
var lastLoadError error

func checkLoadError() error {
	lastLoadErrorMu.Lock()
	defer lastLoadErrorMu.Unlock()
	e := lastLoadError
	lastLoadError = nil
	return e
}

// loadWith implements the shared viper-based config load. explicitPath
// empty uses the conventional search paths (Load's behavior). Mirrors the
// original Load() exactly: env keys win over YAML only for keys forced by
// hasEnv (see overrideKey).
func loadWith(explicitPath string) (Config, string, error) {
	v := viper.New()

	// Set config file name and paths.
	v.SetConfigType("yaml")
	if explicitPath != "" {
		v.SetConfigFile(explicitPath)
	} else {
		v.SetConfigName("config")
		v.AddConfigPath("config")
		v.AddConfigPath(".")
		v.AddConfigPath("/app/data")
		v.AddConfigPath("/config")
	}

	// Enable environment variable support.
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))

	// Backward compat: old Python users may have REGION=us
	v.BindEnv("processing.region", "REGION", "PROCESSING_REGION")

	// Set default values.
	setDefaults(v)

	// Read config file.
	configFileNotFound := false
	if err := v.ReadInConfig(); err != nil {
		notFound := false
		var nfe viper.ConfigFileNotFoundError
		if errors.As(err, &nfe) || (explicitPath != "" && os.IsNotExist(err)) {
			notFound = true
		}
		if notFound {
			configFileNotFound = true
		} else {
			setLoadError(fmt.Errorf("failed to read config file: %w", err))
			return Config{}, "", fmt.Errorf("failed to read config file: %w", err)
		}
	}

	// A present-but-MALFORMED processing.metadata_fields (null, a scalar,
	// a list with a non-string member) would fail the typed decode for
	// the WHOLE file, collapsing every other pin into defaults and
	// aborting startup. Sanitize the file bytes ONCE, before ANY decode
	// (Viper's Unmarshal, the yamlOnly override decode, and the key-set
	// pass all read the same bytes), so the malformed value reads as
	// "the file did not set the selection": the DB row (the durable
	// selection) is honored, and the pin-freeze keeps the durable row's
	// value instead of silently converting it. An explicit empty list is
	// a valid value and stays.
	var rawFileBytes []byte
	if !configFileNotFound {
		// A failed read must not leave a possibly-truncated buffer in
		// rawFileBytes: the yamlOnly override decode below reuses it, and
		// a nil buffer there triggers the loud re-read error path that
		// this one would bypass.
		var readErr error
		rawFileBytes, readErr = os.ReadFile(v.ConfigFileUsed())
		if readErr != nil {
			rawFileBytes = nil
		}
		var rawMap map[string]any
		if rawFileBytes != nil && yaml.Unmarshal(rawFileBytes, &rawMap) == nil {
			if proc, ok := rawMap["processing"].(map[string]any); ok {
				if val, present := proc["metadata_fields"]; present {
					if _, listOK := yamlStringListValue(val); !listOK {
						delete(proc, "metadata_fields")
						if cleaned, cleanErr := yaml.Marshal(rawMap); cleanErr == nil {
							rawFileBytes = cleaned
							_ = v.ReadConfig(bytes.NewReader(cleaned))
							log.Printf("Warning: config processing.metadata_fields is not a string list (%v); treating the key as unset so the saved write selection is honored", val)
						}
					}
				}
			}
		}
	}

	// Both directory indexes are on-only and exact: a non-exact value
	// must not override the YAML/default preference, and an unparseable
	// value would fail the whole decode. Re-assert exact true after load.
	var indexingEnvRestore []func()
	for _, envKey := range []string{"DIRECTORIES_INDEXING_ENABLED", "DIRECTORIES_OUTPUT_INDEXING_ENABLED"} {
		if env := os.Getenv(envKey); env != "" && env != "true" {
			_ = os.Unsetenv(envKey)
			key, value := envKey, env
			indexingEnvRestore = append(indexingEnvRestore, func() { _ = os.Setenv(key, value) })
		}
	}

	// Region normalization is excluded from the env path entirely: the DB
	// row and the YAML file are the sole readers (cmd/bragibooks
	// loadSettingsFromDB + yamlKeysFromFile). Viper's AutomaticEnv would
	// otherwise layer REGION_NORMALIZATION_* over the config at Unmarshal
	// time, and a malformed boolean would fail the WHOLE decode (collapsing
	// every other pin into defaults). Temporarily unset both keys around the
	// Unmarshal so the env layer never sees them; restore after. The YAML
	// override pass (overrideKey) carries the file values through, so a YAML
	// key still wins over the DB row.
	// An invalid output-bitrate environment value would fail Viper's typed
	// decode for the WHOLE file, collapsing unrelated YAML settings to
	// defaults. Exclude it from that decode; applyEnvPriority handles valid
	// values after the YAML override pass and ignores invalid ones.
	var bitrateEnvRestore []func()
	if env, ok := os.LookupEnv("PROCESSING_OUTPUT_BITRATE_KBPS"); ok {
		if _, valid := parseOutputBitrateEnv(env); !valid {
			_ = os.Unsetenv("PROCESSING_OUTPUT_BITRATE_KBPS")
			bitrateEnvRestore = append(bitrateEnvRestore, func() { _ = os.Setenv("PROCESSING_OUTPUT_BITRATE_KBPS", env) })
		}
	}

	var regionEnvRestore []func()
	for _, envKey := range []string{"REGION_NORMALIZATION_ENABLED", "REGION_NORMALIZATION_AUDNEXUS_BASE_URL"} {
		if env, ok := os.LookupEnv(envKey); ok {
			_ = os.Unsetenv(envKey)
			key, value := envKey, env
			regionEnvRestore = append(regionEnvRestore, func() { _ = os.Setenv(key, value) })
		}
	}

	var cfg Config
	unmarshalErr := v.Unmarshal(&cfg)
	for _, restore := range indexingEnvRestore {
		restore()
	}
	for _, restore := range bitrateEnvRestore {
		restore()
	}
	for _, restore := range regionEnvRestore {
		restore()
	}
	if unmarshalErr != nil {
		setLoadError(fmt.Errorf("failed to unmarshal config: %w", unmarshalErr))
		return Config{}, "", fmt.Errorf("failed to unmarshal config: %w", unmarshalErr)
	}

	var configPath string
	if !configFileNotFound {
		configPath = v.ConfigFileUsed()

		// The SAME bytes the sanitize pass saw (or the file itself when
		// no sanitization was needed): decoding the original here would
		// let a malformed metadata_fields abort the typed decode that the
		// Viper pass just survived.
		raw := rawFileBytes
		if raw == nil {
			var readErr error
			raw, readErr = os.ReadFile(configPath)
			if readErr != nil {
				setLoadError(fmt.Errorf("failed to re-read config file for overrides: %w", readErr))
				return Config{}, "", fmt.Errorf("failed to re-read config file for overrides: %w", readErr)
			}
		}
		var yamlOnly Config
		if err := yaml.Unmarshal(raw, &yamlOnly); err != nil {
			setLoadError(fmt.Errorf("failed to parse config file for overrides: %w", err))
			return Config{}, "", fmt.Errorf("failed to parse config file for overrides: %w", err)
		}
		rawMap := parseYAMLMap(raw)
		// yaml.Unmarshal decodes an empty list to a nil slice, so it cannot
		// distinguish "explicit empty" from "absent". metadata_fields makes
		// that distinction load-bearing (nil = default all-supported, [] =
		// the explicit "write nothing" selection, #518), so an empty list
		// PRESENT in the file is restored to a non-nil empty slice here.
		if proc, ok := rawMap["processing"].(map[string]any); ok {
			if v, present := proc["metadata_fields"]; present && isEmptyListValue(v) {
				yamlOnly.Processing.MetadataFields = &[]string{}
			}
		}
		for _, key := range flattenYAMLKeys(rawMap, "") {
			overrideKey(&cfg, &yamlOnly, key)
		}
	}

	// Env vars keep priority over the YAML file for every key the env
	// mechanism knows (row 13): re-assert them after the override pass.
	applyEnvPriority(&cfg)
	// Zero is the API's no-explicit-target value, not a stored target that
	// boot validation should reject. Normalize YAML and environment values
	// at the same boundary before they reach the processor or job planner.
	if cfg.Processing.OutputBitrateKbps != nil && *cfg.Processing.OutputBitrateKbps == 0 {
		cfg.Processing.OutputBitrateKbps = nil
	}
	expandUserPaths(&cfg)
	return cfg, configPath, nil
}

func setLoadError(err error) {
	lastLoadErrorMu.Lock()
	lastLoadError = err
	lastLoadErrorMu.Unlock()
}

// Load loads configuration from the conventional search paths.
// Returns the loaded Config and the path to the config file (or "" if none).
func Load() (Config, string, error) {
	return loadWith("")
}

// yamlKeysFromFile returns the set of dotted keys present in the YAML file
// at path (empty map for a missing/unreadable file).
//
// `processing.metadata_fields` is special: it is dropped from the set when
// its value is present but NOT a valid string list (null, a scalar, or a
// list with a non-string member). A present-but-malformed value must read as
// "the file did not authoritatively set the selection" so the DB row (the
// durable stored selection) is honored at startup and by the pin-freeze —
// never silently collapsed to the default. An explicit empty list IS valid
// (the "write nothing" selection) and stays present.
func yamlKeysFromFile(configPath string) map[string]bool {
	yamlKeys := make(map[string]bool)
	if configPath == "" {
		return yamlKeys
	}
	if raw, readErr := os.ReadFile(configPath); readErr == nil {
		var rawMap map[string]any
		if yaml.Unmarshal(raw, &rawMap) == nil {
			for _, k := range flattenYAMLKeys(rawMap, "") {
				yamlKeys[k] = true
			}
			if proc, ok := rawMap["processing"].(map[string]any); ok {
				if v, present := proc["metadata_fields"]; present {
					if _, listOK := yamlStringListValue(v); !listOK {
						delete(yamlKeys, "processing.metadata_fields")
					}
				}
			}
		}
	}
	return yamlKeys
}

// Config returns the current Config. The returned pointer is an immutable
// snapshot; updates go through SaveKeys (and friends), which swap in a new
// copy. Callers must not mutate the returned Config.
func (cm *ConfigManager) Config() *Config {
	return cm.cfg.Load()
}

// Store atomically replaces the current config with a new immutable copy.
// Callers build the new full config (typically from Config() with a few
// fields changed) and pass the pointer; readers of Config() never observe
// a partially updated struct.
func (cm *ConfigManager) Store(cfg *Config) {
	cm.cfg.Store(cfg)
}

// audiobookdbKeyEnv returns the effective deployment pin for the AudiobookDB
// API key: AUDIOBOOKDB_API_KEY (preferred) wins when set to a non-empty
// value, and the legacy API_KEY_API_KEY is the fallback. An empty string
// means no pin. This is the single source for the pin's presence and
// value: the load overlays (hasEnv, applyEnvPriority), APIKeyEnvManaged,
// and the DB hydration gate in cmd/bragibooks/main.go all derive from it.
func audiobookdbKeyEnv() string {
	if v := os.Getenv("AUDIOBOOKDB_API_KEY"); v != "" {
		return v
	}
	return os.Getenv("API_KEY_API_KEY")
}

// APIKeyEnvManaged reports whether the AudiobookDB API key is
// deployment-managed by environment: AUDIOBOOKDB_API_KEY (preferred) or,
// when it is empty, the legacy API_KEY_API_KEY — a non-empty value,
// literal whitespace included, counts as a pin. When true, the key is
// deployment-managed and settings saves cannot replace it.
func (cm *ConfigManager) APIKeyEnvManaged() bool {
	return audiobookdbKeyEnv() != ""
}

// APIEndpointEnvManaged reports whether the SERVER_API_ENDPOINT_ENABLED
// env var is set (to any non-empty value). When true the enabled flag is
// deployment-managed: the UI enable/disable endpoints must refuse and the
// UI renders the state read-only. This is the single source for that rule.
func (cm *ConfigManager) APIEndpointEnvManaged() bool {
	return os.Getenv("SERVER_API_ENDPOINT_ENABLED") != ""
}

// MetadataEnvManaged reports whether PROCESSING_METADATA_FIELDS and/or
// PROCESSING_METADATA_CHAPTERS pin the per-field write selection
// deployment-side. Env beats the settings stores in the documented
// precedence: the UI renders the pinned controls read-only, the settings
// save ignores the pinned keys, and ReassertMetadataPins keeps the pinned
// values authoritative in the live config until the operator removes the
// pin. Mirrors APIEndpointEnvManaged.
func (cm *ConfigManager) MetadataEnvManaged() (fields, chapters, upstreamOnly, extraAtoms bool) {
	fields = os.Getenv("PROCESSING_METADATA_FIELDS") != ""
	chapters = os.Getenv("PROCESSING_METADATA_CHAPTERS") != ""
	upstreamOnly = os.Getenv("PROCESSING_METADATA_UPSTREAM_ONLY") != ""
	extraAtoms = os.Getenv("PROCESSING_METADATA_EXTRA_ATOMS") != ""
	return
}

// FileModeEnvManaged reports whether PROCESSING_FILE_MODE sets the live mode.
func (cm *ConfigManager) FileModeEnvManaged() bool {
	return os.Getenv("PROCESSING_FILE_MODE") != ""
}

// ReassertFileModePin keeps PROCESSING_FILE_MODE active after a settings save.
func ReassertFileModePin(cfg *Config) {
	if v := os.Getenv("PROCESSING_FILE_MODE"); v != "" {
		cfg.Processing.FileMode = strings.TrimSpace(v)
	}
}

// CoverResolutionEnvManaged reports whether PROCESSING_COVER_RESOLUTION sets
// the live cover resolution.
func (cm *ConfigManager) CoverResolutionEnvManaged() bool {
	return os.Getenv("PROCESSING_COVER_RESOLUTION") != ""
}

// OutputIndexingEnvManaged reports whether the exact
// DIRECTORIES_OUTPUT_INDEXING_ENABLED=true deployment pin force-enables the
// output index. Matching the load-time on-only contract (applyEnvPriority),
// ONLY the exact value "true" pins; any other value is not a pin. The
// settings-save pin freeze uses this to keep the pin out of the durable row
// (F1): an unrelated save must not copy the live re-asserted true into the
// saved settings, or the pin leaks into the saved settings once the operator
// removes it.
func (cm *ConfigManager) OutputIndexingEnvManaged() bool {
	return os.Getenv("DIRECTORIES_OUTPUT_INDEXING_ENABLED") == "true"
}

// ReassertCoverResolutionPin keeps PROCESSING_COVER_RESOLUTION active after a
// settings save, mirroring ReassertFileModePin.
func ReassertCoverResolutionPin(cfg *Config) {
	if v := os.Getenv("PROCESSING_COVER_RESOLUTION"); v != "" {
		cfg.Processing.CoverResolution = strings.TrimSpace(v)
	}
}

// OutputCodecEnvManaged reports whether PROCESSING_OUTPUT_CODEC sets the
// live output codec.
func (cm *ConfigManager) OutputCodecEnvManaged() bool {
	return os.Getenv("PROCESSING_OUTPUT_CODEC") != ""
}

// ReassertOutputCodecPin keeps PROCESSING_OUTPUT_CODEC active after a
// settings save, mirroring ReassertFileModePin.
func ReassertOutputCodecPin(cfg *Config) {
	if v := os.Getenv("PROCESSING_OUTPUT_CODEC"); v != "" {
		cfg.Processing.OutputCodec = strings.TrimSpace(v)
	}
}

// OutputBitrateEnvManaged reports whether PROCESSING_OUTPUT_BITRATE_KBPS
// sets the live output bitrate target.
func (cm *ConfigManager) OutputBitrateEnvManaged() bool {
	return os.Getenv("PROCESSING_OUTPUT_BITRATE_KBPS") != ""
}

// parseOutputBitrateEnv parses a PROCESSING_OUTPUT_BITRATE_KBPS value. A
// non-integer value is ignored (leaving the previous target unchanged) so a
// typo does not fail the whole config decode. Zero is a valid environment
// value and returns a nil target, the API's no-explicit-target meaning.
func parseOutputBitrateEnv(v string) (*int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return nil, false
	}
	if n == 0 {
		return nil, true
	}
	return &n, true
}

// ReassertOutputBitratePin keeps PROCESSING_OUTPUT_BITRATE_KBPS active after a
// settings save, mirroring ReassertFileModePin.
func ReassertOutputBitratePin(cfg *Config) {
	if v := os.Getenv("PROCESSING_OUTPUT_BITRATE_KBPS"); v != "" {
		if n, ok := parseOutputBitrateEnv(v); ok {
			cfg.Processing.OutputBitrateKbps = n
		}
	}
}

// ReassertOutputIndexingPin keeps the DIRECTORIES_OUTPUT_INDEXING_ENABLED=true
// deployment pin active after a settings save, mirroring the load-time
// on-only re-assertion in applyEnvPriority: a settings save stores a freshly
// merged config that would otherwise drop the pin from the live state (C19).
// Only the exact "true" value pins; any other value is not a pin.
func ReassertOutputIndexingPin(cfg *Config) {
	if os.Getenv("DIRECTORIES_OUTPUT_INDEXING_ENABLED") == "true" {
		cfg.Directories.OutputIndexingEnabled = true
	}
}

// ReassertMetadataPins re-applies the PROCESSING_METADATA_* pins to a live
// config. The full env priority runs at load time (applyEnvPriority), but
// the settings save path stores a freshly merged config that would silently
// drop an active pin from the live state for the rest of the process's
// lifetime; callers that replace the live config must re-assert the pins so
// the deployment value stays authoritative (and visible to readers) until
// the operator removes it.
func ReassertMetadataPins(cfg *Config) {
	if v := os.Getenv("PROCESSING_METADATA_FIELDS"); v != "" {
		list := normalizeMetadataPin(v)
		cfg.Processing.MetadataFields = &list
	}
	if v := os.Getenv("PROCESSING_METADATA_CHAPTERS"); v != "" {
		cfg.Processing.MetadataChapters = strings.TrimSpace(v)
	}
	if v := os.Getenv("PROCESSING_METADATA_UPSTREAM_ONLY"); v != "" {
		b := strings.TrimSpace(v) == "true"
		cfg.Processing.MetadataUpstreamOnly = &b
	}
	if v := os.Getenv("PROCESSING_METADATA_EXTRA_ATOMS"); v != "" {
		cfg.Processing.MetadataExtraAtoms = strings.TrimSpace(v)
	}
}

// StoredMetadataSelection reads the durable config file (the store the
// Settings save persists through) and returns the written metadata
// selection: a nil pointer means "not set" (default all-supported-
// available), a present empty list means the explicit none-selected save,
// and a non-empty list is the saved selection. A missing file returns the
// defaults, matching the empty-row baseline. fieldsOK and chaptersOK
// report that the file's value for each key is a valid list / a valid
// string (ABSENT counts as OK for both keys: an absent key is the
// documented default, not an unreadable value); a present malformed
// value leaves the key's value at its default AND its OK flag false, so
// a caller that freezes a pinned key can preserve the durable row's
// current value instead of writing a silently converted one.
func (cm *ConfigManager) StoredMetadataSelection() (fields *[]string, chapters string, fieldsOK, chaptersOK bool) {
	fields = nil
	chapters = "write"
	fieldsOK = true
	chaptersOK = true
	path := cm.configPath
	if path == "" {
		return
	}
	m := parseYAMLMap(mustReadFile(path))
	if m == nil {
		return
	}
	if proc, ok := m["processing"].(map[string]any); ok {
		if v, present := proc["metadata_fields"]; present {
			if list, ok := yamlStringListValue(v); ok {
				fields = &list
			} else {
				fieldsOK = false
			}
		}
		if v, present := proc["metadata_chapters"]; present {
			if s, ok := v.(string); ok {
				chapters = s
			} else {
				chaptersOK = false
			}
		}
	}
	return
}

// StoredMetadataUpstreamExtra reads the durable config file's
// metadata_upstream_only and metadata_extra_atoms values (the same store
// the Settings save persists through). A nil pointer / empty string means
// "the file says nothing about the key" (the settings row is the durable
// value); a present value is authoritative over a stale row. upstreamOK /
// extraOK report that the file's value is valid (ABSENT counts as OK: an
// absent key is the documented default, not an unreadable value); a
// present malformed value leaves the value at its default AND its OK flag
// false, so a caller that freezes a pinned key can preserve the durable
// row's current value instead of writing a silently converted one.
func (cm *ConfigManager) StoredMetadataUpstreamExtra() (upstream *bool, extra string, extraPresent bool, upstreamOK, extraOK bool) {
	upstream = nil
	extra = ""
	extraPresent = false
	upstreamOK = true
	extraOK = true
	path := cm.configPath
	if path == "" {
		return
	}
	m := parseYAMLMap(mustReadFile(path))
	if m == nil {
		return
	}
	if proc, ok := m["processing"].(map[string]any); ok {
		if v, present := proc["metadata_upstream_only"]; present {
			switch b := v.(type) {
			case bool:
				upstream = &b
			case string:
				switch strings.TrimSpace(b) {
				case "true":
					t := true
					upstream = &t
				case "false":
					f := false
					upstream = &f
				default:
					upstreamOK = false
				}
			default:
				upstreamOK = false
			}
		}
		if v, present := proc["metadata_extra_atoms"]; present {
			extraPresent = true
			if s, ok := v.(string); ok {
				// Recognize only the supported policies: an explicit ""
				// is the documented preserve default, and a typo must not
				// overwrite a valid row (it leaves extraOK false so the
				// caller freezes the durable value instead).
				switch strings.TrimSpace(s) {
				case "", "preserve":
					extra = strings.TrimSpace(s)
				case "clear":
					extra = "clear"
				default:
					extraOK = false
				}
			} else {
				extraOK = false
			}
		}
	}
	return
}

// StoredMetadataKeyPresent reports whether the durable config file
// carries a value for each metadata key at all (a present MALFORMED
// value is "present": the typed loader discarded it, so the file has
// said something it will not honor). StoredMetadataSelection's OK flags
// alone cannot distinguish "the file says nothing about the selection"
// (no fields key: the settings row is the durable selection) from "the
// file actively manages the selection" (fields key present: its value,
// default included, is authoritative over a stale row).
func (cm *ConfigManager) StoredMetadataKeyPresent() (fields, chapters, upstreamOnly, extraAtoms bool) {
	path := cm.configPath
	if path == "" {
		return false, false, false, false
	}
	m := parseYAMLMap(mustReadFile(path))
	if m == nil {
		return false, false, false, false
	}
	proc, _ := m["processing"].(map[string]any)
	_, f := proc["metadata_fields"]
	_, c := proc["metadata_chapters"]
	_, u := proc["metadata_upstream_only"]
	_, e := proc["metadata_extra_atoms"]
	return f, c, u, e
}

// mustReadFile reads a file's raw bytes; missing files return nil. It is
// for readers of optional stores (a not-found is a valid empty state), not
// for callers that must distinguish other I/O errors.
func mustReadFile(path string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return raw
}

// yamlStringListValue converts a parsed-YAML list value to a string slice.
// The second return reports that the value was a fully valid list (a
// present empty list is valid and yields an empty slice); a non-list value
// and a list with ANY non-string member are not valid and yield ok=false.
// A silently dropped member would make a mixed list like [title, 7] read
// as the authoritative [title], and the pin-freeze would freeze exactly
// that truncated selection.
func yamlStringListValue(v any) ([]string, bool) {
	l, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(l))
	for _, item := range l {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// normalizeMetadataPin splits a PROCESSING_METADATA_FIELDS pin into its
// field list (an all-whitespace pin is the explicit "write nothing"). The
// values are NOT validated: the boot validation in main.go is the single
// nameable gate (same as the path-format boot check), so a bad pin fails
// startup with a clear diagnosis, not a silently dropped deployment value.
func normalizeMetadataPin(v string) []string {
	parts := strings.Split(v, ",")
	list := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			list = append(list, p)
		}
	}
	return list
}

// AddYAMLKeys records that the given dotted keys are now explicitly present
// in the config file (e.g. after a settings update wrote them), so future
// loads treat file values as authoritative for those keys.
func (cm *ConfigManager) AddYAMLKeys(keys ...string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	for _, k := range keys {
		cm.yamlKeys[k] = true
	}
}

// Save persists the current config (all keys) to the YAML file using atomic
// writes. If no config file was loaded (configPath is empty), defaults to
// defaultConfigPath() (the /config volume in the container image,
// config/config.yaml elsewhere).
func (cm *ConfigManager) Save() error {
	path := cm.configPath
	if path == "" {
		path = defaultConfigPath()
	}
	data, err := yaml.Marshal(cm.Config())
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return atomicWriteFile(path, data, 0o600)
}

// SaveKeys persists ONLY the explicitly changed keys to the YAML file,
// merged into the existing file content, preserving every previously written
// key. This is the settings-update persistence path: writing the whole
// struct (the old Save behavior) would freeze current values of all unedited
// keys over their env-var values (finding: partial YAML save).
func (cm *ConfigManager) SaveKeys(changed map[string]any) error {
	path := cm.configPath
	if path == "" {
		path = defaultConfigPath()
	}

	// Changed keys serialized as a YAML map: top-level section maps get
	// unmarshaled nested; scalar top-level keys map to the key itself.
	var changedFlat map[string]any
	{
		data, err := yaml.Marshal(changed)
		if err != nil {
			return fmt.Errorf("failed to marshal changed keys: %w", err)
		}
		if err := yaml.Unmarshal(data, &changedFlat); err != nil {
			return fmt.Errorf("failed to re-parse changed keys: %w", err)
		}
		if changedFlat == nil {
			changedFlat = make(map[string]any)
		}
	}

	existing := make(map[string]any)
	if raw, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(raw, &existing); err != nil {
			return fmt.Errorf("failed to parse existing config file: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to read existing config file: %w", err)
	}

	for topKey, section := range changedFlat {
		switch s := section.(type) {
		case map[string]any:
			cur, ok := existing[topKey].(map[string]any)
			if !ok {
				cur = make(map[string]any)
			}
			for k, v := range s {
				cur[k] = v
			}
			existing[topKey] = cur
		default:
			existing[topKey] = section
		}
	}

	// Preserve the conventional top-level section order for readable diffs.
	ordered := make(map[string]any, len(existing))
	for _, k := range []string{"server", "database", "m4b_merge", "api_key", "directories", "processing"} {
		if v, ok := existing[k]; ok {
			ordered[k] = v
		}
	}
	for k, v := range existing {
		if _, ok := ordered[k]; !ok {
			ordered[k] = v
		}
	}

	data, err := yaml.Marshal(ordered)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return atomicWriteFile(path, data, 0o600)
}

// SetConfigPath overrides the persisted path used by Save/SaveKeys.
// Calling it after construction makes both the save target and the path
// used by LoadFrom explicit.
func (cm *ConfigManager) SetConfigPath(path string) {
	cm.mu.Lock()
	cm.configPath = path
	cm.mu.Unlock()
}

// LoadFrom loads configuration from the explicit YAML file at path and
// swaps it into the live config. A silently missing file leaves the live
// config on defaults with ConfigPath() == ""; a genuine parse error
// returns the error (row 23: load errors must be visible to the caller,
// which decides degradation).
func (cm *ConfigManager) LoadFrom(path string) (string, error) {
	cfg, resolved, err := loadWith(path)
	if err != nil {
		return "", err
	}
	cm.mu.Lock()
	cm.configPath = resolved
	if resolved != "" {
		cm.yamlKeys = yamlKeysFromFile(resolved)
	}
	cm.mu.Unlock()
	cm.cfg.Store(&cfg)
	return resolved, nil
}

// ConfigPath returns the path to the loaded config file, or "" if no file was found.
func (cm *ConfigManager) ConfigPath() string {
	return cm.configPath
}

// YAMLKeys returns the set of dotted keys present in the loaded YAML config file.
// Returns an empty map if no YAML file was loaded.
func (cm *ConfigManager) YAMLKeys() map[string]bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	out := make(map[string]bool, len(cm.yamlKeys))
	for k, v := range cm.yamlKeys {
		out[k] = v
	}
	return out
}

// isEnvTrue reports whether the named env var is set to a true-ish value.
func isEnvTrue(key string) bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// hasEnv reports whether the env var backing the dotted key is set to a
// non-empty value. The loader's env names are the uppercase dot-replaced
// form of the key (plus the REGION/PROCESSING_REGION aliases for
// processing.region).
func hasEnv(key string) bool {
	if key == "processing.region" {
		return os.Getenv("REGION") != "" || os.Getenv("PROCESSING_REGION") != ""
	}
	if key == "api_key.api_key" {
		return audiobookdbKeyEnv() != ""
	}
	return os.Getenv(strings.ReplaceAll(strings.ToUpper(key), ".", "_")) != ""
}

// expandTilde expands a leading ~ in a path to the user's home directory.
func expandTilde(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return home + path[1:]
		}
	}
	return path
}

// expandUserPaths expands ~ in directory keys once, at apply time, so the
// live config converges on expanded form regardless of whether the values
// came from the file, env vars, or the settings DB. The DB copy may store
// the raw "~" form (it is what the UI sent), and the live config may need
// the expanded form even when YAML outranked the DB — expanding here makes
// all three sources interchangeable.
func expandUserPaths(cfg *Config) {
	cfg.Directories.InputDir = expandTilde(cfg.Directories.InputDir)
	cfg.Directories.OutputDir = expandTilde(cfg.Directories.OutputDir)
	cfg.Directories.CompletedDir = expandTilde(cfg.Directories.CompletedDir)
}

// Env-var precedence (row 13): effective precedence per key is env var >
// YAML file > default. The YAML override pass (in loadWith, via overrideKey
// + hasEnv) only applies a YAML key when its env var is unset, which keeps
// deployment variables (e.g. API_KEY_API_KEY) authoritative even after a
// settings save wrote a file copy. Viper's AutomaticEnv already layers env
// over defaults at Unmarshal time, but that env value can be MISSING while
// an explicit file key is present and vice versa; re-assert the same env
// vars here, using the identical names hasEnv resolves, so the live config
// unconditionally matches the documented precedence.
func applyEnvPriority(cfg *Config) {
	envVal := func(dotted string) string {
		if dotted == "processing.region" {
			if v := os.Getenv("REGION"); v != "" {
				return v
			}
			return os.Getenv("PROCESSING_REGION")
		}
		return os.Getenv(strings.ReplaceAll(strings.ToUpper(dotted), ".", "_"))
	}
	if v := envVal("server.allowed_hosts"); v != "" {
		cfg.Server.AllowedHosts = v
	}
	if v := envVal("server.host"); v != "" {
		cfg.Server.Host = v
	}
	if v := envVal("server.port"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = p
		}
	}
	if v := envVal("database.path"); v != "" {
		cfg.Database.Path = v
	}
	if isEnvTrue("SERVER_API_ENDPOINT_ENABLED") {
		cfg.Server.APIEndpoint.Enabled = true
	}
	// On-only and exact: the documented contract is that ONLY the value
	// "true" force-enables indexing (deployment pin). Any other value —
	// including "false", "1", "yes", "on", "TRUE" — is NOT a pin:
	// loadWith strips it from the Viper env layer and overrideKey keeps
	// the YAML preference, so no non-exact value reaches this branch.
	// Matching the DB-gate form in cmd/bragibooks/main.go.
	if os.Getenv("DIRECTORIES_INDEXING_ENABLED") == "true" {
		cfg.Directories.IndexingEnabled = true
	}
	if os.Getenv("DIRECTORIES_OUTPUT_INDEXING_ENABLED") == "true" {
		cfg.Directories.OutputIndexingEnabled = true
	}
	if v := envVal("m4b_merge.binary"); v != "" {
		cfg.M4bMerge.Binary = v
	}
	// The AudiobookDB key pin resolves through audiobookdbKeyEnv (preferred
	// var first, legacy fallback) so this overlay and the YAML override
	// guard above it apply the same effective value.
	if v := audiobookdbKeyEnv(); v != "" {
		cfg.APIKey.APIKey = v
	}
	if v := envVal("api_key.base_url"); v != "" {
		cfg.APIKey.BaseURL = v
	}
	if v := envVal("processing.region"); v != "" {
		cfg.Processing.Region = v
	}
	// PROCESSING_METADATA_FIELDS pins the per-field write selection as a
	// comma-separated list (an empty list is the explicit "write nothing").
	if v := envVal("processing.metadata_fields"); v != "" {
		list := normalizeMetadataPin(v)
		cfg.Processing.MetadataFields = &list
	}
	if v := envVal("processing.metadata_chapters"); v != "" {
		cfg.Processing.MetadataChapters = strings.TrimSpace(v)
	}
	if v := envVal("processing.metadata_upstream_only"); v != "" {
		b := strings.TrimSpace(v) == "true"
		cfg.Processing.MetadataUpstreamOnly = &b
	}
	if v := envVal("processing.metadata_extra_atoms"); v != "" {
		cfg.Processing.MetadataExtraAtoms = strings.TrimSpace(v)
	}
	if v := envVal("processing.file_mode"); v != "" {
		cfg.Processing.FileMode = strings.TrimSpace(v)
	}
	if v := envVal("processing.cover_resolution"); v != "" {
		cfg.Processing.CoverResolution = strings.TrimSpace(v)
	}
	if v := envVal("processing.output_codec"); v != "" {
		cfg.Processing.OutputCodec = strings.TrimSpace(v)
	}
	if v := envVal("processing.output_bitrate_kbps"); v != "" {
		if n, ok := parseOutputBitrateEnv(v); ok {
			cfg.Processing.OutputBitrateKbps = n
		} else {
			log.Printf("Warning: PROCESSING_OUTPUT_BITRATE_KBPS holds %q (not an integer); ignoring the value", v)
		}
	}
}

// parseYAMLMap unmarshals raw YAML bytes into a generic map (nil on error).
func parseYAMLMap(raw []byte) map[string]any {
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// flattenYAMLKeys returns all dotted keys present in a nested map.
func flattenYAMLKeys(m map[string]any, prefix string) []string {
	var keys []string
	for k, v := range m {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		switch child := v.(type) {
		case map[string]any:
			keys = append(keys, flattenYAMLKeys(child, fullKey)...)
		default:
			keys = append(keys, fullKey)
		}
	}
	return keys
}

// isEmptyListValue reports whether a parsed-YAML value is a present empty
// list (a `key: []` in the file), as opposed to nil (absent) or a non-empty
// list. A `key: []` decodes to an empty []interface{}; a `key:` with no
// value decodes to nil.
func isEmptyListValue(v any) bool {
	if l, ok := v.([]any); ok {
		return len(l) == 0
	}
	return false
}

// overrideKey copies a single dotted key from yamlOnly into target — but
// only when the env var for that key is unset (env wins, so deployment
// config is never silently frozen by a settings save).
func overrideKey(target, yamlOnly *Config, key string) {
	if key == "directories.indexing_enabled" {
		// On-only contract: the YAML value always stands; the exact "true"
		// pin is re-asserted by applyEnvPriority after this pass.
		target.Directories.IndexingEnabled = yamlOnly.Directories.IndexingEnabled
		return
	}
	if key == "directories.output_indexing_enabled" {
		target.Directories.OutputIndexingEnabled = yamlOnly.Directories.OutputIndexingEnabled
		return
	}
	if hasEnv(key) {
		return
	}
	switch key {
	// Server
	case "server.allowed_hosts":
		target.Server.AllowedHosts = yamlOnly.Server.AllowedHosts
	case "server.host":
		target.Server.Host = yamlOnly.Server.Host
	case "server.port":
		target.Server.Port = yamlOnly.Server.Port
	case "server.api_endpoint.enabled":
		target.Server.APIEndpoint.Enabled = yamlOnly.Server.APIEndpoint.Enabled
	// Database
	case "database.path":
		target.Database.Path = yamlOnly.Database.Path
	// M4bMerge
	case "m4b_merge.binary":
		target.M4bMerge.Binary = yamlOnly.M4bMerge.Binary
	// APIKey — the API key persists to the YAML file via settings saves,
	// so it is honored here (the deployment pin, resolved by
	// audiobookdbKeyEnv, keeps priority via hasEnv).
	case "api_key.api_key":
		target.APIKey.APIKey = yamlOnly.APIKey.APIKey
	case "api_key.base_url":
		target.APIKey.BaseURL = yamlOnly.APIKey.BaseURL
	// Directories
	case "directories.input_dir":
		target.Directories.InputDir = yamlOnly.Directories.InputDir
	case "directories.output_dir":
		target.Directories.OutputDir = yamlOnly.Directories.OutputDir
	case "directories.completed_dir":
		target.Directories.CompletedDir = yamlOnly.Directories.CompletedDir
	// Processing
	case "processing.num_cpus":
		target.Processing.NumCPUs = yamlOnly.Processing.NumCPUs
	case "processing.path_format":
		target.Processing.PathFormat = yamlOnly.Processing.PathFormat
	case "processing.region":
		target.Processing.Region = yamlOnly.Processing.Region
	case "processing.log_level":
		target.Processing.LogLevel = yamlOnly.Processing.LogLevel
	case "processing.metadata_fields":
		// The nil (default all) vs explicit-list distinction must survive the
		// YAML pass: an empty YAML list is an explicit "write nothing".
		target.Processing.MetadataFields = yamlOnly.Processing.MetadataFields
	case "processing.metadata_chapters":
		target.Processing.MetadataChapters = yamlOnly.Processing.MetadataChapters
	case "processing.metadata_upstream_only":
		target.Processing.MetadataUpstreamOnly = yamlOnly.Processing.MetadataUpstreamOnly
	case "processing.metadata_extra_atoms":
		target.Processing.MetadataExtraAtoms = yamlOnly.Processing.MetadataExtraAtoms
	case "processing.file_mode":
		target.Processing.FileMode = yamlOnly.Processing.FileMode
	case "processing.cover_resolution":
		target.Processing.CoverResolution = yamlOnly.Processing.CoverResolution
	case "processing.output_codec":
		target.Processing.OutputCodec = yamlOnly.Processing.OutputCodec
	case "processing.output_bitrate_kbps":
		target.Processing.OutputBitrateKbps = yamlOnly.Processing.OutputBitrateKbps
	// Region normalization is excluded from the env path (loadWith unsets
	// REGION_NORMALIZATION_* around the Unmarshal), so the YAML value always
	// stands here and the DB row is the fallback. No hasEnv guard: there is
	// no env source for these keys.
	case "region_normalization.enabled":
		target.RegionNormalization.Enabled = yamlOnly.RegionNormalization.Enabled
	case "region_normalization.audnexus_base_url":
		target.RegionNormalization.AudnexusBaseURL = yamlOnly.RegionNormalization.AudnexusBaseURL
	}
}

// defaultConfigPath is the fallback YAML location for settings writes when
// no config file was loaded. /config is the writable, app-owned volume in
// the container image (the same tree the built-in search paths probe);
// locally the conventional relative path applies (finding: container
// default paths).
func defaultConfigPath() string {
	if st, err := os.Stat("/config"); err == nil && st.IsDir() {
		return "/config/config.yaml"
	}
	return "config/config.yaml"
}

// setDefaults sets default configuration values for Viper.
func setDefaults(v *viper.Viper) {
	v.SetDefault("server.allowed_hosts", "")
	v.SetDefault("server.host", "")
	v.SetDefault("server.port", 8000)
	v.SetDefault("server.api_endpoint.enabled", false)
	v.SetDefault("database.path", "config/bragibooks.db")
	v.SetDefault("m4b_merge.binary", "m4b-merge")
	v.SetDefault("api_key.api_key", "")
	v.SetDefault("api_key.base_url", "https://audiobookdb.org/api")
	v.SetDefault("directories.input_dir", "")
	v.SetDefault("directories.output_dir", "")
	v.SetDefault("directories.completed_dir", "")
	v.SetDefault("directories.indexing_enabled", false)
	v.SetDefault("directories.output_indexing_enabled", false)
	v.SetDefault("region_normalization.enabled", false)
	v.SetDefault("region_normalization.audnexus_base_url", "https://api.audnex.us")
	v.SetDefault("processing.num_cpus", 1)
	v.SetDefault("processing.path_format", "{author}/{title}")
	v.SetDefault("processing.region", "us")
	v.SetDefault("processing.log_level", "info")
	v.SetDefault("processing.file_mode", "copy")
	// processing.output_bitrate_kbps is intentionally NOT defaulted: nil
	// (absent) is the documented "no explicit target" state, distinct from a
	// fixed bitrate.
	v.SetDefault("processing.output_codec", OutputCodecAuto)
	// processing.metadata_fields is intentionally NOT defaulted: nil (absent)
	// is the documented all-supported-available behavior for existing installs,
	// distinct from an explicit empty list (write nothing). Setting a default
	// here would collapse that distinction. processing.metadata_chapters is
	// not defaulted here either: viper folds SetDefault values into EVERY
	// unmarshal, so a default would make the YAML pass (overrideKey) see a
	// "write" that the YAML never set and clobber a DB-saved "preserve".
	// The blank value is the documented default (write) at every consumer:
	// the DB column carries DEFAULT 'write', the load COALESCEs a missing
	// column to 'write', and buildEngineJob treats a blank policy as write.
}

// setDefaultsOnConfig sets default values directly on a Config struct.
// Used when Viper-based loading fails entirely.
func setDefaultsOnConfig(cfg *Config) {
	cfg.Server.Host = ""
	cfg.Server.Port = 8000
	cfg.Database.Path = "config/bragibooks.db"
	cfg.M4bMerge.Binary = "m4b-merge"
	cfg.APIKey.APIKey = ""
	cfg.APIKey.BaseURL = "https://audiobookdb.org/api"
	cfg.Directories.InputDir = ""
	cfg.Directories.OutputDir = ""
	cfg.Directories.CompletedDir = ""
	cfg.Directories.IndexingEnabled = false
	cfg.Directories.OutputIndexingEnabled = false
	cfg.RegionNormalization.Enabled = false
	cfg.RegionNormalization.AudnexusBaseURL = "https://api.audnex.us"
	cfg.Processing.NumCPUs = 1
	cfg.Processing.PathFormat = "{author}/{title}"
	cfg.Processing.Region = "us"
	cfg.Processing.LogLevel = "info"
	cfg.Processing.FileMode = "copy"
	cfg.Processing.OutputCodec = OutputCodecAuto
}

// atomicWriteFile writes data to path atomically using a temp file + rename.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".bragibooks-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	var committed bool
	var closed bool
	defer func() {
		if !closed {
			tmp.Close()
		}
		if !committed {
			os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("failed to sync config: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp config: %w", err)
	}
	closed = true

	if err := os.Chmod(tmpPath, perm); err != nil {
		return fmt.Errorf("failed to chmod config: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		// Docker bind-mounted files live on overlayfs where rename may fail.
		// Fall back to a direct truncate+write.
		if writeErr := writeConfigFallback(path, data, perm); writeErr != nil {
			return fmt.Errorf("failed to rename config (%w) and fallback write also failed: %v", err, writeErr)
		}
		os.Remove(tmpPath)
	}

	committed = true
	return nil
}

func writeConfigFallback(path string, data []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod fallback config: %w", err)
	}
	return nil
}
