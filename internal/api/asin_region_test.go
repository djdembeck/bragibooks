package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/audnexus"
	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
	"github.com/bragibooks/bragibooks/internal/models"
)

// newAsinRegionTestServiceWithTimeout builds an AsinRegionService over a
// migrated temp DB with region normalization enabled and the registry
// pointed at a stub. reqTimeout, when positive, is installed on the audit
// service's request client via WithRequestTimeout so a test can exercise the
// timeout path in milliseconds; zero keeps the production default.
func newAsinRegionTestServiceWithTimeout(t *testing.T, baseURL string, reqTimeout time.Duration) (*AsinRegionService, *sql.DB, *config.ConfigManager) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "asinregion.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cfg := cm.Config()
	cfg.RegionNormalization.Enabled = true
	cfg.RegionNormalization.AudnexusBaseURL = baseURL
	cm.Store(cfg)
	svc := NewAsinRegionService(db, cm)
	if reqTimeout > 0 {
		svc.requestClient = audnexus.NewClient(baseURL).WithRequestTimeout(reqTimeout)
	}
	return svc, db, cm
}

// newAsinRegionTestService builds an AsinRegionService over a migrated temp
// DB with region normalization enabled and the registry pointed at a stub.
func newAsinRegionTestService(t *testing.T, baseURL string) (*AsinRegionService, *sql.DB) {
	t.Helper()
	svc, db, _ := newAsinRegionTestServiceWithTimeout(t, baseURL, 0)
	return svc, db
}

func newRegistryLifecycleDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "registry-lifecycle.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return db
}

func newRegistrySettingsHandler(t *testing.T, db *sql.DB, enabled bool, registryURL string) (*Handler, *AsinRegionService, *config.ConfigManager) {
	t.Helper()
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cfg := cm.Config()
	cfg.RegionNormalization.Enabled = enabled
	cfg.RegionNormalization.AudnexusBaseURL = registryURL
	cm.Store(cfg)
	processor := audio.NewProcessor(cfg.M4bMerge.Binary, cfg.Directories.OutputDir, cfg.Directories.CompletedDir, cfg.Processing.NumCPUs, cfg.Processing.PathFormat, "info", "")
	audiobookDBValue := new(atomic.Value)
	audiobookDBValue.Store(audiobookdb.NewClient(cfg.APIKey.APIKey, cfg.APIKey.BaseURL))
	service := NewAsinRegionService(db, cm)
	h := NewHandler(&Services{
		DB:            db,
		Config:        cm,
		Processor:     processor,
		AudiobookDB:   audiobookDBValue,
		AsinRegionSvc: service,
	})
	return h, service, cm
}

func startAsinRegionWorker(svc *AsinRegionService) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	return cancel, done
}

func waitForAsinRegionGeneration(t *testing.T, svc *AsinRegionService, previous int64) AsinRegionState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status().State
		if st.Generation > previous && st.Status != "queued" && st.Status != "running" {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ASIN region generation did not finish after %d: %+v", previous, svc.Status().State)
	return AsinRegionState{}
}

