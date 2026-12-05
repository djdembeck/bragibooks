package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestSettingsUpstreamMetadataRoundTripAndValidation(t *testing.T) {
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)
	router := buildSettingsRouter(h)
	put := func(body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var response map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode PUT response: %v (%s)", err, rec.Body.String())
		}
		return rec.Code, response
	}

	code, response := put(`{"metadata_upstream_only":false,"metadata_extra_atoms":"clear"}`)
	if code != 200 || response["metadata_upstream_only"] != false || response["metadata_extra_atoms"] != "clear" {
		t.Fatalf("PUT response status=%d body=%v, want false/clear", code, response)
	}
	var upstream, extra string
	if err := db.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&upstream, &extra); err != nil {
		t.Fatal(err)
	}
	if upstream != "false" || extra != "clear" {
		t.Fatalf("stored settings = %q/%q, want false/clear", upstream, extra)
	}
	code, response = settingsRoundTrip(t, h, "GET", "/api/settings")
	if code != 200 || response["metadata_upstream_only"] != false || response["metadata_extra_atoms"] != "clear" {
		t.Fatalf("GET response status=%d body=%v, want false/clear", code, response)
	}
	code, response = put(`{"metadata_extra_atoms":"bogus"}`)
	if code != 400 || !strings.Contains(fmt.Sprint(response), "bogus") {
		t.Fatalf("invalid extra_atoms status/body = %d %v, want 400 naming bogus", code, response)
	}
}

func TestSettingsUpstreamMetadataEnvironmentPin(t *testing.T) {
	t.Setenv("PROCESSING_METADATA_UPSTREAM_ONLY", "true")
	h := newSettingsTestService(t, newSettingsTestDB(t))
	router := buildSettingsRouter(h)
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"metadata_upstream_only":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("pinned PUT = %d: %s", rec.Code, rec.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode pinned PUT: %v", err)
	}
	if response["metadata_upstream_only"] != true || response["metadata_upstream_only_pinned"] != true {
		t.Fatalf("pinned response = %v, want upstream true and pinned", response)
	}
	var upstream string
	if err := h.svc.DB.QueryRow("SELECT metadata_upstream_only FROM settings WHERE id = 1").Scan(&upstream); err != nil {
		t.Fatal(err)
	}
	if upstream != "true" {
		t.Fatalf("pinned DB upstream value = %q, want true", upstream)
	}
}

// TestSettingsUpstreamPinFreezeKeepsDurableRow pins the pin-freeze
// contract for the upstream-only/extra-atoms env pins: when the durable
// file is SILENT on the key and the settings row exists with a valid
// stored value, an unrelated save must persist the ROW's durable
// preference — never the env pin's value. The env pin drives the live
// config (that is what the pin is for), but a later unpin must recover
// the user's stored preference, not the pinned value. A MISSING row still
// falls through to the env value (the documented first-save behavior:
// with nothing stored, the ordinary first save persists the pin).
func TestSettingsUpstreamPinFreezeKeepsDurableRow(t *testing.T) {
	t.Setenv("PROCESSING_METADATA_UPSTREAM_ONLY", "true")
	t.Setenv("PROCESSING_METADATA_EXTRA_ATOMS", "clear")
	db := newSettingsTestDB(t)
	// A durable row exists with the operator's stored preference:
	// upstream-only OFF and extra atoms preserve.
	if _, err := db.Exec("INSERT INTO settings (id, metadata_upstream_only, metadata_extra_atoms) VALUES (1, 'false', 'preserve')"); err != nil {
		t.Fatalf("seed settings row: %v", err)
	}
	h := newSettingsTestService(t, db)
	router := buildSettingsRouter(h)

	// An unrelated save (region) must not persist the pinned values over
	// the durable row.
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"region":"ca"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unrelated pinned save = %d: %s", rec.Code, rec.Body.String())
	}

	var upstream, extra string
	if err := db.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&upstream, &extra); err != nil {
		t.Fatal(err)
	}
	if upstream != "false" || extra != "preserve" {
		t.Fatalf("stored settings = %q/%q, want the durable row values false/preserve (the pin must not ride into the row)", upstream, extra)
	}
	// The LIVE config still carries the env pins (that is what the pin is
	// for): the freeze only guards the persisted snapshot.
	cfg := h.svc.Config.Config()
	if cfg.Processing.MetadataUpstreamOnly == nil || !*cfg.Processing.MetadataUpstreamOnly {
		t.Fatalf("live upstream_only = %#v, want the env pin true", cfg.Processing.MetadataUpstreamOnly)
	}
	if cfg.Processing.MetadataExtraAtoms != "clear" {
		t.Fatalf("live extra_atoms = %q, want the env pin clear", cfg.Processing.MetadataExtraAtoms)
	}

	// The env value still drives a MISSING row: the documented first save
	// persists the pin (with nothing stored, the env value is the only
	// candidate).
	db2 := newSettingsTestDB(t)
	h2 := newSettingsTestService(t, db2)
	req2 := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"region":"ca"}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	buildSettingsRouter(h2).ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("missing-row pinned save = %d: %s", rec2.Code, rec2.Body.String())
	}
	var up2, ex2 string
	if err := db2.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&up2, &ex2); err != nil {
		t.Fatal(err)
	}
	if up2 != "true" || ex2 != "clear" {
		t.Fatalf("missing-row stored settings = %q/%q, want the env pin true/clear (first save persists the pin)", up2, ex2)
	}
}

