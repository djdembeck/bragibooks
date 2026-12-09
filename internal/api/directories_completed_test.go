package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/config"
	dbpkg "github.com/bragibooks/bragibooks/internal/db"
)

func TestListDirectoriesCompletedFlag(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		filepath.Join(root, "done", "a.mp3"),
		filepath.Join(root, "fresh", "b.mp3"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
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

	// No IndexSvc: the filesystem path is exercised. The "done" fixture
	// is aged past the book's created_at (default datetime('now'),
	// second-truncated): with a same-second mtime the identity check
	// could read it as a replacement.
	aged := time.Now().Add(-time.Hour)
	for _, p := range []string{filepath.Join(root, "done"), filepath.Join(root, "done", "a.mp3")} {
		if err := os.Chtimes(p, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
		"Done", filepath.Join(root, "done"), "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
		"Fresh", filepath.Join(root, "fresh"), "pending"); err != nil {
		t.Fatal(err)
	}

	list := func(path string) map[string]bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(path), nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200 (body %s)", path, rec.Code, rec.Body.String())
		}
		var resp ListDirectoriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		completed := map[string]bool{}
		for _, e := range resp.Entries {
			completed[e.Name] = e.Completed
		}
		return completed
	}

	t.Run("dir completion", func(t *testing.T) {
		got := list(root)
		if got["done"] != true {
			t.Fatalf("done dir completed = %v, want true", got["done"])
		}
		if v, ok := got["fresh"]; !ok || v {
			t.Fatalf("fresh dir completed = %v (present = %v), want false", v, ok)
		}
	})

	t.Run("file completion", func(t *testing.T) {
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"Track", filepath.Join(root, "done", "a.mp3"), "done"); err != nil {
			t.Fatal(err)
		}
		got := list(filepath.Join(root, "done"))
		if got["a.mp3"] != true {
			t.Fatalf("a.mp3 completed = %v, want true", got["a.mp3"])
		}
	})

	t.Run("stream completion", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/directories/stream?path="+url.QueryEscape(root), nil)
		rec := httptest.NewRecorder()
		h.StreamDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET stream: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		lines := rec.Body.String()
		if !containsNDJSONCompleted(lines, "done", true) {
			t.Fatalf("stream does not mark done dir completed: %s", lines)
		}
		if !containsNDJSONCompleted(lines, "fresh", false) {
			t.Fatalf("stream marks fresh dir completed: %s", lines)
		}
	})

	t.Run("sub-second mtime inside the import's second", func(t *testing.T) {
		// created_at is second-granularity (fractional discarded), so a
		// source written FRACTIONALLY into the import's own second is the
		// imported source, not a replacement. Pre-truncation, its full
		// mtime compared as newer than the second-truncated created_at
		// and the entry reappeared as a fresh import.
		if err := os.MkdirAll(filepath.Join(root, "frac"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "frac", "a.mp3"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		imported := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		mtime := imported.Add(100 * time.Millisecond) // 12:00:00.100 vs 12:00:00
		if err := os.Chtimes(filepath.Join(root, "frac"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(root, "frac", "a.mp3"), mtime, mtime); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status, created_at) VALUES (?, ?, ?, ?)",
			"Frac", filepath.Join(root, "frac"), "done", imported.Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}
		got := list(root)
		if got["frac"] != true {
			t.Fatalf("frac dir (mtime 100ms into import's second) completed = %v, want true", got["frac"])
		}
	})

	t.Run("lexical redundancy alias", func(t *testing.T) {
		// A stored src_path with lexical redundancy (a "." segment,
		// stored verbatim from the client) matches none of the Clean'd
		// forms srcPathForms emits; the lookup reaches it via the path's
		// ancestor directories, with the Go-side canonicalRoot check
		// making the match exact.
		if err := os.MkdirAll(filepath.Join(root, "red"), 0o755); err != nil {
			t.Fatal(err)
		}
		aged := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(root, "red"), aged, aged); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"Redundant", filepath.Join(root, "red")+"/./", "done"); err != nil {
			t.Fatal(err)
		}
		got := list(root)
		if got["red"] != true {
			t.Fatalf("red dir (src_path with ./ segment) completed = %v, want true", got["red"])
		}
	})

	t.Run("interior single-slash dot form", func(t *testing.T) {
		// A stored src_path with an interior "." segment between two
		// real components (root/a/./b) is the single-slash form that a
		// client builds when it inserts "./" after an existing "/".
		// canonicalForms emits the single-position dot-inserted form
		// (root/a/./b) for this separator position, so the SQL IN
		// pre-filter reaches the row for the Go-side canonicalRoot check.
		intRoot := filepath.Join(root, "int")
		if err := os.MkdirAll(filepath.Join(intRoot, "a", "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		aged := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(intRoot, "a"), aged, aged); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(intRoot, "a", "b"), aged, aged); err != nil {
			t.Fatal(err)
		}
		stored := intRoot + "/a/./b"
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"Interior", stored, "done"); err != nil {
			t.Fatal(err)
		}
		got := list(intRoot + "/a")
		if got["b"] != true {
			t.Fatalf("b dir (interior src_path %q) completed = %v, want true", stored, got["b"])
		}
	})

	t.Run("multiple interior dot insertions", func(t *testing.T) {
		// A stored src_path with "/./" at SEVERAL interior positions at
		// once (multiRoot/./a/./b) was never emitted by the single-position
		// canonicalForms, so the scoped IN filter dropped the row and the
		// already-imported book reappeared as new. The bounded combination
		// enumeration now reaches it.
		multiRoot := filepath.Join(root, "multi")
		if err := os.MkdirAll(filepath.Join(multiRoot, "a", "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		aged := time.Now().Add(-time.Hour)
		for _, p := range []string{filepath.Join(multiRoot, "a"), filepath.Join(multiRoot, "a", "b")} {
			if err := os.Chtimes(p, aged, aged); err != nil {
				t.Fatal(err)
			}
		}
		stored := multiRoot + "/./a/./b"
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"MultiDot", stored, "done"); err != nil {
			t.Fatal(err)
		}
		got := list(filepath.Join(multiRoot, "a"))
		if got["b"] != true {
			t.Fatalf("b dir (multi-dot src_path %q) completed = %v, want true", stored, got["b"])
		}
	})

	t.Run("symlinked parent intake form", func(t *testing.T) {
		// CreateBooks stores intakeSrcPath = resolveSymlinkedDir(Clean(srcPath)):
		// a book imported through a symlinked parent directory is stored
		// under the RESOLVED directory form, which the listing's lexical
		// canonicalRoot never matches. The intake-normalized lookup key
		// reaches the row and maps it back to the lexical entry.
		realSrc := filepath.Join(root, "real", "src")
		if err := os.MkdirAll(realSrc, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		// Age the resolved source past the book's created_at (default
		// datetime('now')): a same-second mtime could read as a replacement.
		aged := time.Now().Add(-time.Hour)
		if err := os.Chtimes(realSrc, aged, aged); err != nil {
			t.Fatal(err)
		}
		// The done book is stored under the intake-normalized (resolved)
		// form, mirroring how CreateBooks stores it.
		lexicalSrc := filepath.Join(root, "link", "src")
		stored := resolveSymlinkedDir(filepath.Clean(lexicalSrc))
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"Symlinked", stored, "done"); err != nil {
			t.Fatal(err)
		}
		got := list(filepath.Join(root, "link"))
		if got["src"] != true {
			t.Fatalf("src (stored under intake form %q) completed = %v, want true", stored, got["src"])
		}
	})

	t.Run("stale path: moved, replaced, original restored", func(t *testing.T) {
		// Deterministic import record: the ORIGINAL source (mtime two
		// hours old) was present when the book was imported (one hour
		// old). The engine keeps src_path after moving the source to the
		// completed directory, so each case below reuses the same path.
		// created_at is UTC (datetime('now')); the offsets are hours
		// apart, so the local zone is irrelevant.
		swap := filepath.Join(root, "swap")
		original := time.Now().UTC().Add(-2 * time.Hour)
		imported := time.Now().UTC().Add(-time.Hour)
		restoreOriginal := func() {
			t.Helper()
			if err := os.MkdirAll(swap, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(swap, "f.mp3"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(swap, "f.mp3"), original, original); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(swap, original, original); err != nil {
				t.Fatal(err)
			}
		}
		restoreOriginal()
		if _, err := db.Exec("INSERT INTO books (title, src_path, status, created_at) VALUES (?, ?, ?, ?)",
			"Swap", swap, "done", imported.Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}

		// Original still present (mtime not newer than the import
		// record): the imported source — completed.
		got := list(root)
		if got["swap"] != true {
			t.Fatalf("swap dir (original present) completed = %v, want true", got["swap"])
		}

		// Source moved away (the engine moves it to the completed
		// directory; src_path is kept): the entry is absent (dropped by
		// readDirectory), not completed.
		if err := os.RemoveAll(swap); err != nil {
			t.Fatal(err)
		}
		got = list(root)
		// The source directory is gone, so readDirectory drops the entry
		// entirely: the listing no longer carries swap (an absent entry
		// cannot be completed). The stale done row must not resurrect it.
		if _, ok := got["swap"]; ok {
			t.Fatalf("swap dir (source removed) still listed with completed = %v", got["swap"])
		}

		// A NEW (non-empty) source at the same path, created AFTER the
		// import record, is a replacement, not the imported source: NOT
		// completed.
		if err := os.MkdirAll(swap, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(swap, "new.mp3"), []byte("y"), 0o644); err != nil {
			t.Fatal(err)
		}
		got = list(root)
		if v, ok := got["swap"]; !ok || v {
			t.Fatalf("swap dir (replacement source) completed = %v (present = %v), want false", v, ok)
		}

		// The original restored (mtime older than the import record) is
		// the imported source again: completed.
		if err := os.RemoveAll(swap); err != nil {
			t.Fatal(err)
		}
		restoreOriginal()
		got = list(root)
		if got["swap"] != true {
			t.Fatalf("swap dir (original restored) completed = %v, want true", got["swap"])
		}
	})

	t.Run("normalization", func(t *testing.T) {
		// A stored src_path with a trailing separator must align to the
		// canonical entry path via canonicalRoot.
		freshDB, err := dbpkg.Open(filepath.Join(t.TempDir(), "t2.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer freshDB.Close()
		if err := dbpkg.RunMigrations(freshDB); err != nil {
			t.Fatal(err)
		}
		h2 := &Handler{svc: &Services{DB: freshDB, Config: cm}}
		if _, err := freshDB.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"DoneTrail", filepath.Join(root, "done")+"/", "done"); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(root), nil)
		rec := httptest.NewRecorder()
		h2.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		var resp ListDirectoriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		completed := map[string]bool{}
		for _, e := range resp.Entries {
			completed[e.Name] = e.Completed
		}
		if completed["done"] != true {
			t.Fatalf("done dir (trailing-separator src_path) completed = %v, want true", completed["done"])
		}
	})
}

// TestListDirectoriesInQueueFlag pins the in_queue signal: a source whose
// path is owned by a book already in the pipeline (pending, matched, or
// processing) is marked, so the Import listing can gray it out instead of
// letting the operator re-import it. Unlike the completed flag, no identity
// check applies — the flag is a plain signal bound to the path, not to the
// source's plausibility as the imported one.
func TestListDirectoriesInQueueFlag(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		filepath.Join(root, "pending-book", "a.mp3"),
		filepath.Join(root, "matched-book", "b.mp3"),
		filepath.Join(root, "processing-book", "c.mp3"),
		filepath.Join(root, "done-book", "d.mp3"),
		filepath.Join(root, "error-book", "e.mp3"),
		filepath.Join(root, "fresh", "f.mp3"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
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

	for _, pair := range []struct{ dir, status string }{
		{"pending-book", "pending"},
		{"matched-book", "matched"},
		{"processing-book", "processing"},
		{"done-book", "done"},
		{"error-book", "error"},
	} {
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			pair.dir, filepath.Join(root, pair.dir), pair.status); err != nil {
			t.Fatal(err)
		}
	}

	inQueue := func(path string) map[string]bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(path), nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200 (body %s)", path, rec.Code, rec.Body.String())
		}
		var resp ListDirectoriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out := map[string]bool{}
		for _, e := range resp.Entries {
			out[e.Name] = e.InQueue
		}
		return out
	}

	t.Run("pipeline statuses mark in_queue", func(t *testing.T) {
		got := inQueue(root)
		for _, name := range []string{"pending-book", "matched-book", "processing-book"} {
			if got[name] != true {
				t.Fatalf("%s in_queue = %v, want true", name, got[name])
			}
		}
		// Terminal statuses are NOT in the pipeline: the source is free
		// to import again (a re-add reuses the completed row as history,
		// but the listing must not gray the source out).
		for _, name := range []string{"done-book", "error-book", "fresh"} {
			if got[name] {
				t.Fatalf("%s in_queue = %v, want false", name, got[name])
			}
		}
	})

	t.Run("file entry inside a pipeline directory", func(t *testing.T) {
		// A book at the directory path is in queue; the file INSIDE it is
		// a separate path with no book of its own, so it stays selectable.
		got := inQueue(filepath.Join(root, "pending-book"))
		if got["a.mp3"] {
			t.Fatalf("a.mp3 in_queue = %v, want false (the book is at the directory, not the file)", got["a.mp3"])
		}
	})

	t.Run("stream carries in_queue", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/directories/stream?path="+url.QueryEscape(root), nil)
		rec := httptest.NewRecorder()
		h.StreamDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET stream: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
		lines := rec.Body.String()
		if !containsNDJSONInQueue(lines, "pending-book", true) {
			t.Fatalf("stream does not mark pending-book in queue: %s", lines)
		}
		if !containsNDJSONInQueue(lines, "fresh", false) {
			t.Fatalf("stream marks fresh in queue: %s", lines)
		}
	})

	t.Run("done book does not shadow a newer in-queue state", func(t *testing.T) {
		// The same path carries a done book AND a pending book (the
		// operator re-added the source after completion: the server
		// reuses the pending row). The in_queue flag is bound to the
		// pipeline statuses only, so the entry is in queue.
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"History", filepath.Join(root, "fresh"), "done"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
			"Again", filepath.Join(root, "fresh"), "pending"); err != nil {
			t.Fatal(err)
		}
		got := inQueue(root)
		if got["fresh"] != true {
			t.Fatalf("fresh in_queue = %v, want true (a pending book at the path)", got["fresh"])
		}
	})
}

