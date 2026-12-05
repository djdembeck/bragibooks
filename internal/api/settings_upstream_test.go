package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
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
