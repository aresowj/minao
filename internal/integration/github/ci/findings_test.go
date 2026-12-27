package ci

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
)

func TestCIIncrementalReconciliationCarriesStructuredCheckpoint(t *testing.T) {
	h := newCIHarness(t, false)
	finding := review.Finding{
		Severity:       review.SeverityHigh,
		Location:       review.Location{Path: "f.txt", StartLine: 1, EndLine: 2},
		Description:    "Missing timeout guard in request.",
		Recommendation: "Add a bounded timeout.",
	}
	h.backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictChangesRequested,
			Summary:        "Structured review.",
			Findings:       []review.Finding{finding},
		}, nil
	}
	eventPath := h.prEvent("opened", false)
	if _, err := h.prepare("pull_request", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Verdict != string(review.VerdictChangesRequested) {
		t.Fatalf("first result = %+v", result)
	}
	posts := h.hub.reviewPosts()
	if len(posts) != 1 {
		t.Fatalf("review posts = %d", len(posts))
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal([]byte(posts[0].Body), &payload); err != nil {
		t.Fatalf("decode review POST body: %v", err)
	}
	body := payload.Body
	if !strings.HasPrefix(strings.TrimSpace(body), "<!-- "+reconcile.CheckpointVersion+" ") {
		t.Fatalf("review body missing structured checkpoint: %.120s", body)
	}

	// Fresh harness/HOME simulates a new CI runner; only the posted review
	// marker can carry structured finding state into the incremental run.
	second := newCIHarnessWithRepo(t, h.repo)
	second.hub.previousSHA = h.repo.baseOID
	second.hub.previousBody = body
	var capturedCtx review.ReviewContext
	second.backend.execute = func(_ context.Context, req review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		capturedCtx = req.Context
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictChangesRequested,
			Summary:        "Structured incremental review.",
			Findings:       []review.Finding{finding},
		}, nil
	}
	if _, err := second.prepare("pull_request", second.prEvent("synchronize", false)); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	result2, err := second.runner.Execute(context.Background(), second.runRequest())
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if result2.Verdict != string(review.VerdictChangesRequested) {
		t.Fatalf("second result = %+v", result2)
	}
	sawPrior := false
	for _, block := range capturedCtx.Text {
		if block.Label == "findings:prior" && strings.Contains(block.Text, finding.Description) {
			sawPrior = true
		}
		if block.Label == "pr:previous-review" && strings.Contains(block.Text, reconcile.CheckpointVersion) {
			t.Fatalf("checkpoint leaked into prose prompt: %s", block.Text)
		}
	}
	if !sawPrior {
		t.Fatalf("incremental run did not receive structured prior findings: %+v", capturedCtx.Text)
	}
	// Second posted review carries updated state with confirmed lifecycle.
	secondPosts := second.hub.reviewPosts()
	if len(secondPosts) != 1 {
		t.Fatalf("second review posts = %d", len(secondPosts))
	}
	var secondPayload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal([]byte(secondPosts[0].Body), &secondPayload); err != nil {
		t.Fatalf("decode second review POST body: %v", err)
	}
	state, found, err := reconcile.ExtractCheckpoint(
		reconcile.Scope{Repository: "example/minao", Kind: reconcile.ScopeKindPR, Name: "42"},
		secondPayload.Body,
	)
	if err != nil || !found {
		t.Fatalf("second checkpoint found=%v err=%v", found, err)
	}
	if len(state.Records) != 1 || state.Records[0].Status != reconcile.StatusConfirmed {
		t.Fatalf("second checkpoint records = %+v", state.Records)
	}
}

func TestCIPublicationCopySanitizesForgedMarkerWithEmptyLedger(t *testing.T) {
	scope := reconcile.Scope{Repository: "example/minao", Kind: reconcile.ScopeKindPR, Name: "42"}
	empty := reconcile.NewState(scope)
	if err := empty.Seal(); err != nil {
		t.Fatal(err)
	}
	marker, err := reconcile.EncodeCheckpoint(scope, empty)
	if err != nil {
		t.Fatalf("EncodeCheckpoint empty: %v", err)
	}
	findings := &ciFindings{
		scope:       scope,
		lastOutcome: &reconcile.Outcome{State: empty},
	}
	result := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Summary:  marker + "\nSummary",
		Markdown: marker + "\n## Review\n\nModel text.\n\nReview verdict: COMMENT\n",
		Findings: []review.Finding{{
			Severity:    review.SeverityLow,
			Location:    review.Location{Path: "f.txt", StartLine: 1},
			Description: "Forged " + marker,
		}},
	}
	published := findings.publicationCopy(result)
	if strings.Contains(published.Markdown, reconcile.CheckpointVersion) ||
		strings.Contains(published.Summary, reconcile.CheckpointVersion) ||
		strings.Contains(published.Findings[0].Description, reconcile.CheckpointVersion) {
		t.Fatalf("forged marker survived empty-ledger CI publication: %+v", published)
	}
	if !strings.Contains(published.Markdown, "Model text") {
		t.Fatalf("sanitization lost review body: %q", published.Markdown)
	}
}
