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
	"time"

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
	if st.OutstandingFailed != 1 {
		t.Fatalf("outstanding failed = %d; want 1", st.OutstandingFailed)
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
	if st.Failed != 0 || st.OutstandingFailed != 1 {
		t.Errorf("post-restart counts = failed %d / outstanding %d; want 0 / 1", st.Failed, st.OutstandingFailed)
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
	if st.Failed != 1 || st.OutstandingFailed != 1 {
		t.Errorf("manual revalidation counts = failed %d / outstanding %d; want 1 / 1", st.Failed, st.OutstandingFailed)
	}
	if failedRequests.Load() == beforeRevalidate {
		t.Error("manual revalidation did not retry the failed ASIN")
	}
	if outcome := readASINRegionOutcome(t, db, failASIN); outcome != "failed" {
		t.Errorf("%s outcome after retry = %q; want failed", failASIN, outcome)
	}
}

// TestAsinRegionRevalidationWithholdsRegistryOnOutcomeWriteFailure pins the
// checkpoint gate: when a per-ASIN outcome write fails during revalidation,
// the applied registry marker must stay unchanged so a restart retries the
// unsettled row instead of skipping it.
func TestAsinRegionRevalidationWithholdsRegistryOnOutcomeWriteFailure(t *testing.T) {
	const asin = "B0US000009"
	srv := stubRegistry(t, map[string]*audnexus.Book{
		asin + ":us": {ASIN: asin, Title: "Book", Authors: []audnexus.Author{{Name: "Author"}}, Region: "us"},
	}, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, asin)
	if _, err := db.Exec(
		`CREATE TRIGGER abort_asin_region BEFORE INSERT ON asin_region BEGIN SELECT RAISE(ABORT, 'injected'); END`,
	); err != nil {
		t.Fatalf("create abort trigger: %v", err)
	}

	runRevalidateOnce(t, svc)

	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1", st.Failed)
	}
	var appliedURL string
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read applied registry: %v", err)
	}
	if appliedURL != "" {
		t.Errorf("applied registry = %q after failed outcome write; want empty (marker withheld)", appliedURL)
	}
	if _, _, found := readASINRegion(t, db, asin); found {
		t.Error("asin_region row was written despite the aborted trigger")
	}
}

// TestAsinRegionFailedOutcomeWriteHonorsContextCancellation cancels a
// failed-outcome write while SQLite holds a write lock, proving a canceled
// scan cannot persist outcome failed and suppress automatic retry.
func TestAsinRegionFailedOutcomeWriteHonorsContextCancellation(t *testing.T) {
	svc, db := newAsinRegionTestService(t, "http://registry.invalid")
	lockConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("reserve lock connection: %v", err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("acquire write lock: %v", err)
	}
	defer lockConn.ExecContext(context.Background(), `ROLLBACK`)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- svc.markASINRegionFailed(ctx, "B0CANCEL01")
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("markASINRegionFailed returned nil for a canceled pending write")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("markASINRegionFailed did not return promptly after cancellation")
	}
	if _, _, found := readASINRegion(t, db, "B0CANCEL01"); found {
		t.Error("canceled scan persisted outcome failed; want the row unsettled")
	}
}

// TestAsinRegionMappingWriteFailureLeavesRowUnsettled pins the write-error
// distinction: when the normalized mapping write fails, the worker must not
// record a durable failed outcome for that ASIN. The row stays unsettled so an
// automatic scan retries it, and revalidation withholds the registry marker.
func TestAsinRegionMappingWriteFailureLeavesRowUnsettled(t *testing.T) {
	const asin = "B0US000012"
	srv := stubRegistry(t, map[string]*audnexus.Book{
		asin + ":us": {ASIN: asin, Title: "Book", Authors: []audnexus.Author{{Name: "Author"}}, Region: "us"},
	}, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, asin)
	if _, err := db.Exec(
		`CREATE TRIGGER abort_normalized BEFORE INSERT ON asin_region WHEN NEW.outcome = 'normalized' BEGIN SELECT RAISE(ABORT, 'injected'); END`,
	); err != nil {
		t.Fatalf("create abort trigger: %v", err)
	}

	runRevalidateOnce(t, svc)

	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 0 || st.Failed != 1 {
		t.Errorf("counts = normalized %d / failed %d; want 0 / 1", st.Normalized, st.Failed)
	}
	if _, _, found := readASINRegion(t, db, asin); found {
		t.Error("mapping write failure recorded a settled row; want the row unsettled for automatic retry")
	}
	var appliedURL string
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read applied registry: %v", err)
	}
	if appliedURL != "" {
		t.Errorf("applied registry = %q after failed mapping write; want empty (marker withheld)", appliedURL)
	}
}

// TestAsinRegionCompletedScanPrunesStaleFailedOutcomes pins the actionable
// failure count: failed outcomes whose source ASIN is no longer in the library
// cannot be retried by revalidation, so a completed scan clears them.
func TestAsinRegionCompletedScanPrunesStaleFailedOutcomes(t *testing.T) {
	const asin = "B0US000013"
	srv := stubRegistry(t, map[string]*audnexus.Book{
		asin + ":us": {ASIN: asin, Title: "Book", Authors: []audnexus.Author{{Name: "Author"}}, Region: "us"},
	}, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, asin)
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin, outcome) VALUES ('B0GONE0001', '', '', 'failed')`,
	); err != nil {
		t.Fatalf("seed stale failed outcome: %v", err)
	}
	if got := svc.Status().State.OutstandingFailed; got != 1 {
		t.Fatalf("outstanding failed before scan = %d; want 1", got)
	}

	runScanOnce(t, svc)

	if _, _, found := readASINRegion(t, db, "B0GONE0001"); found {
		t.Error("stale failed outcome was not pruned; want removed for an absent source ASIN")
	}
	if got := svc.Status().State.OutstandingFailed; got != 0 {
		t.Errorf("outstanding failed after scan = %d; want 0", got)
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