// seedSourceASIN seeds a book_source_metadata row carrying one present ASIN.
func seedSourceASIN(t *testing.T, db *sql.DB, bookID int64, asin string) {
	t.Helper()
	payload := fmt.Sprintf(
		`{"schema":%d,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"files":[{"file":"x.mp3","duration_seconds":1}],"fields":{"asin":{"values":[%q],"source":"embedded","status":"present"}}}`,
		audio.SourceMetadataSchema,
		asin,
	)
	if _, err := db.Exec(
		`INSERT INTO books (id, title, status) VALUES (?, ?, 'pending')`, bookID, "Book "+asin,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO book_source_metadata (book_id, payload) VALUES (?, ?)`, bookID, payload,
	); err != nil {
		t.Fatalf("seed metadata: %v", err)
	}
}

func readASINRegion(t *testing.T, db *sql.DB, asin string) (region, usAsin string, found bool) {
	t.Helper()
	var r, u string
	err := db.QueryRow(`SELECT region, us_asin FROM asin_region WHERE asin = ?`, asin).Scan(&r, &u)
	if err == sql.ErrNoRows {
		return "", "", false
	}
	if err != nil {
		t.Fatalf("read asin_region: %v", err)
	}
	return r, u, true
}

// runScanOnce runs one synchronous normalization pass and waits for it.
func runScanOnce(t *testing.T, svc *AsinRegionService) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	svc.RequestScan()
	// Wait for the scan to reach a terminal state.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status().State
		if st.Status == "done" || st.Status == "error" || st.Status == "interrupted" {
			cancel()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scan did not reach a terminal state")
}

// runRevalidateOnce runs one synchronous FORCED-REVALIDATION pass and waits
// for it. Preservation tests use this instead of RequestScan: an automatic
// pass skips existing asin_region rows, so a preservation test driven by
// RequestScan would never issue the request it claims to preserve against.
func runRevalidateOnce(t *testing.T, svc *AsinRegionService) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	svc.RequestRevalidate()
	// Wait for the scan to reach a terminal state.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status().State
		if st.Status == "done" || st.Status == "error" || st.Status == "interrupted" {
			cancel()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("revalidate did not reach a terminal state")
}

// stubRegistry builds a registry stub keyed by "asin:region" -> response.
// A missing key returns a REGION_UNAVAILABLE 404.
func stubRegistry(t *testing.T, books map[string]*audnexus.Book, searches map[string][]audnexus.SearchResult) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/books/search" {
			q := r.URL.Query().Get("q")
			region := r.URL.Query().Get("region")
			key := q + "|" + region
			if results, ok := searches[key]; ok {
				_ = json.NewEncoder(w).Encode(results)
				return
			}
			_ = json.NewEncoder(w).Encode([]audnexus.SearchResult{})
			return
		}
		// /books/{asin}
		asin := strings.TrimPrefix(r.URL.Path, "/books/")
		region := r.URL.Query().Get("region")
		key := asin + ":" + region
		if book, ok := books[key]; ok {
			_ = json.NewEncoder(w).Encode(book)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": "REGION_UNAVAILABLE", "message": "not in region"},
		})
	}))
}

// TestAsinRegionScanSettlesJPAndUS verifies the core normalization: a JP ASIN
// row gets region='jp' and its US counterpart's us_asin (only when the
// counterpart carries release evidence); the US ASIN row gets region='us',
// us_asin=”.
func TestAsinRegionScanSettlesJPAndUS(t *testing.T) {
	books := map[string]*audnexus.Book{
		// The JP ASIN resolves in jp.
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"},
		// The US counterpart resolves in us (release evidence).
		"B0US000001:us": {ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"},
		// The US ASIN resolves in us.
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []audnexus.Author{{Name: "Bob"}}, Region: "us"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"}},
	}
	srv := stubRegistry(t, books, searches)
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0JP000001")
	seedSourceASIN(t, db, 2, "B0US000002")

	runScanOnce(t, svc)

	// JP ASIN: region jp, US counterpart recorded.
	region, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("B0JP000001 not settled")
	}
	if region != "jp" {
		t.Errorf("B0JP000001 region = %q; want jp", region)
	}
	if usAsin != "B0US000001" {
		t.Errorf("B0JP000001 us_asin = %q; want B0US000001", usAsin)
	}

	// US ASIN: region us, no counterpart.
	region, usAsin, found = readASINRegion(t, db, "B0US000002")
	if !found {
		t.Fatal("B0US000002 not settled")
	}
	if region != "us" {
		t.Errorf("B0US000002 region = %q; want us", region)
	}
	if usAsin != "" {
		t.Errorf("B0US000002 us_asin = %q; want empty", usAsin)
	}
}

// TestAsinRegionScanLoneHitWithoutReleaseLinkage stores us_asin=” when the
// only title-and-author match lacks release evidence.
func TestAsinRegionScanLoneHitWithoutReleaseLinkage(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"},
		// The US search returns a match, but the candidate's US book record
		// does NOT resolve in us (no release linkage): the search hit is
		// returned but GetBook(us) 404s.
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000009", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"}},
	}
	srv := stubRegistry(t, books, searches)
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0JP000001")

	runScanOnce(t, svc)

	region, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("B0JP000001 not settled")
	}
	if region != "jp" {
		t.Errorf("region = %q; want jp", region)
	}
	if usAsin != "" {
		t.Errorf("us_asin = %q; want empty (lone hit without release linkage)", usAsin)
	}
}

// TestAsinRegionScanTwoMatchingUSASINs stores us_asin=” when two US ASINs
// match title and author (ambiguous).
func TestAsinRegionScanTwoMatchingUSASINs(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {
			{ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"},
			{ASIN: "B0US000002", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"},
		},
	}
	srv := stubRegistry(t, books, searches)
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0JP000001")

	runScanOnce(t, svc)

	_, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("B0JP000001 not settled")
	}
	if usAsin != "" {
		t.Errorf("us_asin = %q; want empty (two matching US ASINs)", usAsin)
	}
}

// TestAsinRegionScanEveryRegionUnavailable stores region=” when every region
// is a definitive miss.
func TestAsinRegionScanEveryRegionUnavailable(t *testing.T) {
	srv := stubRegistry(t, map[string]*audnexus.Book{}, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0NOWHER01")

	runScanOnce(t, svc)

	region, usAsin, found := readASINRegion(t, db, "B0NOWHER01")
	if !found {
		t.Fatal("B0NOWHER01 not settled")
	}
	if region != "" {
		t.Errorf("region = %q; want empty (resolves nowhere)", region)
	}
	if usAsin != "" {
		t.Errorf("us_asin = %q; want empty", usAsin)
	}
}

// TestAsinRegionScanInconclusiveRegionPreservesRow verifies a 200 with a
// missing/mismatched region field is inconclusive: the row is preserved and
// the ASIN is failed (not settled).
func TestAsinRegionScanInconclusiveRegionPreservesRow(t *testing.T) {
	// A pre-existing known-good row must be preserved.
	books := map[string]*audnexus.Book{
		// The US probe returns a 200 but with a MISSING region field.
		"B0JP000001:us": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: ""},
	}
	srv := stubRegistry(t, books, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a known-good row.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Revalidate: an automatic pass would SKIP this settled row and never
	// issue the inconclusive-region request, so the preservation would pass
	// vacuously.
	runRevalidateOnce(t, svc)

	region, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("row missing")
	}
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("row = (%q, %q); want the preserved known-good ('jp', 'B0USKNOWN')", region, usAsin)
	}
	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 0 {
		t.Errorf("normalized = %d; want 0 (inconclusive region did not settle the ASIN)", st.Normalized)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1 (inconclusive region is a failure)", st.Failed)
	}
	if outcome := readASINRegionOutcome(t, db, "B0JP000001"); outcome != "failed" {
		t.Errorf("outcome = %q; want failed (durable failed outcome)", outcome)
	}
}

// TestAsinRegionScanAutomaticSkipsSettled verifies an automatic pass skips
// settled rows (a new intake does not wait behind a full replay).
func TestAsinRegionScanAutomaticSkipsSettled(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []audnexus.Author{{Name: "Bob"}}, Region: "us"},
	}
	srv := stubRegistry(t, books, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a settled row.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")
	seedSourceASIN(t, db, 2, "B0US000002")

	runScanOnce(t, svc)

	// The settled JP row is untouched (skipped), the unsettled US row is
	// settled.
	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("settled row was re-probed: (%q, %q); want preserved", region, usAsin)
	}
	region, _, found := readASINRegion(t, db, "B0US000002")
	if !found || region != "us" {
		t.Errorf("unsettled US row not settled: found=%v region=%q", found, region)
	}
}

// TestAsinRegionScanManualRefreshRevalidates verifies a manual refresh
// re-probes even settled rows.
func TestAsinRegionScanManualRefreshRevalidates(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []audnexus.Author{{Name: "Bob"}}, Region: "us"},
	}
	srv := stubRegistry(t, books, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a settled row with a stale region.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0US000002', 'stale', 'STALE')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0US000002")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	// Manual refresh: revalidate.
	svc.RequestRevalidate()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status().State
		if st.Status == "done" || st.Status == "error" || st.Status == "interrupted" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	region, usAsin, _ := readASINRegion(t, db, "B0US000002")
	if region != "us" || usAsin != "" {
		t.Errorf("manual refresh did not revalidate: (%q, %q); want ('us', '')", region, usAsin)
	}
}

// TestAsinRegionScanCrashRecovery verifies a persisted running state is
// converted to interrupted on boot.
func TestAsinRegionScanCrashRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crash.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	// Seed a persisted running state.
	if _, err := db.Exec(
		`INSERT INTO asin_region_state (id, status, detail, generation) VALUES (1, 'running', '', 5)`,
	); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))

	svc := NewAsinRegionService(db, cm)
	st := svc.Status().State
	if st.Status != "interrupted" {
		t.Errorf("status = %q; want interrupted (crash recovery)", st.Status)
	}
	if st.Detail != "previous run ended abruptly" {
		t.Errorf("detail = %q; want 'previous run ended abruptly'", st.Detail)
	}
}

// TestAsinRegionScanUSTimeoutDoesNotSettle verifies a US probe that fails
// (non-definitive) does NOT settle the ASIN: the row is preserved and the
// ASIN is marked failed (Failed==1, Normalized==0) while the known-good
// mapping survives. The stall is held until the SHORT injected request
// timeout expires, so the test exercises a real timeout (not a JSON decode
// against the 15s production deadline).
func TestAsinRegionScanUSTimeoutDoesNotSettle(t *testing.T) {
	// The US endpoint stalls past the per-request deadline; a later region
	// would resolve, but the US availability was never established.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		region := r.URL.Query().Get("region")
		if region == "us" {
			// Stall past the per-request deadline. The worker context stays
			// alive for the full stall so the probe observes a real timeout.
			time.Sleep(500 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	// Inject a short per-request timeout so the stall is a timeout, not a
	// 2s decode wait against the 15s production deadline.
	svc, db, _ := newAsinRegionTestServiceWithTimeout(t, srv.URL, 50*time.Millisecond)
	// Pre-seed a known-good row to confirm preservation.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Revalidate: the pre-seeded known-good row would be SKIPPED by an
	// automatic pass, so the timeout would never be exercised. Revalidate
	// re-probes it, and the timed-out US probe must be recorded as failed.
	runRevalidateOnce(t, svc)

	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("US timeout settled the ASIN: (%q, %q); want the preserved row", region, usAsin)
	}
	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 0 {
		t.Errorf("normalized = %d; want 0 (the timeout did not settle the ASIN)", st.Normalized)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1 (the timed-out probe is a failure)", st.Failed)
	}
}

// TestAsinRegionScanEmptySearchIsFailed verifies an empty Search result is
// treated as failed (incomplete evidence), preserving an existing us_asin.
func TestAsinRegionScanEmptySearchIsFailed(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"},
	}
	// No search entry: the stub returns an empty array.
	srv := stubRegistry(t, books, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a known-good us_asin.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Revalidate: an automatic pass would SKIP this settled row and never
	// issue the empty-search request, so the preservation would pass
	// vacuously.
	runRevalidateOnce(t, svc)

	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("empty Search overwrote the row: (%q, %q); want the preserved known-good us_asin", region, usAsin)
	}
	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 0 {
		t.Errorf("normalized = %d; want 0 (empty search did not settle the ASIN)", st.Normalized)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1 (empty search is a failure)", st.Failed)
	}
}

// TestAsinRegionScanNonASINTokenFiltered verifies a non-ASIN token is
// filtered before any request (no registry probe is made for it).
func TestAsinRegionScanNonASINTokenFiltered(t *testing.T) {
	var probed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probed.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Seed a book whose source ASIN field carries a non-ASIN token. The
	// deriveSourceASIN path normalizes to canonical B[A-Z0-9]{9}; a raw
	// non-ASIN token would not be present. Seed a present value that the
	// probe pattern rejects (11 chars) to exercise the filter.
	payload := fmt.Sprintf(`{"schema":%d,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"files":[{"file":"x.mp3","duration_seconds":1}],"fields":{"asin":{"values":["TOOLONGASIN1"],"source":"embedded","status":"present"}}}`, audio.SourceMetadataSchema)
	if _, err := db.Exec(`INSERT INTO books (id, title, status) VALUES (1, 'X', 'pending')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO book_source_metadata (book_id, payload) VALUES (1, ?)`, payload); err != nil {
		t.Fatal(err)
	}

	runScanOnce(t, svc)

	if probed.Load() != 0 {
		t.Errorf("non-ASIN token was probed: %d requests; want 0", probed.Load())
	}
}

// TestAttachASINRegionProjection verifies the evidence projection: a pending
// book whose source ASIN has a stored US variant serves source_asin.us_asin
// and source_asin.region; a book with no stored variant serves the projection
// unchanged (no us_asin key). The enrichment is gated on the live
// region-normalization setting, so this test builds an ENABLED config and
// service — the gate must still serve the stored variant while enabled.
func TestAttachASINRegionProjection(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "proj.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	// Book 1: JP ASIN with a stored US variant.
	seedSourceASIN(t, db, 1, "B0JP000001")
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0US000001')`,
	); err != nil {
		t.Fatal(err)
	}
	// Book 2: US ASIN with no stored variant.
	seedSourceASIN(t, db, 2, "B0US000002")

	// The gate reads the live setting: provide an enabled config and service
	// so enrichment is exercised (the assertion is unchanged).
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cfg := cm.Config()
	cfg.RegionNormalization.Enabled = true
	cm.Store(cfg)
	asinRegionSvc := NewAsinRegionService(db, cm)

	h := &Handler{svc: &Services{DB: db, Config: cm, AsinRegionSvc: asinRegionSvc}}

	// Build a BookWithPeople slice and attach. Element addresses are stable
	// for the caller's slice, so read the results back from the slice.
	books := []models.BookWithPeople{
		{Book: models.Book{ID: 1, Title: "Book1"}},
		{Book: models.Book{ID: 2, Title: "Book2"}},
	}
	h.attachSourceProjections(books)

	// Book 1 serves the stored US variant.
	if books[0].SourceASIN == nil {
		t.Fatal("book1 SourceASIN nil")
	}
	if books[0].SourceASIN.Value != "B0JP000001" {
		t.Errorf("book1 value = %q; want B0JP000001", books[0].SourceASIN.Value)
	}
	if books[0].SourceASIN.USASIN != "B0US000001" {
		t.Errorf("book1 us_asin = %q; want B0US000001", books[0].SourceASIN.USASIN)
	}
	if books[0].SourceASIN.Region != "jp" {
		t.Errorf("book1 region = %q; want jp", books[0].SourceASIN.Region)
	}

	// Book 2 serves the projection unchanged (no us_asin).
	if books[1].SourceASIN == nil {
		t.Fatal("book2 SourceASIN nil")
	}
	if books[1].SourceASIN.USASIN != "" {
		t.Errorf("book2 us_asin = %q; want empty (no stored variant)", books[1].SourceASIN.USASIN)
	}
	if books[1].SourceASIN.Region != "" {
		t.Errorf("book2 region = %q; want empty (no stored variant)", books[1].SourceASIN.Region)
	}
}

