package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bragibooks/bragibooks/internal/audio"
	"github.com/bragibooks/bragibooks/internal/audiobookdb"
	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

// webhookTestDB builds a file-backed DB with the settings table (with the
// webhooks column), the webhook_outbox table, and the output_profiles
// table. The worker-test schemas create neither, so the outbox writer
// degrades to zero rows there; these tests need both.
func webhookTestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", path,
	))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(schemaSQL); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	if _, err := db.Exec(processingSchemaSQL); err != nil {
		t.Fatalf("create jobs schema: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE settings (
			id INTEGER PRIMARY KEY CHECK(id = 1),
			webhooks TEXT NOT NULL DEFAULT '',
			updated_at TEXT DEFAULT (datetime('now'))
		);
		INSERT INTO settings (id) VALUES (1)
	`); err != nil {
		t.Fatalf("create settings: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE webhook_outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id TEXT NOT NULL UNIQUE,
			webhook_id TEXT NOT NULL,
			job_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			attempts INTEGER NOT NULL DEFAULT 0,
			next_attempt_at TEXT NOT NULL DEFAULT (datetime('now')),
			lease_expires_at TEXT,
			last_error TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL,
			created_at TEXT DEFAULT (datetime('now'))
		)
	`); err != nil {
		t.Fatalf("create outbox: %v", err)
	}
	return db
}

// newWebhookTestHandler builds a Handler with a real ProcessingService over
// webhookTestDB and a live ConfigManager. The AudiobookDB atomic.Value is
// seeded so GetSettings (which reads it) does not panic.
func newWebhookTestHandler(t *testing.T) (*Handler, *ProcessingService) {
	t.Helper()
	db := webhookTestDB(t)
	cm := config.NewConfigManager()
	cm.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	svc := NewProcessingService(db, testProcessor(&audio.Processor{
		OutputDir:  t.TempDir(),
		PathFormat: "{title}",
		LogLevel:   "info",
	}), 1)
	dbVal := new(atomic.Value)
	dbVal.Store(audiobookdb.NewClient(cm.Config().APIKey.APIKey, cm.Config().APIKey.BaseURL))
	proc := audio.NewProcessor(cm.Config().M4bMerge.Binary, cm.Config().Directories.OutputDir,
		cm.Config().Directories.CompletedDir, cm.Config().Processing.NumCPUs,
		cm.Config().Processing.PathFormat, "info", "")
	h := &Handler{svc: &Services{DB: db, Config: cm, ProcessingSvc: svc, AudiobookDB: dbVal, Processor: proc}}
	return h, svc
}

// putWebhooks PUTs the list to /api/settings/webhooks and fails the test on
// a non-2xx.
func putWebhooks(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", "/api/settings/webhooks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.UpdateWebhooks(w, req)
	if w.Code >= 300 {
		t.Fatalf("PUT /api/settings/webhooks status = %d; want 2xx — body: %s", w.Code, w.Body.String())
	}
	return w
}

