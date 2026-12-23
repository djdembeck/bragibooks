package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/version"
)

// cryptoRand is the key-entropy source; a variable (not the package) so a
// test can fault it for the generateAPIKey error path.
var cryptoRand = rand.Reader

func audiobookdbKeySnapshot(client *audiobookdb.Client) (bool, *audiobookdb.APIKeyStatus) {
	if client == nil {
		return false, nil
	}
	return client.APIKeySet(), client.APIKeyStatus()
}

// audiobookdbKeyIdentityChanged reports the non-secret key-identity signal
// for the live client (an opaque per-client token — distinct whenever a
// save built a new client with a different key or target, identical only
// when a save reused the previous client's observation) and whether the
// identity changed since the last read. The token is never derived from
// the key, so the key itself is never exposed through it.
func (h *Handler) audiobookdbKeyIdentityChanged(client *audiobookdb.Client) (string, bool) {
	id := client.KeyIdentity()
	h.keyIdentityMu.Lock()
	defer h.keyIdentityMu.Unlock()
	changed := h.keyIdentitySeen != id
	h.keyIdentitySeen = id
	return id, changed
}

// GetSettings handles GET /api/settings.
// Returns the current settings without the API key.
func (h *Handler) GetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := h.svc.Config.Config()
	client, _ := h.svc.AudiobookDB.Load().(*audiobookdb.Client)
	apiKeySet, apiKeyStatus := audiobookdbKeySnapshot(client)
	keyID, keyChanged := h.audiobookdbKeyIdentityChanged(client)

	// The API key itself is never exposed by any read path: the identity
	// signal is an opaque token, not a digest of the key.
	settings := map[string]any{
		"m4b_merge_binary":                cfg.M4bMerge.Binary,
		"input_dir":                       cfg.Directories.InputDir,
		"output_dir":                      cfg.Directories.OutputDir,
		"completed_dir":                   cfg.Directories.CompletedDir,
		"num_cpus":                        cfg.Processing.NumCPUs,
		"output_scheme":                   cfg.Processing.PathFormat,
		"region":                          cfg.Processing.Region,
		"audiobookdb_base_url":            cfg.APIKey.BaseURL,
		"audiobookdb_api_key_set":         apiKeySet,
		"audiobookdb_api_key_env_managed": h.svc.Config.APIKeyEnvManaged(),
		"audiobookdb_api_key_status":      apiKeyStatus,
		// The cross-tab credential-identity signal: true only when this
		// read first reports the live client's identity (a save replaced
		// the key or endpoint since the last read). The Settings page
		// clears a stale quota verdict on a true signal it has not seen.
		"audiobookdb_api_key_id":         keyID,
		"audiobookdb_api_key_id_changed": keyChanged,
		"api_endpoint_enabled":           cfg.Server.APIEndpoint.Enabled,
		"indexing_enabled":               cfg.Directories.IndexingEnabled,
		"output_indexing_enabled":        cfg.Directories.OutputIndexingEnabled,
		"region_normalization_enabled":   cfg.RegionNormalization.Enabled,
		"audnexus_base_url":              cfg.RegionNormalization.AudnexusBaseURL,
		"api_endpoint_env_managed":       h.svc.Config.APIEndpointEnvManaged(),
		"bragibooks_version":             version.Version,
		"m4b_merge_version":              h.svc.Processor.ReadVersion(),
		// The nil (default all) vs explicit-list distinction must reach the
		// UI: null renders every checkbox checked (the default), [] renders
		// none checked (write nothing).
		"metadata_fields":   cfg.Processing.MetadataFields,
		"metadata_chapters": cfg.Processing.MetadataChapters,
		// The nil (default on) vs explicit-bool distinction must reach the
		// UI: an absent/nil value renders the checkbox CHECKED (the
		// setting defaults on), so GET reports an EFFECTIVE boolean, not
		// the raw column.
		"metadata_upstream_only":     effectiveUpstreamOnly(cfg.Processing.MetadataUpstreamOnly),
		"metadata_extra_atoms":       cfg.Processing.MetadataExtraAtoms,
		"file_mode":                  normalizedFileMode(cfg.Processing.FileMode),
		"cover_resolution":           normalizedCoverResolution(cfg.Processing.CoverResolution),
		"file_mode_pinned":           h.svc.Config.FileModeEnvManaged(),
		"cover_resolution_pinned":    h.svc.Config.CoverResolutionEnvManaged(),
		"output_codec":               normalizedOutputCodec(cfg.Processing.OutputCodec),
		"output_bitrate_kbps":        cfg.Processing.OutputBitrateKbps,
		"output_codec_pinned":        h.svc.Config.OutputCodecEnvManaged(),
		"output_bitrate_kbps_pinned": h.svc.Config.OutputBitrateEnvManaged(),
		"metadata_fields_pinned": func() bool {
			f, _, _, _ := h.svc.Config.MetadataEnvManaged()
			return f
		}(),
		"metadata_chapters_pinned": func() bool {
			_, c, _, _ := h.svc.Config.MetadataEnvManaged()
			return c
		}(),
		"metadata_upstream_only_pinned": func() bool {
			_, _, u, _ := h.svc.Config.MetadataEnvManaged()
			return u
		}(),
		"metadata_extra_atoms_pinned": func() bool {
			_, _, _, e := h.svc.Config.MetadataEnvManaged()
			return e
		}(),
		// Stored profiles the boot validation rejected (the server started
		// anyway so the Settings UI could repair them): the UI renders
		// these as a fixable list. Empty (not null) when the store is
		// clean, so the client can count on a list shape.
		"invalid_output_profiles": bootInvalidProfileList(),
	}

	writeJSON(w, http.StatusOK, settings)
}

// generateAPIKey mints a new external-API key: 32 random bytes, exposed to
// the client as "bk_<64 hex>", stored only as its SHA-256 digest.
func generateAPIKey() (raw string, digest string, err error) {
	var b [32]byte
	if _, err = cryptoRand.Read(b[:]); err != nil {
		return "", "", err
	}
	raw = "bk_" + hex.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

// matchAPIKeyDigest reports whether presented is the key whose digest is
// stored (constant-time compare over the SHA-256 hex digest).
func matchAPIKeyDigest(presented, storedDigest string) bool {
	sum := sha256.Sum256([]byte(presented))
	presentedHex := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(presentedHex), []byte(storedDigest)) == 1
}

// envManagedGuard rejects enable/disable when the env var
// SERVER_API_ENDPOINT_ENABLED is set (deployment-managed state).
// Returns true (and has written the 403 response) when managed.
func (h *Handler) envManagedGuard(w http.ResponseWriter) bool {
	if h.svc.Config.APIEndpointEnvManaged() {
		writeError(w, http.StatusForbidden, "external API state is managed by the SERVER_API_ENDPOINT_ENABLED environment variable")
		return true
	}
	return false
}