// TestAsinRegionScanFailedSearchPreservesExistingUSAsin verifies a failed
// Search (Finding 3) does NOT overwrite an existing known-good us_asin during
// revalidation: the row is preserved and the ASIN is marked failed.
func TestAsinRegionScanFailedSearchPreservesExistingUSAsin(t *testing.T) {
	// The JP ASIN resolves, but the US Search returns a 500 (failed).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/books/search" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// /books/{asin}
		asin := strings.TrimPrefix(r.URL.Path, "/books/")
		region := r.URL.Query().Get("region")
		if asin == "B0JP000001" && region == "jp" {
			_ = json.NewEncoder(w).Encode(audnexus.Book{ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a known-good us_asin.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Manual refresh (revalidate) so the settled row is re-probed.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	svc.RequestRevalidate()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.Status().State
		if st.Status == "done" || st.Status == "error" || st.Status == "interrupted" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	// The known-good us_asin must be preserved (the failed Search did not
	// overwrite it).
	_, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if usAsin != "B0USKNOWN" {
		t.Errorf("us_asin = %q; want the preserved B0USKNOWN (failed Search must not overwrite)", usAsin)
	}
}

// TestAsinRegionScanTitleOnlyHitRejected verifies a title-only hit (no author
// match, Finding 5) is NOT stored as the counterpart when the source carries
// no author: a unique US result with the same title but a different author is
// rejected.
func TestAsinRegionScanTitleOnlyHitRejected(t *testing.T) {
	books := map[string]*audnexus.Book{
		// Source has NO authors.
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{}, Region: "jp"},
		"B0US000001:us": {ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Different Author"}}, Region: "us"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Different Author"}}, Region: "us"}},
	}
	srv := stubRegistry(t, books, searches)
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0JP000001")

	runScanOnce(t, svc)

	// The JP row settles with region jp but NO counterpart (author mismatch).
	region, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("B0JP000001 not settled")
	}
	if region != "jp" {
		t.Errorf("region = %q; want jp", region)
	}
	if usAsin != "" {
		t.Errorf("us_asin = %q; want empty (title-only hit with different author rejected)", usAsin)
	}
}