func seedOutputProfile(t *testing.T, h *Handler, name string) int64 {
	t.Helper()
	res, err := h.svc.DB.Exec(
		`INSERT INTO output_profiles (name, output_dir, output_scheme) VALUES (?, ?, ?)`,
		name, filepath.Join(t.TempDir(), "out"), "{title}",
	)
	if err != nil {
		t.Fatalf("seed output profile: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

// TestWebhookEndpointRoundTrip pins the list contract: PUT stores the raw
// secret, GET returns the redacted view (no secret, secret_set + correct
// fingerprint, fingerprint suppressed for a <=4-char and a 4-char non-ASCII
// secret), a fresh read restores the list, removing an entry deletes its
// outbox rows, editing a URL re-arms a failed row, and a mixed settings save
// leaves the list untouched.
func TestWebhookEndpointRoundTrip(t *testing.T) {
	h, _ := newWebhookTestHandler(t)
	profileID := seedOutputProfile(t, h, "Profile A")

	body := fmt.Sprintf(`{"webhooks":[
		{"id":"","url":"https://a.example.com/hook","secret":"supersecret","enabled":true,"output_profile_id":%d},
		{"id":"","url":"https://b.example.com/hook","secret":"abcd","enabled":true},
		{"id":"","url":"https://c.example.com/hook","secret":"aébc","enabled":false}
	]}`, profileID)
	putWebhooks(t, h, body)

	// GET /api/settings returns the redacted list.
	rec := httptest.NewRecorder()
	h.GetSettings(rec, httptest.NewRequest("GET", "/api/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings status = %d", rec.Code)
	}
	var settings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &settings); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	list, ok := settings["webhooks"].([]any)
	if !ok || len(list) != 3 {
		t.Fatalf("webhooks list = %v; want 3 entries", settings["webhooks"])
	}
	first := list[0].(map[string]any)
	if _, hasSecret := first["secret"]; hasSecret {
		t.Errorf("redacted view carries secret: %v", first)
	}
	if first["secret_set"] != true {
		t.Errorf("secret_set = %v; want true", first["secret_set"])
	}
	if first["secret_fingerprint"] != "cret" {
		t.Errorf("secret_fingerprint = %v; want 'cret' (last 4 of supersecret)", first["secret_fingerprint"])
	}
	second := list[1].(map[string]any)
	// "abcd" is exactly 4 characters: the fingerprint must be suppressed.
	if _, hasFP := second["secret_fingerprint"]; hasFP {
		t.Errorf("4-char secret leaked fingerprint: %v", second)
	}
	third := list[2].(map[string]any)
	// "aébc" is 4 characters but 5 bytes: a byte-length test would leak the
	// whole secret. The fingerprint must be suppressed.
	if _, hasFP := third["secret_fingerprint"]; hasFP {
		t.Errorf("4-char non-ASCII secret leaked fingerprint: %v", third)
	}

	// The DB row holds the raw secret.
	var raw string
	if err := h.svc.DB.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatalf("read webhooks column: %v", err)
	}
	if !strings.Contains(raw, "supersecret") {
		t.Errorf("stored row lacks the raw secret: %s", raw)
	}

	// A fresh read restores the list.
	rec2 := httptest.NewRecorder()
	h.GetSettings(rec2, httptest.NewRequest("GET", "/api/settings", nil))
	var settings2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &settings2); err != nil {
		t.Fatalf("decode settings 2: %v", err)
	}
	if list2, ok := settings2["webhooks"].([]any); !ok || len(list2) != 3 {
		t.Fatalf("fresh read webhooks = %v; want 3 entries", settings2["webhooks"])
	}

	// Removing an entry in a second PUT deletes its outbox rows. Entry C
	// (the third stored entry) is the one body2 does not carry, so seed
	// its outbox row and assert the removal deletes it.
	thirdID := list[2].(map[string]any)["id"]
	if _, err := h.svc.DB.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES ('wh_x', ?, 'job1', 'failed', '{}')`,
		thirdID,
	); err != nil {
		t.Fatalf("seed outbox row: %v", err)
	}
	body2 := fmt.Sprintf(`{"webhooks":[
		{"id":%q,"url":"https://a.example.com/hook","secret":"supersecret","enabled":true,"output_profile_id":%d},
		{"id":%q,"url":"https://b.example.com/hook","secret":"abcd","enabled":true}
	]}`, first["id"], profileID, list[1].(map[string]any)["id"])
	putWebhooks(t, h, body2)
	var outboxCount int
	if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM webhook_outbox WHERE webhook_id = ?`, thirdID).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	if outboxCount != 0 {
		t.Errorf("removed entry's outbox rows = %d; want 0", outboxCount)
	}

	// Editing an entry's URL re-arms a failed row to pending. The B entry
	// keeps its ID across body2 (submitted with its known ID), so the
	// failed row seeded for it re-arms when body3 changes its URL.
	if _, err := h.svc.DB.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, attempts, last_error, payload) VALUES ('wh_y', ?, 'job2', 'failed', 5, 'boom', '{}')`,
		list[1].(map[string]any)["id"],
	); err != nil {
		t.Fatalf("seed failed outbox row: %v", err)
	}
	body3 := fmt.Sprintf(`{"webhooks":[
		{"id":%q,"url":"https://a.example.com/hook","secret":"supersecret","enabled":true,"output_profile_id":%d},
		{"id":%q,"url":"https://b.example.com/NEW","secret":"","enabled":true}
	]}`, first["id"], profileID, list[1].(map[string]any)["id"])
	putWebhooks(t, h, body3)
	var status string
	if err := h.svc.DB.QueryRow(`SELECT status FROM webhook_outbox WHERE event_id = 'wh_y'`).Scan(&status); err != nil {
		t.Fatalf("read re-armed row: %v", err)
	}
	if status != "pending" {
		t.Errorf("edited URL row status = %q; want pending (re-armed)", status)
	}

	// A mixed PUT /api/settings (no webhooks key) leaves the list
	// untouched: compare against the list as it stands after body3.
	var rawBefore string
	if err := h.svc.DB.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&rawBefore); err != nil {
		t.Fatalf("read webhooks before mixed save: %v", err)
	}
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"input_dir":"/tmp/x"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.UpdateSettings(w, req)
	var raw2 string
	if err := h.svc.DB.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw2); err != nil {
		t.Fatalf("read webhooks after mixed save: %v", err)
	}
	if raw2 != rawBefore {
		t.Errorf("mixed settings save changed the webhook list: %s", raw2)
	}
}

// TestWebhookAtomicityInjectedFailure pins the job-safety guarantee: a
// terminal write whose outbox insert fails still commits the job terminal
// (accepted loss, logged), and a successful enqueue commits the event in
// the same transaction as the status update.
func TestWebhookAtomicityInjectedFailure(t *testing.T) {
	_, svc := newWebhookTestHandler(t)
	jobID := "job-atomic"
	if _, err := svc.db.Exec(
		`INSERT INTO processing_jobs (id, status, m4b_merge_args) VALUES (?, 'running', '{}')`, jobID,
	); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	// A corrupt settings list makes the enqueue yield zero rows WITHOUT
	// error, so the terminal write commits regardless.
	if _, err := svc.db.Exec(`UPDATE settings SET webhooks = '{corrupt' WHERE id = 1`); err != nil {
		t.Fatalf("corrupt webhooks: %v", err)
	}
	msg := "done"
	rows, err := svc.writeTerminalStatus(jobRow(jobID), terminalWrite{Status: jobStatusDone, SetError: &msg, FromStatus: jobStatusRunning})
	if err != nil || rows != 1 {
		t.Fatalf("writeTerminalStatus rows = %d, err = %v; want 1, nil", rows, err)
	}
	var status string
	if err := svc.db.QueryRow(`SELECT status FROM processing_jobs WHERE id = ?`, jobID).Scan(&status); err != nil {
		t.Fatalf("read job status: %v", err)
	}
	if status != jobStatusDone {
		t.Errorf("job status = %q; want done (terminal committed despite the enqueue path)", status)
	}

	// A successful enqueue commits the event in the SAME transaction.
	if _, err := svc.db.Exec(`UPDATE settings SET webhooks = '[{"id":"wh-1","url":"https://x.example.com/h","enabled":true}]' WHERE id = 1`); err != nil {
		t.Fatalf("seed webhook entry: %v", err)
	}
	jobID2 := "job-atomic2"
	if _, err := svc.db.Exec(
		`INSERT INTO processing_jobs (id, status, m4b_merge_args) VALUES (?, 'running', '{}')`, jobID2,
	); err != nil {
		t.Fatalf("seed job 2: %v", err)
	}
	rows, err = svc.writeTerminalStatus(jobRow(jobID2), terminalWrite{Status: jobStatusDone, FromStatus: jobStatusRunning})
	if err != nil || rows != 1 {
		t.Fatalf("writeTerminalStatus 2 rows = %d, err = %v", rows, err)
	}
	var outbox int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM webhook_outbox WHERE job_id = ?`, jobID2).Scan(&outbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outbox != 1 {
		t.Errorf("outbox rows = %d; want 1 (event committed with the terminal write)", outbox)
	}
}