// persistAPIEndpointState persists the external-API state (DB first, then
// the YAML flag, rolling the DB back on a file failure) and — only after
// both stores agree — swaps the live state. Returns the previous snapshot
// for rollback and (for enable/reissue) the minted raw key.
//
// It runs the whole read-modify-write under h.svc.settingsMu, the same
// lock UpdateSettings uses for the form save: both persist the entire
// settings row, so unserialized they can interleave snapshot-read and
// row-write and clobber each other (a form save landing after an enable
// would clear the freshly stored key digest, and the returned key would
// stop working after a restart).
//
// requireEnabled (regenerate only) is evaluated against the SAME locked
// snapshot prev that the write is built from: a concurrent disable that
// commits before this flow takes the lock leaves the snapshot disabled,
// so the regenerate fails with 400 instead of persisting enabled=true
// with a fresh key and reopening remote access after a successful
// disable (finding: regenerate precondition race).
func (h *Handler) persistAPIEndpointState(w http.ResponseWriter, enabled bool, keyDigest string, requireEnabled bool) bool {
	h.svc.settingsMu.Lock()
	defer h.svc.settingsMu.Unlock()

	// The pre-commit window (the SettingsPersistDelay test hook; nil in
	// production) is widened BEFORE the authoritative snapshot is taken:
	// the write must be built from the state as it exists when it
	// commits, so a concurrent disable that lands in this window leaves
	// the snapshot disabled (finding: regenerate precondition race). The
	// lock is held across the whole window, so no other flow can commit
	// in it.
	if h.svc.SettingsPersistDelay != nil {
		h.svc.SettingsPersistDelay()
	}

	prev := h.svc.Config.Config()
	if requireEnabled && !prev.Server.APIEndpoint.Enabled {
		writeError(w, http.StatusBadRequest, "enable the external API first")
		return false
	}
	// Full-row write: run the same pin-freeze UpdateSettings applies, so a
	// re-asserted metadata env pin never rides into the durable row
	// (forward write AND the DB rollback below).
	snap := *prev
	if ferr := h.freezePinnedMetadata(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	if ferr := h.freezePinnedFileMode(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	if ferr := h.freezePinnedCoverResolution(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	if ferr := h.freezePinnedOutputCodec(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	if ferr := h.freezePinnedOutputBitrate(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	// F1: the external-API state flow is a full-row write that never
	// changes output_indexing_enabled, so the output-indexing pin freeze
	// always applies here — the re-asserted live true must not ride into
	// the durable row.
	if ferr := h.freezePinnedOutputIndexing(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return false
	}
	snap.Server.APIEndpoint = config.APIEndpointConfig{
		Enabled:   enabled,
		KeyDigest: keyDigest,
	}

	// 1. DB first — the settings row is the authoritative store (it is the
	//    only source a restart reads when no deployment pin exists).
	if err := h.saveSettingsToDB(&snap); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("persist external API state to DB: %v", err))
		return false
	}

	// 2. File second: the enabled flag only (the digest has no YAML path by
	//    tag). The write ALWAYS runs, including from the regenerate path,
	//    which is allowed while SERVER_API_ENDPOINT_ENABLED pins the flag:
	//    while the pin is present it shadows this file value (env wins at
	//    load, and the value written equals the pin — enable/disable are
	//    the only flows the env guard blocks), and once the pin is removed
	//    the file flag matches the pin that governed the write.
	if err := h.svc.Config.SaveKeys(map[string]any{"server": map[string]any{"api_endpoint": map[string]any{"enabled": enabled}}}); err != nil {
		rbSnap := *prev
		if ferr := h.freezePinnedMetadata(&rbSnap); ferr != nil {
			// Rollback lost: the pin is unreadable, so the row cannot be
			// restored without persisting the pin. Report both failures.
			log.Printf("Warning: external API state file save failed and DB rollback also failed (pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if ferr := h.freezePinnedFileMode(&rbSnap); ferr != nil {
			log.Printf("Warning: external API state file save failed and DB rollback also failed (file-mode pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if ferr := h.freezePinnedCoverResolution(&rbSnap); ferr != nil {
			log.Printf("Warning: external API state file save failed and DB rollback also failed (cover-resolution pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if ferr := h.freezePinnedOutputCodec(&rbSnap); ferr != nil {
			log.Printf("Warning: external API state file save failed and DB rollback also failed (output-codec pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if ferr := h.freezePinnedOutputBitrate(&rbSnap); ferr != nil {
			log.Printf("Warning: external API state file save failed and DB rollback also failed (output-bitrate pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if ferr := h.freezePinnedOutputIndexing(&rbSnap); ferr != nil {
			log.Printf("Warning: external API state file save failed and DB rollback also failed (output-indexing pin freeze: %v; file error: %v)", ferr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		if rbErr := h.saveSettingsToDB(&rbSnap); rbErr != nil {
			// Both stores now disagree and the rollback lost: report both,
			// keep the live process on the previous state (it and the DB
			// revert together on the next successful action), do NOT swap.
			log.Printf("Warning: external API state file save failed and DB rollback also failed: %v (file error: %v)", rbErr, err)
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
			return false
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("save external API state: %v", err))
		return false
	}

	// 3. Both stores persisted: swap the live state so the next request sees
	//    it without a restart.
	h.svc.Config.SetAPIEndpointState(enabled, keyDigest)
	h.svc.Config.AddYAMLKeys("server.api_endpoint.enabled")
	return true
}

// EnableAPIEndpoint enables the external API and mints a new key. The raw
// key is returned ONLY here — reveal-once by design.
func (h *Handler) EnableAPIEndpoint(w http.ResponseWriter, r *http.Request) {
	if h.envManagedGuard(w) {
		return
	}
	raw, digest, err := generateAPIKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate API key")
		return
	}
	if !h.persistAPIEndpointState(w, true, digest, false) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "api_key": raw})
}

// DisableAPIEndpoint disables the external API and wipes the stored key.
func (h *Handler) DisableAPIEndpoint(w http.ResponseWriter, r *http.Request) {
	if h.envManagedGuard(w) {
		return
	}
	if !h.persistAPIEndpointState(w, false, "", false) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
}

// RegenerateAPIEndpoint mints a fresh key while the external API is
// enabled, invalidating the previous one. Allowed in env-managed mode
// (only the enabled flag is deployment-managed, not the key).
//
// The "enabled" precondition is enforced INSIDE settingsMu, against the
// same locked snapshot the row write is built from (a fast pre-check
// here skips the key mint when it is already known to be disabled; the
// locked check is the authoritative one — a disable that commits first
// makes the regenerate fail with 400, never re-enable, finding:
// regenerate precondition race).
func (h *Handler) RegenerateAPIEndpoint(w http.ResponseWriter, r *http.Request) {
	if !h.svc.Config.Config().Server.APIEndpoint.Enabled {
		writeError(w, http.StatusBadRequest, "enable the external API first")
		return
	}
	raw, digest, err := generateAPIKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate API key")
		return
	}
	if !h.persistAPIEndpointState(w, true, digest, true) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "api_key": raw})
}

// nullableIntField distinguishes an ABSENT JSON field (Set false) from an
// explicit null or integer (Set true). A settings save uses this to clear the
// optional output bitrate without clearing it on unrelated partial updates.
type nullableIntField struct {
	Set   bool
	Value *int
}

func (f *nullableIntField) UnmarshalJSON(data []byte) error {
	f.Set = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		f.Value = nil
		return nil
	}
	var v int
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return err
	}
	f.Value = &v
	return nil
}

// UpdateSettingsRequest is the JSON body accepted by PUT /api/settings.
type UpdateSettingsRequest struct {
	AudiobookdbAPIKey     *string `json:"audiobookdb_api_key"`
	AudiobookdbBaseURL    *string `json:"audiobookdb_base_url"`
	M4bMergeBinary        *string `json:"m4b_merge_binary"`
	InputDir              *string `json:"input_dir"`
	OutputDir             *string `json:"output_dir"`
	CompletedDir          *string `json:"completed_dir"`
	NumCPUs               *int    `json:"num_cpus"`
	OutputScheme          *string `json:"output_scheme"`
	Region                *string `json:"region"`
	IndexingEnabled       *bool   `json:"indexing_enabled"`
	OutputIndexingEnabled *bool   `json:"output_indexing_enabled"`
	// RegionNormalizationEnabled turns on the background ASIN region
	// normalization service. Follows the same partial-update semantics as
	// the other flags: an absent field leaves the saved value untouched.
	RegionNormalizationEnabled *bool `json:"region_normalization_enabled"`
	// AudnexusBaseURL is the audnexus registry endpoint the normalization
	// service probes. An absent field leaves the saved value untouched.
	AudnexusBaseURL *string `json:"audnexus_base_url"`
	// MetadataFields is the per-field embedded-metadata write selection
	// (#518): a present array (possibly empty = write nothing) is the
	// explicit selection; an ABSENT field leaves the saved selection
	// untouched (standard partial-update semantics — the default
	// all-supported-available behavior is the stored zero value, not a
	// request-time reset). The values must name supported fields
	// (validated below).
	MetadataFields *[]string `json:"metadata_fields"`
	// MetadataChapters is the chapter write policy: "write" (default;
	// embed the release's chapters + sidecar) or "preserve" (no chapter
	// mutation; single natively-copyable input only).
	MetadataChapters *string `json:"metadata_chapters"`
	// MetadataUpstreamOnly makes the matched AudiobookDB metadata
	// authoritative: a present true is ON, a present false is OFF, an
	// absent field leaves the saved value untouched (partial-update
	// semantics). When ON, the per-field selection is inactive.
	MetadataUpstreamOnly *bool `json:"metadata_upstream_only"`
	// MetadataExtraAtoms is the engine's non-core atom policy: "" or
	// "preserve" (default) or "clear". An absent field leaves the saved
	// value untouched.
	MetadataExtraAtoms *string `json:"metadata_extra_atoms"`
	// FileMode is the output file mode (#523): "copy" (default), "move",
	// "hardlink", or "symlink".
	FileMode *string `json:"file_mode"`
	// CoverResolution is the catalog cover resolution: "original"
	// (default), "detail", "large", "medium", or "small". An absent field
	// leaves the saved value untouched (partial-update semantics).
	CoverResolution *string `json:"cover_resolution"`
	// OutputCodec is the output audio codec policy: "auto" (default),
	// "match", or "usac". An absent field leaves the saved value untouched.
	OutputCodec *string `json:"output_codec"`
	// OutputBitrateKbps is the optional fixed total audio-stream bitrate in
	// kbit/s. An absent field leaves the saved target untouched; an explicit
	// null (or zero) clears it to no target.
	OutputBitrateKbps nullableIntField `json:"output_bitrate_kbps"`
}

// UpdateSettings handles PUT /api/settings.
//
// Persistence order (finding: split-brain): the settings DB row is written
// FIRST (it is the durable settings store), then the YAML file. If the DB
// write fails, nothing was written. If the file write fails afterwards, the
// DB row is re-set from the previous config so the two stores can never
// diverge, and the error is returned. Only after both persist is the live
// config pointer swapped and the processor/clients refreshed.
//
// The YAML file is written PARTIALLY — only the keys explicitly updated by
// this request — so saving one setting does not freeze the others' env-var
// values (finding: partial YAML save).
func (h *Handler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req UpdateSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate before applying anything.
	if req.InputDir != nil && strings.TrimSpace(*req.InputDir) == "" {
		writeError(w, http.StatusBadRequest, "input directory must not be empty")
		return
	}
	if req.OutputDir != nil && strings.TrimSpace(*req.OutputDir) == "" {
		writeError(w, http.StatusBadRequest, "output directory must not be empty")
		return
	}
	if req.NumCPUs != nil && *req.NumCPUs < 0 {
		writeError(w, http.StatusBadRequest, "CPU count must be zero or greater")
		return
	}
	if req.OutputScheme != nil {
		// Only the engine-independent structural rules run here (a value
		// the engine cannot resolve inside the output root must fail HERE
		// with 400, not make the next startup fatal). The token
		// vocabulary is validated UNDER the settings lock, where whether
		// this request swaps the engine is knowable: a concurrent save
		// may have published the same binary before this request takes
		// the lock, and only the in-lock comparison against prev decides
		// which registry (the candidate's or the live one) the scheme
		// must satisfy. A lock-free precheck reading the config could
		// see a stale binary and pick the wrong validation path.
		if verr := audio.ValidateRelativePathStructure(*req.OutputScheme); verr != nil {
			writeError(w, http.StatusBadRequest, "output scheme: "+verr.Error())
			return
		}
	}
	// SSRF guard (finding: base URL policy) — the proxy target must be a
	// trusted origin; anything else can exfiltrate the API key.
	if req.AudiobookdbBaseURL != nil && *req.AudiobookdbBaseURL != "" {
		if err := validateAudiobookdbBaseURL(*req.AudiobookdbBaseURL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// The audnexus registry URL is an operator-supplied arbitrary URL (no
	// trusted-origin allowlist, unlike AudiobookDB): validate scheme and
	// host only, since audnexus is an arbitrary operator URL. An empty
	// submitted value is rejected: it would bypass validation yet still be
	// copied into the live config and YAML (the DB writer substitutes the
	// default only for its own column), leaving the running scanner — and
	// the YAML-preferred value after restart — with an empty URL.
	if req.AudnexusBaseURL != nil {
		trimmed := strings.TrimSpace(*req.AudnexusBaseURL)
		if trimmed == "" {
			writeError(w, http.StatusBadRequest, "audnexus base URL must not be empty")
			return
		}
		if err := validateAudnexusBaseURL(trimmed); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Validate and store the SAME trimmed value: the raw request value
		// could carry surrounding whitespace that the stored value and the
		// changed-map entry would otherwise diverge from what was checked.
		req.AudnexusBaseURL = &trimmed
	}
	// A stale client cannot re-key a deployment-pinned key: the submitted
	// key is dropped from this save BEFORE validation (a malformed key
	// cannot 400 unrelated settings in the same PUT), and the saved
	// DB/YAML keys are preserved on the full-row write. GET reports the
	// pin so the UI renders the field read-only. The pin itself
	// (AUDIOBOOKDB_API_KEY, with the legacy API_KEY_API_KEY fallback) is
	// re-asserted by applyEnvPriority — the same env-managed contract as
	// the API endpoint.
	if h.svc.Config.APIKeyEnvManaged() {
		req.AudiobookdbAPIKey = nil
	}
	// A deployment pin outranks the Settings form. Ignore a stale full-form
	// value before validation, then preserve the saved DB preference on every
	// full-row write. SaveKeys leaves an existing YAML preference untouched.
	fileModePinned := h.svc.Config.FileModeEnvManaged()
	if fileModePinned {
		req.FileMode = nil
	}
	outputCodecPinned := h.svc.Config.OutputCodecEnvManaged()
	if outputCodecPinned {
		req.OutputCodec = nil
	}
	outputBitratePinned := h.svc.Config.OutputBitrateEnvManaged()
	if outputBitratePinned {
		req.OutputBitrateKbps = nullableIntField{}
	}
	// A deployment pin (PROCESSING_METADATA_FIELDS /
	// PROCESSING_METADATA_CHAPTERS) outranks the settings stores: it stays
	// authoritative for jobs while present (applyEnvPriority re-asserts it),
	// so a save of the pinned value must not be persisted as if it had
	// taken effect. The pinned key is dropped from this save BEFORE
	// validation, so a stale client that posts a malformed value for the
	// pinned key cannot 400 unrelated settings in the same PUT; GET
	// reports the pin so the UI renders those controls read-only. Same
	// env-managed contract as the API endpoint.
	if h.svc.Config.CoverResolutionEnvManaged() {
		req.CoverResolution = nil
	}
	fieldsPinned, chaptersPinned, upstreamPinned, extraPinned := h.svc.Config.MetadataEnvManaged()
	if fieldsPinned {
		req.MetadataFields = nil
	}
	if chaptersPinned {
		req.MetadataChapters = nil
	}
	if upstreamPinned {
		req.MetadataUpstreamOnly = nil
	}
	if extraPinned {
		req.MetadataExtraAtoms = nil
	}
	// Per-field write selection (#518): a PRESENT (unpinned) value is
	// validated — an unknown field name is a 400 naming it, since the UI
	// derives its checkbox list from the verified engine capabilities and
	// a stale client that sends a dropped field must fail loudly. An
	// ABSENT value leaves the saved selection untouched (partial-update
	// semantics). The chapter policy accepts only the two Bragi-derived
	// values (write/preserve).
	if req.MetadataFields != nil {
		if _, err := audio.NormalizeSelectableFields(*req.MetadataFields); err != nil {
			writeError(w, http.StatusBadRequest, "metadata fields: "+err.Error())
			return
		}
	}
	if req.MetadataChapters != nil {
		c := strings.TrimSpace(*req.MetadataChapters)
		if c != audio.ChaptersPolicyValueWrite && c != audio.ChaptersPolicyValuePreserve {
			writeError(w, http.StatusBadRequest, "chapter write policy must be \"write\" or \"preserve\"")
			return
		}
	}
	if req.MetadataExtraAtoms != nil {
		e := strings.TrimSpace(*req.MetadataExtraAtoms)
		if e != "" && e != "preserve" && e != "clear" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("extra atoms policy must be \"preserve\" or \"clear\", got %q", e))
			return
		}
	}
	if req.FileMode != nil {
		mode := strings.TrimSpace(*req.FileMode)
		if mode == "" {
			mode = "copy"
		}
		*req.FileMode = mode
		switch mode {
		case "copy", "move", "hardlink", "symlink":
		default:
			writeError(w, http.StatusBadRequest, `file mode must be "copy", "move", "hardlink", or "symlink"`)
			return
		}
	}
	if req.CoverResolution != nil {
		if _, verr := audio.NormalizeCoverResolution(*req.CoverResolution); verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
	}
	if req.OutputCodec != nil {
		codec := config.NormalizeOutputCodec(*req.OutputCodec)
		if !config.IsValidOutputCodec(codec) {
			writeError(w, http.StatusBadRequest, `output codec must be "auto", "match", or "usac"`)
			return
		}
		*req.OutputCodec = codec
	}
	if req.OutputBitrateKbps.Set && req.OutputBitrateKbps.Value != nil {
		n := *req.OutputBitrateKbps.Value
		if n < 0 {
			writeError(w, http.StatusBadRequest, "output bitrate must be a positive whole number of kbit/s, or blank for no explicit target")
			return
		}
		if n == 0 {
			req.OutputBitrateKbps.Value = nil
		}
	}

	// Directories the server creates subdirectories in are probed before
	// persisting, but only when this request CHANGES the value: the stored
	// value is not re-probed, so a mount that went away cannot block
	// unrelated saves (including the save that clears or fixes it), while a
	// newly submitted path the server cannot write is rejected here instead
	// of failing 0s into a job. Blank completed_dir clears the setting.
	// probedOutputDir/probedCompletedDir are the trimmed, tilde-expanded
	// values the server actually validated; persisting them (rather than
	// the raw request values) keeps the stored path equal to the probed one.
	var probedOutputDir, probedCompletedDir string
	if req.OutputDir != nil {
		v, err := probeChangedDir("output directory", *req.OutputDir, h.svc.Config.Config().Directories.OutputDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		probedOutputDir = v
	}
	if req.CompletedDir != nil {
		v, err := probeChangedDir("completed directory", *req.CompletedDir, h.svc.Config.Config().Directories.CompletedDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		probedCompletedDir = v
	}

	// Serialize with the external-API state flows (same full-row
	// read-modify-write; see persistAPIEndpointState). The lock covers
	// snapshot-read through row-write, so a concurrent save cannot
	// interleave its row write with this one.
	h.svc.settingsMu.Lock()
	defer h.svc.settingsMu.Unlock()

	prev := h.svc.Config.Config()
	snap := *prev
	// Every FULL-ROW settings write — the form save, the external-API
	// state flow, and every DB rollback below — must run the same
	// pin-freeze before it touches the stores, or the re-asserted env
	// pin rides into the durable row and stops looking like a pin once
	// it is removed.
	if ferr := h.freezePinnedMetadata(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	if ferr := h.freezePinnedFileMode(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	if ferr := h.freezePinnedCoverResolution(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	if ferr := h.freezePinnedOutputCodec(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	if ferr := h.freezePinnedOutputBitrate(&snap); ferr != nil {
		writeError(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	// F1: keep the output-indexing pin out of an UNRELATED save. When the
	// exact DIRECTORIES_OUTPUT_INDEXING_ENABLED=true pin is set and this
	// request does NOT explicitly change output_indexing_enabled, restore
	// the saved preference so the re-asserted live true does not ride into
	// the durable row (it would leak into saved settings once the operator
	// removes the pin and restarts). An explicit change is applied below.
	if req.OutputIndexingEnabled == nil {
		if ferr := h.freezePinnedOutputIndexing(&snap); ferr != nil {
			writeError(w, http.StatusInternalServerError, ferr.Error())
			return
		}
	}
	// Token-vocabulary validation for this request's output scheme runs
	// HERE, under the lock: the lock-free precheck above covered only the
	// engine-independent structure, and only the in-lock comparison
	// against prev settles whether this request swaps the engine. A
	// same-binary save validates against the live registry; the swap
	// branch below validates against the candidate's registry.
	if req.OutputScheme != nil && (req.M4bMergeBinary == nil || *req.M4bMergeBinary == prev.M4bMerge.Binary) {
		if verr := audio.ValidateRelativePathFormat(*req.OutputScheme); verr != nil {
			writeError(w, http.StatusBadRequest, "output scheme: "+verr.Error())
			return
		}
	}
	changed := make(map[string]any)
	if h.svc.SettingsPersistDelay != nil {
		h.svc.SettingsPersistDelay()
	}

	if req.AudiobookdbAPIKey != nil {
		snap.APIKey.APIKey = *req.AudiobookdbAPIKey
		changed["api_key"] = mergeChangedMap(changed, "api_key", "api_key", *req.AudiobookdbAPIKey)
	}
	if req.AudiobookdbBaseURL != nil {
		snap.APIKey.BaseURL = *req.AudiobookdbBaseURL
		changed["api_key"] = mergeChangedMap(changed, "api_key", "base_url", *req.AudiobookdbBaseURL)
	}
	var newBinaryCapsChecked *audio.Capabilities
	if req.M4bMergeBinary != nil {
		if *req.M4bMergeBinary != prev.M4bMerge.Binary {
			// A re-pointed engine binary is gated BEFORE the save is
			// accepted: a binary the boot gate would refuse (missing,
			// too old, no protocol capabilities) must not become the live
			// engine and start failing jobs. The gate probes the exact
			// path requested, so a relative path resolves against the
			// server's cwd the same way the launch will. The verified
			// capabilities are retained: step 3 publishes them together
			// with the binary swap (no second probe after the swap).
			//
			// The probe EXECUTES the path: a failing version check, an
			// incompatible format, or a failed save cannot protect against
			// that execution. Restrict the candidate to an absolute path
			// that is a regular file before the probe runs — a relative
			// path (resolved against the server's cwd) or a non-regular
			// file (directory, device) is not a valid engine binary.
			if !filepath.IsAbs(*req.M4bMergeBinary) {
				writeError(w, http.StatusBadRequest, "engine binary must be an absolute path")
				return
			}
			if fi, serr := os.Stat(*req.M4bMergeBinary); serr != nil || !fi.Mode().IsRegular() {
				writeError(w, http.StatusBadRequest, "engine binary is not a regular file: "+*req.M4bMergeBinary)
				return
			}
			caps, err := h.svc.Processor.CheckCapabilitiesFor(r.Context(), *req.M4bMergeBinary)
			if err != nil {
				writeError(w, http.StatusBadRequest, "engine check failed for "+*req.M4bMergeBinary+": "+err.Error())
				return
			}
			newBinaryCapsChecked = caps
			// The swap is not complete until EVERY effective scheme is
			// revalidated against the CANDIDATE's token set: the global
			// output scheme and each saved output-profile scheme were
			// validated against the CURRENT engine, and a scheme the old
			// engine accepted that the new one rejects must refuse the
			// save — not become a run-time failure for every job that
			// resolves through it. Validation runs BEFORE req.OutputScheme
			// is merged into snap below, so the effective global scheme
			// is the request's own value when it supplies one (it already
			// passed the candidate-independent structural rules above),
			// falling back to snap's persisted value.
			candReg := make(map[string]struct{}, len(caps.PathTokens))
			for _, t := range caps.PathTokens {
				candReg[t.Name] = struct{}{}
			}
			effectiveScheme := snap.Processing.PathFormat
			if req.OutputScheme != nil {
				effectiveScheme = *req.OutputScheme
			}
			if effectiveScheme != "" {
				if verr := audio.ValidatePathFormatForRegistry(effectiveScheme, candReg); verr != nil {
					writeError(w, http.StatusBadRequest, "output scheme: "+verr.Error())
					return
				}
			}
			prows, perr := h.svc.DB.Query("SELECT name, output_scheme FROM output_profiles WHERE output_scheme != ''")
			if perr != nil {
				writeError(w, http.StatusInternalServerError, "list output profiles: "+perr.Error())
				return
			}
			for prows.Next() {
				var name, scheme string
				if sErr := prows.Scan(&name, &scheme); sErr != nil {
					prows.Close()
					writeError(w, http.StatusInternalServerError, "list output profiles: "+sErr.Error())
					return
				}
				if verr := audio.ValidatePathFormatForRegistry(scheme, candReg); verr != nil {
					prows.Close()
					writeError(w, http.StatusBadRequest, fmt.Sprintf("output profile %q scheme is not valid for the new engine: %v", name, verr))
					return
				}
			}
			if cerr := prows.Close(); cerr != nil {
				writeError(w, http.StatusInternalServerError, "list output profiles: "+cerr.Error())
				return
			}
			if rowsErr := prows.Err(); rowsErr != nil {
				writeError(w, http.StatusInternalServerError, "list output profiles: "+rowsErr.Error())
				return
			}
		}
		snap.M4bMerge.Binary = *req.M4bMergeBinary
		changed["m4b_merge"] = mergeChangedMap(changed, "m4b_merge", "binary", *req.M4bMergeBinary)
	}
	if req.InputDir != nil {
		snap.Directories.InputDir = *req.InputDir
		changed["directories"] = mergeChangedMap(changed, "directories", "input_dir", *req.InputDir)
	}
	if req.OutputDir != nil {
		// Persist the probed (trimmed) value, not the raw request value.
		snap.Directories.OutputDir = probedOutputDir
		changed["directories"] = mergeChangedMap(changed, "directories", "output_dir", probedOutputDir)
	}
	if req.CompletedDir != nil {
		// Persist the probed (trimmed) value, not the raw request value.
		snap.Directories.CompletedDir = probedCompletedDir
		changed["directories"] = mergeChangedMap(changed, "directories", "completed_dir", probedCompletedDir)
	}
	if req.NumCPUs != nil {
		snap.Processing.NumCPUs = *req.NumCPUs
		changed["processing"] = mergeChangedMap(changed, "processing", "num_cpus", *req.NumCPUs)
	}
	if req.OutputScheme != nil {
		snap.Processing.PathFormat = *req.OutputScheme
		changed["processing"] = mergeChangedMap(changed, "processing", "path_format", *req.OutputScheme)
	}
	if req.Region != nil {
		snap.Processing.Region = *req.Region
		changed["processing"] = mergeChangedMap(changed, "processing", "region", *req.Region)
	}
	if req.IndexingEnabled != nil {
		snap.Directories.IndexingEnabled = *req.IndexingEnabled
		changed["directories"] = mergeChangedMap(changed, "directories", "indexing_enabled", *req.IndexingEnabled)
	}
	if req.OutputIndexingEnabled != nil {
		snap.Directories.OutputIndexingEnabled = *req.OutputIndexingEnabled
		changed["directories"] = mergeChangedMap(changed, "directories", "output_indexing_enabled", *req.OutputIndexingEnabled)
	}
	if req.RegionNormalizationEnabled != nil {
		snap.RegionNormalization.Enabled = *req.RegionNormalizationEnabled
		changed["region_normalization"] = mergeChangedMap(changed, "region_normalization", "enabled", *req.RegionNormalizationEnabled)
	}
	if req.AudnexusBaseURL != nil {
		// req.AudnexusBaseURL was trimmed (and userinfo-rejected) during
		// validation above: store and report the SAME trimmed value so the
		// persisted URL, the changed-map entry, and the validated value all
		// agree.
		snap.RegionNormalization.AudnexusBaseURL = *req.AudnexusBaseURL
		changed["region_normalization"] = mergeChangedMap(changed, "region_normalization", "audnexus_base_url", *req.AudnexusBaseURL)
	}
	// The rollback must restore the PREVIOUS DURABLE value, not the live
	// config's effective value: prev carries the re-asserted
	// DIRECTORIES_OUTPUT_INDEXING_ENABLED pin (the live config is exactly
	// the contaminated copy). With a stored false and the pin set, a
	// rollback built from prev would write the pin's true into the DB.
	// Capture the durable value from the settings row under the settings
	// lock, BEFORE the DB write.
	var prevOutputIndexing bool
	{
		var stored int
		if err := h.svc.DB.QueryRow(
			`SELECT COALESCE(output_indexing_enabled, 0) FROM settings WHERE id = 1`,
		).Scan(&stored); err != nil && err != sql.ErrNoRows {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("read saved output-indexing preference: %v", err))
			return
		}
		prevOutputIndexing = stored != 0
	}
	if req.MetadataFields != nil {
		// Store the normalized (trimmed, de-duplicated) list; nil would
		// mean "reset to default" but a present array always yields a
		// non-nil normalized value (possibly empty = write nothing).
		norm, _ := audio.NormalizeSelectableFields(*req.MetadataFields)
		snap.Processing.MetadataFields = &norm
		changed["processing"] = mergeChangedMap(changed, "processing", "metadata_fields", norm)
	}
	if req.MetadataChapters != nil {
		snap.Processing.MetadataChapters = strings.TrimSpace(*req.MetadataChapters)
		changed["processing"] = mergeChangedMap(changed, "processing", "metadata_chapters", snap.Processing.MetadataChapters)
	}
	if req.MetadataUpstreamOnly != nil {
		snap.Processing.MetadataUpstreamOnly = req.MetadataUpstreamOnly
		changed["processing"] = mergeChangedMap(changed, "processing", "metadata_upstream_only", *req.MetadataUpstreamOnly)
	}
	if req.MetadataExtraAtoms != nil {
		snap.Processing.MetadataExtraAtoms = strings.TrimSpace(*req.MetadataExtraAtoms)
		changed["processing"] = mergeChangedMap(changed, "processing", "metadata_extra_atoms", snap.Processing.MetadataExtraAtoms)
	}
	if req.FileMode != nil {
		snap.Processing.FileMode = strings.TrimSpace(*req.FileMode)
		changed["processing"] = mergeChangedMap(changed, "processing", "file_mode", snap.Processing.FileMode)
	}
	if req.CoverResolution != nil {
		norm, _ := audio.NormalizeCoverResolution(*req.CoverResolution)
		snap.Processing.CoverResolution = norm
		changed["processing"] = mergeChangedMap(changed, "processing", "cover_resolution", norm)
	}
	if req.OutputCodec != nil {
		snap.Processing.OutputCodec = config.NormalizeOutputCodec(*req.OutputCodec)
		changed["processing"] = mergeChangedMap(changed, "processing", "output_codec", snap.Processing.OutputCodec)
	}
	if req.OutputBitrateKbps.Set {
		snap.Processing.OutputBitrateKbps = req.OutputBitrateKbps.Value
		var bitrateValue any
		if snap.Processing.OutputBitrateKbps != nil {
			bitrateValue = *snap.Processing.OutputBitrateKbps
		}
		changed["processing"] = mergeChangedMap(changed, "processing", "output_bitrate_kbps", bitrateValue)
	}

	// A changed output policy or engine binary must be checked against the
	// capabilities of the engine that will run it. The candidate probe above
	// is retained for a swap; otherwise the live processor has the verified
	// current capabilities. Legacy engines without output_codecs keep their
	// previous settings behavior and are not given invented bitrate bounds.
	if req.OutputCodec != nil || req.OutputBitrateKbps.Set || newBinaryCapsChecked != nil {
		caps := h.svc.Processor.Capabilities()
		if newBinaryCapsChecked != nil {
			caps = newBinaryCapsChecked
		}
		if caps != nil && caps.OutputCodecs != nil {
			// Validate the effective live values, including deployment pins,
			// while leaving the durable snapshot used below unchanged.
			effective := snap
			config.ReassertOutputCodecPin(&effective)
			config.ReassertOutputBitratePin(&effective)
			policy := config.NormalizeOutputCodec(effective.Processing.OutputCodec)
			if err := caps.SupportsNewAudioJob(policy); err != nil {
				writeError(w, http.StatusBadRequest, "output codec: "+err.Error())
				return
			}
			if target := effective.Processing.OutputBitrateKbps; target != nil {
				codecs := []string{"aac"}
				switch policy {
				case config.OutputCodecUsac:
					codecs = []string{"usac"}
				case config.OutputCodecMatch:
					codecs = []string{"aac", "usac"}
				}
				var lastErr error
				valid := false
				for _, codec := range codecs {
					bitrate := *target
					if codec == "usac" {
						if rounded, err := caps.OutputCodecs.RoundUSACBitrate(bitrate); err == nil {
							bitrate = rounded
						} else {
							lastErr = err
							continue
						}
					}
					if err := caps.OutputCodecs.ValidateBitrateAnyLayout(codec, bitrate); err == nil {
						valid = true
						break
					} else {
						lastErr = err
					}
				}
				if !valid && lastErr != nil {
					writeError(w, http.StatusBadRequest, "output bitrate: "+lastErr.Error())
					return
				}
			}
		}
	}

	// 1. DB first.
	if err := h.saveSettingsToDB(&snap); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("persist settings to DB: %v", err))
		return
	}

	// 2. File second; on failure roll the DB row back to the previous state
	//    so DB and file agree again.
	if len(changed) > 0 {
		if err := h.svc.Config.SaveKeys(changed); err != nil {
			// Full-row write: the rollback runs the same pin-freeze as
			// the forward write, so the restored row cannot carry the
			// re-asserted pin.
			rbSnap := *prev
			if ferr := h.freezePinnedMetadata(&rbSnap); ferr != nil {
				log.Printf("Warning: settings file save failed and DB rollback also failed (metadata pin freeze: %v)", ferr)
			} else if ferr := h.freezePinnedFileMode(&rbSnap); ferr != nil {
				log.Printf("Warning: settings file save failed and DB rollback also failed (file-mode pin freeze: %v)", ferr)
			} else if ferr := h.freezePinnedCoverResolution(&rbSnap); ferr != nil {
				log.Printf("Warning: settings file save failed and DB rollback also failed (cover-resolution pin freeze: %v)", ferr)
			} else if ferr := h.freezePinnedOutputCodec(&rbSnap); ferr != nil {
				log.Printf("Warning: settings file save failed and DB rollback also failed (output-codec pin freeze: %v)", ferr)
			} else if ferr := h.freezePinnedOutputBitrate(&rbSnap); ferr != nil {
				log.Printf("Warning: settings file save failed and DB rollback also failed (output-bitrate pin freeze: %v)", ferr)
			} else if req.OutputIndexingEnabled == nil {
				if ferr := h.freezePinnedOutputIndexing(&rbSnap); ferr != nil {
					log.Printf("Warning: settings file save failed and DB rollback also failed (output-indexing pin freeze: %v)", ferr)
				} else if rbErr := h.saveSettingsToDB(&rbSnap); rbErr != nil {
					log.Printf("Warning: settings file save failed and DB rollback also failed: %v", rbErr)
				}
			} else {
				// An explicit output_indexing_enabled change: the request's
				// own value was applied to the row above, so the rollback
				// must restore the PREVIOUS DURABLE value (captured before
				// the write), not the live config's effective value — the
				// effective value carries the re-asserted pin and would
				// write the pin's value into the DB.
				rbSnap.Directories.OutputIndexingEnabled = prevOutputIndexing
				if rbErr := h.saveSettingsToDB(&rbSnap); rbErr != nil {
					log.Printf("Warning: settings file save failed and DB rollback also failed: %v", rbErr)
				}
			}
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save config: %v", err))
			return
		}
	}

	// 3. Both stores persisted: swap in the new immutable live config
	//    (directory ~ expanded so the live value is absolute) and refresh
	//    the live services (finding: live settings apply).
	//
	// newBinaryCaps is the verified capabilities of a re-pointed engine
	// binary, captured by the pre-save gate above. It is published TOGETHER
	// with the binary swap below: re-probing after ApplyConfig would leave a
	// window where jobs run the new binary against the previous binary's
	// capabilities and token registry, and a transient probe failure there
	// would only be logged while the stale state kept serving. The pre-save
	// result is the same probe, already succeeded, so nothing is lost.
	var newBinaryCaps *audio.Capabilities
	if req.M4bMergeBinary != nil && *req.M4bMergeBinary != prev.M4bMerge.Binary {
		newBinaryCaps = newBinaryCapsChecked
	}
	live := snap
	live.Directories.InputDir = expandTilde(live.Directories.InputDir)
	live.Directories.OutputDir = expandTilde(live.Directories.OutputDir)
	live.Directories.CompletedDir = expandTilde(live.Directories.CompletedDir)
	// A settings save stores a freshly merged config; without this the
	// active PROCESSING_METADATA_* pins would vanish from the live state
	// for the rest of the process's lifetime (jobs would then run the
	// saved value, not the deployment pin).
	config.ReassertMetadataPins(&live)
	config.ReassertFileModePin(&live)
	config.ReassertCoverResolutionPin(&live)
	config.ReassertOutputCodecPin(&live)
	config.ReassertOutputBitratePin(&live)
	config.ReassertOutputIndexingPin(&live)
	h.svc.Config.Store(&live)
	for _, k := range changedDottedKeys(changed) {
		h.svc.Config.AddYAMLKeys(k)
	}
	// A swapped engine binary means a new protocol surface: the
	// capabilities stored for the previous binary are stale, and the
	// Settings picker + every save-time format validation render from
	// them. The capabilities AND the binary must publish under ONE
	// processor lock: a queue in the interval between two separate
	// publishes would freeze the NEW engine identity (from the
	// capabilities) with the OLD binary (the snapshot's Binary), and a
	// worker that runs before the binary half lands trips the pre-launch
	// identity gate. ApplyConfigAndSelectionWithCapabilities sets both at
	// once, so every reader pairs a matching (identity, binary). The
	// token registry refresh and the invalid-profile re-derivation run
	// after the processor publish: they are read-side conveniences for
	// the Settings page, not part of the job's frozen identity.
	if newBinaryCaps != nil {
		h.svc.Processor.ApplyConfigAndSelectionWithCapabilities(h.svc.Config.Config(), newBinaryCaps)
		tokenNames := make([]string, 0, len(newBinaryCaps.PathTokens))
		for _, t := range newBinaryCaps.PathTokens {
			tokenNames = append(tokenNames, t.Name)
		}
		audio.SetPathFormatTokens(tokenNames)
		// The saved profile schemes were validated against the PREVIOUS
		// engine's token set at write time: a swap can make a stored
		// profile invalid (or repair one). Re-derive the invalid-profile
		// list against the new registry so the Settings page tracks the
		// live engine, not the boot-time verdict.
		refreshInvalidProfiles(h.svc.DB)
	} else {
		// No binary swap: the mutable settings AND the write selection
		// refresh under ONE processor lock: the save changes both, and a
		// queue snapshot taken between two separate applies would freeze
		// a mixed generation into the job args. Queued jobs keep their
		// frozen policy; new jobs pick up the complete saved state.
		h.svc.Processor.ApplyConfigAndSelection(h.svc.Config.Config())
	}
	newAdbClient := audiobookdb.NewClient(live.APIKey.APIKey, live.APIKey.BaseURL)
	previousAdbClient, _ := h.svc.AudiobookDB.Load().(*audiobookdb.Client)
	newAdbClient.ShareStatusFrom(previousAdbClient)
	h.svc.AudiobookDB.Store(newAdbClient)

	// Scan trigger: turning the index on, or re-pointing the input root
	// while it is on, schedules a (re)scan so the index tracks the new
	// root. When DIRECTORIES_INDEXING_ENABLED forces the flag on at boot,
	// the "turning on" transition never happens here (the flag was
	// already on) — the boot scan covers that case. Non-blocking; the
	// caller polls GET /api/index.
	if h.svc.IndexSvc != nil {
		enabledOn := !prev.Directories.IndexingEnabled && snap.Directories.IndexingEnabled
		rootMoved := snap.Directories.IndexingEnabled &&
			canonicalRoot(prev.Directories.InputDir) != canonicalRoot(snap.Directories.InputDir)
		if enabledOn || rootMoved {
			h.svc.IndexSvc.RequestScan()
		}
	}

	if h.svc.OutputIndexSvc != nil {
		// The trigger must read the EFFECTIVE live flag, not the submitted
		// snapshot value: a DIRECTORIES_OUTPUT_INDEXING_ENABLED=true pin
		// re-asserts output indexing on the live config above even when this
		// save submits output_indexing_enabled:false. Comparing against the
		// snapshot would read the pin-restored root move as "indexing off"
		// and skip the rescan, leaving the index stale on the new root.
		// An unpinned request that disables indexing still reads false here
		// (the pin is absent), so it schedules nothing, unchanged.
		effective := live.Directories.OutputIndexingEnabled
		enabledOn := !prev.Directories.OutputIndexingEnabled && effective
		rootMoved := effective &&
			canonicalRoot(prev.Directories.OutputDir) != canonicalRoot(live.Directories.OutputDir)
		if enabledOn || rootMoved {
			h.svc.OutputIndexSvc.RequestScan()
		}
	}

	if h.svc.AsinRegionSvc != nil {
		// A settings enable or live registry change must compare against the
		// last fully applied registry. The durable identity also catches a URL
		// saved while disabled across a service restart.
		enabledOn := !prev.RegionNormalization.Enabled && live.RegionNormalization.Enabled
		registryChanged := live.RegionNormalization.AudnexusBaseURL != prev.RegionNormalization.AudnexusBaseURL
		if enabledOn || (registryChanged && live.RegionNormalization.Enabled) {
			h.svc.AsinRegionSvc.RequestScanForCurrentRegistry()
		}
	}

	// Re-snapshot the m4b-merge version and pair its result with the live
	// binary in the response: a second read here could observe the value
	// stored by an overlapping update.
	m4bMergeVersion := h.svc.Processor.UpdateVersion()

	apiKeySet, apiKeyStatus := audiobookdbKeySnapshot(newAdbClient)
	// A save always builds a new client, so this read reports whether the
	// credential identity changed (a key or endpoint change) against the
	// last GET: the Settings page clears a stale verdict on the signal.
	keyID, keyChanged := h.audiobookdbKeyIdentityChanged(newAdbClient)
	settings := map[string]any{
		"m4b_merge_binary": live.M4bMerge.Binary,
		// Included so the client's draft-vs-saved tracking (the index
		// status row appears only once the preference is saved) reads the
		// saved truth from this response, matching GET's shape.
		"indexing_enabled":                live.Directories.IndexingEnabled,
		"output_indexing_enabled":         live.Directories.OutputIndexingEnabled,
		"region_normalization_enabled":    live.RegionNormalization.Enabled,
		"audnexus_base_url":               live.RegionNormalization.AudnexusBaseURL,
		"input_dir":                       live.Directories.InputDir,
		"output_dir":                      live.Directories.OutputDir,
		"completed_dir":                   live.Directories.CompletedDir,
		"num_cpus":                        live.Processing.NumCPUs,
		"output_scheme":                   live.Processing.PathFormat,
		"region":                          live.Processing.Region,
		"audiobookdb_base_url":            live.APIKey.BaseURL,
		"audiobookdb_api_key_set":         apiKeySet,
		"audiobookdb_api_key_env_managed": h.svc.Config.APIKeyEnvManaged(),
		"audiobookdb_api_key_status":      apiKeyStatus,
		"audiobookdb_api_key_id":          keyID,
		"audiobookdb_api_key_id_changed":  keyChanged,
		"bragibooks_version":              version.Version,
		"m4b_merge_version":               m4bMergeVersion,
		"metadata_fields":                 live.Processing.MetadataFields,
		"metadata_chapters":               live.Processing.MetadataChapters,
		"metadata_upstream_only":          effectiveUpstreamOnly(live.Processing.MetadataUpstreamOnly),
		"metadata_extra_atoms":            live.Processing.MetadataExtraAtoms,
		"file_mode":                       normalizedFileMode(live.Processing.FileMode),
		"cover_resolution":                normalizedCoverResolution(live.Processing.CoverResolution),
		"output_codec":                    normalizedOutputCodec(live.Processing.OutputCodec),
		"output_bitrate_kbps":             live.Processing.OutputBitrateKbps,
		"output_codec_pinned":             outputCodecPinned,
		"output_bitrate_kbps_pinned":      outputBitratePinned,
		// The pin indicator the Settings page reconciles after a save: a
		// page left open across a restart with PROCESSING_COVER_RESOLUTION
		// set would otherwise keep showing the value it submitted in an
		// enabled selector. GET reports it, so the PUT must too.
		"cover_resolution_pinned":       h.svc.Config.CoverResolutionEnvManaged(),
		"file_mode_pinned":              fileModePinned,
		"metadata_fields_pinned":        fieldsPinned,
		"metadata_chapters_pinned":      chaptersPinned,
		"metadata_upstream_only_pinned": upstreamPinned,
		"metadata_extra_atoms_pinned":   extraPinned,
		// The invalid-profile list must reach the client from the PUT too:
		// an engine-binary swap in this very save re-derives the list
		// (refreshInvalidProfiles above), and the page copies it from the
		// response so the repair list tracks the live engine without a
		// follow-up GET. Empty (not null) when the store is clean,
		// matching GET's shape.
		"invalid_output_profiles": bootInvalidProfileList(),
	}

	writeJSON(w, http.StatusOK, settings)
}

// mergeChangedMap sets sub inside the top-level section of a partial-save
// map, creating the section when absent, and returns it.
func mergeChangedMap(changed map[string]any, top string, sub string, value any) map[string]any {
	section, _ := changed[top].(map[string]any)
	if section == nil {
		section = make(map[string]any)
		changed[top] = section
	}
	section[sub] = value
	return section
}

// changedDottedKeys lists the dotted keys present in a partial-save map.
func changedDottedKeys(changed map[string]any) []string {
	var keys []string
	for top, section := range changed {
		if s, ok := section.(map[string]any); ok {
			for k := range s {
				keys = append(keys, top+"."+k)
			}
		} else {
			keys = append(keys, top)
		}
	}
	return keys
}

// validateAudiobookdbBaseURL enforces the trusted-origin policy for the
// audiobookdb proxy target (finding: SSRF). The policy — https only on
// audiobookdb.org and its subdomains, localhost/http dev targets only
// behind BRAGIBOOKS_ALLOW_LOCAL_ADB — lives in
// audiobookdb.TrustedBaseURL, shared with the client's request-time gate.
func validateAudiobookdbBaseURL(raw string) error {
	_, err := audiobookdb.TrustedBaseURL(raw)
	return err
}

// validateAudnexusBaseURL enforces the shape policy for the audnexus
// registry URL: http/https scheme and a non-empty host. Unlike the
// AudiobookDB proxy target there is no trusted-origin allowlist — audnexus
// is an arbitrary operator URL — so only the scheme and host are checked.
func validateAudnexusBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid audnexus base URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("audnexus base URL must use http or https")
	}
	if u.Host == "" {
		return fmt.Errorf("audnexus base URL must include a host")
	}
	// Reject userinfo: the Settings responses serialize the URL verbatim, so
	// an embedded credential (user:pass@host) would be echoed back to every
	// client. Credentials have no place in an operator registry URL.
	if u.User != nil {
		return fmt.Errorf("audnexus base URL must not include credentials")
	}
	return nil
}

func (h *Handler) freezePinnedFileMode(snap *config.Config) error {
	if !h.svc.Config.FileModeEnvManaged() {
		return nil
	}
	var stored string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(file_mode, 'copy') FROM settings WHERE id = 1`,
	).Scan(&stored)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cannot save while PROCESSING_FILE_MODE is set: the saved file mode is unreadable: %w", err)
	}
	if err == sql.ErrNoRows {
		stored = "copy"
	}
	snap.Processing.FileMode = normalizedFileMode(stored)
	return nil
}

func normalizedFileMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "copy"
	}
	return mode
}

func normalizedOutputCodec(codec string) string {
	return config.NormalizeOutputCodec(codec)
}

// freezePinnedOutputCodec restores the saved output codec when
// PROCESSING_OUTPUT_CODEC pins it, mirroring freezePinnedFileMode: a
// full-row write must not let a re-asserted env pin ride into the durable
// row, so the stored preference is restored before the write.
func (h *Handler) freezePinnedOutputCodec(snap *config.Config) error {
	if !h.svc.Config.OutputCodecEnvManaged() {
		return nil
	}
	var stored string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(output_codec, 'auto') FROM settings WHERE id = 1`,
	).Scan(&stored)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cannot save while PROCESSING_OUTPUT_CODEC is set: the saved output codec is unreadable: %w", err)
	}
	if err == sql.ErrNoRows {
		stored = config.OutputCodecAuto
	}
	snap.Processing.OutputCodec = normalizedOutputCodec(stored)
	return nil
}

// freezePinnedOutputBitrate restores the saved output bitrate when
// PROCESSING_OUTPUT_BITRATE_KBPS pins it, mirroring freezePinnedFileMode:
// a full-row write must not let a re-asserted env pin ride into the durable
// row. A saved NULL restores as no explicit target.
func (h *Handler) freezePinnedOutputBitrate(snap *config.Config) error {
	if !h.svc.Config.OutputBitrateEnvManaged() {
		return nil
	}
	var stored sql.NullInt64
	err := h.svc.DB.QueryRow(
		`SELECT output_bitrate_kbps FROM settings WHERE id = 1`,
	).Scan(&stored)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cannot save while PROCESSING_OUTPUT_BITRATE_KBPS is set: the saved output bitrate is unreadable: %w", err)
	}
	if err == sql.ErrNoRows || !stored.Valid {
		snap.Processing.OutputBitrateKbps = nil
		return nil
	}
	v := int(stored.Int64)
	snap.Processing.OutputBitrateKbps = &v
	return nil
}

// freezePinnedCoverResolution restores the saved cover resolution when
// PROCESSING_COVER_RESOLUTION pins it, mirroring freezePinnedFileMode: a
// full-row write must not let a re-asserted env pin ride into the durable
// row, so the stored preference is restored before the write.
func (h *Handler) freezePinnedCoverResolution(snap *config.Config) error {
	if !h.svc.Config.CoverResolutionEnvManaged() {
		return nil
	}
	var stored string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(cover_resolution, 'original') FROM settings WHERE id = 1`,
	).Scan(&stored)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cannot save while PROCESSING_COVER_RESOLUTION is set: the saved cover resolution is unreadable: %w", err)
	}
	if err == sql.ErrNoRows {
		stored = audio.CoverResolutionOriginal
	}
	snap.Processing.CoverResolution = normalizedCoverResolution(stored)
	return nil
}

// freezePinnedOutputIndexing restores the saved output-indexing preference
// when the exact DIRECTORIES_OUTPUT_INDEXING_ENABLED=true pin force-enables
// it, mirroring freezePinnedCoverResolution (F1): a full-row write must not
// let the re-asserted pin ride into the durable row. The leak this prevents:
// a saved preference of false, YAML that omits the key, and the pin set —
// a PUT that only changes an unrelated field (e.g. region) would otherwise
// copy the live re-asserted true into the full settings row; after the
// operator removes the pin and restarts, that saved true leaks into the
// settings as if it were a user selection. Only an EXPLICIT output_indexing_enabled
// change in the request (handled by the caller before this freeze) may
// override the saved preference.
func (h *Handler) freezePinnedOutputIndexing(snap *config.Config) error {
	if !h.svc.Config.OutputIndexingEnvManaged() {
		return nil
	}
	var stored int
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(output_indexing_enabled, 0) FROM settings WHERE id = 1`,
	).Scan(&stored)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cannot save while DIRECTORIES_OUTPUT_INDEXING_ENABLED is set: the saved output-indexing preference is unreadable: %w", err)
	}
	if err == sql.ErrNoRows {
		stored = 0
	}
	snap.Directories.OutputIndexingEnabled = stored != 0
	return nil
}