// TestAsinRegionStoredMappingDisabledFallsBack pins the core disable fix:
// stored-mapping consumers must be gated on the LIVE Enabled() setting. The
// stored mappings are kept for a re-enable, so with the feature disabled the
// pending list must serve the source-ASIN projection (no us_asin/region) and
// the Match-evidence lookup must report no stored US variant — even though a
// stored us_asin exists.
func TestAsinRegionStoredMappingDisabledFallsBack(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "disabled.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	// Seed a book whose source ASIN has a STORED us_asin variant.
	seedSourceASIN(t, db, 1, "B0JP000001")
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0US000001')`,
	); err != nil {
		t.Fatal(err)
	}

	// Build the Handler with region normalization DISABLED. The stored row
	// must NOT be served: consumers fall back to source-ASIN behavior.
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cfg := cm.Config()
	cfg.RegionNormalization.Enabled = false
	cm.Store(cfg)
	asinRegionSvc := NewAsinRegionService(db, cm)
	h := &Handler{svc: &Services{DB: db, Config: cm, AsinRegionSvc: asinRegionSvc}}

	// attachSourceProjections (the pending list consumer): the stored variant
	// must not be served.
	books := []models.BookWithPeople{
		{Book: models.Book{ID: 1, Title: "Book1"}},
	}
	h.attachSourceProjections(books)
	if books[0].SourceASIN == nil {
		t.Fatal("SourceASIN nil")
	}
	if books[0].SourceASIN.Value != "B0JP000001" {
		t.Errorf("value = %q; want B0JP000001", books[0].SourceASIN.Value)
	}
	if books[0].SourceASIN.USASIN != "" {
		t.Errorf("us_asin = %q; want empty (disabled must fall back to source ASIN)", books[0].SourceASIN.USASIN)
	}
	if books[0].SourceASIN.Region != "" {
		t.Errorf("region = %q; want empty (disabled must fall back to source ASIN)", books[0].SourceASIN.Region)
	}

	// lookupUSVariant (the Match-evidence consumer): the stored variant must
	// not be reported.
	snap := &audio.SourceMetadata{
		Schema:      audio.SourceMetadataSchema,
		SourceKind:  "file",
		FilesTotal:  1,
		FilesProbed: 1,
		Fields: map[string]audio.SourceField{
			audio.FieldASIN: {Values: []string{"B0JP000001"}, Source: audio.SourceEmbedded, Status: audio.StatusPresent},
		},
	}
	if got := h.lookupUSVariant(snap); got != "" {
		t.Errorf("lookupUSVariant = %q; want empty (disabled must fall back to source ASIN)", got)
	}
}

