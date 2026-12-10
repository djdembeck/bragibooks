package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bragibooks/bragibooks/internal/config"
	"github.com/bragibooks/bragibooks/internal/models"
)

// webhookEvent is the typed JSON body delivered to a webhook target. It is
// built from the processing_jobs row that ACTUALLY transitioned to a
// terminal status, stored in the outbox payload WITHOUT sent_at, and
// stamped with sent_at (RFC3339 UTC) per delivery attempt — so the raw
// body and signature differ per attempt while event_id stays stable for
// recipient deduplication.
type webhookEvent struct {
	Event             string  `json:"event"`
	EventID           string  `json:"event_id"`
	SentAt            string  `json:"sent_at,omitempty"`
	JobID             string  `json:"job_id"`
	BookID            *int64  `json:"book_id"`
	Status            string  `json:"status"`
	OutputFile        *string `json:"output_file"`
	Error             *string `json:"error"`
	OutputProfileID   *int64  `json:"output_profile_id"`
	OutputProfileName string  `json:"output_profile_name"`
}

// webhookStatusEventName maps a DB terminal status to its event name.
// Only merge jobs reach the outbox writer; audit rows and the orphan sweep
// never call it.
func webhookStatusEventName(status string) string {
	switch status {
	case "done":
		return "job.done"
	case "error":
		return "job.failed"
	case "cancelled":
		return "job.cancelled"
	default:
		return ""
	}
}

// signWebhookBody returns the HMAC-SHA256 hex of t + "." + body keyed by
// secret — the raw-body signature the dispatcher POSTs.
func signWebhookBody(secret string, t int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.", t)))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// webhookClient returns an HTTP client for a webhook delivery: 10s total
// timeout, no automatic redirect following (a redirected POST would become
// a GET and a final 2xx would misreport success — the same posture as the
// cover download client).
func webhookClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// postWebhookEvent POSTs the marshaled body to the URL with the optional
// signature header and returns the response (caller closes the body). A
// non-2xx response is returned, not an error.
func postWebhookEvent(ctx context.Context, client *http.Client, target string, body []byte, secret string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		now := time.Now().Unix()
		req.Header.Set("X-Bragibooks-Signature", fmt.Sprintf("t=%d,v1=%s", now, signWebhookBody(secret, now, body)))
	}
	return client.Do(req)
}

// insertTerminalOutbox inserts one outbox row per matching enabled entry
// for the job's terminal status, inside tx. Matching: entry.Enabled AND
// (entry.OutputProfileID == nil OR the job's frozen output_profile_id
// equals it). It reads the entry list from the settings row
// (SELECT webhooks FROM settings WHERE id = 1) INSIDE the caller's
// transaction. If the settings table is absent, the row is missing, or the
// JSON is corrupt, it yields ZERO rows without error (delivery is
// best-effort). Only merge jobs reach this writer, so action filtering is
// structural (audit rows and the orphan sweep never call it).
func (s *ProcessingService) insertTerminalOutbox(tx *sql.Tx, job *models.ProcessingJob, ev webhookEvent) error {
	// The caller only invokes this for a terminal transition, and the event
	// name is derived from the NEW status. An empty event name means a
	// non-terminal status; yield zero rows.
	if ev.Event == "" {
		return nil
	}
	var raw string
	err := tx.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		// The settings table may be absent (worker-test schemas). Zero rows.
		return nil
	}
	if raw == "" {
		return nil
	}
	var entries []webhookEntryStorable
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		// Corrupt stored list: best-effort delivery yields zero rows.
		return nil
	}
	// The job's profile binding is parsed from the job's frozen args with
	// the already-tagged jobArgs type, so OutputProfileID matches the
	// stored snake_case key. A decode failure treats the job as global
	// (unbound entries still fire, profile-bound ones do not).
	var frozen jobArgs
	if err := json.Unmarshal([]byte(job.M4bMergeArgs), &frozen); err != nil {
		frozen = jobArgs{}
	}
	for _, entry := range entries {
		if !entry.Enabled {
			continue
		}
		if entry.OutputProfileID != nil {
			if frozen.OutputProfileID == nil || *frozen.OutputProfileID != *entry.OutputProfileID {
				continue
			}
		}
		// Each outbox row carries its OWN event_id (the column is UNIQUE):
		// recipients deduplicate per delivered event, and one terminal
		// transition fans out to one row per matching entry. The event_id
		// is stable across that row's retries.
		rowEventID := "wh_" + uuid.New().String()
		body := ev
		body.EventID = rowEventID
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal webhook event: %w", err)
		}
		if _, err := tx.Exec(
			`INSERT INTO webhook_outbox (event_id, webhook_id, job_id, status, attempts, next_attempt_at, last_error, payload) VALUES (?, ?, ?, 'pending', 0, datetime('now'), '', ?)`,
			rowEventID, entry.ID, job.ID, string(bodyBytes),
		); err != nil {
			return fmt.Errorf("insert webhook outbox row: %w", err)
		}
	}
	return nil
}