// normalizedCoverResolution renders the EFFECTIVE cover resolution: the empty
// stored value is the documented default ("original"), so GET reports "original"
// for an absent stored value and the UI binds the default option.
func normalizedCoverResolution(resolution string) string {
	resolution = strings.TrimSpace(resolution)
	if resolution == "" {
		return audio.CoverResolutionOriginal
	}
	return resolution
}

// effectiveUpstreamOnly renders the setting's EFFECTIVE boolean: nil (the
// stored default) is ON, so GET reports true for an absent stored value and
// the UI binds a checked box. A present false is OFF.
func effectiveUpstreamOnly(v *bool) bool {
	if v == nil {
		return true
	}
	return *v
}

// freezePinnedMetadata applies the durable-value freeze to a settings copy
// before it is written to ANY full-row store (the form save, the
// external-API state flow, and every DB rollback): after an earlier save,
// the live config carries the re-asserted env values, and letting them ride
// along would leak the pin into the durable stores (env must outrank, never
// overwrite, the settings stores — a pinned operator who later edits an
// unrelated setting would otherwise persist the pin as if it were a user
// selection). The durable file is read, not the live config, because the
// live config is exactly the contaminated copy.
//
// The freeze, per pinned key, writes back the DURABLE value so the env pin
// never rides into a freshly written row. The durable value for a key
// follows the documented startup precedence — the file is primary, the
// settings row is the fallback the file falls back to:
//
//   - file carries a VALID value for the key (present + OK) -> the file is
//     authoritative; freeze its value.
//   - file is SILENT on the key (absent: not present, and absent counts as
//     OK so it is not treated as unreadable) -> the row is where the
//     effective value comes from; freeze the row, so a DB-only selection
//     survives an unrelated save. A MISSING row is not corruption: with
//     nothing stored, the documented default (nil fields / "write"
//     chapters) IS the durable value, and the ordinary first save
//     proceeds.
//   - file carries a MALFORMED value (present, not OK) -> the typed loader
//     discarded it, so the row (the documented DB fallback) is the truth;
//     freeze the row.
//
// Presence is tracked PER KEY: a file that sets only metadata_chapters is
// silent on metadata_fields and vice versa.
//
// Abort conditions (per key, for the pinned keys):
//   - the row read fails (a real query error) -> the fallback is unknown,
//     and writing would replace the durable selection with the default or
//     persist the pin into a fresh row;
//   - the file MANAGES the key (present, MALFORMED value: the typed loader
//     discarded it, so the file said something it will not honor) and no
//     settings row exists -> there is no durable row to fall back to, and
//     a first save would persist the pin (or default-overwrite the file's
//     intent).
//
// A MISSING row with the file SILENT on the key is NOT an abort: with
// nothing stored and no file intent, the documented default IS the durable
// value and the ordinary first save proceeds. A corrupt COLUMN of an
// existing row is not an abort either: the full-row save writes the live
// (default) value for that column, which REPAIRS the row to the documented
// default, while the sibling's valid stored value is preserved.
//
// The upstream-only and extra-atoms pins (u/e) read the row only when the
// row EXISTS (the same per-key presence discipline): a missing row keeps
// the env value, because with nothing stored the ordinary first save
// persists the pin (the documented behavior), and an unreadable u/e column
// of an existing row is the documented default — the row read returns the
// default, never a guess.
func (h *Handler) freezePinnedMetadata(snap *config.Config) error {
	f, c, u, e := h.svc.Config.MetadataEnvManaged()
	if !f && !c && !u && !e {
		return nil
	}
	storedFields, storedChapters, fieldsOK, chaptersOK := h.svc.Config.StoredMetadataSelection()
	storedUpstream, storedExtra, storedExtraPresent, upstreamOK, extraOK := h.svc.Config.StoredMetadataUpstreamExtra()
	fileFieldsPresent, fileChaptersPresent, fileUpstreamPresent, fileExtraPresent := h.svc.Config.StoredMetadataKeyPresent()
	fieldsCorrupt := f && !fieldsOK && fileFieldsPresent
	chaptersCorrupt := c && !chaptersOK && fileChaptersPresent
	upstreamCorrupt := u && !upstreamOK && fileUpstreamPresent
	extraCorrupt := e && !extraOK && fileExtraPresent
	needRow := fieldsCorrupt || chaptersCorrupt || upstreamCorrupt || extraCorrupt ||
		(f && !fileFieldsPresent) || (c && !fileChaptersPresent) ||
		(u && !fileUpstreamPresent) || (e && !fileExtraPresent)
	var rowFields *[]string
	rowChapters := "" // '' = the documented default (write)
	// rowExists tracks whether the settings row exists; false when the
	// row is missing (or was never read because needRow is false). The
	// u/e pin freeze below reads the row only when it exists, so a missing
	// row keeps the env value (the documented first-save behavior: with
	// nothing stored, the ordinary first save persists the pin).
	rowExists := false
	if needRow {
		// The reader returns the VALID sibling column and drops only the
		// corrupt one (a corrupt column falls back to the documented
		// default above), so a corrupt fields column keeps a good
		// chapters value and vice versa. queryOK is false ONLY on a real
		// query failure; a missing row and a corrupt column are both
		// readable states (rowExists is false only when there is no row).
		var fieldsValid, chaptersValid, queryOK bool
		rowFields, rowChapters, fieldsValid, chaptersValid, queryOK = h.storedMetadataRow()
		rowExists = queryOK && (fieldsValid || chaptersValid)
		if !queryOK {
			// The row is the fallback for a pinned key and it cannot be
			// read: writing would replace the durable selection with the
			// default (or persist the pin into a fresh row). Abort
			// instead of guessing.
			return fmt.Errorf("cannot save while a metadata write pin is set: the stored selection is unreadable (settings row query failed); resolve the failure, then retry")
		}
		if !rowExists && (fieldsCorrupt || chaptersCorrupt) {
			// The file manages a pinned key with a value the loader will
			// not honor, and there is no durable row to fall back to: a
			// first save would persist the pin (or default-overwrite the
			// file's intent). Abort before any store write.
			return fmt.Errorf("cannot save while a metadata write pin is set: the stored selection is unreadable (malformed config value and no stored row); resolve the config, then retry")
		}
	}
	if f {
		switch {
		case !fieldsOK || !fileFieldsPresent:
			snap.Processing.MetadataFields = rowFields
		default:
			snap.Processing.MetadataFields = storedFields
		}
	}
	if c {
		switch {
		case !chaptersOK || !fileChaptersPresent:
			snap.Processing.MetadataChapters = rowChapters
		default:
			snap.Processing.MetadataChapters = storedChapters
		}
	}
	if u {
		// Env-pinned key. Precedence mirrors the boot load: a VALID YAML
		// value is authoritative (the file actively manages the key), then
		// the durable row when it exists, then the env value only for a
		// missing row (the documented first-save behavior: with nothing
		// stored and the file silent, the ordinary first save persists the
		// pin).
		switch {
		case storedUpstream != nil && upstreamOK && fileUpstreamPresent:
			snap.Processing.MetadataUpstreamOnly = storedUpstream
		case rowExists:
			snap.Processing.MetadataUpstreamOnly = h.rowUpstreamOnly()
		default:
			if v, present := os.LookupEnv("PROCESSING_METADATA_UPSTREAM_ONLY"); present && v != "" {
				b := strings.TrimSpace(v) == "true"
				snap.Processing.MetadataUpstreamOnly = &b
			}
		}
	}
	if e {
		// Same precedence as the upstream-only key: a valid YAML value
		// first, then the durable row when it exists, the env value only
		// for a missing row. An explicit empty YAML value is the
		// documented preserve default (the PUT accepts and persists it),
		// so it freezes as "" — not as "missing" — and must not fall
		// through to the env pin.
		switch {
		case storedExtraPresent && extraOK:
			snap.Processing.MetadataExtraAtoms = storedExtra
		case rowExists:
			snap.Processing.MetadataExtraAtoms = h.rowExtraAtoms()
		default:
			if v, present := os.LookupEnv("PROCESSING_METADATA_EXTRA_ATOMS"); present && v != "" {
				snap.Processing.MetadataExtraAtoms = strings.TrimSpace(v)
			}
		}
	}
	return nil
}