// TestAsinRegionScanCollectFailurePublishesError pins the collectASINs fix:
// a failed collection query is a real error, and the scan must publish an
// "error" terminal (not "done") for a pass that never saw the library.
func TestAsinRegionScanCollectFailurePublishesError(t *testing.T) {
	books := map[string]*audnexus.Book{}
	searches := map[string][]audnexus.SearchResult{}
	srv := stubRegistry(t, books, searches)
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Corrupt the collection path: the source_index query must fail.
	if _, err := db.Exec(`DROP TABLE source_index`); err != nil {
		t.Fatal(err)
	}

	runScanOnce(t, svc)

	st := svc.Status().State
	if st.Status != "error" {
		t.Errorf("terminal status = %q; want error (collection failure must not publish done)", st.Status)
	}
	if !strings.Contains(st.Detail, "collect ASINs") {
		t.Errorf("detail = %q; want it to mention collect ASINs", st.Detail)
	}
}

// TestAsinRegionCounterpartLookupFailurePreservesUSAsin pins the
// release-evidence lookup failure branch: when the candidate's US book record
// cannot be resolved with a NON-definitive error (a 5xx), the ASIN is failed
// and any known-good us_asin is preserved — the candidate is NOT stored and
// the stored mapping is not overwritten with "".
func TestAsinRegionCounterpartLookupFailurePreservesUSAsin(t *testing.T) {
	// The JP ASIN resolves, the US Search yields a unique title+author match
	// with a valid ASIN, but the candidate's US GetBook returns a 5xx
	// (non-definitive): the release-evidence lookup fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/books/search" {
			q := r.URL.Query().Get("q")
			if q == "Wonderland" {
				_ = json.NewEncoder(w).Encode([]audnexus.SearchResult{
					{ASIN: "B0US000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "us"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]audnexus.SearchResult{})
			return
		}
		asin := strings.TrimPrefix(r.URL.Path, "/books/")
		region := r.URL.Query().Get("region")
		if asin == "B0JP000001" && region == "jp" {
			_ = json.NewEncoder(w).Encode(audnexus.Book{ASIN: "B0JP000001", Title: "Wonderland", Authors: []audnexus.Author{{Name: "Alice"}}, Region: "jp"})
			return
		}
		if asin == "B0US000001" {
			// Non-definitive failure on the release-evidence lookup.
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a known-good us_asin.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	// Revalidate so the settled row is re-probed.
	runRevalidateOnce(t, svc)

	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("row = (%q, %q); want the preserved known-good ('jp', 'B0USKNOWN')", region, usAsin)
	}
	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Normalized != 0 {
		t.Errorf("normalized = %d; want 0 (release-evidence lookup failure is a failure)", st.Normalized)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1 (release-evidence lookup failure is a failure)", st.Failed)
	}
}

// TestAsinRegionUpsertFailureCountsASINFailed pins the upsert-error fix: a
// failed asin_region write must count the ASIN as failed and leave the row
// unsettled (still eligible for a later scan), not silently settle it.
func TestAsinRegionUpsertFailureCountsASINFailed(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []audnexus.Author{{Name: "Bob"}}, Region: "us"},
	}
	srv := stubRegistry(t, books, map[string][]audnexus.SearchResult{})
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	seedSourceASIN(t, db, 1, "B0US000002")

	// Inject a trigger that aborts the asin_region write, so the upsert fails.
	if _, err := db.Exec(
		`CREATE TRIGGER abort_asin_region BEFORE INSERT ON asin_region BEGIN SELECT RAISE(ABORT, 'injected'); END`,
	); err != nil {
		t.Fatal(err)
	}

	runScanOnce(t, svc)

	st := svc.Status().State
	if st.Status != "done" {
		t.Errorf("terminal status = %q; want done", st.Status)
	}
	if st.Failed != 1 {
		t.Errorf("failed = %d; want 1 (upsert failure counts the ASIN failed)", st.Failed)
	}
	if st.Normalized != 0 {
		t.Errorf("normalized = %d; want 0 (a failed write must not settle the ASIN)", st.Normalized)
	}
	// The row must NOT be settled: it stays eligible for a later scan.
	if _, _, found := readASINRegion(t, db, "B0US000002"); found {
		t.Error("asin_region row was settled despite the upsert failure; want unsettled")
	}
}

// TestAsinRegionScanDisabledMidScanStopsPass pins the per-iteration Enabled()
// check: disabling the feature while a scan is in flight stops the pass
// immediately (the terminal is "interrupted" with detail "disabled") instead
// of letting the loop keep probing and writing. The first request handler
// flips the flag synchronously before responding, so the second iteration
// observes the disabled setting.
func TestAsinRegionScanDisabledMidScanStopsPass(t *testing.T) {
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))

	dbPath := filepath.Join(t.TempDir(), "midscan.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	// The config flip is race-free: the handler NEVER mutates the shared
	// config object. It copies the current config (Config() returns an
	// immutable snapshot that must not be mutated), sets the flag on the copy,
	// and Store()s the copy — an atomic pointer swap. The worker's Enabled()
	// (a Config() read) then observes either the old or the new pointer, never
	// a partially updated struct.
	var firstRequest atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if firstRequest.Swap(true) == false {
			// First request: disable the feature. The per-ASIN loop stops
			// before the second ASIN.
			next := *cm.Config()
			next.RegionNormalization.Enabled = false
			cm.Store(&next)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	cfg := *cm.Config()
	cfg.RegionNormalization.Enabled = true
	cfg.RegionNormalization.AudnexusBaseURL = srv.URL
	cm.Store(&cfg)
	svc := NewAsinRegionService(db, cm)

	// Seed three books so the pass has three ASINs to probe.
	seedSourceASIN(t, db, 1, "B0AAA00001")
	seedSourceASIN(t, db, 2, "B0AAA00002")
	seedSourceASIN(t, db, 3, "B0AAA00003")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	svc.RequestScan()

	// Wait for the terminal state.
	deadline := time.Now().Add(10 * time.Second)
	var st AsinRegionState
	for time.Now().Before(deadline) {
		st = svc.Status().State
		if st.Status == "done" || st.Status == "error" || st.Status == "interrupted" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if st.Status != "interrupted" {
		t.Errorf("terminal status = %q; want interrupted (disabling mid-scan must stop the pass)", st.Status)
	}
	if st.Detail != "disabled" {
		t.Errorf("detail = %q; want 'disabled'", st.Detail)
	}
	// The per-ASIN loop must have stopped after the first ASIN: the remaining
	// ASINs are unsettled (still eligible). The first ASIN legitimately probes
	// all 10 regions (its region miss is definitive), so the request count is
	// not bounded by 1; the disable lands before the SECOND ASIN's first
	// iteration and stops the pass there.
	for _, asin := range []string{"B0AAA00002", "B0AAA00003"} {
		if _, _, found := readASINRegion(t, db, asin); found {
			t.Errorf("%s was settled despite the mid-scan disable; want unsettled", asin)
		}
	}
	// The first ASIN must have been settled (its probe completed before the
	// disable), proving the pass ran and stopped at the right boundary.
	if _, _, found := readASINRegion(t, db, "B0AAA00001"); !found {
		t.Error("B0AAA00001 was not settled; want the pass to have completed the first ASIN")
	}
}

func TestAsinRegionRevalidatesFinalRegistryAfterActivePass(t *testing.T) {
	const asin = "B0US000002"
	book := audnexus.Book{ASIN: asin, Title: "Active Registry Book", Region: "us"}
	bEntered := make(chan struct{}, 1)
	releaseB := make(chan struct{})
	bServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/books/"+asin && r.URL.Query().Get("region") == "us" {
			select {
			case bEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseB:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(book)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "REGION_UNAVAILABLE"}})
	}))
	defer bServer.Close()

	aEntered := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var aRequests atomic.Int32
	aServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/books/"+asin && r.URL.Query().Get("region") == "us" {
			aRequests.Add(1)
			select {
			case aEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseA:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(book)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "REGION_UNAVAILABLE"}})
	}))
	defer aServer.Close()

	db := newRegistryLifecycleDB(t)
	seedSourceASIN(t, db, 1, asin)
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES (?, 'stale', 'B0USSTALE')`, asin,
	); err != nil {
		t.Fatalf("seed settled mapping: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO asin_region_state (id, status, generation, applied_registry_url)
		VALUES (1, 'done', 4, ?)
	`, aServer.URL); err != nil {
		t.Fatalf("seed applied registry A: %v", err)
	}

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cfg := *cm.Config()
	cfg.RegionNormalization.Enabled = true
	cfg.RegionNormalization.AudnexusBaseURL = bServer.URL
	cm.Store(&cfg)
	svc := NewAsinRegionService(db, cm)
	ctx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(workerDone)
	}()
	defer func() {
		cancel()
		<-workerDone
	}()

	initialGeneration := svc.Status().State.Generation
	svc.RequestScanForCurrentRegistry()
	select {
	case <-bEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("registry B revalidation did not reach its blocked request")
	}

	cfg = *cm.Config()
	cfg.RegionNormalization.AudnexusBaseURL = aServer.URL
	cm.Store(&cfg)
	svc.RequestScanForCurrentRegistry()
	close(releaseB)
	select {
	case <-aEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("registry A was not forced after the active B pass")
	}

	var appliedURL string
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read applied marker while A is active: %v", err)
	}
	if appliedURL != bServer.URL {
		t.Errorf("applied registry while A is active = %q, want completed B pass %q", appliedURL, bServer.URL)
	}
	close(releaseA)
	st := waitForAsinRegionGeneration(t, svc, initialGeneration)
	if st.Status != "done" {
		t.Errorf("final status = %q, want done", st.Status)
	}
	if aRequests.Load() == 0 {
		t.Error("registry A received no forced revalidation request")
	}
	appliedURL = ""
	if err := db.QueryRow(`SELECT applied_registry_url FROM asin_region_state WHERE id = 1`).Scan(&appliedURL); err != nil {
		t.Fatalf("read final applied marker: %v", err)
	}
	if appliedURL != aServer.URL {
		t.Errorf("final applied registry = %q, want A %q", appliedURL, aServer.URL)
	}
	region, usAsin, found := readASINRegion(t, db, asin)
	if !found || region != "us" || usAsin != "" {
		t.Errorf("final mapping = (%q, %q), found=%v; want ('us', '')", region, usAsin, found)
	}
}
