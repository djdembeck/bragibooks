package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DirectoryEntry represents a single file or directory in the listing.
type DirectoryEntry struct {
	Name      string `json:"name"`
	Type      string `json:"type"` // "file" or "dir"
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModTime   string `json:"mod_time"` // RFC 3339 timestamp
	Completed bool   `json:"completed"`
}

// DirectoryTreeEntry extends DirectoryEntry with recursive children.
type DirectoryTreeEntry struct {
	Name         string               `json:"name"`
	Path         string               `json:"path"`
	IsDirectory  bool                 `json:"is_directory"`
	Size         int64                `json:"size"`
	Children     []DirectoryTreeEntry `json:"children,omitempty"`
	CycleSkipped bool                 `json:"cycle_skipped,omitempty"`
}

// ListDirectoriesResponse is the JSON shape returned by GET /api/directories.
// Index is set ONLY in the index-mode filesystem fallback (a guarded or
// truncated root): the entries are filesystem-sourced, the state is the
// CURRENT root's — so a fresh page visit sees the just-finished scan's
// freshness instead of treating it as stale.
type ListDirectoriesResponse struct {
	Path    string           `json:"path"`
	Entries []DirectoryEntry `json:"entries"`
	Index   *IndexState      `json:"index,omitempty"` // same-root index state in the index-mode fallback
}