// rowUpstreamOnly reads the settings row's metadata_upstream_only column
// for the pin freeze: ” (unset) is the documented default (on), "true"/
// "false" are the stored spellings, and a corrupt value keeps the default.
func (h *Handler) rowUpstreamOnly() *bool {
	var col string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(metadata_upstream_only, '') FROM settings WHERE id = 1`,
	).Scan(&col)
	if err != nil {
		b := true
		return &b
	}
	switch col {
	case "true":
		b := true
		return &b
	case "false":
		b := false
		return &b
	default:
		b := true
		return &b
	}
}

// rowExtraAtoms reads the settings row's metadata_extra_atoms column for
// the pin freeze: ” (unset) is the documented default (preserve), and a
// corrupt value keeps the default.
func (h *Handler) rowExtraAtoms() string {
	var col string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(metadata_extra_atoms, '') FROM settings WHERE id = 1`,
	).Scan(&col)
	if err != nil {
		return ""
	}
	if col == "preserve" || col == "clear" {
		return col
	}
	return ""
}

// storedMetadataRow reads the settings row's metadata selection columns
// with PER-COLUMN validity, decoding them the way saveSettingsToDB writes
// them (fields: JSON array text, ” = unset default; chapters: policy
// string, ” = default write). fieldsValid/chaptersValid report that each
// column holds a valid value — an EMPTY column IS valid (the documented
// default for that key) — so a corrupt value in one column does not
// discard a valid value in the other (fields must be a JSON ARRAY — `null`
// unmarshals to a nil slice without error and is corrupt; chapters must be
// a present non-empty value).
// queryOK is false only on a real query failure (it is true for a missing
// row and for a read row); a missing row is a valid empty state — with
// nothing stored the documented default is the durable value, while a
// query failure is corruption and the caller must abort. With a read row,
// a nil fields pointer is the UNSET default; a present empty list is the
// none-selected save.
func (h *Handler) storedMetadataRow() (fields *[]string, chapters string, fieldsValid, chaptersValid bool, queryOK bool) {
	var fieldsCol, chaptersCol string
	err := h.svc.DB.QueryRow(
		`SELECT COALESCE(metadata_fields, ''), COALESCE(metadata_chapters, '') FROM settings WHERE id = 1`,
	).Scan(&fieldsCol, &chaptersCol)
	if err != nil {
		if err != sql.ErrNoRows {
			// A real query failure: not trustworthy, and distinct from a
			// missing row (queryOK true) so the caller can treat it as
			// corruption, not "nothing stored".
			return nil, "", false, false, false
		}
		return nil, "", false, false, true // no row: a valid empty state
	}
	// An EMPTY column is the documented default for that key (fields: no
	// selection saved; chapters: write) — a VALID value, not corruption.
	// Only a PRESENT value that fails to parse is invalid.
	switch {
	case fieldsCol == "":
		fieldsValid = true
	default:
		var f []string
		if jerr := json.Unmarshal([]byte(fieldsCol), &f); jerr == nil && f != nil {
			fields = &f
			fieldsValid = true
		}
	}
	switch {
	case chaptersCol == "":
		chaptersValid = true
	default:
		chapters = chaptersCol
		chaptersValid = true
	}
	return fields, chapters, fieldsValid, chaptersValid, true
}