// containsNDJSONInQueue reports whether the NDJSON body carries an entry
// named name whose in_queue field equals want. The field is decoded as
// *bool: an OMITTED field (DirectoryEntry's zero false) must NOT match
// want=false — only an explicit false does.
func containsNDJSONInQueue(body, name string, want bool) bool {
	type ndjsonEntry struct {
		Name    string `json:"name"`
		InQueue *bool  `json:"in_queue"`
	}
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			continue
		}
		var e ndjsonEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.Name == name {
			return e.InQueue != nil && *e.InQueue == want
		}
	}
	return false
}

// TestDoneSourcePathsLexicalForms pins finding A: books.src_path stores the
// client string VERBATIM, so a done book imported via a tilde or relative
// alias of the listed path must still mark it completed. The scoped query
// reaches such rows by carrying every lexical form in its IN list.
func TestDoneSourcePathsLexicalForms(t *testing.T) {
	// Tilde alias: point HOME at a temp dir so ~/in/done is a lexical
	// alias of <home>/in/done.
	// The sources predate the import record (created_at is second-
	// granularity), so the mtime identity check accepts them.
	original := time.Now().UTC().Add(-time.Hour)
	imported := time.Now().UTC().Add(-30 * time.Minute)
	aged := func(p string) {
		t.Helper()
		if err := os.Chtimes(p, original, original); err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	// On Windows os.UserHomeDir reads USERPROFILE; on Unix HOME. Set both
	// so the tilde form reaches the stored alias on either platform.
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("UserHomeDir = %q, %v; want %q", got, err, home)
	}
	if err := os.MkdirAll(filepath.Join(home, "in", "done"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "in", "done", "a.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	aged(filepath.Join(home, "in", "done", "a.mp3"))
	aged(filepath.Join(home, "in", "done"))

	// Relative alias: a base under the server's working directory, so
	// <base>/in2/done has a relative lexical form.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp(cwd, "reltest-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	if err := os.MkdirAll(filepath.Join(base, "in2", "done"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "in2", "done", "b.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	aged(filepath.Join(base, "in2", "done", "b.mp3"))
	aged(filepath.Join(base, "in2", "done"))
	relBase, err := filepath.Rel(cwd, base)
	if err != nil {
		t.Fatal(err)
	}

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
	cm.Store(cm.Config())
	h := &Handler{svc: &Services{DB: db, Config: cm}}

	tildePath := "~/in/done"
	relPath := filepath.Join(relBase, "in2", "done")
	for _, p := range []string{tildePath, relPath} {
		if _, err := db.Exec("INSERT INTO books (title, src_path, status, created_at) VALUES (?, ?, ?, ?)",
			"Alias", p, "done", imported.Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}
	}

	for dir, want := range map[string]bool{
		filepath.Join(home, "in"):  true,
		filepath.Join(base, "in2"): true,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/directories?path="+url.QueryEscape(dir), nil)
		rec := httptest.NewRecorder()
		h.ListDirectories(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200 (body %s)", dir, rec.Code, rec.Body.String())
		}
		var resp ListDirectoriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		found := false
		for _, e := range resp.Entries {
			if e.Name == "done" {
				found = true
				if e.Completed != want {
					t.Fatalf("%s: completed = %v, want %v (stored aliases %q, %q)", dir, e.Completed, want, tildePath, relPath)
				}
			}
		}
		if !found {
			t.Fatalf("GET %s: no entry named done: %s", dir, rec.Body.String())
		}
	}
}

// TestCanonicalFormsWindowsForwardSlashAliases pins finding 2: on Windows
// (filepath.Separator != '/'), canonicalForms must ALSO emit the
// forward-slash spelling of each inserted variant, so a done row stored as
// "C:/input/./book" for the canonical "C:\input\book" is reached by the
// scoped IN query. The windows branch is dead code on Linux (where
// filepath.Separator is '/'), so the test drives canonicalFormsFor with a
// Windows separator directly and runs on every platform.
func TestCanonicalFormsWindowsForwardSlashAliases(t *testing.T) {
	hasForm := func(forms []string, want string) bool {
		for _, f := range forms {
			if f == want {
				return true
			}
		}
		return false
	}

	// Windows: the inserted variant is emitted in three spellings — the
	// mixed form, the all-backslash alt, and the all-forward-slash alias.
	c := `C:\input\book`
	forms := canonicalFormsFor(c, '\\')
	for _, want := range []string{
		`C:/input/./book`, // forward-slash alias (the fix)
		`C:\input/./book`, // mixed form (pre-existing)
		`C:\input\.\book`, // all-backslash alt (pre-existing)
	} {
		if !hasForm(forms, want) {
			t.Errorf("canonicalFormsFor(%q, '\\') missing %q; got %v", c, want, forms)
		}
	}

	// Linux invariance: with sep '/', the windows branch is not taken, so
	// no form contains the platform separator (backslash).
	for _, f := range canonicalFormsFor(`C:/input/book`, '/') {
		if strings.ContainsRune(f, '\\') {
			t.Errorf("linux form %q contains backslash; windows branch leaked", f)
		}
	}
}

// containsNDJSONCompleted reports whether the NDJSON body carries an entry
// named name whose completed field equals want. The completed field is
// decoded as *bool: an OMITTED field (DirectoryEntry's zero false) must
// NOT match want=false — only an explicit false does.
func containsNDJSONCompleted(body, name string, want bool) bool {
	type ndjsonEntry struct {
		Name      string `json:"name"`
		Completed *bool  `json:"completed"`
	}
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			continue
		}
		var e ndjsonEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.Name == name {
			return e.Completed != nil && *e.Completed == want
		}
	}
	return false
}

