package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

// TestReprocessExistingMediaReviewConfirm pins that a reprocess whose computed
// destination already exists stops at the same existing-media review the queue
// uses. Confirming Replace then queues the reviewed single job, with the prior
// file selected for recovery and no request-batch identity.
func TestReprocessExistingMediaReviewConfirm(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	seedMergeRow(t, fx.h, "seeded-run", 1,
		`{"src_paths":["`+fx.source+`"],"output_scheme":"{author}/{title}"}`,
		"2026-12-01 10:00:00")

	request := StartReprocessRequest{BookID: 1, PathFormat: "{author}/{title}"}
	first := postReprocess(t, fx.h, request)
	if first.Code != http.StatusOK {
		t.Fatalf("review status = %d, want 200 (body %s)", first.Code, first.Body.String())
	}
	var reviewed StartProcessingResponse
	if err := json.Unmarshal(first.Body.Bytes(), &reviewed); err != nil {
		t.Fatalf("decode review: %v", err)
	}
	if len(reviewed.Jobs) != 0 {
		t.Fatalf("review queued %d jobs; want none before confirmation", len(reviewed.Jobs))
	}
	if reviewed.UpgradeReview == nil || len(reviewed.UpgradeReview.Books) != 1 {
		t.Fatalf("review = %+v; want one existing-media book", reviewed.UpgradeReview)
	}
	var queued int
	if err := fx.h.svc.DB.QueryRow(
		"SELECT COUNT(*) FROM processing_jobs WHERE status IN ('queued', 'running')",
	).Scan(&queued); err != nil {
		t.Fatalf("count queued jobs: %v", err)
	}
	if queued != 0 {
		t.Fatalf("queued jobs = %d during review; want 0", queued)
	}

	book := reviewed.UpgradeReview.Books[0]
	if book.DestinationPath != fx.exact {
		t.Fatalf("reviewed destination = %q; want %q", book.DestinationPath, fx.exact)
	}
	replaceID := ""
	for _, candidate := range book.Candidates {
		if candidate.ExactDestination {
			replaceID = candidate.ID
		}
	}
	if replaceID == "" {
		t.Fatalf("review candidates = %+v; want the exact destination", book.Candidates)
	}

	queue := true
	request.UpgradeReviewToken = reviewed.UpgradeReview.Token
	request.UpgradeDecisions = []UpgradeDecision{{
		BookID:             1,
		Queue:              &queue,
		ReplaceCandidateID: replaceID,
	}}
	second := postReprocess(t, fx.h, request)
	if second.Code != http.StatusOK {
		t.Fatalf("confirm status = %d, want 200 (body %s)", second.Code, second.Body.String())
	}
	var confirmed StartProcessingResponse
	if err := json.Unmarshal(second.Body.Bytes(), &confirmed); err != nil {
		t.Fatalf("decode confirm: %v", err)
	}
	if confirmed.UpgradeReview != nil {
		t.Fatalf("confirmation returned another review: %+v", confirmed.UpgradeReview)
	}
	if len(confirmed.Jobs) != 1 {
		t.Fatalf("confirmed jobs = %+v; want one", confirmed.Jobs)
	}

	var stored string
	var batchID sql.NullString
	if err := fx.h.svc.DB.QueryRow(
		"SELECT m4b_merge_args, batch_id FROM processing_jobs WHERE id = ?",
		confirmed.Jobs[0].ID,
	).Scan(&stored, &batchID); err != nil {
		t.Fatalf("read queued job: %v", err)
	}
	if batchID.Valid {
		t.Fatalf("reprocess job batch_id = %q; want NULL (no request batch)", batchID.String)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil {
		t.Fatalf("decode job args: %v", err)
	}
	if args.Upgrade == nil || args.Upgrade.Replace == nil {
		t.Fatalf("stored upgrade action = %+v; want a replacement", args.Upgrade)
	}
	if args.Upgrade.DestinationPath != fx.exact {
		t.Fatalf("stored destination = %q; want %q", args.Upgrade.DestinationPath, fx.exact)
	}
	if len(args.SrcPaths) != 1 || args.SrcPaths[0] != fx.source {
		t.Fatalf("stored src_paths = %v; want [%s]", args.SrcPaths, fx.source)
	}
	if args.OutputScheme != "{author}/{title}" {
		t.Fatalf("stored output_scheme = %q; want the reviewed format", args.OutputScheme)
	}
	var detail string
	if err := fx.h.svc.DB.QueryRow(
		"SELECT detail FROM processing_jobs WHERE id = ?", confirmed.Jobs[0].ID,
	).Scan(&detail); err != nil {
		t.Fatalf("read job detail: %v", err)
	}
	if detail != "reprocess: inputs from original source paths" {
		t.Fatalf("job detail = %q; want the reprocess provenance", detail)
	}
}

// TestReprocessWithoutExistingMediaQueuesDestinationGuard pins the other half
// of the reprocess preflight: a collision-free destination queues normally,
// but the job still carries the reviewed destination so a file that appears
// before the engine starts is refused before the overwrite attempt.
func TestReprocessWithoutExistingMediaQueuesDestinationGuard(t *testing.T) {
	fx := newUpgradeReviewFixture(t, false, false)
	seedMergeRow(t, fx.h, "seeded-run", 1,
		`{"src_paths":["`+fx.source+`"],"output_scheme":"{author}/{title}"}`,
		"2026-12-01 10:00:00")
	if err := os.Remove(fx.exact); err != nil {
		t.Fatalf("remove destination: %v", err)
	}
	rescanUpgradeIndex(t, fx, 2)

	request := StartReprocessRequest{BookID: 1, PathFormat: "{author}/{title}"}
	w := postReprocess(t, fx.h, request)
	if w.Code != http.StatusOK {
		t.Fatalf("reprocess status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var response StartProcessingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode reprocess: %v", err)
	}
	if response.UpgradeReview != nil || len(response.Jobs) != 1 {
		t.Fatalf("reprocess response = %+v; want one job and no review", response)
	}

	var stored string
	if err := fx.h.svc.DB.QueryRow(
		"SELECT m4b_merge_args FROM processing_jobs WHERE id = ?", response.Jobs[0].ID,
	).Scan(&stored); err != nil {
		t.Fatalf("read queued job: %v", err)
	}
	var args jobArgs
	if err := json.Unmarshal([]byte(stored), &args); err != nil {
		t.Fatalf("decode job args: %v", err)
	}
	if args.Upgrade == nil {
		t.Fatal("queued reprocess has no destination guard")
	}
	if args.Upgrade.Replace != nil {
		t.Fatalf("collision-free reprocess selected a replacement: %+v", args.Upgrade.Replace)
	}
	if args.Upgrade.DestinationPath != fx.exact {
		t.Fatalf("guard destination = %q; want %q", args.Upgrade.DestinationPath, fx.exact)
	}
}