// saveSettingsToDB persists the config to the settings table in the database.
// Uses INSERT OR REPLACE to handle both initial setup and updates.
// Directory paths are stored in expanded (absolute) form.
func (h *Handler) saveSettingsToDB(cfg *config.Config) error {
	apiEnabled := 0
	if cfg.Server.APIEndpoint.Enabled {
		apiEnabled = 1
	}
	indexingEnabled := 0
	if cfg.Directories.IndexingEnabled {
		indexingEnabled = 1
	}
	outputIndexingEnabled := 0
	if cfg.Directories.OutputIndexingEnabled {
		outputIndexingEnabled = 1
	}
	regionNormalizationEnabled := 0
	if cfg.RegionNormalization.Enabled {
		regionNormalizationEnabled = 1
	}
	audnexusBaseURL := cfg.RegionNormalization.AudnexusBaseURL
	if strings.TrimSpace(audnexusBaseURL) == "" {
		audnexusBaseURL = "https://api.audnex.us"
	}
	// settings update must preserve: the legacy-token one-shot marker, both
	// independent index opt-ins, and metadata/write-policy selections.
	metadataFieldsCol := ""
	if cfg.Processing.MetadataFields != nil {
		if b, err := json.Marshal(*cfg.Processing.MetadataFields); err == nil {
			metadataFieldsCol = string(b)
		}
	}
	metadataChaptersCol := cfg.Processing.MetadataChapters
	if metadataChaptersCol == "" {
		metadataChaptersCol = "write"
	}
	// Upstream-only: '' is the documented default (on — an absent stored
	// value reads as true at every consumer). "true"/"false" are the only
	// stored spellings; a nil config value stores ''.
	metadataUpstreamOnlyCol := ""
	if cfg.Processing.MetadataUpstreamOnly != nil {
		if *cfg.Processing.MetadataUpstreamOnly {
			metadataUpstreamOnlyCol = "true"
		} else {
			metadataUpstreamOnlyCol = "false"
		}
	}
	metadataExtraAtomsCol := cfg.Processing.MetadataExtraAtoms
	if metadataExtraAtomsCol == "" {
		metadataExtraAtomsCol = "preserve"
	}
	fileModeCol := cfg.Processing.FileMode
	if fileModeCol == "" {
		fileModeCol = "copy"
	}
	coverResolutionCol := cfg.Processing.CoverResolution
	if coverResolutionCol == "" {
		coverResolutionCol = audio.CoverResolutionOriginal
	}
	outputCodecCol := normalizedOutputCodec(cfg.Processing.OutputCodec)
	var outputBitrateCol any
	if cfg.Processing.OutputBitrateKbps != nil {
		outputBitrateCol = *cfg.Processing.OutputBitrateKbps
	}
	var legacyMigrated int
	if err := h.svc.DB.QueryRow(
		`SELECT COALESCE(legacy_token_migrated, 0) FROM settings WHERE id = 1`,
	).Scan(&legacyMigrated); err != nil && err != sql.ErrNoRows {
		return err
	}
	var storedAPIKey string
	if h.svc.Config.APIKeyEnvManaged() {
		err := h.svc.DB.QueryRow(`SELECT COALESCE(audiobookdb_api_key, '') FROM settings WHERE id = 1`).Scan(&storedAPIKey)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("read saved AudiobookDB API key: %w", err)
		}
	}
	apiKey := cfg.APIKey.APIKey
	if h.svc.Config.APIKeyEnvManaged() {
		apiKey = storedAPIKey
	}
	_, err := h.svc.DB.Exec(`
		INSERT OR REPLACE INTO settings (id, audiobookdb_api_key, audiobookdb_base_url, m4b_merge_binary, input_dir, output_dir, completed_dir, num_cpus, output_scheme, region, api_enabled, api_key_digest, legacy_token_migrated, indexing_enabled, output_indexing_enabled, region_normalization_enabled, audnexus_base_url, metadata_fields, metadata_chapters, metadata_upstream_only, metadata_extra_atoms, file_mode, cover_resolution, output_codec, output_bitrate_kbps, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'))
	`,
		apiKey,
		cfg.APIKey.BaseURL,
		cfg.M4bMerge.Binary,
		expandTilde(cfg.Directories.InputDir),
		expandTilde(cfg.Directories.OutputDir),
		expandTilde(cfg.Directories.CompletedDir),
		cfg.Processing.NumCPUs,
		cfg.Processing.PathFormat,
		cfg.Processing.Region,
		apiEnabled,
		cfg.Server.APIEndpoint.KeyDigest,
		legacyMigrated,
		indexingEnabled,
		outputIndexingEnabled,
		regionNormalizationEnabled,
		audnexusBaseURL,
		metadataFieldsCol,
		metadataChaptersCol,
		metadataUpstreamOnlyCol,
		metadataExtraAtomsCol,
		fileModeCol,
		coverResolutionCol,
		outputCodecCol,
		outputBitrateCol,
	)
	return err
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

// probeChangedDir checks a submitted directory setting the server must write
// to, but only when it differs from the live (tilde-expanded) value. label
// names the settings field in the returned 400 message. An empty submitted
// value always passes: clearing an optional directory never needs access.
// It returns the probed (trimmed, tilde-expanded) value so the caller
// persists exactly what was validated — the raw request value may carry
// surrounding whitespace the probe stripped.
func probeChangedDir(label, submitted, live string) (string, error) {
	v := expandTilde(strings.TrimSpace(submitted))
	if v == "" || v == live {
		return v, nil
	}
	if err := audio.CheckDirWritable(v); err != nil {
		return "", fmt.Errorf("%s %w", label, err)
	}
	return v, nil
}