// TestListIndexedChildrenInQueueFlag pins the indexed-listing path: the
// Import page requests ?index=1 whenever indexing is enabled, so the
// in_queue marking must ride the index-backed listing too, not only the
// filesystem and stream shapes. One status-mismatched row (done) keeps a
// regression to a done-only status set from passing.
func TestListIndexedChildrenInQueueFlag(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		filepath.Join(root, "pending-book", "a.mp3"),
		filepath.Join(root, "done-book", "d.mp3"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	svc, cm := newIndexTestService(t, root)
	db := svc.db
	if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
		"Pending", filepath.Join(root, "pending-book"), "pending"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO books (title, src_path, status) VALUES (?, ?, ?)",
		"Done", filepath.Join(root, "done-book"), "done"); err != nil {
		t.Fatal(err)
	}
	h := &Handler{svc: &Services{DB: db, Config: cm, IndexSvc: svc}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	if st := runToTerminal(t, svc); st.Status != "done" {
		t.Fatalf("scan status = %s, want done (detail %q)", st.Status, st.Detail)
	}

	entries, ok, err := h.listIndexedChildren(root)
	if err != nil || !ok {
		t.Fatalf("listIndexedChildren: ok=%v err=%v", ok, err)
	}
	byName := map[string]IndexedDirectoryEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if e, found := byName["pending-book"]; !found || !e.InQueue {
		t.Fatalf("pending-book in_queue = %v (found=%v), want true", e.InQueue, found)
	}
	if e, found := byName["done-book"]; !found || e.InQueue {
		t.Fatalf("done-book in_queue = %v (found=%v), want false", e.InQueue, found)
	}
}