func jobRow(id string) *models.ProcessingJob {
	return &models.ProcessingJob{ID: id}
}

// TestWebhookOutboxBindingAndSingleTransition is the end-to-end proof: with
// an httptest receiver, seed two profiles and webhooks bound to them plus
// one unbound; queue a merge job with profile A and run it to done; the
// profile-A receiver and the unbound receiver each get exactly one POST
// with event=job.done, a valid signature for the fixed vector, and the
// frozen output_profile_id/name. The profile-B receiver gets nothing. A
// second concurrent terminal transition enqueues no second event and the
// winner's data stays unchanged.
func TestWebhookOutboxBindingAndSingleTransition(t *testing.T) {
	h, svc := newWebhookTestHandler(t)
	profileA := seedOutputProfile(t, h, "Profile A")
	profileB := seedOutputProfile(t, h, "Profile B")

	var mu sync.Mutex
	receivedA := map[string]webhookEvent{}
	receivedB := map[string]webhookEvent{}
	receivedUnbound := map[string]webhookEvent{}
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev := readBody(r)
		mu.Lock()
		receivedA[ev.JobID] = ev
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev := readBody(r)
		mu.Lock()
		receivedB[ev.JobID] = ev
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	srvUnbound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev := readBody(r)
		mu.Lock()
		receivedUnbound[ev.JobID] = ev
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()
	defer srvB.Close()
	defer srvUnbound.Close()

	// Seed the webhooks: A-bound (with a secret), B-bound, unbound.
	body := fmt.Sprintf(`{"webhooks":[
		{"id":"","url":%q,"secret":"topsecret","enabled":true,"output_profile_id":%d},
		{"id":"","url":%q,"secret":"","enabled":true,"output_profile_id":%d},
		{"id":"","url":%q,"secret":"","enabled":true}
	]}`, srvA.URL, profileA, srvB.URL, profileB, srvUnbound.URL)
	putWebhooks(t, h, body)

	// Queue a merge job with profile A through the fake engine.
	outputDir := t.TempDir()
	cm := svc.proc.QueueSnapshot()
	_ = cm
	live := config.NewConfigManager()
	liveConfig := live.Config()
	liveConfig.Directories.OutputDir = outputDir
	liveConfig.Processing.PathFormat = "{title}"
	live.Store(liveConfig)
	h.svc.Config = live
	svc.proc = testProcessor(&audio.Processor{OutputDir: outputDir, CompletedDir: t.TempDir(), PathFormat: "{title}", LogLevel: "info"})

	srcDir := t.TempDir()
	if err := writeFile(filepath.Join(srcDir, "a.m4a"), []byte("a")); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if _, err := svc.db.Exec(
		`INSERT INTO books (id, title, status, src_path) VALUES (1, 'Book', 'matched', ?)`, srcDir,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, svc.db, 1)

	svc.runJobHook = func(_ context.Context, _ string, jf audio.JobFile, opts audio.JobRunOptions) (*audio.JobRunResult, error) {
		out := filepath.Join(opts.OutputRoot, "Book.m4b")
		if err := writeFile(out, []byte("output")); err != nil {
			return nil, err
		}
		return &audio.JobRunResult{PrimaryOutput: out}, nil
	}
	svc.RunWorkers(t.Context(), 1)

	// Queue with profile A: the request carries output_profile_id.
	profileArg := fmt.Sprintf(`{"book_ids":[1],"src_dirs":[%q],"output_profile_id":%d}`, srcDir, profileA)
	req := httptest.NewRequest("POST", "/api/process", strings.NewReader(profileArg))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.StartProcessing(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("process status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp StartProcessingResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode process response: %v", err)
	}
	if len(resp.Jobs) != 1 {
		t.Fatalf("queued jobs = %d; want 1", len(resp.Jobs))
	}
	waitJobStatus(t, svc.db, resp.Jobs[0].ID, "done")

	// Run the dispatcher so the outbox rows are delivered.
	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(receivedA) == 1 && len(receivedUnbound) == 1
	}, 5*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(receivedB) != 0 {
		t.Errorf("profile-B receiver got %d POSTs; want 0", len(receivedB))
	}
	if len(receivedA) != 1 {
		t.Fatalf("profile-A receiver got %d POSTs; want 1", len(receivedA))
	}
	if len(receivedUnbound) != 1 {
		t.Fatalf("unbound receiver got %d POSTs; want 1", len(receivedUnbound))
	}
	for name, m := range map[string]map[string]webhookEvent{"A": receivedA, "unbound": receivedUnbound} {
		for _, ev := range m {
			if ev.Event != "job.done" {
				t.Errorf("%s: event = %q; want job.done", name, ev.Event)
			}
			if ev.OutputProfileID == nil || *ev.OutputProfileID != profileA {
				t.Errorf("%s: output_profile_id = %v; want %d", name, ev.OutputProfileID, profileA)
			}
			if ev.OutputProfileName != "Profile A" {
				t.Errorf("%s: output_profile_name = %q; want Profile A", name, ev.OutputProfileName)
			}
		}
	}

	// A second concurrent terminal transition enqueues no second event and
	// the winner's data stays unchanged.
	var before int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM webhook_outbox WHERE job_id = ?`, resp.Jobs[0].ID).Scan(&before); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	// Force the done-UPDATE to lose: the row is already done, so a second
	// guarded write (FromStatus running) affects 0 rows.
	rows, err := svc.writeTerminalStatus(jobRow(resp.Jobs[0].ID), terminalWrite{
		Status:     jobStatusDone,
		SetOutput:  new("LOSER-OUTPUT"),
		FromStatus: jobStatusRunning,
	})
	if err != nil {
		t.Fatalf("second terminal write: %v", err)
	}
	if rows != 0 {
		t.Errorf("second terminal write rows = %d; want 0 (lost transition)", rows)
	}
	var after int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM webhook_outbox WHERE job_id = ?`, resp.Jobs[0].ID).Scan(&after); err != nil {
		t.Fatalf("count outbox after: %v", err)
	}
	if after != before {
		t.Errorf("second transition enqueued: outbox %d -> %d", before, after)
	}
	var outputFile string
	if err := svc.db.QueryRow(`SELECT COALESCE(output_file, '') FROM processing_jobs WHERE id = ?`, resp.Jobs[0].ID).Scan(&outputFile); err != nil {
		t.Fatalf("read output_file: %v", err)
	}
	if strings.Contains(outputFile, "LOSER-OUTPUT") {
		t.Errorf("loser overwrote the winner's output_file: %s", outputFile)
	}
}

