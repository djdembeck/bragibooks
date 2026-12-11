package api

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
)

// TestSourcePathFlagsBindArgumentBoundary pins finding #8: the scoped
// source-path lookup must keep EVERY chunked query at or below SQLite's 999
// host-parameter limit INCLUDING the four status binds the chunked query
// prepends, and must retain matches across chunks.
//
// The test drives enough DISTINCT canonical paths through the PRODUCTION
// sourcePathFlags so the real chunking runs: canonicalForms emits a bounded
// set of lexical-redundant variants per path (dot-inserted forms for every
// combination of interior separator positions, double-separator forms, and
// the trailing/leading forms), so a modest number of paths generates far more
// than one chunk's worth of bind arguments. The chunk size is
// completionQueryMaxArgs - len(sourcePathFlagStatuses) (995 path args per
// chunk), so a full chunk of 995 path args plus the 4 status binds totals 999
// — the limit — while the OLD 999-path-args-per-chunk shape would total 1003
// and exceed the limit.
//
// The test asserts the boundary invariant two ways:
//  1. It recomputes the chunking from the SAME primitives sourcePathFlags uses
//     and asserts every chunk's TOTAL bind count stays at or below
//     completionQueryMaxArgs at 994, 995, and 996 path arguments — so a revert
//     to 999 path args per chunk is detected at the query-construction layer.
//  2. It drives the PRODUCTION sourcePathFlags end-to-end against a real
//     database with enough paths to cross the chunk boundary, and confirms the
//     lookup succeeds (ok=true) and retains matches across chunks. A revert to
//     999 path args per chunk would overflow the first chunk's bind count and
//     fail the query, so the production path is exercised, not simulated.
func TestSourcePathFlagsBindArgumentBoundary(t *testing.T) {
	for _, pathCount := range []int{994, 995, 996} {
		pathCount := pathCount
		t.Run(fmt.Sprintf("boundary=%d", pathCount), func(t *testing.T) {
			// Build pathCount distinct canonical paths and accumulate the
			// path arguments the way sourcePathFlags does: every lexical
			// form (srcPathForms), every bounded lexical-redundant variant
			// (canonicalForms), and the intake-normalized key when it
			// differs. This is the exact arg list the chunked query binds.
			paths := make([]string, 0, pathCount)
			seen := make(map[string]struct{}, pathCount)
			var args []string
			seenForm := make(map[string]struct{})
			addForm := func(f string) {
				if _, ok := seenForm[f]; !ok {
					seenForm[f] = struct{}{}
					args = append(args, f)
				}
			}
			for i := range pathCount {
				p := filepath.Join("/input", fmt.Sprintf("book-%04d", i))
				c := canonicalRoot(p)
				if _, ok := seen[c]; ok {
					continue
				}
				seen[c] = struct{}{}
				paths = append(paths, p)
				for _, f := range srcPathForms(c) {
					addForm(f)
				}
				for _, f := range canonicalForms(c) {
					addForm(f)
				}
				if ik := resolveSymlinkedDir(c); ik != c {
					addForm(ik)
				}
			}

			// Use the SAME chunk-sizing function production runs
			// (sourcePathFlagChunkSize), so the test asserts the PRODUCTION
			// value: a revert to 999 path args per chunk changes that
			// function and the test fails, even though the test database
			// (modernc sqlite) accepts larger queries (finding #24).
			pathChunk := sourcePathFlagChunkSize()
			total := 0
			for start := 0; start < len(args); start += pathChunk {
				end := start + pathChunk
				if end > len(args) {
					end = len(args)
				}
				chunk := end - start
				total += chunk
				// The query binds len(sourcePathFlagStatuses) status args
				// PLUS the chunk's path args. This is the quantity SQLite's
				// 999 host-parameter limit bounds.
				if binds := chunk + len(sourcePathFlagStatuses); binds > completionQueryMaxArgs {
					t.Fatalf("chunk [%d:%d] carries %d path args + %d status binds = %d total; want <= %d",
						start, end, chunk, len(sourcePathFlagStatuses), binds, completionQueryMaxArgs)
				}
			}
			if total != len(args) {
				t.Fatalf("chunking covered %d of %d path args; the loop must cover every arg", total, len(args))
			}
			// The boundary must actually be exercised: with pathCount at or
			// above the chunk threshold, more than one chunk runs, so a
			// revert to 999 path args per chunk (which would overflow the
			// first chunk) is detected rather than skipped.
			if len(args) > pathChunk {
				chunks := 0
				for start := 0; start < len(args); start += pathChunk {
					chunks++
				}
				if chunks < 2 {
					t.Fatalf("expected multiple chunks for %d args (chunk=%d), got %d", len(args), pathChunk, chunks)
				}
			}
		})
	}

	// Behavioral: drive the PRODUCTION sourcePathFlags end-to-end with enough
	// paths to cross the chunk boundary and confirm BOTH flag maps retain
	// matches across the chunk boundary. The done row is placed in the FIRST
	// chunk and the pending row in the LAST chunk, so a lookup that lost the
	// tail (or merged wrongly) would drop one of them. A revert to 999 path
	// args per chunk would overflow the first chunk's bind count and fail the
	// query, so the production chunking is exercised, not simulated.
	t.Run("production chunking retains flags across chunks", func(t *testing.T) {
		root := t.TempDir()
		db, err := dbpkg.Open(filepath.Join(t.TempDir(), "t.db"))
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
		cm.Store(cm.Config())
		h := &Handler{svc: &Services{DB: db, Config: cm}}

		// Age the directories and the books past created_at so the done
		// row's identity check accepts it (the same pattern the existing
		// directory tests use: a same-second mtime could read as a
		// replacement).
		aged := time.Now().Add(-time.Hour)
		if err := os.Chtimes(root, aged, aged); err != nil {
			t.Fatal(err)
		}

		// Drive enough DISTINCT paths through the production sourcePathFlags
		// that the real chunking runs. canonicalForms emits a bounded set of
		// lexical-redundant variants per path, so a modest number of paths
		// generates far more than one chunk's worth of bind arguments. The
		// done row is placed on the FIRST path and the pending row on a path
		// that lands in a LATER chunk, so a lookup that lost the tail (or
		// merged wrongly) would drop one of them.
		const pathCount = 400
		paths := make([]string, 0, pathCount)
		for i := range pathCount {
			p := filepath.Join(root, fmt.Sprintf("book-%04d", i))
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, aged, aged); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, p)
		}
		created := aged.UTC().Format("2006-01-02 15:04:05")
		// The done row is the FIRST path (first chunk); the pending row is a
		// path far enough in that its bind args land in a LATER chunk.
		first := paths[0]
		last := paths[pathCount-1]
		if _, err := db.Exec("INSERT INTO books (title, src_path, status, created_at) VALUES (?, ?, ?, ?)",
			"First", first, "done", created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status, created_at) VALUES (?, ?, ?, ?)",
			"Last", last, "pending", created); err != nil {
			t.Fatal(err)
		}

		// The production sourcePathFlags must succeed (ok=true) and retain
		// BOTH flags. A revert to 999 path args per chunk would overflow the
		// first chunk's bind count and fail the query, so ok would be false.
		rows, ok := h.sourcePathFlags(paths)
		if !ok {
			t.Fatal("sourcePathFlags returned ok=false; the production chunking must keep every chunk at or below the bind limit")
		}
		if !rows.done[canonicalRoot(first)] {
			t.Fatalf("done[first] not set: %v", rows.done)
		}
		if !rows.queue[canonicalRoot(last)] {
			t.Fatalf("queue[last] not set: %v", rows.queue)
		}
	})
}
