package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
	_ "modernc.org/sqlite"
)

// newIndexTestService builds an IndexService over a migrated temp DB with a
// temp input root. ffprobe is left empty so no subprocess is needed.
func newIndexTestService(t *testing.T, inputDir string) (*IndexService, *config.ConfigManager) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "index.db")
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
	cm.Config().Directories.InputDir = inputDir
	cm.Store(cm.Config())
	return NewIndexService(db, cm, ""), cm
}

// TestIndexServiceGenerationStableAcrossCoalesce fires two rapid refresh
// requests before the scan runs and asserts both observe the same
// generation and the scan completes for it.
func TestIndexServiceGenerationStableAcrossCoalesce(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"a/x", "b/y"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ := newIndexTestService(t, root)
	// No worker: the cap-1 channel never drains, so the first request stays
	// "queued" and the second must coalesce into it (same generation).
	st1 := svc.RequestScan()
	if st1.State.Status != "queued" {
		t.Fatalf("first request status = %s, want queued", st1.State.Status)
	}
	st2 := svc.RequestScan()
	if st2.State.Generation != st1.State.Generation {
		t.Fatalf("coalesced generations differ: %d vs %d", st1.State.Generation, st2.State.Generation)
	}
	if st2.State.Status != "queued" {
		t.Fatalf("coalesced status = %s, want queued", st2.State.Status)
	}

	// With the worker running, that accepted generation must reach a
	// terminal state.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	gen := st1.State.Generation
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := svc.Status()
		if st.State.Generation == gen && st.State.Status == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scan did not finish: %+v", st.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// root/a, root/a/x, root/b, root/b/y = 4 paths.
	if st := svc.Status(); st.State.Entries != 4 {
		t.Errorf("entries = %d, want 4", st.State.Entries)
	}
}