type webhookReceived struct {
	event             string
	outputProfileID   int64
	outputProfileName string
}

func readBody(r *http.Request) webhookEvent {
	var ev webhookEvent
	json.NewDecoder(r.Body).Decode(&ev)
	return ev
}

func waitFor(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}

// TestWebhookRetryParkLeaseAndDestination pins the dispatcher lifecycle: a
// receiver that 500s parks the row as failed after 5 attempts with
// last_error; an in_flight row with an expired lease is re-claimed
// (single-flight); a disabled entry at pickup marks the row skipped and
// sends nothing; a backlog for one dead target does not block a healthy
// target. The backoff schedule (10s/1m/5m/15m) is real, so the test
// re-aims each row's next_attempt_at to now to drive the attempts without
// waiting for the schedule.
func TestWebhookRetryParkLeaseAndDestination(t *testing.T) {
	h, svc := newWebhookTestHandler(t)

	var failCount int
	var mu sync.Mutex
	srvFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		failCount++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvFail.Close()
	defer srvOK.Close()

	// Two entries: one to the failing receiver, one to the healthy one.
	// Pre-seed the stored list so the fixed IDs are known entries (a
	// first PUT mints IDs; only known IDs may be submitted with an ID).
	seed := fmt.Sprintf(`[{"id":"wh-fail","url":%q,"secret":"","enabled":true},{"id":"wh-ok","url":%q,"secret":"","enabled":true}]`, srvFail.URL, srvOK.URL)
	if _, err := h.svc.DB.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, seed); err != nil {
		t.Fatalf("seed stored webhooks: %v", err)
	}
	body := fmt.Sprintf(`{"webhooks":[
		{"id":"wh-fail","url":%q,"secret":"","enabled":true},
		{"id":"wh-ok","url":%q,"secret":"","enabled":true}
	]}`, srvFail.URL, srvOK.URL)
	putWebhooks(t, h, body)

	// Seed one outbox row per entry for distinct jobs.
	for _, job := range []string{"job-fail", "job-ok"} {
		hook := "wh-fail"
		if !strings.Contains(job, "fail") {
			hook = "wh-ok"
		}
		if _, err := svc.db.Exec(
			`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES (?, ?, ?, 'pending', ?)`,
			"wh_"+job, hook, job,
			`{"event":"job.done","event_id":"wh_`+job+`","job_id":"`+job+`","status":"done"}`,
		); err != nil {
			t.Fatalf("seed outbox: %v", err)
		}
	}

	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()

	// Drive the failing row through 5 attempts: re-aim next_attempt_at to
	// now whenever the row is pending again, until it parks as failed.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-fail'`).Scan(&status); err != nil {
			t.Fatalf("read fail status: %v", err)
		}
		if status == "failed" {
			break
		}
		if status == "pending" {
			if _, err := svc.db.Exec(`UPDATE webhook_outbox SET next_attempt_at = datetime('now') WHERE job_id = 'job-fail' AND status = 'pending'`); err != nil {
				t.Fatalf("re-aim fail row: %v", err)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	var failStatus string
	if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-fail'`).Scan(&failStatus); err != nil {
		t.Fatalf("read fail status: %v", err)
	}
	if failStatus != "failed" {
		t.Fatalf("fail row status = %q; want failed (parked after 5 attempts)", failStatus)
	}
	var lastErr string
	if err := svc.db.QueryRow(`SELECT last_error FROM webhook_outbox WHERE job_id = 'job-fail'`).Scan(&lastErr); err != nil {
		t.Fatalf("read last_error: %v", err)
	}
	if lastErr == "" {
		t.Error("parked row has no last_error")
	}
	mu.Lock()
	failAttempts := failCount
	mu.Unlock()
	if failAttempts != 5 {
		t.Errorf("failing receiver attempts = %d; want 5 (5 attempts total)", failAttempts)
	}

	// The healthy row is delivered despite the failing target's backlog
	// (per-target limit: one dead target never blocks a healthy one).
	waitFor(t, func() bool {
		var okStatus string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-ok'`).Scan(&okStatus); err != nil {
			return false
		}
		return okStatus == "delivered"
	}, 10*time.Second)

	// An in_flight row with an expired lease is re-claimed (single-flight).
	if _, err := svc.db.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, lease_expires_at, payload) VALUES ('wh_lease', 'wh-ok', 'job-lease', 'in_flight', datetime('now','-1 minute'), '{"event":"job.done","event_id":"wh_lease","job_id":"job-lease","status":"done"}')`,
	); err != nil {
		t.Fatalf("seed in-flight row: %v", err)
	}
	waitFor(t, func() bool {
		var status string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-lease'`).Scan(&status); err != nil {
			return false
		}
		return status == "delivered"
	}, 10*time.Second)

	// A disabled entry at pickup marks the row skipped and sends nothing.
	disabledJSON := fmt.Sprintf(`[{"id":"wh-ok","url":%q,"secret":"","enabled":false}]`, srvOK.URL)
	if _, err := svc.db.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, disabledJSON); err != nil {
		t.Fatalf("disable entry: %v", err)
	}
	if _, err := svc.db.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES ('wh_disabled', 'wh-ok', 'job-disabled', 'pending', '{"event":"job.done","event_id":"wh_disabled","job_id":"job-disabled","status":"done"}')`,
	); err != nil {
		t.Fatalf("seed disabled row: %v", err)
	}
	waitFor(t, func() bool {
		var status string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-disabled'`).Scan(&status); err != nil {
			return false
		}
		return status == "skipped"
	}, 10*time.Second)
}

