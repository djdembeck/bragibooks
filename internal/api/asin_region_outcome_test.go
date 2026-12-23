package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audnexus"
)

// TestAsinRegionPassWithFailuresPersistsOutcomesAndRegistry pins the
// per-ASIN outcome contract: a completed pass records a durable outcome for
// both normalized and failed ASINs and commits the applied registry URL even
// when rows failed. A restart must skip both outcomes instead of reprobing
// every ASIN, while a manual revalidation still retries them.
func TestAsinRegionPassWithFailuresPersistsOutcomesAndRegistry(t *testing.T) {
	const (
		okASIN   = "B0US000001"
		failASIN = "B0FAIL0001"
	)
	var totalRequests atomic.Int64
	var failedRequests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		asin := strings.TrimPrefix(r.URL.Path, "/books/")
		region := r.URL.Query().Get("region")
		if asin == okASIN && region == "us" {
			_ = json.NewEncoder(w).Encode(audnexus.Book{
				ASIN: okASIN, Title: "Good Book",
				Authors: []audnexus.Author{{Name: "Good Author"}},
				Region:  "us",
			})
			return
		}
		if asin == failASIN {
			failedRequests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "REGION_UNAVAILABLE"}})
	}))
	defer srv.Close()

	svc, db, cm := newAsinRegionTestServiceWithTimeout(t, srv.URL, 0)
	seedSourceASIN(t, db, 1, okASIN)
	seedSourceASIN(t, db, 2, failASIN)

	// First pass: startup triggers a revalidation (empty applied registry).
	runRevalidateOnce(t, svc)

	st := svc.Status().State
	if st.Status != "done" {
		t.Fatalf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 1 || st.Failed != 1 {
		t.Fatalf("counts = normalized %d / failed %d; want 1 / 1", st.Normalized, st.Failed)
	}

	region, usAsin, found := readASINRegion(t, db, okASIN)
	if !found || region != "us" || usAsin != "" {
		t.Fatalf("normalized mapping = (%q, %q), found=%v; want ('us', ''), found", region, usAsin, found)
	}
	if _, _, found := readASINRegion(t, db, failASIN); !found {
		t.Fatalf("%s has no durable asin_region outcome row; want outcome failed", failASIN)
	}
	if outcome := readASINRegionOutcome(t, db, okASIN); outcome != "normalized" {
		t.Errorf("%s outcome = %q; want normalized", okASIN, outcome)
	}
	if outcome := readASINRegionOutcome(t, db, failASIN); outcome != "failed" {
		t.Errorf("%s outcome = %q; want failed", failASIN, outcome)
	}

	var appliedURL string
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read applied registry: %v", err)
	}
	if appliedURL != srv.URL {
		t.Errorf("applied registry after pass with failures = %q; want %q", appliedURL, srv.URL)
	}

	// Restart against the same database. Startup sees the applied registry
	// matching and runs an automatic scan; every ASIN already has a durable
	// outcome, so no registry requests are made.
	restarted := NewAsinRegionService(db, cm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		restarted.Run(ctx)
		close(done)
	}()

	beforeRestart := totalRequests.Load()
	previous := restarted.Status().State.Generation
	restarted.RequestScanForCurrentRegistry()
	st = waitForAsinRegionGeneration(t, restarted, previous)
	if st.Status != "done" {
		t.Errorf("post-restart status = %q; want done", st.Status)
	}
	if got := totalRequests.Load() - beforeRestart; got != 0 {
		t.Errorf("post-restart automatic scan made %d registry requests; want 0 (settled normalized and failed rows)", got)
	}

	// A manual revalidation still retries the failed row alongside settled
	// normalized rows.
	previous = st.Generation
	beforeRevalidate := failedRequests.Load()
	restarted.RequestRevalidate()
	st = waitForAsinRegionGeneration(t, restarted, previous)
	cancel()
	<-done
	if st.Status != "done" {
		t.Errorf("manual revalidation status = %q; want done", st.Status)
	}
	if failedRequests.Load() == beforeRevalidate {
		t.Error("manual revalidation did not retry the failed ASIN")
	}
	if outcome := readASINRegionOutcome(t, db, failASIN); outcome != "failed" {
		t.Errorf("%s outcome after retry = %q; want failed", failASIN, outcome)
	}
}

func readASINRegionOutcome(t *testing.T, db *sql.DB, asin string) string {
	t.Helper()
	var outcome string
	if err := db.QueryRow(`SELECT outcome FROM asin_region WHERE asin = ?`, asin).Scan(&outcome); err != nil {
		t.Fatalf("read outcome for %s: %v", asin, err)
	}
	return outcome
}