// webhookEventForJob builds the terminal event for a job row read AFTER
// its status write committed, so the event reflects the row that actually
// transitioned. The event_id is stable across dispatcher retries.
func webhookEventForJob(row webhookJobRow, status string) webhookEvent {
	ev := webhookEvent{
		Event:      webhookStatusEventName(status),
		EventID:    "wh_" + uuid.New().String(),
		JobID:      row.ID,
		Status:     status,
		Error:      row.Error,
		OutputFile: row.OutputFile,
	}
	if row.BookID.Valid {
		bid := row.BookID.Int64
		ev.BookID = &bid
	}
	var frozen jobArgs
	if err := json.Unmarshal([]byte(row.M4bMergeArgs), &frozen); err == nil {
		ev.OutputProfileID = frozen.OutputProfileID
		ev.OutputProfileName = frozen.OutputProfileName
	}
	return ev
}

// webhookJobRow is the post-update read of one processing_jobs row, used
// to build the terminal event from the row that actually transitioned.
type webhookJobRow struct {
	ID           string
	BookID       sql.NullInt64
	M4bMergeArgs string
	Error        *string
	OutputFile   *string
}

// terminalUpdateExec builds and runs the terminal UPDATE for one write
// inside tx. SetError/SetOutput/SetOutputFile/SetArgs nil leaves the
// column untouched; FromStatus "" is unconditional, else the UPDATE is
// conditional on the current status. Returns RowsAffected.
func terminalUpdateExec(tx *sql.Tx, job *models.ProcessingJob, w terminalWrite) (int64, error) {
	sets := []string{"status = ?", "completed_at = datetime('now')"}
	var vals []any
	vals = append(vals, w.Status)
	if w.SetError != nil {
		sets = append(sets, "error = ?")
		vals = append(vals, *w.SetError)
	}
	if w.SetOutput != nil {
		sets = append(sets, "output = ?")
		vals = append(vals, *w.SetOutput)
	}
	if w.SetOutputFile != nil {
		sets = append(sets, "output_file = ?")
		vals = append(vals, *w.SetOutputFile)
	}
	if w.SetArgs != nil {
		sets = append(sets, "m4b_merge_args = ?")
		vals = append(vals, *w.SetArgs)
	}
	query := "UPDATE processing_jobs SET " + strings.Join(sets, ", ") + " WHERE id = ?"
	vals = append(vals, job.ID)
	if w.FromStatus != "" {
		query += " AND status = ?"
		vals = append(vals, w.FromStatus)
	}
	res, err := tx.Exec(query, vals...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// webhookEntryStorable is the on-disk settings-row shape (same fields as
// config.WebhookEntry, kept local so this file does not depend on the
// config package's serialization tags).
type webhookEntryStorable struct {
	ID              string `json:"id"`
	URL             string `json:"url"`
	Secret          string `json:"secret,omitempty"`
	Enabled         bool   `json:"enabled"`
	OutputProfileID *int64 `json:"output_profile_id,omitempty"`
}

// WebhookView is the redacted wire shape for responses: the secret never
// leaves; SecretFingerprint identifies it by its last 4 characters only
// when the secret has more than 4 characters (rune count, not bytes), so a
// short key never leaks through the fingerprint.
type WebhookView struct {
	ID                string `json:"id"`
	URL               string `json:"url"`
	SecretSet         bool   `json:"secret_set"`
	SecretFingerprint string `json:"secret_fingerprint,omitempty"`
	Enabled           bool   `json:"enabled"`
	OutputProfileID   *int64 `json:"output_profile_id,omitempty"`
	ParkedCount       int    `json:"parked_count"`
	LastError         string `json:"last_error"`
}

// WebhookEntryInput is the request shape for the webhook list write.
type WebhookEntryInput struct {
	ID              string `json:"id"`
	URL             string `json:"url"`
	Secret          string `json:"secret"`
	Enabled         bool   `json:"enabled"`
	OutputProfileID *int64 `json:"output_profile_id"`
}

// secretFingerprint returns the last 4 CHARACTERS of the secret ONLY when
// the secret has more than 4 characters, counting Unicode code points
// (not bytes), extracted by rune. Otherwise "".
func secretFingerprint(secret string) string {
	if utf8.RuneCountInString(secret) <= 4 {
		return ""
	}
	runes := []rune(secret)
	return string(runes[len(runes)-4:])
}

// webhookDeliveryRequest is the body for POST /api/settings/webhooks/test.
type webhookDeliveryRequest struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

// TestWebhook delivers a synthetic signed test event to a webhook URL. It
// resolves the entry (stored id when present, draft values otherwise) and
// POSTs synchronously — no outbox row, no retries, ignores enabled. A
// blank submitted secret keeps the stored secret; a referenced-but-missing
// stored id with no draft values is a 404.
func (h *Handler) TestWebhook(w http.ResponseWriter, r *http.Request) {
	var req webhookDeliveryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var target string
	var secret string
	if req.ID != "" {
		entry, ok := h.lookupWebhookEntry(req.ID)
		if !ok {
			writeError(w, http.StatusNotFound, "webhook not found")
			return
		}
		target = entry.URL
		secret = entry.Secret
		if req.URL != "" {
			target = req.URL
		}
		if req.Secret != "" {
			secret = req.Secret
		}
		// A BLANK submitted secret keeps the stored secret, so an
		// unchanged saved row tests signed, not unsigned.
	} else {
		target = req.URL
		secret = req.Secret
	}
	if target == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}

	ev := webhookEvent{
		Event:   "test",
		EventID: "wh_" + uuid.New().String(),
		JobID:   "test",
		Status:  "test",
	}
	body, err := json.Marshal(ev)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal test event")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	resp, err := postWebhookEvent(ctx, webhookClient(), target, body, secret)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": 0, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	writeJSON(w, http.StatusOK, map[string]any{"ok": resp.StatusCode >= 200 && resp.StatusCode < 300, "status": resp.StatusCode, "error": ""})
}

// updateWebhooksRequest is the body for PUT /api/settings/webhooks: an
// EXPLICIT array replaces the whole list. An omitted or null field is a 400
// (not a silent clear); an explicit [] clears the list.
type updateWebhooksRequest struct {
	Webhooks *[]WebhookEntryInput `json:"webhooks"`
}

// UpdateWebhooks replaces the whole webhook list (issue #541). It is the
// single write path for the list: under settingsMu it reads the current
// stored list, validates every submitted entry, resolves IDs (empty = new,
// a known ID with an empty secret keeps the stored secret), and commits the
// list change plus its outbox maintenance in ONE transaction — a rejected
// destination can never be published before a compensating write, and an
// unrelated settings save can never delete entries. It then publishes the
// new list to the live config before releasing the lock.
func (h *Handler) UpdateWebhooks(w http.ResponseWriter, r *http.Request) {
	var req updateWebhooksRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Webhooks == nil {
		writeError(w, http.StatusBadRequest, "webhooks field is required (send an explicit array; [] clears the list)")
		return
	}

	h.svc.settingsMu.Lock()
	defer h.svc.settingsMu.Unlock()

	// Read the CURRENT stored list.
	var raw string
	if err := h.svc.DB.QueryRow(`SELECT COALESCE(webhooks, '') FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		writeError(w, http.StatusInternalServerError, "read stored webhooks: "+err.Error())
		return
	}
	var stored []webhookEntryStorable
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &stored); err != nil {
			stored = nil
		}
	}
	storedByID := make(map[string]webhookEntryStorable, len(stored))
	for _, e := range stored {
		storedByID[e.ID] = e
	}

	// Validate every submitted entry BEFORE any list or outbox change.
	seen := make(map[string]bool, len(*req.Webhooks))
	validated := make([]webhookEntryStorable, 0, len(*req.Webhooks))
	for i, in := range *req.Webhooks {
		label := fmt.Sprintf("webhook %d", i+1)
		u, err := url.Parse(strings.TrimSpace(in.URL))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: url must be an absolute http(s) URL with a host", label))
			return
		}
		secret := strings.TrimSpace(in.Secret)
		if utf8.RuneCountInString(secret) > 256 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: secret must be at most 256 characters", label))
			return
		}
		if in.ID != "" {
			if _, ok := storedByID[in.ID]; !ok {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: unknown webhook id %q", label, in.ID))
				return
			}
			if seen[in.ID] {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: duplicate webhook id %q", label, in.ID))
				return
			}
			seen[in.ID] = true
		}
		if in.OutputProfileID != nil {
			var count int
			if err := h.svc.DB.QueryRow(`SELECT COUNT(*) FROM output_profiles WHERE id = ?`, *in.OutputProfileID).Scan(&count); err != nil {
				writeError(w, http.StatusInternalServerError, "check output profile: "+err.Error())
				return
			}
			if count == 0 {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("output profile not found: %d", *in.OutputProfileID))
				return
			}
		}
		entry := webhookEntryStorable{
			ID:              in.ID,
			URL:             strings.TrimSpace(in.URL),
			Secret:          secret,
			Enabled:         in.Enabled,
			OutputProfileID: in.OutputProfileID,
		}
		if entry.ID == "" {
			entry.ID = uuid.New().String()
		} else if secret == "" {
			// A known ID with an empty submitted secret keeps the stored
			// secret (the UI shows a fingerprint, never the value).
			entry.Secret = storedByID[entry.ID].Secret
		}
		validated = append(validated, entry)
	}

	// Removed IDs: stored entries the new list does not carry.
	newIDs := make(map[string]bool, len(validated))
	for _, e := range validated {
		newIDs[e.ID] = true
	}
	var removed []string
	for _, e := range stored {
		if !newIDs[e.ID] {
			removed = append(removed, e.ID)
		}
	}

	// Re-arm targets: known IDs whose URL or Secret changed.
	var rearm []string
	for _, e := range validated {
		old, ok := storedByID[e.ID]
		if !ok {
			continue
		}
		if old.URL != e.URL || old.Secret != e.Secret {
			rearm = append(rearm, e.ID)
		}
	}

	listBytes, err := json.Marshal(validated)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal webhooks: "+err.Error())
		return
	}
	if err := h.persistWebhookChange(listBytes, removed, rearm); err != nil {
		writeError(w, http.StatusInternalServerError, "persist webhooks: "+err.Error())
		return
	}

	// Publish to the live config BEFORE releasing settingsMu: a later
	// ordinary settings save copies the live snapshot and rewrites the
	// whole row, so without this it would erase the committed list.
	live := *h.svc.Config.Config()
	live.Webhooks = make([]config.WebhookEntry, 0, len(validated))
	for _, e := range validated {
		live.Webhooks = append(live.Webhooks, config.WebhookEntry{
			ID:              e.ID,
			URL:             e.URL,
			Secret:          e.Secret,
			Enabled:         e.Enabled,
			OutputProfileID: e.OutputProfileID,
		})
	}
	h.svc.Config.Store(&live)

	writeJSON(w, http.StatusOK, map[string]any{"webhooks": redactWebhookEntries(validated, h.svc.DB)})
}

// persistWebhookChange commits the new list, the removals' outbox cleanup,
// and the re-arms in ONE transaction: on any statement error the whole
// transaction rolls back (nothing published, no deliveries deleted).
func (h *Handler) persistWebhookChange(list []byte, removed []string, rearm []string) error {
	tx, err := h.svc.DB.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.Exec(`UPDATE settings SET webhooks = ?, updated_at = datetime('now') WHERE id = 1`, string(list)); err != nil {
		return err
	}
	for _, id := range removed {
		if _, err := tx.Exec(`DELETE FROM webhook_outbox WHERE webhook_id = ?`, id); err != nil {
			return err
		}
	}
	for _, id := range rearm {
		if _, err := tx.Exec(`UPDATE webhook_outbox SET status='pending', attempts=0, next_attempt_at=datetime('now'), last_error='', lease_expires_at=NULL WHERE webhook_id = ? AND status='failed'`, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// lookupWebhookEntry reads the stored entry by ID from the settings row.
func (h *Handler) lookupWebhookEntry(id string) (webhookEntryStorable, bool) {
	var raw string
	if err := h.svc.DB.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		return webhookEntryStorable{}, false
	}
	if raw == "" {
		return webhookEntryStorable{}, false
	}
	var entries []webhookEntryStorable
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return webhookEntryStorable{}, false
	}
	for _, e := range entries {
		if e.ID == id {
			return e, true
		}
	}
	return webhookEntryStorable{}, false
}

// redactWebhookEntries maps stored entries to the redacted wire view,
// attaching each entry's parked-failure count and last error from
// webhook_outbox.
func redactWebhookEntries(entries []webhookEntryStorable, db *sql.DB) []WebhookView {
	views := make([]WebhookView, 0, len(entries))
	for _, e := range entries {
		v := WebhookView{
			ID:                e.ID,
			URL:               e.URL,
			SecretSet:         e.Secret != "",
			SecretFingerprint: secretFingerprint(e.Secret),
			Enabled:           e.Enabled,
			OutputProfileID:   e.OutputProfileID,
		}
		if db != nil {
			var parked int
			var lastErr string
			if err := db.QueryRow(
				`SELECT COUNT(*), COALESCE(MAX(last_error), '') FROM webhook_outbox WHERE webhook_id = ? AND status = 'failed'`,
				e.ID,
			).Scan(&parked, &lastErr); err == nil {
				v.ParkedCount = parked
				v.LastError = lastErr
			}
		}
		views = append(views, v)
	}
	return views
}

// WebhookDispatcher delivers queued webhook_outbox rows: it recovers
// expired leases, claims due pending rows single-flight, resolves each
// queued event's destination from the CURRENT settings entry, and POSTs
// with retries (5 attempts, backoff) until delivered, parked (failed), or
// skipped.
type WebhookDispatcher struct {
	db   *sql.DB
	mu   sync.Mutex
	done chan struct{}
}

// NewWebhookDispatcher builds the dispatcher.
func NewWebhookDispatcher(db *sql.DB) *WebhookDispatcher {
	return &WebhookDispatcher{db: db, done: make(chan struct{})}
}

// Run loops every second delivering due rows until ctx is done. It mirrors
// the IndexService Run/Wait pattern: main calls Run in a goroutine and
// Wait() after srv.Shutdown so the DB close never lands under a live
// dispatcher.
func (s *WebhookDispatcher) Run(ctx context.Context) {
	defer close(s.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.deliverOnce(ctx)
		}
	}
}

// Wait blocks until the dispatcher loop has returned.
func (s *WebhookDispatcher) Wait() {
	<-s.done
}

// deliverOnce runs one dispatcher pass: recover expired leases, then
// deliver due rows under the concurrency caps.
func (s *WebhookDispatcher) deliverOnce(ctx context.Context) {
	// Recover expired leases: an in_flight row whose lease elapsed is
	// handed back to the pending queue.
	if _, err := s.db.Exec(`UPDATE webhook_outbox SET status='pending', lease_expires_at=NULL WHERE status='in_flight' AND lease_expires_at < datetime('now')`); err != nil {
		log.Printf("webhook dispatcher: recover leases: %v", err)
		return
	}

	// Resolve eligible rows BEFORE reserving a slot, so a saturated target
	// is skipped rather than blocking a healthy one.
	var rows []webhookCandidate
	qrows, err := s.db.Query(`SELECT id, webhook_id, payload FROM webhook_outbox WHERE status='pending' AND next_attempt_at <= datetime('now') ORDER BY next_attempt_at, id`)
	if err != nil {
		log.Printf("webhook dispatcher: query due rows: %v", err)
		return
	}
	defer qrows.Close()
	for qrows.Next() {
		var c webhookCandidate
		if err := qrows.Scan(&c.id, &c.webhookID, &c.payload); err != nil {
			log.Printf("webhook dispatcher: scan due row: %v", err)
			return
		}
		entry, ok := s.resolveEntry(c.webhookID)
		if !ok {
			// Entry missing or disabled: park as skipped, no send.
			s.markRow(c.id, "skipped", "entry removed or disabled")
			continue
		}
		if entry.OutputProfileID != nil {
			var ev webhookEvent
			if json.Unmarshal([]byte(c.payload), &ev) == nil {
				// A bound entry owns ONLY events frozen with that profile ID.
				// A null event profile (a global job) is NOT a match: the entry
				// was bound after the event was queued, so the event no longer
				// belongs to this entry. Treat null and non-null as unequal.
				if ev.OutputProfileID == nil || *ev.OutputProfileID != *entry.OutputProfileID {
					s.markRow(c.id, "skipped", "binding moved; event no longer belongs to this entry")
					continue
				}
			}
		}
		c.target = entry.URL
		c.secret = entry.Secret
		rows = append(rows, c)
	}
	if err := qrows.Err(); err != nil {
		log.Printf("webhook dispatcher: iterate due rows: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}

	// Reserve slots: per-URL in-flight limit of 2, global cap of 4. A
	// saturated target is skipped without blocking.
	s.mu.Lock()
	inFlight := make(map[string]int)
	global := 0
	var deliverable []webhookCandidate
	for _, c := range rows {
		if global >= 4 {
			break
		}
		if inFlight[c.target] >= 2 {
			continue
		}
		inFlight[c.target]++
		global++
		deliverable = append(deliverable, c)
	}
	s.mu.Unlock()

	// Deliver concurrently so a slow endpoint does not hold up later
	// healthy targets. The per-URL limit of 2 and global cap of 4 are
	// already enforced above, so at most 4 deliveries run at once.
	var wg sync.WaitGroup
loop:
	for _, c := range deliverable {
		select {
		case <-ctx.Done():
			break loop
		default:
		}
		wg.Add(1)
		go func(c webhookCandidate) {
			defer wg.Done()
			s.deliverRow(ctx, c)
		}(c)
	}
	wg.Wait()
}

// resolveEntry loads the current settings entry by ID. An entry that is
// missing or disabled resolves to false, so the caller marks the row
// skipped and sends nothing (destination ownership: a disabled entry does
// not own queued events).
func (s *WebhookDispatcher) resolveEntry(id string) (webhookEntryStorable, bool) {
	var raw string
	if err := s.db.QueryRow(`SELECT webhooks FROM settings WHERE id = 1`).Scan(&raw); err != nil {
		return webhookEntryStorable{}, false
	}
	if raw == "" {
		return webhookEntryStorable{}, false
	}
	var entries []webhookEntryStorable
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return webhookEntryStorable{}, false
	}
	for _, e := range entries {
		if e.ID == id {
			if !e.Enabled {
				return webhookEntryStorable{}, false
			}
			return e, true
		}
	}
	return webhookEntryStorable{}, false
}

// webhookCandidate is one due outbox row with its resolved destination.
type webhookCandidate struct {
	id        int64
	webhookID string
	payload   string
	target    string
	secret    string
}

// markRow writes a terminal/interim status for one row, conditioned on the
// row still being pending so a concurrent claim or finish is not overwritten.
// The skip transitions run BEFORE the claim, but a candidate scan and a
// claim are separate statements: a stale candidate whose row was already
// claimed or finished by another pass must not be clobbered.
func (s *WebhookDispatcher) markRow(id int64, status, lastErr string) {
	if _, err := s.db.Exec(`UPDATE webhook_outbox SET status=?, last_error=? WHERE id=? AND status='pending'`, status, lastErr, id); err != nil {
		log.Printf("webhook dispatcher: mark row %d: %v", id, err)
	}
}

// deliverRow claims one pending row single-flight and POSTs it, retrying
// with backoff up to 5 attempts.
func (s *WebhookDispatcher) deliverRow(ctx context.Context, c webhookCandidate) {
	var lease string
	err := s.db.QueryRow(
		`UPDATE webhook_outbox SET status='in_flight', lease_expires_at=datetime('now','+60 seconds') WHERE id=? AND status='pending' AND next_attempt_at <= datetime('now') RETURNING lease_expires_at`,
		c.id,
	).Scan(&lease)
	if err != nil {
		// Lost claim: another worker owns it.
		return
	}

	// Stamp sent_at (RFC3339 UTC) for THIS attempt: the stored payload has
	// no sent_at, so the raw body and signature differ per attempt while
	// event_id stays stable for recipient deduplication.
	body, err := stampAttemptSentAt(c.payload)
	if err != nil {
		log.Printf("webhook dispatcher: stamp attempt for row %d: %v", c.id, err)
		return
	}
	resp, err := postWebhookEvent(ctx, webhookClient(), c.target, body, c.secret)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			s.finishRow(c.id, lease, "delivered", "", 0)
			return
		}
		err = fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	// Failure: increment attempts; park on the 5th.
	var attempts int
	if err := s.db.QueryRow(`SELECT attempts FROM webhook_outbox WHERE id=?`, c.id).Scan(&attempts); err != nil {
		log.Printf("webhook dispatcher: read attempts for %d: %v", c.id, err)
		return
	}
	attempts++
	if attempts >= 5 {
		s.finishRow(c.id, lease, "failed", err.Error(), attempts)
		return
	}
	if _, err := s.db.Exec(
		`UPDATE webhook_outbox SET status='pending', attempts=?, next_attempt_at=datetime('now','+'||?||' seconds'), lease_expires_at=NULL, last_error=? WHERE id=? AND lease_expires_at=?`,
		attempts, fmt.Sprintf("%d", retryDelaySeconds(attempts)), truncateErr(err.Error()), c.id, lease,
	); err != nil {
		log.Printf("webhook dispatcher: reschedule row %d: %v", c.id, err)
	}
}

// stampAttemptSentAt returns the stored payload with sent_at set to the
// current UTC time (RFC3339) for this delivery attempt. The stored payload
// carries no sent_at; the dispatcher stamps it per attempt so the raw body
// and signature differ per attempt while event_id stays stable.
func stampAttemptSentAt(payload string) ([]byte, error) {
	var ev webhookEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return nil, err
	}
	ev.SentAt = time.Now().UTC().Format(time.RFC3339)
	return json.Marshal(ev)
}

// retryDelaySeconds maps attempt number (1-based, after failure) to the
// issue schedule 10s/1m/5m/15m.
func retryDelaySeconds(attempt int) int {
	switch attempt {
	case 1:
		return 10
	case 2:
		return 60
	case 3:
		return 300
	case 4:
		return 900
	default:
		return 900
	}
}

// finishRow writes a terminal result conditioned on the exact lease this
// attempt acquired, so a stale or recovered worker cannot clobber.
func (s *WebhookDispatcher) finishRow(id int64, lease, status, lastErr string, attempts int) {
	if _, err := s.db.Exec(
		`UPDATE webhook_outbox SET status=?, last_error=?, attempts=?, lease_expires_at=NULL WHERE id=? AND lease_expires_at=?`,
		status, truncateErr(lastErr), attempts, id, lease,
	); err != nil {
		log.Printf("webhook dispatcher: finish row %d: %v", id, err)
	}
}

func truncateErr(s string) string {
	if len(s) > 500 {
		return s[:500]
	}
	return s
}