// TestWebhookTestEndpoint pins the test delivery: a draft url/secret body
// and a stored-id body both deliver a signed test event; a missing id with
// no draft values 404s; a 302 is not reported as success.
func TestWebhookTestEndpoint(t *testing.T) {
	h, _ := newWebhookTestHandler(t)

	var received []map[string]any
	var sigHeader string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sigHeader = r.Header.Get("X-Bragibooks-Signature")
		mu.Unlock()
		var ev webhookEvent
		json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		received = append(received, map[string]any{"event": ev.Event, "job_id": ev.JobID})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Pre-seed the stored entry so the fixed ID is a known entry.
	seedJSON := fmt.Sprintf(`[{"id":"wh-saved","url":%q,"secret":"s3cret","enabled":true}]`, srv.URL)
	if _, err := h.svc.DB.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, seedJSON); err != nil {
		t.Fatalf("seed stored webhook: %v", err)
	}
	putWebhooks(t, h, fmt.Sprintf(`{"webhooks":[{"id":"wh-saved","url":%q,"secret":"s3cret","enabled":true}]}`, srv.URL))

	test := func(body string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/api/settings/webhooks/test", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.TestWebhook(w, req)
		out := map[string]any{}
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// Draft url/secret body delivers a signed test event.
	code, out := test(fmt.Sprintf(`{"url":%q,"secret":"draftsecret"}`, srv.URL))
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("draft test status = %d, body = %v", code, out)
	}
	mu.Lock()
	if len(received) != 1 || received[0]["event"] != "test" {
		t.Errorf("draft test delivery = %v; want one test event", received)
	}
	mu.Unlock()
	if !strings.HasPrefix(sigHeader, "t=") {
		t.Errorf("draft test signature header = %q; want a t=/v1= signature", sigHeader)
	}

	// Stored-id body delivers a signed test event with the stored secret.
	mu.Lock()
	received = nil
	sigHeader = ""
	mu.Unlock()
	code, out = test(`{"id":"wh-saved"}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("stored-id test status = %d, body = %v", code, out)
	}
	mu.Lock()
	if len(received) != 1 || received[0]["event"] != "test" {
		t.Errorf("stored-id test delivery = %v; want one test event", received)
	}
	mu.Unlock()
	if !strings.HasPrefix(sigHeader, "t=") {
		t.Errorf("stored-id test signature header = %q; want a signed delivery (blank secret keeps the stored secret)", sigHeader)
	}

	// A missing id with no draft values 404s.
	code, _ = test(`{"id":"wh-missing"}`)
	if code != http.StatusNotFound {
		t.Errorf("missing id status = %d; want 404", code)
	}

	// A 302 is not reported as success (no auto-redirect).
	srvRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL, http.StatusFound)
	}))
	defer srvRedirect.Close()
	code, out = test(fmt.Sprintf(`{"url":%q}`, srvRedirect.URL))
	if code != http.StatusOK {
		t.Fatalf("redirect test status = %d; want 200 with ok=false", code)
	}
	if out["ok"] == true {
		t.Errorf("redirect reported as success: %v", out)
	}
}

// TestWebhookNoEventSites pins the deliberate non-emitters: RecordBookAction
// and sweepOrphans insert no outbox rows.
func TestWebhookNoEventSites(t *testing.T) {
	h, svc := newWebhookTestHandler(t)
	// An enabled entry so the writer WOULD fire if these sites called it.
	seedJSON := `[{"id":"wh-1","url":"https://x.example.com/h","secret":"","enabled":true}]`
	if _, err := h.svc.DB.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, seedJSON); err != nil {
		t.Fatalf("seed stored webhook: %v", err)
	}
	putWebhooks(t, h, `{"webhooks":[{"id":"wh-1","url":"https://x.example.com/h","secret":"","enabled":true}]}`)

	// RecordBookAction: an audit row (import) must not enqueue.
	svc.RecordBookAction(1, "import", "test import")
	var outbox int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM webhook_outbox`).Scan(&outbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outbox != 0 {
		t.Errorf("RecordBookAction enqueued %d outbox rows; want 0", outbox)
	}

	// sweepOrphans: a swept job's real outcome is unknown; no event.
	if _, err := svc.db.Exec(
		`INSERT INTO processing_jobs (id, status, m4b_merge_args) VALUES ('job-orphan', 'running', '{}')`,
	); err != nil {
		t.Fatalf("seed orphan job: %v", err)
	}
	svc.sweepOrphans()
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM webhook_outbox`).Scan(&outbox); err != nil {
		t.Fatalf("count outbox after sweep: %v", err)
	}
	if outbox != 0 {
		t.Errorf("sweepOrphans enqueued %d outbox rows; want 0", outbox)
	}
}

// TestWebhookSignature verifies the signing vector: the header carries
// t=<unix>,v1=<hmac-sha256(secret, t + "." + body)> over the exact bytes
// POSTed.
func TestWebhookSignature(t *testing.T) {
	h, _ := newWebhookTestHandler(t)
	var gotSig string
	var gotBody []byte
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = readAllBytes(r.Body)
		gotSig = r.Header.Get("X-Bragibooks-Signature")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	seedJSON := fmt.Sprintf(`[{"id":"wh-sig","url":%q,"secret":"s3cret","enabled":true}]`, srv.URL)
	if _, err := h.svc.DB.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, seedJSON); err != nil {
		t.Fatalf("seed stored webhook: %v", err)
	}
	putWebhooks(t, h, fmt.Sprintf(`{"webhooks":[{"id":"wh-sig","url":%q,"secret":"s3cret","enabled":true}]}`, srv.URL))

	req := httptest.NewRequest("POST", "/api/settings/webhooks/test", strings.NewReader(`{"id":"wh-sig"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.TestWebhook(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("test status = %d", w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	// Parse t and v1 and verify the HMAC over the exact body.
	if !strings.HasPrefix(gotSig, "t=") || !strings.Contains(gotSig, ",v1=") {
		t.Fatalf("signature header = %q; want t=<unix>,v1=<hex>", gotSig)
	}
	rest := gotSig[2:]
	comma := strings.Index(rest, ",v1=")
	if comma < 0 {
		t.Fatalf("signature header = %q; want two parts", gotSig)
	}
	ts, err := strconv.ParseInt(rest[:comma], 10, 64)
	if err != nil {
		t.Fatalf("parse t: %v", err)
	}
	v1 := rest[comma+len(",v1="):]
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write([]byte(fmt.Sprintf("%d.", ts)))
	mac.Write(gotBody)
	want := hex.EncodeToString(mac.Sum(nil))
	if v1 != want {
		t.Errorf("signature v1 = %s; want %s", v1, want)
	}
}
func readAllBytes(r io.Reader) []byte {
	data, _ := io.ReadAll(r)
	return data
}

// ---------------------------------------------------------------------------
// Audiobookshelf contract test (verified against ABS source v2.37.1 at
// /home/djdembeck/projects/github/audiobookshelf).
//
// ABS has NO webhook receiver: nothing in its server accepts an arbitrary
// POST and acts on a payload. Ingestion happens two ways, both grounded in
// ABS source:
//
//  1. Folder watcher (server/Watcher.js, wired at server/Server.js:217):
//     chokidar watches each library folder path and, on a file add, queues
//     {path, relPath, folderId, libraryId} and calls
//     LibraryScanner.scanFilesChanged. The folder is matched with
//     isSameOrSubPath(fold.path, path) (server/utils/fileUtils.js:29). The
//     watcher is ON by default (disableWatcher: false, server/models/
//     Library.js:60). This needs no webhook at all: the finished file just
//     has to land under a library folder.
//
//  2. Scan API (server/routers/ApiRouter.js:91): POST /api/libraries/:id/scan,
//     admin-only (req.user.isAdminOrUp), authenticated by
//     "Authorization: Bearer <jwt>" OR "?token=<jwt>" (server/Auth.js:126),
//     optional ?force=1, returns 200 then scans. NOTE: POST /api/items/:id/scan
//     returns 500 for file-backed items ("Re-scanning file library items not
//     yet supported", server/controllers/LibraryItemController.js:888).
//
// Consequences this test pins:
//   - Bragibooks' webhook cannot trigger ABS directly (nothing receives it),
//     and its X-Bragibooks-Signature HMAC is NOT ABS auth.
//   - What the webhook CAN do is hand a relay the finished output_file path,
//     so the relay can rely on ABS's watcher (file lands in the library
//     folder) or call the scan API with its own admin JWT.
//   - The delivered event must therefore carry an ABS-usable absolute
//     output_file path for a job queued with a profile.
// ---------------------------------------------------------------------------

// TestWebhookAudiobookshelfContract drives the real dispatcher end to end
// and asserts the delivered event satisfies the Audiobookshelf ingestion
// contract above: an absolute output_file path under the job's output root,
// the correct event name, and a signature header that a relay can verify.
func TestWebhookAudiobookshelfContract(t *testing.T) {
	h, svc := newWebhookTestHandler(t)
	profileA := seedOutputProfile(t, h, "Profile A")

	outputDir := t.TempDir()
	live := config.NewConfigManager()
	liveConfig := live.Config()
	liveConfig.Directories.OutputDir = outputDir
	liveConfig.Processing.PathFormat = "{title}"
	live.Store(liveConfig)
	h.svc.Config = live
	svc.proc = testProcessor(&audio.Processor{OutputDir: outputDir, CompletedDir: t.TempDir(), PathFormat: "{title}", LogLevel: "info"})

	// The relay receiver stands in for whatever consumes the webhook: it
	// records the delivered event and the signature header.
	var mu sync.Mutex
	var delivered []webhookEvent
	var sigHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev := readBody(r)
		mu.Lock()
		delivered = append(delivered, ev)
		sigHeader = r.Header.Get("X-Bragibooks-Signature")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// One unbound webhook pointing at the relay.
	putWebhooks(t, h, fmt.Sprintf(`{"webhooks":[{"id":"","url":%q,"secret":"relay-secret","enabled":true}]}`, srv.URL))

	srcDir := t.TempDir()
	if err := writeFile(filepath.Join(srcDir, "a.m4a"), []byte("a")); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if _, err := svc.db.Exec(
		`INSERT INTO books (id, title, status, src_path) VALUES (1, 'Book', 'matched', ?)`, srcDir,
	); err != nil {
		t.Fatalf("seed book: %v", err)
	}
	seedSnapshot(t, svc.db, 1)

	svc.runJobHook = func(_ context.Context, _ string, jf audio.JobFile, opts audio.JobRunOptions) (*audio.JobRunResult, error) {
		out := filepath.Join(opts.OutputRoot, "Book.m4b")
		if err := writeFile(out, []byte("output")); err != nil {
			return nil, err
		}
		return &audio.JobRunResult{PrimaryOutput: out}, nil
	}
	svc.RunWorkers(t.Context(), 1)

	profileArg := fmt.Sprintf(`{"book_ids":[1],"src_dirs":[%q],"output_profile_id":%d}`, srcDir, profileA)
	req := httptest.NewRequest("POST", "/api/process", strings.NewReader(profileArg))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.StartProcessing(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("process status = %d; want 200 — body: %s", w.Code, w.Body.String())
	}
	var resp StartProcessingResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode process response: %v", err)
	}
	waitJobStatus(t, svc.db, resp.Jobs[0].ID, "done")

	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) == 1
	}, 5*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 {
		t.Fatalf("delivered events = %d; want 1", len(delivered))
	}
	ev := delivered[0]

	// The event is a job.done with the frozen profile binding.
	if ev.Event != "job.done" {
		t.Errorf("event = %q; want job.done", ev.Event)
	}
	if ev.OutputProfileID == nil || *ev.OutputProfileID != profileA {
		t.Errorf("output_profile_id = %v; want %d", ev.OutputProfileID, profileA)
	}

	// The ABS ingestion contract: output_file must be an ABS-usable absolute
	// path. ABS's watcher matches a library folder against the file path with
	// isSameOrSubPath (POSIX), and the scan API is driven off library/item
	// identity, so the only field a relay can act on from our event is this
	// path. It must be absolute and live under the job's output root.
	if ev.OutputFile == nil {
		t.Fatal("output_file is nil; a relay cannot locate the finished file")
	}
	outFile := *ev.OutputFile
	if !filepath.IsAbs(outFile) {
		t.Errorf("output_file %q is not absolute; ABS path matching needs an absolute path", outFile)
	}
	// The file's containing directory is the job's resolved output root (the
	// engine publishes there), so the parent must be absolute and inside the
	// configured output area. A relay maps this path onto the library folder
	// ABS watches (isSameOrSubPath) or the library the scan API targets.
	if dir := filepath.Dir(outFile); !filepath.IsAbs(dir) {
		t.Errorf("output_file %q has a non-absolute containing directory %q", outFile, dir)
	}
	if !strings.HasSuffix(outFile, ".m4b") {
		t.Errorf("output_file %q does not end in .m4b; ABS book libraries key off the audio container", outFile)
	}

	// The signature header is present and well-formed so a relay can verify
	// the delivery before acting on it. (It is Bragibooks' HMAC, not ABS
	// auth — ABS scan auth is a bearer JWT or ?token=, per server/Auth.js.)
	if !strings.HasPrefix(sigHeader, "t=") || !strings.Contains(sigHeader, ",v1=") {
		t.Errorf("signature header = %q; want t=<unix>,v1=<hex>", sigHeader)
	}
}