// TestSettingsUpstreamPinFreezePrefersYAMLValue pins the pin-freeze
// precedence for a pinned key the FILE actively manages: a valid YAML
// value is authoritative over both the durable row and the env value, so
// an unrelated save persists the YAML preference instead of the env pin.
func TestSettingsUpstreamPinFreezePrefersYAMLValue(t *testing.T) {
	// The env pins DIFFER from the YAML values below, so a freeze that
	// wrote the env value would be visible in the stored row.
	t.Setenv("PROCESSING_METADATA_UPSTREAM_ONLY", "true")
	t.Setenv("PROCESSING_METADATA_EXTRA_ATOMS", "clear")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	// Write the durable config file with the operator's YAML preferences:
	// upstream-only OFF and extra atoms preserve.
	cfgPath := h.svc.Config.ConfigPath()
	if cfgPath == "" {
		t.Fatal("config path empty")
	}
	yaml := "" +
		"processing:\n" +
		"  metadata_upstream_only: false\n" +
		"  metadata_extra_atoms: preserve\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	// An unrelated save (region) must persist the YAML values, not the
	// env pins and not a (missing) row.
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"region":"ca"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	buildSettingsRouter(h).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unrelated pinned save = %d: %s", rec.Code, rec.Body.String())
	}

	var upstream, extra string
	if err := db.QueryRow("SELECT metadata_upstream_only, metadata_extra_atoms FROM settings WHERE id = 1").Scan(&upstream, &extra); err != nil {
		t.Fatal(err)
	}
	if upstream != "false" || extra != "preserve" {
		t.Fatalf("stored settings = %q/%q, want the YAML values false/preserve (a pinned key the file manages freezes from YAML, not the env pin)", upstream, extra)
	}
}

// TestSettingsUpstreamPinFreezeHonorsEmptyYAMLE extra pins the extra-atoms
// precedence: an explicit empty YAML value is the documented preserve
// default, so a clear env pin must NOT ride over it on an unrelated save.
func TestSettingsUpstreamPinFreezeHonorsEmptyYAMLEExtra(t *testing.T) {
	t.Setenv("PROCESSING_METADATA_EXTRA_ATOMS", "clear")
	db := newSettingsTestDB(t)
	h := newSettingsTestService(t, db)

	cfgPath := h.svc.Config.ConfigPath()
	if cfgPath == "" {
		t.Fatal("config path empty")
	}
	// An explicit empty metadata_extra_atoms means preserve.
	yaml := "" +
		"processing:\n" +
		"  metadata_extra_atoms: \"\"\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"region":"ca"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	buildSettingsRouter(h).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unrelated pinned save = %d: %s", rec.Code, rec.Body.String())
	}

	var extra string
	if err := db.QueryRow("SELECT metadata_extra_atoms FROM settings WHERE id = 1").Scan(&extra); err != nil {
		t.Fatal(err)
	}
	if extra != "preserve" {
		t.Fatalf("stored extra_atoms = %q, want preserve (the explicit empty YAML value freezes as the preserve default, not the clear env pin)", extra)
	}
}