// ListDirectories handles GET /api/directories?path=/some/dir.
// With ?index=1 (and indexing enabled and the path at/below the input
// root) the listing is served from the source index with per-entry
// evidence; a fallback (stale root, guarded/truncated table, index read
// error) keeps the filesystem read and, for the SAME root, carries the
// index status in `index` (state without rows) so the client can keep
// the freshness/warning the indexed shape shows; any other case keeps
// the existing filesystem read and the existing response shape.
func (h *Handler) ListDirectories(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}

	// Index mode: the flag is present, the feature is on, and the
	// requested path equals the canonical root or is below it.
	// fallbackIndex marks a request that fell back to the filesystem for
	// a path at/below the current root: the response below then carries
	// the same-root index status (state, not rows). The root is captured
	// ONCE here — the same value that decides index-mode eligibility —
	// and reused by the fallback metadata gate below: a config change
	// mid-request must not let a filesystem listing served for the old
	// root carry the NEW root's status. The gate itself compares against
	// the SYMLINK-RESOLVED directory the fallback read below opens —
	// resolved ONCE before the enumeration, and shared with the read —
	// the form scan() stores as IndexState.Root — so the status binds to
	// the tree actually served, not the configured root captured before
	// the read.
	var fallbackIndex bool
	root := canonicalRoot(h.svc.Config.Config().Directories.InputDir)
	if r.URL.Query().Has("index") && h.svc.IndexSvc != nil && h.svc.IndexSvc.Enabled() {
		cleanPath := canonicalRoot(path)
		if cleanPath == root || strings.HasPrefix(cleanPath, indexChildPrefix(root)) {
			entries, ok, err := h.listIndexedChildren(cleanPath)
			switch {
			case err != nil:
				// An index read failure falls back to the filesystem read
				// below — the index is a cache, the tree is the truth.
				log.Printf("index: list %s: %v (falling back to filesystem)", cleanPath, err)
				fallbackIndex = true
			case ok:
				state := h.svc.IndexSvc.Status().State
				resp := IndexedDirectoriesResponse{
					Path:    cleanPath,
					Entries: entries,
					Index:   &state,
				}
				writeJSON(w, http.StatusOK, resp)
				return
			default:
				// Guarded/truncated/stale table: filesystem entries, with
				// the same-root index status below.
				fallbackIndex = true
			}
		}
	}

	// The fallback gate below must compare against the target the read
	// opens, not a fresh post-read lookup: a symlink retargeted between
	// the enumeration and a late EvalSymlinks would pair the old
	// target's entries with the new target's status. Resolve ONCE here,
	// before the read, and let the gate reuse the same value. Only a
	// request that can reach the gate (fell back for an eligible path)
	// pays this I/O — plain requests and non-fallback index requests
	// resolve nothing.
	//
	// The resolution is the OS traversal form, not a lexical clean:
	// EvalSymlinks DIRECTLY on the request path, with no lexical
	// pre-cleaning (resolvedRoot/canonicalRoot Clean before they
	// resolve). A request like root/link/../subdir where link symlinks
	// to /outside/child denotes /outside/subdir at the OS — the
	// symlink is followed before the .. is taken — while a lexical
	// clean collapses link/.. to root and denotes root/subdir; reading
	// the lexical form would enumerate the wrong directory and let the
	// gate attach the root's index status to unrelated entries. On
	// EvalSymlinks error the original path stands UNTOUCHED (degraded
	// behavior: read the lexical path, gate degrades as it does today).
	// On successful resolution the value is the fully-resolved absolute
	// form shared by the read and the containment gate: for a relative
	// request it is EvalSymlinks on the RAW concatenation of the
	// process working directory (os.Getwd) and the request path in ONE
	// pass — no Join, no Clean — so `..` components survive to be
	// traversed by the OS in order against the real working directory
	// (a `..` after a resolved component pops the RESOLVED component),
	// not lexically collapsed against the PWD alias; a lexical Abs of
	// the EvalSymlinks result would collapse `..` against the
	// un-resolved $PWD string and can denote a different directory.
	//
	// The branch per request form:
	//   - absolute: a single EvalSymlinks (its result is already
	//     absolute);
	//   - Windows root-relative (leading separator of EITHER kind — Go
	//     treats \ and / as separators on Windows — with no volume, so
	//     not absolute by filepath's definition): the current volume is
	//     supplied first (only the VolumeName of the working directory,
	//     e.g. C: + \books = C:\books) so the resolved form carries the
	//     drive letter the absolute index root has; if os.Getwd fails,
	//     the path resolves as-is;
	//   - Windows drive-relative (a volume, no separator, e.g.
	//     C:books): the drive's CWD is extracted via Abs of the bare
	//     volume + separator (syscall.FullPathName on Windows) — the
	//     request suffix is NOT cleaned — and the untouched suffix is
	//     resolved raw against it through the same single
	//     EvalSymlinks pass, so `..` keeps OS-traversal semantics;
	//   - ordinary relative: the raw Getwd+path concatenation above.
	// Both volume branches are no-ops on Unix, where VolumeName is
	// always "". On any failure (Getwd, Abs, EvalSymlinks) the original
	// lexical path is used as-is.
	var resolved string
	if fallbackIndex {
		resolved = path
		switch {
		case filepath.IsAbs(path) || strings.HasPrefix(path, string(os.PathSeparator)) || strings.HasPrefix(path, "/"):
			p := path
			if !filepath.IsAbs(path) && filepath.VolumeName(path) == "" {
				// Root-relative without a volume: supply only the
				// current volume (a no-op on Unix).
				if wd, err := os.Getwd(); err == nil {
					p = filepath.VolumeName(wd) + path
				}
			}
			if r, err := filepath.EvalSymlinks(p); err == nil {
				resolved = r
			}
		case filepath.VolumeName(path) != "":
			// Windows drive-relative (e.g. C:books): Abs of the bare
			// volume + separator extracts that drive's OWN working
			// directory WITHOUT cleaning the request suffix (a no-op
			// on Unix, where VolumeName is always ""); the untouched
			// suffix is then resolved raw, the same single-pass way
			// as the ordinary-relative case, so `..` keeps
			// OS-traversal semantics. A leading separator on the
			// suffix is impossible: IsAbs catches C:/books in the
			// absolute case above.
			vol := filepath.VolumeName(path)
			if base, err := filepath.Abs(vol + string(os.PathSeparator)); err == nil {
				if r, err := filepath.EvalSymlinks(base + string(os.PathSeparator) + strings.TrimPrefix(path, vol)); err == nil {
					resolved = r
				}
			}
		default:
			if wd, err := os.Getwd(); err == nil {
				if r, err := filepath.EvalSymlinks(wd + string(os.PathSeparator) + path); err == nil {
					resolved = r
				}
			}
		}
	}
	// The SAME resolved target goes to the read: on the fallback path
	// enumeration and the status gate below bind to one directory, so a
	// symlink retargeted mid-request cannot pair one target's entries
	// with the other's status. When resolved equals path this is the
	// original read; when it differs only by resolution form it
	// denotes the same directory; all other requests keep the original
	// path exactly as before.
	readPath := path
	if fallbackIndex {
		readPath = resolved
	}

	entries, err := readDirectory(readPath)
	if err != nil {
		// readDirectory returns os.Stat/os.ReadDir *os.PathError
		// verbatim; on the fallback path that pathname is the RESOLVED
		// target. Rewrite it to the lexical request path so the error,
		// like the success entries, never discloses the resolved form.
		// Non-fallback requests and non-PathError values pass through
		// unchanged.
		if fallbackIndex {
			var pe *os.PathError
			if errors.As(err, &pe) {
				pe = &os.PathError{Op: pe.Op, Path: path, Err: pe.Err}
				err = pe
			}
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The read above may have enumerated the RESOLVED target; keep the
	// client-facing entry paths LEXICAL (built from the requested path),
	// so the resolved form never leaks into the response. A no-op
	// whenever the read used the original path.
	if fallbackIndex && resolved != path {
		for i := range entries {
			entries[i].Path = filepath.Join(path, entries[i].Name)
		}
	}
	// Mark entries whose source path has a completed book; the flag binds
	// to the final client-facing path above.
	if done := h.doneSourcePaths(pathsOf(entries)); done != nil {
		for i := range entries {
			entries[i].Completed = done[canonicalRoot(entries[i].Path)]
		}
	}

	resp := ListDirectoriesResponse{
		Path:    path,
		Entries: entries,
	}
	// Index-mode fallback: serve the same-READ-root index status alongside
	// the filesystem entries (state, not rows — the entries stay
	// filesystem-sourced). A fresh page visit then sees the just-finished
	// scan's freshness (no spurious rescan queued for a cap-truncated
	// root) and the incomplete-index warning; a state from ANOTHER root
	// (a re-pointed input) is not served for this path. The gate
	// compares against the SAME resolved target the read above
	// enumerated: the read target is the OS-resolved (symlink-aware,
	// traversal-order-preserving) form of the request path, computed
	// ONCE before enumeration and shared by the read and this gate —
	// the form scan() stores as IndexState.Root, so the gate compares
	// like with like. Client-facing paths stay lexical.
	// A symlink below the guarded root resolves to the tree the walk
	// stores as file-symlink rows (never descended), and a
	// symlink-configured root can retarget between the eligibility check
	// and this read; either way the served tree is the RESOLVED target's,
	// and the status must bind to it. The binding is CONTAINMENT, not
	// equality: a fallback read of a DESCENDANT of the indexed root
	// serves the indexed tree's subtree, so it carries the status too —
	// while a sibling that merely shares the root's string prefix is not
	// contained. The gate compares against the resolved directory, not
	// the configured root captured at the top, nor a re-resolved
	// CurrentRoot: the read happened in this request for this path, so a
	// mid-request config change cannot bind the NEW root's status to a
	// listing of the old root's tree. Path resolution runs ONLY here —
	// plain (non-?index) requests and index requests that did not fall
	// back pay zero path-resolution I/O. Residual TOCTOU, accepted by
	// design: the gate binds to the resolved string computed before
	// enumeration; an ancestor component swapped for a symlink before
	// the read's re-open by name stays a window (out-of-root browsing
	// is permitted) — a descriptor-level pin would need an fd-based
	// reader.
	if fallbackIndex {
		state := h.svc.IndexSvc.Status().State
		if state.Root != "" && indexedRootContains(state.Root, resolved) {
			resp.Index = &state
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// doneSourcePaths returns the subset of paths that are completed: a
// completed (status='done') book AND a source that currently exists at the
// path and is plausibly the imported one. The lookup is scoped to the
// lexical forms of the canonical paths being listed — never the full books
// table — so an empty or one-child directory pays one lookup instead of a
// full-table scan on every listing call. Normalization is LEXICAL
// (expandTilde + Clean + Abs via canonicalRoot), never symlink-resolving:
// books.src_path stores the client string verbatim, so a resolved form
// would miss its book — and the IN list carries EVERY lexical form a
// stored alias could take: srcPathForms (tilde, relative, trailing
// separator) plus lexicalDotForms (the "./"-inserted variants), so a
// book imported via a relative or tilde path of the same location, or
// stored with lexical redundancy ("/input/./book", which matches none
// of the Clean'd forms), is found. A done book keeps its original
// src_path after processing (the source move to the completed
// directory is done by the engine, with no Go-side src_path write), so a
// NEW source later arriving at that same path must not be marked completed
// by the stale book: isImportedSource keeps completion bound to a source
// that is there NOW and not newer than the import record. A DB read failure
// degrades to an empty set — the listing must never fail because the flag
// is unavailable.
//
// completionQueryMaxArgs caps one lookup's bind arguments at SQLite's
// host-parameter limit (999): a directory large enough to exceed the
// limit is looked up in several chunked queries whose results merge,
// instead of one oversized query failing and degrading the whole listing
// to no completion flags. The forms per canonical path are the lexical
// forms (srcPathForms, ≤6) plus the "./"-inserted variants
// (lexicalDotForms). lexicalDotForms emits the dot-inserted form with
// every combination of insertions at each interior separator (a 2^(n-1)
// mask over the n-1 interior positions), so a path string of n
// components contributes 2^(n-1)-1 dot-inserted forms plus 3 trailing
// and leading forms (c+"/.", c+"/./", and "./"+c) — exponential in the
// component count, absorbed by the 999-arg chunking budget.
const completionQueryMaxArgs = 999

func (h *Handler) doneSourcePaths(paths []string) map[string]bool {
	canonical := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		c := canonicalRoot(p)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			canonical = append(canonical, c)
		}
	}
	if len(canonical) == 0 {
		return map[string]bool{}
	}
	// books.src_path stores the client string VERBATIM, so a stored row for
	// a clean canonical path C carries C in any lexical form that
	// canonicalRoot maps to C (srcPathForms), and MAY carry lexical
	// redundancy (a client-built "/input/./book" or a trailing "/.") that
	// matches none of the Clean'd forms. lexicalDotForms emits the
	// "./"-inserted variants of C that canonicalRoot also maps to C, so
	// the IN list is a superset that reaches such aliases, O(entries);
	// the Go-side canonicalRoot membership check below makes the match
	// EXACT, so the superset can never mark a path that is not being
	// listed.
	var args []any
	seenForm := make(map[string]struct{})
	addForm := func(f string) {
		if _, ok := seenForm[f]; !ok {
			seenForm[f] = struct{}{}
			args = append(args, f)
		}
	}
	for _, c := range canonical {
		for _, f := range srcPathForms(c) {
			addForm(f)
		}
		for _, f := range lexicalDotForms(c) {
			addForm(f)
		}
	}
	m := make(map[string]bool, len(canonical))
	for start := 0; start < len(args); start += completionQueryMaxArgs {
		end := start + completionQueryMaxArgs
		if end > len(args) {
			end = len(args)
		}
		rows, err := h.svc.DB.Query(
			"SELECT src_path, created_at FROM books WHERE status = 'done' AND src_path IN ("+
				strings.Repeat("?,", len(args[start:end])-1)+"?)",
			args[start:end]...,
		)
		if err != nil {
			return nil
		}
		for rows.Next() {
			// created_at is NULLABLE (the schema's DEFAULT does not make
			// it NOT NULL): a NULL timestamp reaches the documented
			// existence fallback (importTime("") -> zero time), so Scan
			// must accept NULL instead of silently dropping the row.
			var (
				p       string
				created sql.NullString
			)
			if rows.Scan(&p, &created) == nil {
				c := canonicalRoot(p)
				if _, ok := seen[c]; ok && isImportedSource(c, importTime(created.String)) {
					m[c] = true
				}
			}
		}
		// A late iteration (or close) error degrades to the empty set
		// (nil): a partial map would mark an arbitrary subset completed,
		// which is worse than marking nothing. Mirrors the index listing's
		// treatment of late row errors.
		if rows.Close() != nil || rows.Err() != nil {
			return nil
		}
	}
	return m
}

// srcPathForms returns every lexical form a stored books.src_path for the
// clean canonical path c could take: the client string is stored VERBATIM
// and canonicalRoot (expandTilde + Clean + Abs) maps each of these to c —
// the absolute form, with a trailing separator, the tilde form (under the
// user's home, in BOTH the separator spelling and its forward-slash
// spelling — expandTilde recognizes only a "~/" prefix), and the
// relative form (under the server's working directory). Duplicates
// (e.g. cwd == home) collapse to one entry.
func srcPathForms(c string) []string {
	sep := string(filepath.Separator)
	forms := []string{c, c + sep}
	add := func(f ...string) {
		for _, x := range f {
			dup := false
			for _, y := range forms {
				if x == y {
					dup = true
					break
				}
			}
			if !dup {
				forms = append(forms, x)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = filepath.Clean(home)
		switch {
		case c == home:
			add("~" + sep) // expandTilde("~/") = home
		case strings.HasPrefix(c, home+sep):
			t := "~" + c[len(home):] // e.g. ~/books/done
			// expandTilde recognizes ONLY a "~/" prefix, so on
			// Windows a "~"-spelled form with backslash separators
			// ("~\books\done") never expands: also emit the
			// forward-slash spelling of the same relative path.
			if windows := filepath.Separator != '/'; windows {
				tFS := "~" + strings.ReplaceAll(c[len(home):], sep, "/")
				add(t, t+sep, tFS, tFS+"/")
			} else {
				add(t, t+sep)
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		cwd = filepath.Clean(cwd)
		switch {
		case c == cwd:
			add(".")
		case strings.HasPrefix(c, cwd+sep):
			if r, err := filepath.Rel(cwd, c); err == nil && !strings.HasPrefix(r, "..") {
				add(r, r+sep)
			}
		}
	}
	return forms
}

// lexicalDotForms returns the lexical-redundant variants of the clean
// canonical path c that a VERBATIM-stored books.src_path could take and
// that canonicalRoot (Clean) maps back to c: at each interior separator,
// the dot-inserted form (e.g. /input/./book or C:\input\.\book) and the
// double-separator form (e.g. /input//book or C:\input\\book), in BOTH
// the '/' spelling and the '\\' spelling on Windows (a verbatim-stored
// src_path may spell interior separators with either); on Linux the two
// spellings coincide, so each position yields a single spelling and the
// emitted forms are byte-for-byte unchanged; the trailing forms c+"/."
// and c+"/./"; and the leading "./" form ("./"+c, which Clean maps back
// to c because "./" is a no-op prefix before an absolute path). Each
// interior position carries a dot-inserted form with every combination
// of insertions at the other positions, so a stored value with dot
// segments at SEVERAL interior positions at once (a client that inserts
// "./" at each "/") is reachable too. The count is bounded by the
// path's component count, not the directory's — a stored value with
// lexical redundancy of its OWN location is reachable, while a book
// stored under a DIFFERENT location is not fetched.
func lexicalDotForms(c string) []string {
	forms := []string{}
	if c == "" || c == "/" {
		return forms
	}
	rest := strings.TrimSuffix(c, "/")
	windows := filepath.Separator != '/'
	var seps []int
	for i := range len(rest) {
		if rest[i] == '/' || rest[i] == filepath.Separator {
			seps = append(seps, i)
		}
	}
	// dotInserted tracks, for each interior separator position, whether
	// a "./" was inserted AT that position (the other positions keep the
	// plain separator), so a stored value with dot segments at several
	// interior positions at once is emitted too — not only the
	// one-position forms.
	dotInserted := make([]bool, len(seps))
	for mask := 0; mask < 1<<len(seps); mask++ {
		for j := range seps {
			dotInserted[j] = mask&(1<<j) != 0
		}
		var sb strings.Builder
		prev := 0
		for j, i := range seps {
			if dotInserted[j] {
				sb.WriteString(rest[prev:i])
				sb.WriteString("/./")
			} else {
				sb.WriteString(rest[prev:i])
				sb.WriteByte('/')
			}
			prev = i + 1
		}
		sb.WriteString(rest[prev:])
		form := sb.String()
		if windows && strings.ContainsRune(rest, filepath.Separator) {
			// A verbatim-stored src_path may spell interior separators
			// with either separator kind on Windows: emit the '\\'
			// spelling of the form too.
			alt := strings.ReplaceAll(form, "/", string(filepath.Separator))
			if alt != form {
				forms = append(forms, alt)
			}
		}
		forms = append(forms, form)
	}
	return append(forms, "./"+rest, rest+"/.", rest+"/./")
}

// importTime parses books.created_at (SQLite datetime('now'): UTC, second
// granularity). The parse is pinned to time.UTC: a location-less parse
// yields a local-zone time, which would shift the mtime comparison by the
// local offset. A missing or unparseable value yields the zero time: the
// identity check then falls back to existence alone.
func importTime(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t
}

// isImportedSource reports whether the source currently at p is plausibly
// the source the done book, imported at importedAt, was processed from. A
// stat failure (vanished, unreadable) is treated as absent: a completed
// flag must never outlive its source. The schema records no size or hash
// of the source at import time — books.created_at is the only import-time
// identity it carries — so the check is a heuristic with an explicit
// direction: a source whose mtime is NEWER than the import record appeared
// (or changed) after the import, so it is a REPLACEMENT and the path is
// not completed; at or older is accepted. The comparison is made at the
// database's second granularity: a source whose sub-second mtime falls
// inside the import's own second is treated as the imported source.
// Residual limitation: a replacement written in the same second as the
// import (any sub-second offset) is indistinguishable from the imported
// source, and a replacement with an artificially aged mtime passes.
func isImportedSource(p string, importedAt time.Time) bool {
	fi, err := os.Stat(p)
	if err != nil {
		return false
	}
	if importedAt.IsZero() {
		return true
	}
	// Compare at the precision the database records (created_at is
	// second-granularity): a source written fractionally into the import's
	// own second is treated as the imported source, not a later
	// replacement.
	return !fi.ModTime().Truncate(time.Second).After(importedAt)
}

// pathsOf extracts the entry paths for a scoped completion lookup.
func pathsOf(entries []DirectoryEntry) []string {
	paths := make([]string, len(entries))
	for i := range entries {
		paths[i] = entries[i].Path
	}
	return paths
}

// StreamDirectories handles GET /api/directories/stream?path=/some/dir.
// Outputs NDJSON with one JSON object per line per directory entry.
func (h *Handler) StreamDirectories(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")

	entries, err := readDirectory(path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if done := h.doneSourcePaths(pathsOf(entries)); done != nil {
		for i := range entries {
			entries[i].Completed = done[canonicalRoot(entries[i].Path)]
		}
	}

	enc := json.NewEncoder(w)
	for _, entry := range entries {
		if err := enc.Encode(entry); err != nil {
			return
		}
	}
}

// GetDirectoryTreeResponse is the JSON shape returned by GET /api/directories/tree.
type GetDirectoryTreeResponse struct {
	Path    string               `json:"path"`
	Entries []DirectoryTreeEntry `json:"entries"`
}

// GetDirectoryTree handles GET /api/directories/tree?path=/some/dir&max_depth=50.
func (h *Handler) GetDirectoryTree(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}

	maxDepth := 50
	if s := r.URL.Query().Get("max_depth"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			maxDepth = n
		}
	}

	entries := buildDirectoryTree(path, maxDepth, 0, nil)

	writeJSON(w, http.StatusOK, GetDirectoryTreeResponse{
		Path:    path,
		Entries: entries,
	})
}

// buildDirectoryTree recursively builds a tree of DirectoryTreeEntry nodes.
// visited tracks resolved (real) paths to prevent infinite loops from symlinks.
func buildDirectoryTree(dir string, maxDepth, currentDepth int, visited map[string]struct{}) []DirectoryTreeEntry {
	if currentDepth >= maxDepth {
		return nil
	}

	if visited == nil {
		visited = make(map[string]struct{})
	}

	// Resolve symlinks for cycle detection
	resolved, err := filepath.EvalSymlinks(dir)
	if err == nil {
		if _, ok := visited[resolved]; ok {
			// Cycle detected — skip this directory
			return nil
		}
		visited[resolved] = struct{}{}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	result := make([]DirectoryTreeEntry, 0, len(entries))
	for _, e := range entries {
		// Skip hidden files and directories
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}

		fullPath := filepath.Join(dir, e.Name())
		isDir := e.IsDir()

		entry := DirectoryTreeEntry{
			Name:        e.Name(),
			Path:        fullPath,
			IsDirectory: isDir,
		}

		info, err := e.Info()
		if err == nil {
			entry.Size = info.Size()
		}

		if isDir {
			entry.Children = buildDirectoryTree(fullPath, maxDepth, currentDepth+1, visited)
		}

		result = append(result, entry)
	}

	// Sort: directories first, then files, alphabetically within each group
	sortTree(result)
	return result
}

// sortTree sorts directory tree entries: directories before files, alphabetical within.
func sortTree(entries []DirectoryTreeEntry) {
	for i := 0; i < len(entries)-1; i++ {
		for j := i + 1; j < len(entries); j++ {
			if entries[i].IsDirectory && !entries[j].IsDirectory {
				entries[i], entries[j] = entries[j], entries[i]
			} else if entries[i].IsDirectory == entries[j].IsDirectory {
				if entries[i].Name > entries[j].Name {
					entries[i], entries[j] = entries[j], entries[i]
				}
			}
		}
	}
}

// readDirectory reads the given path and returns a list of entries.
func readDirectory(path string) ([]DirectoryEntry, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, os.ErrInvalid
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}

	result := make([]DirectoryEntry, 0, len(entries))
	for _, e := range entries {
		// Skip hidden files and directories
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}

		entry := DirectoryEntry{
			Name: e.Name(),
			Path: filepath.Join(path, e.Name()),
		}
		info, err := e.Info()
		if err == nil {
			entry.Size = info.Size()
			entry.ModTime = info.ModTime().UTC().Format("2006-01-02T15:04:05Z")
		}

		if e.IsDir() {
			entry.Type = "dir"
		} else {
			entry.Type = "file"
		}

		result = append(result, entry)
	}

	// Sort: directories first, then files, alphabetically within each group
	// (simple sort for now)
	_ = sortDir(result)

	return result, nil
}

// sortDir sorts directories before files, alphabetically within each group.
func sortDir(entries []DirectoryEntry) []DirectoryEntry {
	for i := 0; i < len(entries)-1; i++ {
		for j := i + 1; j < len(entries); j++ {
			// Directories come before files
			if entries[i].Type == "file" && entries[j].Type == "dir" {
				entries[i], entries[j] = entries[j], entries[i]
			} else if entries[i].Type == entries[j].Type {
				// Alphabetical within same type
				if entries[i].Name > entries[j].Name {
					entries[i], entries[j] = entries[j], entries[i]
				}
			}
		}
	}
	return entries
}