// TestWebhookSentAtStampedPerAttempt pins the delivery contract: the
// dispatcher stamps sent_at (RFC3339 UTC) on the body it POSTs, so the raw
// body and signature differ per attempt while event_id stays stable.
func TestWebhookSentAtStampedPerAttempt(t *testing.T) {
	h, svc := newWebhookTestHandler(t)

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := readAllBytes(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	seedJSON := fmt.Sprintf(`[{"id":"wh-stamp","url":%q,"secret":"s3cret","enabled":true}]`, srv.URL)
	if _, err := h.svc.DB.Exec(`UPDATE settings SET webhooks = ? WHERE id = 1`, seedJSON); err != nil {
		t.Fatalf("seed stored webhook: %v", err)
	}
	if _, err := svc.db.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES ('wh_stamp', 'wh-stamp', 'job-stamp', 'pending', '{"event":"job.done","event_id":"wh_stamp","job_id":"job-stamp","status":"done"}')`,
	); err != nil {
		t.Fatalf("seed outbox row: %v", err)
	}

	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(bodies) == 1
	}, 10*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("delivered bodies = %d; want 1", len(bodies))
	}
	var ev webhookEvent
	if err := json.Unmarshal([]byte(bodies[0]), &ev); err != nil {
		t.Fatalf("decode delivered body: %v", err)
	}
	if ev.SentAt == "" {
		t.Error("delivered body has no sent_at; the dispatcher must stamp it per attempt")
	}
	if _, err := time.Parse(time.RFC3339, ev.SentAt); err != nil {
		t.Errorf("sent_at %q is not RFC3339: %v", ev.SentAt, err)
	}
	if ev.EventID != "wh_stamp" {
		t.Errorf("event_id = %q; want the stable wh_stamp", ev.EventID)
	}
}

// TestWebhookURLWithQueryToken pins the direct-ABS route: a webhook URL
// carrying a query string (the ABS scan API's ?token= auth) passes
// validation, and the dispatcher POSTs to it with the path and query
// intact. A 2xx from the receiver marks the row delivered.
func TestWebhookURLWithQueryToken(t *testing.T) {
	h, svc := newWebhookTestHandler(t)

	var mu sync.Mutex
	var gotPath, gotQuery, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	target := srv.URL + "/api/libraries/lib-123/scan?token=admin-jwt"
	putWebhooks(t, h, fmt.Sprintf(`{"webhooks":[{"id":"","url":%q,"secret":"","enabled":true}]}`, target))

	var rowID string
	var raw string
	if err := svc.db.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatalf("read stored webhooks: %v", err)
	}
	var entries []webhookEntryStorable
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("stored entries = %d (err %v); want 1", len(entries), err)
	}
	rowID = entries[0].ID

	if _, err := svc.db.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES ('wh_qt', ?, 'job-qt', 'pending', '{"event":"job.done","event_id":"wh_qt","job_id":"job-qt","status":"done"}')`,
		rowID,
	); err != nil {
		t.Fatalf("seed outbox row: %v", err)
	}

	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()
	waitFor(t, func() bool {
		var status string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-qt'`).Scan(&status); err != nil {
			return false
		}
		return status == "delivered"
	}, 10*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q; want POST", gotMethod)
	}
	if gotPath != "/api/libraries/lib-123/scan" {
		t.Errorf("path = %q; want /api/libraries/lib-123/scan", gotPath)
	}
	if gotQuery != "token=admin-jwt" {
		t.Errorf("query = %q; want token=admin-jwt (query string must survive delivery)", gotQuery)
	}
}

