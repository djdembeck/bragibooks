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

	"github.com/bragibooks/bragibooks/internal/audnexus"
	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
	"github.com/bragibooks/bragibooks/internal/models"
)

// newAsinRegionTestService builds an AsinRegionService over a migrated temp
// DB with region normalization enabled and the registry pointed at a stub.
func newAsinRegionTestService(t *testing.T, baseURL string) (*AsinRegionService, *sql.DB) {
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
	return NewAsinRegionService(db, cm), db
}

// seedSourceASIN seeds a book_source_metadata row carrying one present ASIN.
func seedSourceASIN(t *testing.T, db *sql.DB, bookID int64, asin string) {
	t.Helper()
	payload := fmt.Sprintf(
		`{"schema":2,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"files":[{"file":"x.mp3","duration_seconds":1}],"fields":{"asin":{"values":[%q],"source":"embedded","status":"present"}}}`,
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
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "jp"},
		// The US counterpart resolves in us (release evidence).
		"B0US000001:us": {ASIN: "B0US000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "us"},
		// The US ASIN resolves in us.
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []string{"Bob"}, Region: "us"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "us"}},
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
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "jp"},
		// The US search returns a match, but the candidate's US book record
		// does NOT resolve in us (no release linkage): the search hit is
		// returned but GetBook(us) 404s.
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000009", Title: "Wonderland", Authors: []string{"Alice"}, Region: "us"}},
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
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "jp"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {
			{ASIN: "B0US000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "us"},
			{ASIN: "B0US000002", Title: "Wonderland", Authors: []string{"Alice"}, Region: "us"},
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
		"B0JP000001:us": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: ""},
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

	runScanOnce(t, svc)

	region, usAsin, found := readASINRegion(t, db, "B0JP000001")
	if !found {
		t.Fatal("row missing")
	}
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("row = (%q, %q); want the preserved known-good ('jp', 'B0USKNOWN')", region, usAsin)
	}
}

// TestAsinRegionScanAutomaticSkipsSettled verifies an automatic pass skips
// settled rows (a new intake does not wait behind a full replay).
func TestAsinRegionScanAutomaticSkipsSettled(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []string{"Bob"}, Region: "us"},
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
		"B0US000002:us": {ASIN: "B0US000002", Title: "Another Book", Authors: []string{"Bob"}, Region: "us"},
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
// (non-definitive) does NOT settle the ASIN: the row is preserved and a
// later region's 200 does not write a new region.
func TestAsinRegionScanUSTimeoutDoesNotSettle(t *testing.T) {
	// The US endpoint stalls (times out); a later region would resolve, but
	// the US availability was never established.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		region := r.URL.Query().Get("region")
		if region == "us" {
			// Stall past the per-request deadline.
			time.Sleep(2 * time.Second)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"REGION_UNAVAILABLE"}}`))
	}))
	defer srv.Close()

	svc, db := newAsinRegionTestService(t, srv.URL)
	// Pre-seed a known-good row to confirm preservation.
	if _, err := db.Exec(
		`INSERT INTO asin_region (asin, region, us_asin) VALUES ('B0JP000001', 'jp', 'B0USKNOWN')`,
	); err != nil {
		t.Fatal(err)
	}
	seedSourceASIN(t, db, 1, "B0JP000001")

	runScanOnce(t, svc)

	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("US timeout settled the ASIN: (%q, %q); want the preserved row", region, usAsin)
	}
}

// TestAsinRegionScanEmptySearchIsFailed verifies an empty Search result is
// treated as failed (incomplete evidence), preserving an existing us_asin.
func TestAsinRegionScanEmptySearchIsFailed(t *testing.T) {
	books := map[string]*audnexus.Book{
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "jp"},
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

	runScanOnce(t, svc)

	region, usAsin, _ := readASINRegion(t, db, "B0JP000001")
	if region != "jp" || usAsin != "B0USKNOWN" {
		t.Errorf("empty Search overwrote the row: (%q, %q); want the preserved known-good us_asin", region, usAsin)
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
	payload := `{"schema":2,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"files":[{"file":"x.mp3","duration_seconds":1}],"fields":{"asin":{"values":["TOOLONGASIN1"],"source":"embedded","status":"present"}}}`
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
// unchanged (no us_asin key).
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

	h := &Handler{svc: &Services{DB: db}}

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
			_ = json.NewEncoder(w).Encode(audnexus.Book{ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{"Alice"}, Region: "jp"})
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
		"B0JP000001:jp": {ASIN: "B0JP000001", Title: "Wonderland", Authors: []string{}, Region: "jp"},
		"B0US000001:us": {ASIN: "B0US000001", Title: "Wonderland", Authors: []string{"Different Author"}, Region: "us"},
	}
	searches := map[string][]audnexus.SearchResult{
		"Wonderland|us": {{ASIN: "B0US000001", Title: "Wonderland", Authors: []string{"Different Author"}, Region: "us"}},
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
