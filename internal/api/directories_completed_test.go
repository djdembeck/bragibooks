package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

	// No IndexSvc: the filesystem path is exercised.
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
		if got["fresh"] != false {
			t.Fatalf("fresh dir completed = %v, want false", got["fresh"])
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

// containsNDJSONCompleted reports whether the NDJSON body carries an entry
// named name whose completed field equals want.
func containsNDJSONCompleted(body, name string, want bool) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			continue
		}
		var e DirectoryEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.Name == name {
			return e.Completed == want
		}
	}
	return false
}