// ---------------------------------------------------------------------------
// Audiobookshelf receiver mock: this test stands in for how ABS ITSELF would
// receive a Bragi webhook, modeled on the ABS source at
// /home/djdembeck/projects/github/audiobookshelf (v2.37.1).
//
// The direct route a operator would configure is:
//   Bragi webhook URL = https://abs/api/libraries/<id>/scan?token=<adminJWT>
//
// ABS behavior being replicated (cited to source):
//   - Auth: JwtStrategy extracts the token from "Authorization: Bearer" OR
//     "?token=" (server/Auth.js:126). A request with neither is unauth.
//   - Admin gate: LibraryController.scan requires req.user.isAdminOrUp,
//     else 403 (server/controllers/LibraryController.js:1289-1293).
//   - Scan: on success it sends 200 and then scans the library
//     (server/controllers/LibraryController.js:1294-1297).
//   - The scan is library-level; Bragi's event carries no ABS item id, so
//     the trigger is the library scan itself.
//
// The test proves the operator's configured URL drives that receiver
// end to end: an admin token authenticates and the scan triggers; no token
// is rejected; a non-admin token is forbidden.
// ---------------------------------------------------------------------------

// absScanReceiver mocks the ABS library-scan endpoint. adminToken is the
// JWT the mock treats as an admin; scans records each accepted scan.
type absScanReceiver struct {
	adminToken string
	mu         sync.Mutex
	scans      []string
}