// TestIndexServiceCrashRecovery seeds a persisted non-terminal status (what
// a SIGKILL mid-scan leaves — the token is consumed for a "running" scan,
// the rescan token is still queued for "queued") and asserts a fresh
// service supersedes it: boot marks the dead generation "interrupted",
// and the first RequestScan runs a NEW scan (a higher generation), not a
// coalesce into the dead one.
func TestIndexServiceCrashRecovery(t *testing.T) {
	for _, status := range []string{"running", "queued"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(t.TempDir(), "index.db")
			db, err := dbpkg.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := dbpkg.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(
				`INSERT INTO index_state (id, root, entries, last_run_at, status, detail, generation) VALUES (1, ?, 0, NULL, ?, '', 4)`,
				root, status,
			); err != nil {
				t.Fatal(err)
			}
			cm := config.NewConfigManager()
			cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
			cm.Config().Directories.InputDir = root
			cm.Store(cm.Config())

			// Fresh boot: the dead non-terminal generation must be
			// marked interrupted (not left pollable as non-terminal).
			svc := NewIndexService(db, cm, "")
			if svc.Status().State.Status != "interrupted" {
				t.Fatalf("boot status = %s, want interrupted (crash recovery from %q)", svc.Status().State.Status, status)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go svc.Run(ctx)

			st := svc.RequestScan()
			if st.State.Generation <= 4 {
				t.Fatalf("generation %d not superseding dead generation 4", st.State.Generation)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				cur := svc.Status()
				if cur.State.Status == "done" && cur.State.Generation == st.State.Generation {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("scan after crash recovery did not finish: %+v", cur.State)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// TestIndexServiceTruncatedWalkDoesNotPrune pins the no-prune invariant:
// a walk cut short by the depth cap must not delete rows for paths the
// truncated walk never reached.
func TestIndexServiceTruncatedWalkDoesNotPrune(t *testing.T) {
	root := t.TempDir()
	// "zzz" is protected: indexed by the complete scan, then made UNREACHABLE
	// by the entry cap. The cap trips on len(rows) >= indexMaxEntries and
	// returns SkipAll, so the walk stops before it reaches any lexically
	// later path (zzz sorts after the f-files). The assertion below only
	// has teeth when the protected row is genuinely outside the truncated
	// walked set: with a depth-cap design a shallow sibling is still walked
	// after truncation, so a buggy prune would pass undetected.
	prot := filepath.Join(root, "zzz")
	if err := os.MkdirAll(prot, 0o755); err != nil {
		t.Fatal(err)
	}
	svc, cm := newIndexTestService(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)

	run := func() IndexState {
		st := svc.RequestScan()
		deadline := time.Now().Add(30 * time.Second)
		for {
			cur := svc.Status()
			if cur.State.Generation == st.State.Generation &&
				cur.State.Status != "queued" && cur.State.Status != "running" {
				return cur.State
			}
			if time.Now().After(deadline) {
				t.Fatalf("scan did not finish: %+v", cur.State)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	st := run()
	if st.Status != "done" {
		t.Fatalf("complete scan status = %s, want done", st.Status)
	}
	if st.Entries != 1 {
		t.Fatalf("complete scan entries = %d, want 1", st.Entries)
	}

	// Add indexMaxEntries files that sort BEFORE zzz (f < z): the second
	// scan records all of them, trips the entry cap, and SkipAll stops the
	// walk before zzz is visited — so zzz's row is absent from the
	// (incomplete) walked set a buggy prune would act on.
	for i := 0; i < indexMaxEntries; i++ {
		f := filepath.Join(root, fmt.Sprintf("f%05d", i))
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatalf("seed entry file %d: %v", i, err)
		}
	}
	_ = cm

	st = run()
	if st.Status != "truncated" {
		t.Fatalf("capped scan status = %s, want truncated (%s)", st.Status, st.Detail)
	}
	db := svc.db
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM source_index WHERE path = ?`, prot).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("protected path pruned by truncated walk: %d rows, want 1", n)
	}
}

// TestIndexServiceShutdownQueued pins the shutdown contract for a request
// that is QUEUED (token in the req channel, scan never started) when the
// context cancels: it must end at "interrupted", not stuck (and not at a
// "done" from the worker racing ahead and consuming the token first). The
// request is queued BEFORE Run starts, with an ALREADY-cancelled context:
// the worker's ctx.Done() select arm fires before it can drain the token,
// so the cancellation path is exercised deterministically.
func TestIndexServiceShutdownQueued(t *testing.T) {
	root := t.TempDir()
	svc, _ := newIndexTestService(t, root)

	// Queue the request first: no worker is running, so the token sits
	// unconsumed in the req channel.
	st := svc.RequestScan()
	if st.State.Status != "queued" {
		t.Fatalf("pre-queue status = %s, want queued", st.State.Status)
	}

	// Then start the worker with an already-cancelled context: the only
	// reachable arm is ctx.Done(), so the queued token dies un-consumed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	go svc.Run(ctx)
	svc.Wait()
	if got := svc.Status().State.Generation; got != st.State.Generation {
		t.Fatalf("generation changed after shutdown: %d vs %d", got, st.State.Generation)
	}
	if st := svc.Status(); st.State.Status != "interrupted" {
		t.Fatalf("post-shutdown status = %s, want interrupted (the token was never consumed)", st.State.Status)
	}
	// The persisted row (what a fresh boot's loadState would see) is
	// terminal too.
	var status string
	if err := svc.db.QueryRow(`SELECT status FROM index_state WHERE id = 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "interrupted" {
		t.Fatalf("persisted status = %s, want interrupted", status)
	}
}

// TestIndexServiceShutdownQueuedRescanBothTerminal pins the shutdown
// contract for a mid-scan root change: the running scan's terminal
// regresses the mirror to its OWN generation, leaving the queued rescan
// generation without a terminal. Cancelling while that rescan token is
// still queued must leave BOTH generations terminal — the poller for the
// queued (accepted) generation must never hang on a non-terminal.
func TestIndexServiceShutdownQueuedRescanBothTerminal(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	// A deep-ish tree so the walk outlasts the test's root change.
	for i := range 3000 {
		if err := os.MkdirAll(filepath.Join(root1, "d", fmt.Sprintf("%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root2, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, cm := newIndexTestService(t, root1)
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)

	st1 := svc.RequestScan()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if svc.Status().State.Status == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scan did not start: %+v", svc.Status().State)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Root change mid-scan queues exactly one rescan generation.
	cfg := cm.Config()
	cfg.Directories.InputDir = root2
	cm.Store(cfg)
	st2 := svc.RequestScan()
	if st2.State.Generation != st1.State.Generation+1 {
		t.Fatalf("rescan generation = %d, want %d", st2.State.Generation, st1.State.Generation+1)
	}
	// Cancel immediately: the old scan's terminal (or its interruption)
	// regresses the mirror below the rescan's generation while its token
	// is still queued, and Run must interrupt the rescan generation too.
	cancel()
	svc.Wait()

	// The persisted row (what a fresh boot's loadState would see) must be
	// terminal for the HIGHEST accepted generation — non-terminal there
	// means a poller for the rescan's generation hangs until a boot.
	var status string
	var gen int64
	if err := svc.db.QueryRow(`SELECT status, generation FROM index_state WHERE id = 1`).Scan(&status, &gen); err != nil {
		t.Fatal(err)
	}
	if gen != st2.State.Generation {
		t.Fatalf("persisted generation = %d, want the rescan's %d", gen, st2.State.Generation)
	}
	if status != "interrupted" {
		t.Fatalf("persisted status = %s, want interrupted for the rescan generation", status)
	}
	// In-memory mirror: terminal for the rescan generation.
	st := svc.Status().State
	if st.Generation != st2.State.Generation {
		t.Fatalf("final generation = %d, want the rescan's %d", st.Generation, st2.State.Generation)
	}
	switch st.Status {
	case "interrupted", "done", "truncated":
	default:
		t.Fatalf("final status = %s, want a terminal state for the rescan generation", st.Status)
	}
}

// TestIndexHelpersWildcardAndRoot pins likeEscape/indexImmediateChild
// against the containment and pruning paths most likely to regress
// silently: LIKE wildcards in a literal prefix and the filesystem-root
// special case.
func TestIndexHelpersWildcardAndRoot(t *testing.T) {
	sep := string(os.PathSeparator)
	like := []struct {
		in, want string
	}{
		{"/a", "/a"},
		{`a\b`, `a\\b`},
		{`a\b%`, `a\\b\%`},
		{"a%b", `a\%b`},
		{"a_b", `a\_b`},
		{"a_%\\b", `a\_\%\\b`},
	}
	for _, tc := range like {
		if got := likeEscape(tc.in); got != tc.want {
			t.Errorf("likeEscape(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	child := []struct {
		dir, cand string
		want      bool
	}{
		{"/", "/a", true},
		{"/", "/a/b", false},
		{"/a%", "/a%/x", true},
		{"/a%", "/a%x", false},
		{"/a_b", "/a_b/c", true},
		{"/a_b", "/a_b_c/d", false},
		{"/a" + sep + "b", "/a" + sep + "b" + sep + "c", true},
		{"/a" + sep + "b", "/a" + sep + "bc", false},
	}
	for _, tc := range child {
		if got := indexImmediateChild(tc.dir, tc.cand); got != tc.want {
			t.Errorf("indexImmediateChild(%q, %q) = %v, want %v", tc.dir, tc.cand, got, tc.want)
		}
	}
}

// TestRebaseUnderPinsJoinSemantics pins the listIndexedChildren rebases
// (incoming stored prefix, outgoing display paths) against the case raw
// concatenation mangles: a lexical root whose symlink resolves to a
// path that begins exactly one more separator — the degenerate form of
// the "/" target. A stored prefix of "root//book" matches no stored row
// (empty listing, silent filesystem fallback) and a displayed
// "//book" is a mangled double-slash path; filepath.Join semantics
// collapse the separator in both directions.
func TestRebaseUnderPinsJoinSemantics(t *testing.T) {
	cases := []struct {
		p, from, to, want string
	}{
		// Filesystem-root target: the "/" case, directly.
		{"/book", "/", "/mnt/sym", "/mnt/sym/book"},
		{"/mnt/sym/book", "/mnt/sym", "/", "/book"},
		// Nested form: the target begins the lexical root's tail plus one
		// more separator (a "/"-adjacent target at depth).
		{"/mnt/sym", "/base", "/mnt/base", "/mnt/base/mnt/sym"},
		{"/mnt/base/mnt/sym", "/mnt/base", "/base", "/base/mnt/sym"},
		// Normal nested symlink root: no separator doubling already, so
		// the join must be a no-op there.
		{"/link/book", "/link", "/real", "/real/book"},
		{"/real/book", "/real", "/link", "/link/book"},
	}
	for _, tc := range cases {
		if got := rebaseUnder(tc.p, tc.from, tc.to); got != tc.want {
			t.Errorf("rebaseUnder(%q, %q, %q) = %q, want %q", tc.p, tc.from, tc.to, got, tc.want)
		}
	}
}

// TestRequestScanRootChangeQueuedCoalesces pins the generation contract
// when the input root changes while a rescan is queued: the second
// request must coalesce into the accepted generation, not bump a new one
// that no scan will ever terminate (activeRoot must be cleared at every
// terminal state).
func TestRequestScanRootChangeQueuedCoalesces(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	svc, cm := newIndexTestService(t, root1)

	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)

	// Complete a scan on root1, then stop the worker.
	st0 := svc.RequestScan()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := svc.Status()
		if st.State.Generation == st0.State.Generation && st.State.Status == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first scan did not finish: %+v", st.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	svc.Wait()

	// Re-point the root: the rescan request is queued (no worker yet).
	cfg := cm.Config()
	cfg.Directories.InputDir = root2
	cm.Store(cfg)
	st1 := svc.RequestScan()
	if st1.State.Status != "queued" {
		t.Fatalf("root-change request status = %s, want queued", st1.State.Status)
	}
	// A repeated request before the worker consumes must coalesce.
	st2 := svc.RequestScan()
	if st2.State.Generation != st1.State.Generation {
		t.Fatalf("second request generation %d != queued generation %d (coalescing broken by stale active root)", st2.State.Generation, st1.State.Generation)
	}
}

// runToTerminal drives a RequestScan to its terminal state (or fails the
// test on timeout), returning the terminal state.
func runToTerminal(t *testing.T, svc *IndexService) IndexState {
	t.Helper()
	st := svc.RequestScan()
	deadline := time.Now().Add(30 * time.Second)
	for {
		cur := svc.Status()
		if cur.State.Generation == st.State.Generation &&
			cur.State.Status != "queued" && cur.State.Status != "running" {
			return cur.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("scan did not finish: %+v", cur.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// mustWalk runs one walk and fails on truncation/cancellation.
func mustWalk(t *testing.T, svc *IndexService, root string) []indexRow {
	t.Helper()
	rows, truncated, _, detail, cancelled := svc.walk(context.Background(), root)
	if truncated || cancelled {
		t.Fatalf("walk truncated=%v cancelled=%v detail=%q", truncated, cancelled, detail)
	}
	return rows
}

// completeSnapPayload is a stored snapshot that sourceMetadataComplete
// accepts, so classify treats the row as stable.
func completeSnapPayload() string {
	return `{"schema":2,"source_kind":"file","files_total":1,"files_probed":1,"degraded":false,"files":[{"file":"x.mp3","duration_seconds":1}],"fields":{"asin":{"values":["B000000000"],"source":"embedded","status":"present"}}}`
}

// storeIndexRow seeds a stored index row with the given signals.
func storeIndexRow(t *testing.T, db *sql.DB, path string, size int64, modtime, payload string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		VALUES (?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		path, filepath.Base(path), "file", size, modtime, payload)
	if err != nil {
		t.Fatalf("seed row %s: %v", path, err)
	}
}

// TestClassifyTerminatesOnVanishedStoredRow pins the cursor fix: a stored
// row that sorts BEFORE a later walked path (with no walked row matching
// it — the row vanished) must be consumed by the merge, not pinned, or the
// loop spins forever on the walked path.
func TestClassifyTerminatesOnVanishedStoredRow(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stored row "dir/a.mp3" is gone from the filesystem; "dir/z.txt"
	// exists. "dir/a.mp3" < "dir/z.txt", so the vanished row sorts before
	// the walked path that would expose a stale cursor.
	storeIndexRow(t, db, filepath.Join(root, "dir", "a.mp3"), 10, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	if err := os.WriteFile(filepath.Join(root, "dir", "z.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	done := make(chan struct{})
	go func() {
		_, extract, _, _ := svc.classify(mustWalk(t, svc, root), root)
		_ = extract
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("classify did not terminate on vanished stored row (stale cursor)")
	}
}

// TestClassifyTerminatesOnVanishedLastStoredRow is the same hazard with the
// vanished row as the LAST stored row.
func TestClassifyTerminatesOnVanishedLastStoredRow(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	// The only stored row is gone; the only walked path sorts after it.
	storeIndexRow(t, db, filepath.Join(root, "a.mp3"), 10, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	if err := os.WriteFile(filepath.Join(root, "z.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	done := make(chan struct{})
	go func() {
		_, _, _, _ = svc.classify(mustWalk(t, svc, root), root)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("classify did not terminate on vanished last stored row (stale cursor)")
	}
}

// TestClassifyDirectoryReextractOnChildChange pins directory snapshot
// invalidation: a folder with a complete snapshot must land in the extract
// set when a new file appears under it (its own mtime is not consulted).
func TestClassifyDirectoryReextractOnChildChange(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "folder")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	// Stored: the folder row (complete snapshot) and its one child file.
	storeIndexRow(t, db, folder, 0, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	child := filepath.Join(folder, "c.mp3")
	storeIndexRow(t, db, child, 10, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	if err := os.WriteFile(child, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Force the folder's on-disk mtime to exactly the stored signal so the
	// test isolates the child-change rule (a real entry-add would bump it).
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(folder, ts, ts)

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// Add a second file under the folder; the folder's stored snapshot no
	// longer covers the subtree, so it must be re-extracted.
	if err := os.WriteFile(filepath.Join(folder, "d.mp3"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Restore the folder mtime to the stored signal again (the add bumped
	// it; the rule under test is the child change, not the mtime bump).
	_ = os.Chtimes(folder, ts, ts)

	_, extract, _, _ := svc.classify(mustWalk(t, svc, root), root)
	found := false
	for _, r := range extract {
		if r.Path == folder {
			found = true
		}
	}
	if !found {
		t.Errorf("folder with changed children not in extract set: %+v", extract)
	}
}

// TestClassifyCountsOnlyNewPaths: the added count is the number of extract
// rows with no stored row from a prior scan. Changed signals and
// re-extractions of existing rows must not count as new — that is what keeps
// the progress banner quiet on a no-op refresh.
func TestClassifyCountsOnlyNewPaths(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	existing := filepath.Join(root, "existing.mp3")
	if err := os.WriteFile(existing, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(existing, ts, ts)
	storeIndexRow(t, db, existing, 10, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// A rewrite of an existing path (new size, new mtime): re-extracted,
	// NOT new.
	if err := os.WriteFile(existing, []byte("01234567890123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(existing, ts.Add(time.Hour), ts.Add(time.Hour))

	// Two genuinely new paths: a directory and a file under it.
	folder := filepath.Join(root, "new folder")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "a.mp3"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	unchanged, extract, added, _ := svc.classify(mustWalk(t, svc, root), root)
	if len(unchanged) != 0 {
		t.Fatalf("unchanged = %+v, want empty (the existing file was rewritten)", unchanged)
	}
	if len(extract) != 3 {
		t.Fatalf("extract = %d paths, want 3 (rewritten file + new dir + new file)", len(extract))
	}
	if added != 2 {
		t.Fatalf("added = %d, want 2 (the rewritten file is not new)", added)
	}
}

// truncatedDirSnapPayload is a stored directory snapshot that hit the
// discovery/probe caps: stable first-N evidence, not self-healing.
func truncatedDirSnapPayload() string {
	return `{"schema":2,"source_kind":"folder","files_total":100,"files_probed":100,"truncated":true,"degraded":false,"files":[],"fields":{}}`
}

// storeDirRow seeds a stored directory index row with the given signals.
func storeDirRow(t *testing.T, db *sql.DB, path string, size int64, modtime, payload string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		VALUES (?, ?, 'dir', ?, ?, ?, datetime('now'), datetime('now'))`,
		path, filepath.Base(path), size, modtime, payload); err != nil {
		t.Fatalf("seed dir row %s: %v", path, err)
	}
}

// TestClassifyStableTruncatedDirUnchanged pins the steady state for dirs
// whose stored snapshot hit the probe caps (box sets with >100 files):
// with unchanged signals and no child events, the dir must stay out of the
// extract set — re-probing ~100 files per dir on every refresh would spend
// the scan budget and the index would never settle. A degraded dir must
// still self-heal (re-extract) on the same signals.
func TestClassifyStableTruncatedDirUnchanged(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "box-set")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(folder, "c.mp3")
	if err := os.WriteFile(child, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(folder, ts, ts) // force BEFORE the stat the signals come from
	info, err := os.Stat(folder)
	if err != nil {
		t.Fatal(err)
	}
	mt := ts.Format("2006-01-02T15:04:05.000000000Z")
	storeDirRow(t, db, folder, info.Size(), mt, truncatedDirSnapPayload())
	cinfo, err := os.Stat(child)
	if err != nil {
		t.Fatal(err)
	}
	cmt := cinfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z")
	storeIndexRow(t, db, child, cinfo.Size(), cmt, completeSnapPayload())

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// Unchanged subtree: the truncated dir must be unchanged.
	unchanged, extract, _, _ := svc.classify(mustWalk(t, svc, root), root)
	inExtract := func(rows []indexRow, p string) bool {
		for _, r := range rows {
			if r.Path == p {
				return true
			}
		}
		return false
	}
	if inExtract(extract, folder) {
		t.Errorf("stable truncated dir re-extracted with unchanged signals: extract=%+v", extract)
	}
	if !inExtract(unchanged, folder) {
		t.Errorf("stable truncated dir not unchanged: unchanged=%+v", unchanged)
	}

	// A degraded stored dir with the same signals must still re-extract:
	// its surviving values are not evidence (self-healing rule).
	if _, err := db.Exec(`UPDATE source_index SET payload = ? WHERE path = ?`,
		`{"schema":2,"source_kind":"folder","files_total":0,"files_probed":0,"degraded":true,"files":[],"fields":{}}`,
		folder); err != nil {
		t.Fatal(err)
	}
	_, extract2, _, _ := svc.classify(mustWalk(t, svc, root), root)
	if !inExtract(extract2, folder) {
		t.Errorf("degraded dir not re-extracted on refresh: extract=%+v", extract2)
	}
}

// TestClassifyTruncatedDirWithFileErrorsReextracts pins the boundary of
// the truncated-dir steady-state exception: a truncated snapshot is
// accepted as stable first-N evidence only when its truncation came from
// a clean discovery/probe cap (every probed file without a per-file
// error). A truncated snapshot that also carries per-file probe errors is
// a partial pass, not a clean cap — its surviving values are partial, so
// the dir must re-extract on the next pass (self-heal), the same rule as
// a degraded dir.
func TestClassifyTruncatedDirWithFileErrorsReextracts(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "box-set")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(folder, "c.mp3")
	if err := os.WriteFile(child, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(folder, ts, ts)
	info, err := os.Stat(folder)
	if err != nil {
		t.Fatal(err)
	}
	mt := ts.Format("2006-01-02T15:04:05.000000000Z")
	cinfo, err := os.Stat(child)
	if err != nil {
		t.Fatal(err)
	}
	cmt := cinfo.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z")
	storeIndexRow(t, db, child, cinfo.Size(), cmt, completeSnapPayload())

	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")
	inExtract := func(rows []indexRow, p string) bool {
		for _, r := range rows {
			if r.Path == p {
				return true
			}
		}
		return false
	}

	// Truncated WITH a per-file probe error: not clean-cap evidence — the
	// dir must be re-extracted.
	storeDirRow(t, db, folder, info.Size(), mt,
		`{"schema":2,"source_kind":"folder","files_total":100,"files_probed":100,"truncated":true,"degraded":false,"files":[{"file":"c.mp3","error":"probe failed"}],"fields":{}}`)
	_, extract, _, _ := svc.classify(mustWalk(t, svc, root), root)
	if !inExtract(extract, folder) {
		t.Fatalf("truncated dir with a per-file file error NOT re-extracted: extract=%+v", extract)
	}

	// The clean cap truncation (no per-file errors) stays stable.
	if _, err := db.Exec(`UPDATE source_index SET payload = ? WHERE path = ?`,
		truncatedDirSnapPayload(), folder); err != nil {
		t.Fatal(err)
	}
	_, extract2, _, _ := svc.classify(mustWalk(t, svc, root), root)
	if inExtract(extract2, folder) {
		t.Errorf("clean cap truncation re-extracted on unchanged signals: extract=%+v", extract2)
	}
}

// TestClassifyNonAudioFileSkipsExtraction pins the non-audio extract gate:
// a non-audio file gets a complete (empty) snapshot and never re-enters the
// extract set on a later refresh.
func TestClassifyNonAudioFileSkipsExtraction(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// First pass: the non-audio file is new, so it is extracted once.
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, extract1, _, _ := svc.classify(mustWalk(t, svc, root), root)
	if len(extract1) != 1 || extract1[0].Path != filepath.Join(root, "notes.txt") {
		t.Fatalf("first pass extract = %+v, want the non-audio file", extract1)
	}
	if extract1[0].Payload == "" {
		t.Fatal("non-audio file must carry a complete (empty) snapshot, not a live probe")
	}

	// Simulate the row landing (upsertAll is not run here: seed the
	// walked signals with the snapshot classify built), then a second
	// refresh: the file must be unchanged (size/modtime match AND
	// complete stored payload), absent from the extract set.
	info, err := os.Stat(extract1[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO source_index (path, name, type, size, modtime, payload, indexed_at, seen_at)
		VALUES (?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		extract1[0].Path, "notes.txt", "file", info.Size(),
		info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		extract1[0].Payload); err != nil {
		t.Fatal(err)
	}
	_, extract2, _, _ := svc.classify(mustWalk(t, svc, root), root)
	for _, r := range extract2 {
		if r.Path == filepath.Join(root, "notes.txt") {
			t.Errorf("non-audio file re-extracted on second refresh: %+v", extract2)
		}
	}
}

// degradedFileSnapPayload is the stored form a non-audio file took under
// the pre-fix binary: ffprobed, failed, degraded — re-extracted on every
// refresh.
func degradedFileSnapPayload() string {
	return `{"schema":2,"source_kind":"unknown","files_total":0,"files_probed":0,"truncated":false,"degraded":true,"duration_seconds":0,"files":[],"fields":{}}`
}

// TestClassifyLegacyDegradedNonAudioSelfHeals pins the self-heal for
// non-audio rows stored degraded by an older binary: on refresh the row
// must re-enter the extract set carrying the complete (empty) snapshot —
// not an empty Payload (which the scan's post-loop would mislabel as a
// budget failure, pinning the row degraded on every pass) — and a second
// refresh must find it unchanged.
func TestClassifyLegacyDegradedNonAudioSelfHeals(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	if err := os.WriteFile(filepath.Join(root, "track.cue"), []byte("FILE"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "track.cue"))
	if err != nil {
		t.Fatal(err)
	}
	storeIndexRow(t, db, filepath.Join(root, "track.cue"), info.Size(),
		info.ModTime().UTC().Format("2006-01-02T15:04:05.000000000Z"), degradedFileSnapPayload())

	_, extract, _, _ := svc.classify(mustWalk(t, svc, root), root)
	var row *indexRow
	for i := range extract {
		if extract[i].Path == filepath.Join(root, "track.cue") {
			row = &extract[i]
			break
		}
	}
	if row == nil {
		t.Fatalf("degraded non-audio file not in extract set: %+v", extract)
	}
	if row.Payload == "" {
		t.Fatal("degraded non-audio file must carry the empty snapshot, not an empty payload")
	}
	var snap audio.SourceMetadata
	if err := json.Unmarshal([]byte(row.Payload), &snap); err != nil {
		t.Fatalf("payload is not a snapshot: %v", err)
	}
	if !snap.Complete() || snap.Degraded {
		t.Errorf("empty snapshot not complete: %+v", snap)
	}

	// Row lands with the empty snapshot: the next refresh is unchanged.
	if _, err := db.Exec(`UPDATE source_index SET payload = ? WHERE path = ?`,
		row.Payload, filepath.Join(root, "track.cue")); err != nil {
		t.Fatal(err)
	}
	_, extract2, _, _ := svc.classify(mustWalk(t, svc, root), root)
	for _, r := range extract2 {
		if r.Path == filepath.Join(root, "track.cue") {
			t.Errorf("non-audio file re-extracted after self-heal: %+v", extract2)
		}
	}
}

// TestIndexServiceRootChangeMidScanStableGeneration pins the generation
// contract for a root change during a running scan: the rescan's generation
// is stable under repeated requests, and the running scan publishes only
// its OWN generation's terminal.
func TestIndexServiceRootChangeMidScanStableGeneration(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root1, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root2, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, cm := newIndexTestService(t, root1)

	// No worker: first request stays queued, second coalesces.
	st1 := svc.RequestScan()
	st2 := svc.RequestScan()
	if st2.State.Generation != st1.State.Generation {
		t.Fatalf("queued generations differ: %d vs %d", st2.State.Generation, st1.State.Generation)
	}
	gen1 := st1.State.Generation

	// Root changes while "queued" (worker not started): the accepted scan
	// has not run yet, so the rescan COALESCES into its generation (the
	// scan reads the root at start and will scan root2) — the generation
	// must stay stable under repeated requests in the window.
	cfg := cm.Config()
	cfg.Directories.InputDir = root2
	cm.Store(cfg)
	st3 := svc.RequestScan()
	if st3.State.Generation != gen1 {
		t.Fatalf("root-change generation = %d, want stable %d (queued scan retargets)", st3.State.Generation, gen1)
	}
	st4 := svc.RequestScan()
	if st4.State.Generation != gen1 {
		t.Fatalf("repeat request generation = %d, want stable %d", st4.State.Generation, gen1)
	}

	// The worker must run ONE scan for generation gen1 and publish its
	// terminal for the NEW root — never a terminal claiming the old root.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	deadline := time.Now().Add(30 * time.Second)
	for {
		cur := svc.Status()
		if cur.State.Status == "done" || cur.State.Status == "truncated" ||
			cur.State.Status == "error" || cur.State.Status == "interrupted" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scan did not finish: %+v", cur.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := svc.Status()
	if st.State.Generation != gen1 {
		t.Fatalf("terminal generation = %d, want %d", st.State.Generation, gen1)
	}
	if st.State.Status != "done" {
		t.Fatalf("terminal status = %s, want done (detail %q)", st.State.Status, st.State.Detail)
	}
	if st.State.Root != canonicalRoot(root2) {
		t.Fatalf("terminal root = %s, want %s", st.State.Root, canonicalRoot(root2))
	}
}

// TestIndexServiceEmptyRootIsError pins the empty-configured-dir guard: a
// missing/empty input dir must end in an "error" terminal naming the
// problem — never a zero-entry scan of the process cwd.
func TestIndexServiceEmptyRootIsError(t *testing.T) {
	svc, _ := newIndexTestService(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != "" {
		t.Fatalf("root = %q, want empty (no authoritative root published)", st.Root)
	}
	var n int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM source_index`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("source_index has %d rows, want 0", n)
	}
}

// TestIndexServiceMissingRootPreservesPriorRoot pins the stat-failure rule:
// when a configured root disappears, the terminal must NOT publish the
// attempted root (the listing guard would serve stale rows for it) — the
// prior indexed root is preserved.
func TestIndexServiceMissingRootPreservesPriorRoot(t *testing.T) {
	root := t.TempDir()
	svc, cm := newIndexTestService(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("initial scan status = %s, want done", st.Status)
	}
	priorRoot := st.Root

	// Re-point at a non-existent directory.
	cfg := cm.Config()
	cfg.Directories.InputDir = filepath.Join(root, "gone")
	cm.Store(cfg)
	st = runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != priorRoot {
		t.Fatalf("root = %q, want prior root %q preserved", st.Root, priorRoot)
	}
}

// TestIndexServiceSymlinkedRootScanned pins symlinked-root resolution: the
// scan must see the target's contents (WalkDir never follows a symlinked
// root) and store the resolved path as the root.
func TestIndexServiceSymlinkedRootScanned(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realRoot, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	svc, _ := newIndexTestService(t, link)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("status = %s, want done (detail %q)", st.Status, st.Detail)
	}
	// The symlinked root itself is not indexed as a directory row; the
	// target's children are (a single directory "a" here).
	if st.Entries != 1 {
		t.Fatalf("entries = %d, want 1 (a)", st.Entries)
	}
	if st.Root != realRoot {
		t.Fatalf("root = %q, want resolved %q", st.Root, realRoot)
	}
}

// TestDeletePrefixRemovesDescendants pins the LIKE-escape order: rows
// UNDER the old root (not just the root path itself) must be deleted,
// including a descendant whose name contains LIKE metacharacters.
func TestDeletePrefixRemovesDescendants(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// Native separators: deletePrefix builds its descendant LIKE pattern
	// with the platform's separator (indexChildPrefix), so the fixture
	// rows must use the same form to be matched (on Windows a "/"-joined
	// row would sit outside the pattern and survive).
	oldRoot := filepath.Join("/data", "old root")
	paths := []string{
		oldRoot,
		filepath.Join(oldRoot, "x.mp3"),
		filepath.Join(oldRoot, "a%b", "c.mp3"), // metacharacters in a descendant name
	}
	for _, p := range paths {
		storeIndexRow(t, db, p, 1, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	}
	if err := svc.deletePrefix(oldRoot, ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM source_index WHERE path = ?`, p).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("row %s survived deletePrefix", p)
		}
	}
}

// TestDeletePrefixKeepPrefixPreservesRootRow pins the predicate grouping:
// the keep exclusion must apply to the path = oldRoot arm too, not only
// the LIKE arm (SQL AND binds tighter than OR). A child→parent root
// switch (switch-back) whose child-root scan was truncated leaves the
// child's root row behind; deletePrefix must keep it — a deleted root row
// is classified unchanged and upsertAll only bumps seen_at, so the
// directory would be absent from the index. The fixtures use native
// separators: deletePrefix builds its descendant LIKE pattern with the
// platform's separator (indexChildPrefix), so "/"-joined rows would sit
// outside the pattern on Windows and survive there.
func TestDeletePrefixKeepPrefixPreservesRootRow(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// Child→parent switch: the old root sits UNDER the keep prefix, so
	// every old-root row is a kept row — including the old root's own
	// row, which only the parenthesized predicate keeps (an ungrouped
	// keep exclusion binds to the LIKE arm alone and deletes it).
	oldRoot := filepath.Join("/data", "books", "favorites")
	keepRoot := filepath.Join("/data", "books")
	kept := []string{
		oldRoot, // the old root's own row: path = oldRoot arm under keep
		filepath.Join(oldRoot, "c.mp3"),
		keepRoot, // the new root's row: path = keepPrefix arm
	}
	for _, p := range kept {
		storeIndexRow(t, db, p, 1, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	}
	if err := svc.deletePrefix(oldRoot, keepRoot); err != nil {
		t.Fatal(err)
	}
	for _, p := range kept {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM source_index WHERE path = ?`, p).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("row %s = %d, want 1 (the keep exclusion must cover the path = oldRoot arm too)", p, n)
		}
	}
}

// TestDeletePrefixKeepPrefixDeletesOutsideKeep pins the selective-deletion
// half of the keep contract: with keepPrefix set, deletePrefix must DELETE
// old-root rows that sit OUTSIDE the keep subtree (including the old root's
// own row and metacharacter descendants) while PRESERVING the rows INSIDE
// it. The child→parent test above keeps every old-root row, so without this
// case a broken keep prefix (never matching, or matching everything) would
// pass both deletion tests.
func TestDeletePrefixKeepPrefixDeletesOutsideKeep(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")

	// Parent→child switch: the keep prefix sits UNDER the old root, so
	// the old root's rows split into a kept subtree and residue. Native
	// separators: deletePrefix builds its LIKE patterns with the
	// platform's separator (indexChildPrefix), so the fixture rows must
	// match that form.
	oldRoot := filepath.Join("/data", "old")
	keepRoot := filepath.Join(oldRoot, "keep")
	kept := []string{
		keepRoot,                         // the keep root's own row: path = keepPrefix arm
		filepath.Join(keepRoot, "k.mp3"), // a kept descendant
	}
	deleted := []string{
		oldRoot, // the old root's own row: NOT under the keep prefix
		filepath.Join(oldRoot, "x.mp3"),
		filepath.Join(oldRoot, "a%b", "c.mp3"), // metacharacters in a descendant name
	}
	for _, p := range append(append([]string{}, kept...), deleted...) {
		storeIndexRow(t, db, p, 1, "2026-01-01T00:00:00.000000000Z", completeSnapPayload())
	}
	if err := svc.deletePrefix(oldRoot, keepRoot); err != nil {
		t.Fatal(err)
	}
	for _, p := range kept {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM source_index WHERE path = ?`, p).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("row %s = %d, want 1 (the keep prefix must preserve rows inside the keep subtree)", p, n)
		}
	}
	for _, p := range deleted {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM source_index WHERE path = ?`, p).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("row %s = %d, want 0 (rows outside the keep prefix must be deleted)", p, n)
		}
	}
}

// TestIndexServiceModtimePrecision pins subsecond change detection: a
// same-size rewrite within the same second must be classified as changed.
func TestIndexServiceModtimePrecision(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.mp3")
	if err := os.WriteFile(path, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ := newIndexTestService(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("initial scan status = %s, want done", st.Status)
	}
	// Same size, rewrite (mtime moves; same second on coarse clocks).
	if err := os.WriteFile(path, []byte("1111111111"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("rescan status = %s, want done", st.Status)
	}
	// The rewritten row must have been re-extracted: with ffprobe empty it
	// lands as a degraded payload — proof it was NOT classified unchanged.
	var payload string
	if err := svc.db.QueryRow(`SELECT payload FROM source_index WHERE path = ?`, path).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var snap audio.SourceMetadata
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		t.Fatalf("payload not json: %v", err)
	}
	if !snap.Degraded {
		t.Fatalf("rewritten row not re-extracted (no degraded payload): %s", payload)
	}
}

// TestIndexServiceRootChangeMidRunningScan pins the in-flight rescan
// contract: a root change while a scan is RUNNING queues exactly one
// rescan generation, stable under repeated requests; the old scan's
// terminal publishes for its OWN generation/root, and the rescan's
// terminal lands for the new root.
func TestIndexServiceRootChangeMidRunningScan(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	// A deep-ish tree so the walk outlasts the test's root change.
	for i := 0; i < 3000; i++ {
		if err := os.MkdirAll(filepath.Join(root1, "d", fmt.Sprintf("%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root2, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, cm := newIndexTestService(t, root1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)

	st1 := svc.RequestScan()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if svc.Status().State.Status == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scan did not start: %+v", svc.Status().State)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Root change while the walk is in flight.
	cfg := cm.Config()
	cfg.Directories.InputDir = root2
	cm.Store(cfg)
	st2 := svc.RequestScan()
	if st2.State.Generation != st1.State.Generation+1 {
		t.Fatalf("rescan generation = %d, want %d", st2.State.Generation, st1.State.Generation+1)
	}
	// Repeated refreshes in the window must coalesce into the rescan.
	for i := 0; i < 5; i++ {
		if st := svc.RequestScan(); st.State.Generation != st2.State.Generation {
			t.Fatalf("repeat %d generation = %d, want stable %d", i, st.State.Generation, st2.State.Generation)
		}
	}
	// The old scan's terminal (its own generation) is transient — the
	// rescan supersedes it at once — so assert the invariant instead: no
	// terminal ever claims the RESCAN's generation for the OLD root (the
	// original bug), and the final terminal is the rescan's, for the new
	// root.
	deadline = time.Now().Add(30 * time.Second)
	oldRoot, newRoot := canonicalRoot(root1), canonicalRoot(root2)
	for {
		st := svc.Status().State
		if (st.Status == "done" || st.Status == "truncated") &&
			st.Generation == st2.State.Generation && st.Root == oldRoot {
			t.Fatalf("old scan published a terminal for the rescan's generation %d with the old root %s", st2.State.Generation, oldRoot)
		}
		if st.Status == "done" && st.Generation == st2.State.Generation && st.Root == newRoot {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rescan terminal not observed: %+v", st)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestIndexServicePersistenceFailureIsTerminal pins the persistence
// contract: an upsert failure must end the scan in "error" WITHOUT
// publishing the attempted root (nothing was stored, so claiming done
// would assert an index the table does not have).
func TestIndexServicePersistenceFailureIsTerminal(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, _ := newIndexTestService(t, root)
	// Deterministic upsert failure: every INSERT into source_index aborts.
	if _, err := svc.db.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON source_index
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != "" {
		t.Fatalf("root = %q, want empty (failed scan must not publish its attempted root)", st.Root)
	}
	var n int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM source_index`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("source_index has %d rows, want 0", n)
	}
}

// TestListIndexedChildrenFallsBackAfterPartialWrite pins the
// partial-upsert listing contract: when a scan's upsertAll fails mid-write
// (bounded batches commit independently, so earlier batches can land while
// a later one fails), the root is retained as authoritative and the table
// is left half-written. The indexed listing must keep serving the
// FILESYSTEM for that root — the half-written table is missing new paths
// and stale evidence — until a clean scan completes on the same root,
// which releases the guard.
func TestListIndexedChildrenFallsBackAfterPartialWrite(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "a.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")
	h := &Handler{svc: &Services{DB: db, Config: cm, IndexSvc: svc}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)

	// Clean scan: the listing serves the index.
	st := runToTerminal(t, svc)
	if st.Status != "done" || st.Root != root {
		t.Fatalf("initial scan status = %s root %q, want done on %s", st.Status, st.Root, root)
	}
	if entries, ok, err := h.listIndexedChildren(root); err != nil || !ok || len(entries) != 1 {
		t.Fatalf("clean listing = ok=%v n=%d err=%v, want ok with d", ok, len(entries), err)
	}

	// Partial write: the next scan commits no rows (the trigger aborts
	// every upsert write), ends in "error", and retains the root — the
	// table keeps the clean scan's rows, i.e. a partially-written state
	// from the failed scan's perspective.
	if _, err := db.Exec(`CREATE TRIGGER fail_upsert AFTER UPDATE ON source_index
		FOR EACH ROW WHEN NEW.path IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	st = runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("failed scan status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != root {
		t.Fatalf("failed scan root = %q, want the retained root %q", st.Root, root)
	}
	if got := svc.writeFailedRootContains(root); !got {
		t.Fatalf("writeFailedRoots missing %q after the failed scan", root)
	}
	// The listing must fall back to the filesystem for the half-written
	// root: no index entries served.
	if entries, ok, err := h.listIndexedChildren(root); err != nil || ok || len(entries) != 0 {
		t.Fatalf("post-failure listing = ok=%v n=%d err=%v, want filesystem fallback (not the index)", ok, len(entries), err)
	}

	// Clean scan on the same root: the table is fully written again and
	// the guard releases.
	if _, err := db.Exec(`DROP TRIGGER fail_upsert`); err != nil {
		t.Fatal(err)
	}
	st = runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("healing scan status = %s, want done", st.Status)
	}
	if got := svc.writeFailedRootContains(root); got {
		t.Fatalf("writeFailedRoots still marks %q after a clean scan on the root", root)
	}
	if entries, ok, err := h.listIndexedChildren(root); err != nil || !ok || len(entries) != 1 {
		t.Fatalf("healed listing = ok=%v n=%d err=%v, want the index served again", ok, len(entries), err)
	}
}

// seedPriorRootScan drives one clean scan to "done" so a prior root is the
// authoritative stored root, then re-points the configured input dir.
func seedPriorRootScan(t *testing.T, svc *IndexService, cm *config.ConfigManager, priorRoot, newRoot string) {
	t.Helper()
	cm.Config().Directories.InputDir = priorRoot
	cm.Store(cm.Config())
	if st := runToTerminal(t, svc); st.Status != "done" {
		t.Fatalf("prior-root scan = %s (detail %q), want done", st.Status, st.Detail)
	}
	cm.Config().Directories.InputDir = newRoot
	cm.Store(cm.Config())
}

// TestIndexServiceDeletePrefixFailureIsTerminal pins the root-change
// persistence contract: when clearing the prior root's rows fails, the
// scan must end in "error" WITHOUT publishing the attempted new root —
// the mixed old/new rows would be served as the index, so the prior
// authoritative root is preserved.
func TestIndexServiceDeletePrefixFailureIsTerminal(t *testing.T) {
	priorRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(priorRoot, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(priorRoot, "d", "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	newRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(newRoot, "n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newRoot, "n", "b.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, cm := newIndexTestService(t, priorRoot)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	seedPriorRootScan(t, svc, cm, priorRoot, newRoot)
	// Deterministic persistence failure: every DELETE from source_index
	// aborts. On this root change the first DELETE the scan issues is
	// deletePrefix's (clearing the prior root's rows); even if the
	// delete had not run, the same trigger fires in pruneVanished, so
	// the contract under test (terminal error, prior root preserved)
	// is the same at either persistence step.
	if _, err := svc.db.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON source_index
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	st := runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("deletePrefix failure: status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != priorRoot {
		t.Fatalf("deletePrefix failure: root = %q, want the prior root %q (a failed root-change must not publish the attempted root)", st.Root, priorRoot)
	}
	var n int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM source_index`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatalf("deletePrefix failure: source_index is empty, want the prior root's rows preserved")
	}
}

// TestIndexServicePruneFailureIsTerminal pins the prune persistence
// contract: when deleting vanished rows fails, the scan must end in
// "error" WITHOUT publishing the attempted root — the vanished rows
// would be served as if still present, so the prior authoritative root
// is preserved.
func TestIndexServicePruneFailureIsTerminal(t *testing.T) {
	priorRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(priorRoot, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keep.txt", "gone.txt"} {
		if err := os.WriteFile(filepath.Join(priorRoot, "d", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ := newIndexTestService(t, priorRoot)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	// Index the full tree, then remove one file: the next scan's walk
	// sees a vanished row, so pruneVanished must delete it.
	if st := runToTerminal(t, svc); st.Status != "done" {
		t.Fatalf("prior-root scan = %s (detail %q), want done", st.Status, st.Detail)
	}
	if err := os.Remove(filepath.Join(priorRoot, "d", "gone.txt")); err != nil {
		t.Fatal(err)
	}
	// Deterministic pruneVanished failure: every DELETE from
	// source_index aborts (upsertAll writes via INSERT ... ON CONFLICT,
	// which is an INSERT, not a DELETE, so it is unaffected).
	if _, err := svc.db.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON source_index
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	st := runToTerminal(t, svc)
	if st.Status != "error" {
		t.Fatalf("status = %s, want error (detail %q)", st.Status, st.Detail)
	}
	if st.Root != priorRoot {
		t.Fatalf("root = %q, want the prior root %q (a failed prune must not publish the attempted root)", st.Root, priorRoot)
	}
	var n int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM source_index`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	// The vanished row must still be present (its delete was aborted).
	if n < 2 {
		t.Fatalf("source_index has %d rows, want >= 2 (the vanished row's delete was aborted)", n)
	}
}

// newIndexHandler builds a Handler wired to the index service's DB and
// config, so handler endpoints (refresh, directories index mode) run
// against a real migrated index.
func newIndexHandler(t *testing.T, svc *IndexService, cm *config.ConfigManager, db *sql.DB) *Handler {
	t.Helper()
	return &Handler{svc: &Services{DB: db, Config: cm, IndexSvc: svc}}
}

// TestRefreshIndexHandler pins the POST /api/index/refresh contract:
// enabled → 202 with the queued status the caller polls (the scan is
// scheduled by the handler, not run inline); disabled → its 400 response.
func TestRefreshIndexHandler(t *testing.T) {
	t.Run("enabled-queues-scan", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(t.TempDir(), "index.db")
		db, err := dbpkg.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := dbpkg.RunMigrations(db); err != nil {
			t.Fatal(err)
		}
		cm := config.NewConfigManager()
		cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		cm.Config().Directories.InputDir = root
		cm.Config().Directories.IndexingEnabled = true
		cm.Store(cm.Config())
		svc := NewIndexService(db, cm, "")
		h := newIndexHandler(t, svc, cm, db)

		rec := httptest.NewRecorder()
		h.RefreshIndex(rec, httptest.NewRequest(http.MethodPost, "/api/index/refresh", nil))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST refresh: status = %d, want 202 (body %s)", rec.Code, rec.Body.String())
		}
		var got IndexStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !got.Enabled {
			t.Fatal("response enabled = false, want true")
		}
		if got.State.Status != "queued" {
			t.Fatalf("state.status = %s, want queued (handler must queue the scan, not run it)", got.State.Status)
		}
		if got.State.Generation != 1 {
			t.Fatalf("state.generation = %d, want 1 (the generation the caller polls)", got.State.Generation)
		}
	})

	t.Run("disabled-refused", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(t.TempDir(), "index.db")
		db, err := dbpkg.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := dbpkg.RunMigrations(db); err != nil {
			t.Fatal(err)
		}
		cm := config.NewConfigManager()
		cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		cm.Config().Directories.InputDir = root
		cm.Config().Directories.IndexingEnabled = false
		cm.Store(cm.Config())
		svc := NewIndexService(db, cm, "")
		h := newIndexHandler(t, svc, cm, db)

		rec := httptest.NewRecorder()
		h.RefreshIndex(rec, httptest.NewRequest(http.MethodPost, "/api/index/refresh", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST refresh (disabled): status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if got["error"] == "" {
			t.Fatalf("disabled response has no error: %s", rec.Body.String())
		}
		if st := svc.Status().State; st.Status != "never" || st.Generation != 0 {
			t.Fatalf("disabled request must not schedule a scan: %+v", st)
		}
	})
}

// TestListDirectoriesIndexMode pins GET /api/directories?index=1: when the
// index is enabled AND the stored rows belong to the current root, the
// listing is served from the index (IndexedDirectoriesResponse: per-entry
// evidence + the index state); when the stored rows are from a PREVIOUS
// root (re-pointed input, rescan not landed), the filesystem fallback
// serves the plain listing — a stale index never masquerades as the
// current directory.
func TestListDirectoriesIndexMode(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"a", "a/x.mp3", "b"} {
		p := filepath.Join(root, sub)
		if sub == "a/x.mp3" {
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = root
	cm.Config().Directories.IndexingEnabled = true
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")
	h := newIndexHandler(t, svc, cm, db)

	// Land a complete scan so the stored index matches the current root.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("scan = %s (detail %q), want done", st.Status, st.Detail)
	}

	t.Run("indexed-response-shape", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(root)+"&index=1", nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET index mode: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["path"] != root {
			t.Fatalf("path = %v, want %s", body["path"], root)
		}
		// Index state is present (the indexed response shape).
		idx, ok := body["index"].(map[string]any)
		if !ok {
			t.Fatalf("response has no index state (not the indexed shape): %s", rec.Body.String())
		}
		if idx["status"] != "done" {
			t.Fatalf("index.status = %v, want done", idx["status"])
		}
		entries, ok := body["entries"].([]any)
		if !ok {
			t.Fatalf("entries = %T, want array", body["entries"])
		}
		// Dirs first, name ascending: a, b, then the file under a is NOT
		// an immediate child of the root.
		if len(entries) != 2 {
			t.Fatalf("entries = %d, want 2 (a, b)", len(entries))
		}
		first, _ := entries[0].(map[string]any)
		if first["name"] != "a" || first["type"] != "dir" {
			t.Fatalf("first entry = %v, want dir a", first)
		}
		// Per-entry evidence is derived from the stored payload.
		ev, ok := first["evidence"].(map[string]any)
		if !ok {
			t.Fatalf("entry a has no evidence: %v", first)
		}
		if ev["title"] == "" {
			t.Fatalf("evidence.title empty: %v", ev)
		}
		// Completed flag: a done book at a's source path marks it, a
		// pending book at b's does not. Age a past the book's created_at
		// (default datetime('now'), second-truncated): a same-second
		// mtime could read as a replacement under the identity check.
		aged := time.Now().Add(-time.Hour)
		for _, p := range []string{filepath.Join(root, "a"), filepath.Join(root, "a", "x.mp3")} {
			if err := os.Chtimes(p, aged, aged); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"DoneA", filepath.Join(root, "a"), "done"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"FreshB", filepath.Join(root, "b"), "pending"); err != nil {
			t.Fatal(err)
		}
		req2 := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(root)+"&index=1", nil)
		rec2 := httptest.NewRecorder()
		h.ListDirectories(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("GET index mode (completed): status = %d, want 200 (body %s)", rec2.Code, rec2.Body.String())
		}
		var body2 map[string]any
		if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
			t.Fatalf("decode: %v", err)
		}
		// The second response must still be the INDEXED shape: a
		// filesystem fallback carries index state too, but its entries
		// carry no evidence. An entry with a stored payload (a, probed
		// to a degraded snapshot) must show evidence.
		entries2, ok := body2["entries"].([]any)
		if !ok {
			t.Fatalf("entries = %T, want array", body2["entries"])
		}
		if len(entries2) != 2 {
			t.Fatalf("entries = %d, want 2 (a, b)", len(entries2))
		}
		entryA, _ := entries2[0].(map[string]any)
		if entryA["name"] != "a" {
			t.Fatalf("first entry = %v, want dir a", entries2[0])
		}
		if _, ok := entryA["evidence"].(map[string]any); !ok {
			t.Fatalf("entry a has no evidence (not the indexed shape): %s", rec2.Body.String())
		}
		// Both entries must carry an EXPLICIT boolean completed flag:
		// a two-value lookup (not `== true`, which an absent field also
		// passes as false) and a bool type assertion.
		completed := map[string]bool{}
		for _, e := range entries2 {
			em, _ := e.(map[string]any)
			name := em["name"].(string)
			v, ok := em["completed"].(bool)
			if !ok {
				t.Fatalf("entry %s: completed is %T, want bool", name, em["completed"])
			}
			if _, dup := completed[name]; dup {
				t.Fatalf("entry %s listed twice", name)
			}
			completed[name] = v
		}
		if v, ok := completed["a"]; !ok || !v {
			t.Fatalf("entry a completed = %v (present = %v), want true", v, ok)
		}
		if v, ok := completed["b"]; !ok || v {
			t.Fatalf("entry b completed = %v (present = %v), want false", v, ok)
		}
	})

	t.Run("root-mismatch-falls-back-to-filesystem", func(t *testing.T) {
		// Re-point the input root: the stored rows belong to the PREVIOUS
		// root, so the index must not answer for the new one.
		newRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(newRoot, "fresh"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := cm.Config()
		cfg.Directories.InputDir = newRoot
		cm.Store(cfg)

		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(newRoot)+"&index=1", nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET fallback: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if _, present := body["index"]; present {
			t.Fatalf("stale-root response carries the index state (the index answered for a root it does not own): %s", rec.Body.String())
		}
		entries, _ := body["entries"].([]any)
		if len(entries) != 1 {
			t.Fatalf("entries = %v, want 1 (fresh, from the filesystem)", entries)
		}
		first, _ := entries[0].(map[string]any)
		if first["name"] != "fresh" {
			t.Fatalf("first entry = %v, want dir fresh (filesystem fallback)", first)
		}
	})
}

// countingFFprobeStub writes an ffprobe stub that reads the input it is
// given and appends a marker derived from the CONTENT it read (not the
// path argument) to logPath, then answers with a valid, complete probe
// document, so callers can count how many times the scanner probed a
// given file. The marker is the file's content: each fixture carries a
// distinct byte string, so the log proves the child read the right file
// through whatever path it was handed. On Linux the scanner hands the
// probe the opened descriptor's /proc/<pid>/fd/<n> path (the
// symlink-confinement fix), so the stub resolves that back to the real
// path before reading it. On darwin/BSD the probe receives /dev/fd/3
// (the inherited descriptor) and reads it directly. A plain pathname is
// read as-is.
func countingFFprobeStub(t *testing.T, logPath string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	script := "#!/bin/bash\nfor last; do :; done\n" +
		"case \"$last\" in /proc/[0-9]*/fd/*)\n" +
		"  pid=${last#/proc/}; pid=${pid%%/*}\n" +
		"  after=${last#*/fd/}; n=${after%%/*}\n" +
		"  rest=${after#*/}; [ \"$rest\" = \"$after\" ] && rest=\"\"\n" +
		"  dir=$(readlink \"/proc/$pid/fd/$n\")\n" +
		"  [ -n \"$rest\" ] && last=\"$dir/$rest\" || last=\"$dir\"\n" +
		"  ;;\nesac\n" +
		"echo \"$(cat \"$last\")\" >> " + logPath + "\n" +
		`echo '{"format":{"duration":"10","tags":{"title":"T"}}, "streams":[]}'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write ffprobe stub: %v", err)
	}
	return path
}

// TestIndexScanProbesEachFileOnce pins the de-dupe: a first scan of a
// tree probes a directory and its audio children with ONE ffprobe pass
// (the folder's), derives the children's file rows from it, and never
// re-probes an unchanged tree on a second scan.
func TestIndexScanProbesEachFileOnce(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "book"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Each audio fixture carries a DISTINCT content marker: the stub
	// logs what it reads, so the log proves the child read each file
	// (through a /proc path, a /dev/fd/3 descriptor, or a plain
	// pathname) exactly once.
	for _, name := range []struct{ name, marker string }{
		{"01.m4b", "marker-a"},
		{"02.m4b", "marker-b"},
	} {
		if err := os.WriteFile(filepath.Join(root, "book", name.name), []byte(name.marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "book", "README.txt"), []byte("readme"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "top.m4b"), []byte("marker-c"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("notes"), 0o644); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "probes.log")
	svc, _ := newIndexTestService(t, root)
	svc.ffprobe = countingFFprobeStub(t, logPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("initial scan status = %s, want done", st.Status)
	}

	// Probes: the book dir's single pass probes each of its audio children
	// ONCE, and top.m4b probes once (its parent is the input root, which
	// has no indexed row, so it cannot derive). Every audio file's CONTENT
	// MARKER appears exactly once in the log — a standalone probe of an
	// already-covered child would show its marker twice. Non-audio files
	// never appear. The markers are read from the input the probe actually
	// opens (a /proc path, a /dev/fd/3 descriptor, or a plain pathname),
	// not from the path argument, so the dedup holds on every platform.
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	probed := strings.Fields(string(data))
	count := map[string]int{}
	for _, m := range probed {
		count[m]++
	}
	if len(probed) != 3 {
		t.Fatalf("probed %d invocations %v, want 3 (one per audio file total)", len(probed), probed)
	}
	for _, m := range []string{"marker-a", "marker-b", "marker-c"} {
		if count[m] != 1 {
			t.Errorf("%s probed %d times, want exactly 1 (all: %v)", m, count[m], probed)
		}
	}

	for _, m := range []string{"readme", "notes"} {
		if count[m] != 0 {
			t.Errorf("%s probed %d times, want 0 (non-audio; all: %v)", m, count[m], probed)
		}
	}

	// The non-audio file keeps the complete EMPTY snapshot (not a
	// degraded "probe failed" row, and nothing probed).
	var readmePayload string
	if err := svc.db.QueryRow(`SELECT payload FROM source_index WHERE path = ?`, filepath.Join(root, "book", "README.txt")).Scan(&readmePayload); err != nil {
		t.Fatal(err)
	}
	var readme audio.SourceMetadata
	if err := json.Unmarshal([]byte(readmePayload), &readme); err != nil {
		t.Fatalf("readme payload not json: %v", err)
	}
	if readme.Degraded || readme.SourceKind != "file" || readme.FilesTotal != 0 || len(readme.Files) != 0 {
		t.Errorf("readme row = %+v, want complete empty file snapshot", readme)
	}

	// A derived audio child is complete and carries the folder pass's
	// per-file duration.
	var child audio.SourceMetadata
	if err := json.Unmarshal([]byte(payloadFor(t, svc.db, filepath.Join(root, "book", "01.m4b"))), &child); err != nil {
		t.Fatalf("child payload not json: %v", err)
	}
	if !sourceMetadataComplete(&child) {
		t.Errorf("derived child not complete: %+v", child)
	}
	if child.DurationSeconds != 10 {
		t.Errorf("derived child duration = %v, want 10", child.DurationSeconds)
	}

	// Second scan: nothing changed, so no path is re-probed.
	st = runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("rescan status = %s, want done", st.Status)
	}
	data, _ = os.ReadFile(logPath)
	if n := len(strings.Fields(string(data))); n != 3 {
		t.Errorf("rescan total probes = %d, want 3 (nothing changed)", n)
	}

	// Incremental ordering: an in-place rewrite of a child (size/mtime
	// change) dirties the parent, and classify's second pass appends the
	// parent AFTER the changed child to the extract set. The extraction
	// loop must sort by path (parent before children) so the child
	// DERIVES from the parent's single pass — exactly ONE probe for the
	// file, not a standalone probe plus the parent's pass.
	if err := os.WriteFile(filepath.Join(root, "book", "01.m4b"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("rewrite rescan status = %s, want done", st.Status)
	}
	data, _ = os.ReadFile(logPath)
	probed = strings.Fields(string(data))
	count = map[string]int{}
	for _, p := range probed {
		count[p]++
	}
	// First scan: 3 probes (book/01 as marker-a, book/02 as marker-b,
	// top as marker-c). Rewrite pass: the rewritten child is covered by
	// its parent's single folder pass, which probes the dir's audio
	// children (01 and 02) — and the child must NOT be probed standalone
	// a second time on top of that. top.m4b and everything else is
	// untouched. The rewrite changes 01.m4b's content, so the two folder
	// passes read it as marker-a (before) and 0123456789 (after): together
	// that is the child probed exactly ONCE per folder pass, never
	// standalone.
	if n := len(probed); n != 5 {
		t.Fatalf("total probes after in-place rewrite = %d (%v), want 5 (one folder pass: 01+02)", n, probed)
	}
	if count["marker-a"]+count["0123456789"] != 2 {
		t.Errorf("rewritten child probed %d times (marker-a=%d, 0123456789=%d), want 2 (one per folder pass; a standalone probe would make it 3)", count["marker-a"]+count["0123456789"], count["marker-a"], count["0123456789"])
	}
	if count["marker-b"] != 2 {
		t.Errorf("unrewritten child probed %d times, want 2 (folder pass re-probes the dir's children)", count["marker-b"])
	}
	if count["marker-c"] != 1 {
		t.Errorf("top.m4b probed %d times, want 1", count["marker-c"])
	}
}

func payloadFor(t *testing.T, db *sql.DB, path string) string {
	t.Helper()
	var payload string
	if err := db.QueryRow(`SELECT payload FROM source_index WHERE path = ?`, path).Scan(&payload); err != nil {
		t.Fatalf("payload for %s: %v", path, err)
	}
	return payload
}

// TestListDirectoriesIndexModeSymlinkedRoot pins the symlinked-root listing
// contract: the stored rows hang off the RESOLVED root, the client
// navigates with the LEXICAL (symlink) root, and the entries must come back
// rebased onto the lexical form — the inverse of the stored-prefix rebase.
// A resolved-form entry path would fail ListDirectories' lexical-root index
// gate on the next navigation and silently fall back to the filesystem.
func TestListDirectoriesIndexModeSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realRoot, "book"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "top.m4b"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := dbpkg.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := dbpkg.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	cm.Config().Directories.InputDir = link
	cm.Config().Directories.IndexingEnabled = true
	cm.Store(cm.Config())
	svc := NewIndexService(db, cm, "")
	h := newIndexHandler(t, svc, cm, db)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	st := runToTerminal(t, svc)
	if st.Status != "done" {
		t.Fatalf("scan = %s (detail %q), want done", st.Status, st.Detail)
	}
	if st.Root != realRoot {
		t.Fatalf("scan root = %q, want resolved %q", st.Root, realRoot)
	}

	t.Run("listing-via-symlink-root-uses-index-with-lexical-paths", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(link)+"&index=1", nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET index mode: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		// Index state is present: the index answered, not the filesystem.
		idx, ok := body["index"].(map[string]any)
		if !ok {
			t.Fatalf("response has no index state (filesystem fallback for a symlinked root): %s", rec.Body.String())
		}
		if idx["status"] != "done" {
			t.Fatalf("index.status = %v, want done", idx["status"])
		}
		entries, ok := body["entries"].([]any)
		if !ok {
			t.Fatalf("entries = %T, want array", body["entries"])
		}
		// Dirs first, name ascending: book (dir), top.m4b (file).
		if len(entries) != 2 {
			t.Fatalf("entries = %d, want 2 (book, top.m4b)", len(entries))
		}
		book, _ := entries[0].(map[string]any)
		top, _ := entries[1].(map[string]any)
		// Entry paths are the LEXICAL form (the client's next navigation
		// stays inside index mode), not the resolved root's rows.
		wantBook := filepath.Join(link, "book")
		wantTop := filepath.Join(link, "top.m4b")
		if book["path"] != wantBook {
			t.Fatalf("book path = %v, want lexical %q", book["path"], wantBook)
		}
		if top["path"] != wantTop {
			t.Fatalf("top.m4b path = %v, want lexical %q", top["path"], wantTop)
		}
		if book["evidence"] == nil {
			t.Fatalf("book entry has no evidence: %v", book)
		}

		// Navigation into a returned child must stay in index mode.
		req = httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(wantBook)+"&index=1", nil)
		rec = httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET child index mode: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var childBody map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &childBody); err != nil {
			t.Fatalf("decode child: %v", err)
		}
		if _, ok := childBody["index"].(map[string]any); !ok {
			t.Fatalf("child listing fell back to the filesystem (lexical child path rejected): %s", rec.Body.String())
		}
	})
}

// TestWalkDoesNotFollowChildDirSymlinks pins the descriptor-anchored
// descent: a child that is a SYMLINK to outside the root is not descended
// (the walk never follows directory symlinks), and an in-root dir-symlink
// is recorded as a file row, not walked as a directory. Children are
// opened with openat against the parent's already-open descriptor
// (openIndexChildDir), so a full-path re-open by name cannot redirect the
// descent outside the root.
func TestWalkDoesNotFollowChildDirSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "in.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A child that is a symlink to outside the root (never descended).
	if err := os.Symlink(outside, filepath.Join(root, "out-link")); err != nil {
		t.Fatal(err)
	}
	// A child that is a symlink to a directory INSIDE the root: recorded
	// as a file row (the lstat type), never descended either.
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "in-link")); err != nil {
		t.Fatal(err)
	}

	svc, _ := newIndexTestService(t, root)
	rows := mustWalk(t, svc, root)
	byPath := map[string]indexRow{}
	for _, r := range rows {
		byPath[r.Path] = r
	}
	if _, ok := byPath[filepath.Join(root, "real", "in.txt")]; !ok {
		t.Errorf("real child not walked: %v", rows)
	}
	for p := range byPath {
		for _, link := range []string{"out-link", "in-link"} {
			if strings.HasPrefix(p, filepath.Join(root, link)+string(os.PathSeparator)) {
				t.Errorf("walk descended into the symlinked child %s (dir symlinks must not be followed)", p)
			}
		}
	}
	if r, ok := byPath[filepath.Join(root, "in-link")]; !ok || r.Type != "file" {
		t.Errorf("in-root dir-symlink row = %+v (present = %v); want a file-type row (lstat, no descent)", r, ok)
	}
	if _, ok := byPath[filepath.Join(root, "out-link")]; ok {
		t.Errorf("out-of-root dir-symlink has a row; it must be skipped entirely")
	}
}

// TestWalkSwappedChildSymlinkFailsClosed pins the fail-closed open: the
// child is read as a directory from the parent's already-open descriptor,
// then replaced by a symlink before the openat — the open must FAIL
// (O_NOFOLLOW) instead of following the link, so the walk never descends
// into a name a writer swapped. This is the walk's exact open sequence
// (readDirWith reads the entries from the parent fd; readDirChild openats
// the child against that same fd), with the swap placed in the
// read→open window deterministically.
func TestWalkSwappedChildSymlinkFailsClosed(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The child starts as a REAL directory; the parent is opened while it
	// is still there, and the entries are read from the parent's own
	// descriptor — the walk's sequence.
	if err := os.MkdirAll(filepath.Join(root, "swapped"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	parent, err := openIndexDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	entries, rerr := parent.ReadDir(4096)
	if rerr != nil && rerr != io.EOF {
		t.Fatal(err)
	}
	sawDir := false
	for _, d := range entries {
		if d.Name() == "swapped" && d.IsDir() {
			sawDir = true
		}
	}
	if !sawDir {
		t.Fatalf("the parent's descriptor did not read \"swapped\" as a directory: %v", entries)
	}
	// The swap: the directory is gone, a symlink stands in its place —
	// before the child open, as in the walk's read→open window.
	if err := os.Rename(filepath.Join(root, "swapped"), filepath.Join(root, "swapped-real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "swapped")); err != nil {
		t.Fatal(err)
	}
	// The openat against the parent fd must fail closed (O_NOFOLLOW): the
	// name is a symlink now, and the walk never follows directory symlinks.
	if _, err := openIndexChildDir(parent, "swapped", root); err == nil {
		t.Fatal("openIndexChildDir opened the swapped-in symlink; want a failure (O_NOFOLLOW)")
	}
	// The controls: the real directory (under its new name) and the other
	// plain child open fine against the same parent fd.
	if f, err := openIndexChildDir(parent, "swapped-real", root); err != nil {
		t.Fatalf("openIndexChildDir failed on the real (renamed) directory: %v", err)
	} else {
		f.Close()
	}
	if f, err := openIndexChildDir(parent, "plain", root); err != nil {
		t.Fatalf("openIndexChildDir failed on a plain directory child: %v", err)
	} else {
		f.Close()
	}
}

func rowsHavePath(rows []indexRow, p string) (indexRow, bool) {
	for _, r := range rows {
		if r.Path == p {
			return r, true
		}
	}
	return indexRow{}, false
}

// TestWalkDepthBoundStopsDrain pins the depth-bound recovery: a tree at
// the max depth with MANY over-bound entries must terminate (the drain
// stops at the first over-bound entry — every remaining one would be
// unindexable) and record the truncation, without enumerating the rest.
func TestWalkDepthBoundStopsDrain(t *testing.T) {
	root := t.TempDir()
	// A chain of indexMaxDepth directories (the max recordable depth); the
	// next level is over the bound.
	dir := root
	for i := range indexMaxDepth {
		dir = filepath.Join(dir, fmt.Sprintf("d%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	over := filepath.Join(dir, "x")
	if err := os.MkdirAll(over, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 5000 {
		if err := os.WriteFile(filepath.Join(over, fmt.Sprintf("f%04d", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc, _ := newIndexTestService(t, root)
	rows, truncated, ioFailed, detail, cancelled := svc.walk(context.Background(), root)
	if !truncated || cancelled {
		t.Fatalf("truncated=%v cancelled=%v detail=%q; want the depth bound recorded", truncated, cancelled, detail)
	}
	if ioFailed {
		t.Fatalf("ioFailed = true; the depth bound is a cap, not an I/O failure (%q)", detail)
	}
	if !strings.Contains(detail, "depth cap") {
		t.Errorf("detail = %q; want the depth cap named", detail)
	}
	maxDepth := 0
	for _, r := range rows {
		d := strings.Count(strings.TrimPrefix(r.Path, root), string(os.PathSeparator))
		if d > maxDepth {
			maxDepth = d
		}
		if d > indexMaxDepth {
			t.Errorf("row %s is %d deep; the cap is %d", r.Path, d, indexMaxDepth)
		}
	}
	if maxDepth != indexMaxDepth {
		t.Errorf("max row depth = %d; want the walk to reach exactly %d", maxDepth, indexMaxDepth)
	}
}

// TestWalkIOTruncationKeepsWriteFailedGuard pins the guard asymmetry: an
// I/O-failed truncation (an unreadable subdirectory) leaves the walked set
// INCOMPLETE, so the partial-write guard must be RETAINED at the terminal
// (the listing keeps serving the filesystem until a clean scan).
func TestWalkIOTruncationKeepsWriteFailedGuard(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not hide a directory from root")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ok", "in.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "hidden.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	svc, _ := newIndexTestService(t, root)
	rootCanon := svc.CurrentRoot()
	if !svc.armWriteFailedRoots(1, rootCanon) {
		t.Fatal("armWriteFailedRoots failed")
	}
	rows, truncated, ioFailed, _, cancelled := svc.walk(context.Background(), rootCanon)
	if !truncated || !ioFailed || cancelled {
		t.Fatalf("walk = truncated %v ioFailed %v cancelled %v; want the unreadable directory recorded as an I/O-failed truncation", truncated, ioFailed, cancelled)
	}
	if _, ok := rowsHavePath(rows, filepath.Join(rootCanon, "locked", "hidden.txt")); ok {
		t.Errorf("the unreadable directory's contents were walked: %v", rows)
	}
	svc.setTerminal(1, "truncated", "io", len(rows), rootCanon, true)
	if !svc.writeFailedRootContains(rootCanon) {
		t.Errorf("the partial-write guard was released on an I/O-failed truncation; the table is incomplete and the listing must keep serving the filesystem")
	}
}

// TestWalkCapTruncationKeepsWriteFailedGuard pins the guard's behavior
// for a cap-only truncation (entry cap): the walk indexed everything the
// cap allows, but directories the walk never reached read as
// authoritative empty listings from the index, so the table is NOT a
// proof of complete listings — the guard stays and the listings fall
// back to the filesystem. A later clean "done" terminal on the root is
// the release path.
func TestWalkCapTruncationKeepsWriteFailedGuard(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "zzz"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range indexMaxEntries {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ := newIndexTestService(t, root)
	rootCanon := svc.CurrentRoot()
	if !svc.armWriteFailedRoots(1, rootCanon) {
		t.Fatal("armWriteFailedRoots failed")
	}
	rows, truncated, ioFailed, detail, cancelled := svc.walk(context.Background(), rootCanon)
	if !truncated || ioFailed || cancelled {
		t.Fatalf("walk = truncated %v ioFailed %v cancelled %v (%q); want a cap-only truncation", truncated, ioFailed, cancelled, detail)
	}
	if len(rows) != indexMaxEntries {
		t.Fatalf("rows = %d; want exactly the entry cap", len(rows))
	}
	svc.setTerminal(1, "truncated", detail, len(rows), rootCanon, false)
	if !svc.writeFailedRootContains(rootCanon) {
		t.Errorf("the partial-write guard was released on a cap-only truncation; the walk did not index every directory, so the listings must keep serving the filesystem")
	}
}