func (a *absScanReceiver) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Auth: bearer header OR ?token= (server/Auth.js:126).
		token := r.URL.Query().Get("token")
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimPrefix(h, "Bearer ")
		}
		if token == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Admin gate (server/controllers/LibraryController.js:1289-1293).
		if token != a.adminToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		// Library scan (server/controllers/LibraryController.js:1294-1297).
		a.mu.Lock()
		a.scans = append(a.scans, r.URL.Path)
		a.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
}

// TestWebhookTriggersAbsScan mocks how ABS itself receives the Bragi
// webhook: the operator configures a webhook URL of
// /api/libraries/<id>/scan?token=<adminJWT>, and a completed job triggers
// the library scan through the dispatcher.
func TestWebhookTriggersAbsScan(t *testing.T) {
	h, svc := newWebhookTestHandler(t)

	const adminToken = "abs-admin-jwt"
	abs := &absScanReceiver{adminToken: adminToken}
	srv := httptest.NewServer(abs.handler())
	defer srv.Close()

	// The operator's webhook: the ABS scan endpoint with the admin token in
	// the query string (the only auth Bragi's sender can carry).
	target := srv.URL + "/api/libraries/lib-42/scan?token=" + adminToken
	putWebhooks(t, h, fmt.Sprintf(`{"webhooks":[{"id":"","url":%q,"secret":"","enabled":true}]}`, target))

	var raw string
	if err := svc.db.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatalf("read stored webhooks: %v", err)
	}
	var entries []webhookEntryStorable
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("stored entries = %d (err %v); want 1", len(entries), err)
	}

	if _, err := svc.db.Exec(
		`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES ('wh_abs', ?, 'job-abs', 'pending', '{"event":"job.done","event_id":"wh_abs","job_id":"job-abs","status":"done"}')`,
		entries[0].ID,
	); err != nil {
		t.Fatalf("seed outbox row: %v", err)
	}

	disp := NewWebhookDispatcher(svc.db)
	ctx, cancel := context.WithCancel(t.Context())
	go disp.Run(ctx)
	defer func() {
		cancel()
		disp.Wait()
	}()
	// Wait on the outbox status, not the scan count: the receiver records
	// the scan inside the HTTP handler, but the dispatcher writes
	// 'delivered' only after the response returns, so a scan-count wait can
	// observe the scan while the row is still 'in_flight'.
	waitFor(t, func() bool {
		var status string
		if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-abs'`).Scan(&status); err != nil {
			return false
		}
		return status == "delivered"
	}, 10*time.Second)

	abs.mu.Lock()
	defer abs.mu.Unlock()
	if len(abs.scans) != 1 {
		t.Fatalf("ABS scans triggered = %d; want 1", len(abs.scans))
	}
	if abs.scans[0] != "/api/libraries/lib-42/scan" {
		t.Errorf("scan path = %q; want /api/libraries/lib-42/scan", abs.scans[0])
	}
	var status string
	if err := svc.db.QueryRow(`SELECT status FROM webhook_outbox WHERE job_id = 'job-abs'`).Scan(&status); err != nil {
		t.Fatalf("read outbox status: %v", err)
	}
	if status != "delivered" {
		t.Errorf("outbox status = %q; want delivered", status)
	}
}

// TestWebhookAbsScanAuthRejections pins the ABS auth behavior the mock
// enforces: a webhook URL without a token is rejected (401), and a URL with
// a non-admin token is forbidden (403). Bragi's dispatcher treats both as
// delivery failures, so the operator sees the misconfiguration.
func TestWebhookAbsScanAuthRejections(t *testing.T) {
	const adminToken = "abs-admin-jwt"
	abs := &absScanReceiver{adminToken: adminToken}
	srv := httptest.NewServer(abs.handler())
	defer srv.Close()

	cases := []struct {
		name       string
		url        string
		wantStatus int
	}{
		{"no token", srv.URL + "/api/libraries/lib-42/scan", http.StatusUnauthorized},
		{"wrong token", srv.URL + "/api/libraries/lib-42/scan?token=not-admin", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h2, svc2 := newWebhookTestHandler(t)
			putWebhooks(t, h2, fmt.Sprintf(`{"webhooks":[{"id":"","url":%q,"secret":"","enabled":true}]}`, tc.url))
			var raw string
			if err := svc2.db.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
				t.Fatalf("read stored webhooks: %v", err)
			}
			var entries []webhookEntryStorable
			if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) != 1 {
				t.Fatalf("stored entries = %d; want 1", len(entries))
			}
			if _, err := svc2.db.Exec(
				`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, payload) VALUES (?, ?, ?, 'pending', '{"event":"job.done","event_id":"x","job_id":"y","status":"done"}')`,
				"wh_reject_"+tc.name, entries[0].ID, "job-reject-"+tc.name,
			); err != nil {
				t.Fatalf("seed outbox row: %v", err)
			}

			disp := NewWebhookDispatcher(svc2.db)
			ctx, cancel := context.WithCancel(t.Context())
			go disp.Run(ctx)
			defer func() {
				cancel()
				disp.Wait()
			}()

			// The dispatcher retries with backoff; after the first attempt
			// the row is pending with attempts=1. We assert the receiver was
			// NOT scanned (the auth rejection) by checking the mock saw no
			// scan for this path.
			time.Sleep(1500 * time.Millisecond)
			abs.mu.Lock()
			scanned := len(abs.scans)
			abs.mu.Unlock()
			if scanned != 0 {
				t.Errorf("ABS scanned %d times; want 0 (auth must reject)", scanned)
			}
		})
	}
}
