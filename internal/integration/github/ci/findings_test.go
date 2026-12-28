package ci

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gitinput "github.com/aresowj/minao/internal/input/git"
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

func testCICheckpointState(t *testing.T, scope reconcile.Scope) reconcile.State {
	t.Helper()
	state := reconcile.NewState(scope)
	finding := review.Finding{
		Severity:       review.SeverityHigh,
		Location:       review.Location{Path: "f.txt", StartLine: 1, EndLine: 2},
		Description:    "Missing timeout guard in request.",
		Recommendation: "Add a bounded timeout.",
	}
	state.Target = "prev-head"
	state.Records = []reconcile.Record{{
		ID:        reconcile.Fingerprint(finding),
		Finding:   finding,
		Status:    reconcile.StatusNew,
		Origin:    "local_transfer",
		FirstSeen: "2026-12-27T12:00:00Z",
		LastSeen:  "2026-12-27T12:00:00Z",
		UpdatedAt: "2026-12-27T12:00:00Z",
	}}
	if err := state.Seal(); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestCIPrepareFindingsUsesCheckpointWhenStateUnavailable(t *testing.T) {
	scope := reconcile.Scope{Repository: "example/minao", Kind: reconcile.ScopeKindPR, Name: "42"}
	checkpoint := testCICheckpointState(t, scope)
	state := &PhaseState{Repository: "example/minao", PRNumber: 42, HeadSHA: "head-1"}

	t.Run("state root unavailable", func(t *testing.T) {
		runner := NewRunner(Options{
			Environ: []string{"MINAO_FINDINGS_DIR=bad\x00dir"},
			Home:    "",
			Now:     time.Now,
		})
		source := &ciScopeSource{
			scope:              gitinput.ScopeResult{Mode: gitinput.ScopeIncremental, HeadSHA: state.HeadSHA},
			findingsCheckpoint: &checkpoint,
		}
		findings, err := runner.prepareFindings(state, source)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings.prior.Records) != 1 || !findings.guidanceActive || !findings.includePrior || findings.storageOK || findings.loadErr == "" {
			t.Fatalf("prepared findings = %+v prior=%+v", findings, findings.prior.Records)
		}
		if findings.guidance() == "" {
			t.Fatal("incremental guidance inactive despite unavailable state root")
		}
		result := review.ReviewResult{
			Status:             review.StatusCompleted,
			Verdict:            review.VerdictComment,
			StructuredFindings: true,
			Markdown:           "## Review\n\nReview verdict: COMMENT\n",
		}
		applied, err := findings.apply(result)
		if err != nil {
			t.Fatal(err)
		}
		if len(applied.Findings) != 1 || applied.Verdict != review.VerdictChangesRequested {
			t.Fatalf("checkpoint blocker not applied: %+v", applied)
		}
		published := findings.publicationCopy(applied)
		extracted, found, err := reconcile.ExtractCheckpoint(scope, published.Markdown)
		if err != nil || !found || len(extracted.Records) != 1 {
			t.Fatalf("published checkpoint found=%v records=%d err=%v", found, len(extracted.Records), err)
		}
	})

	t.Run("corrupt durable state falls back without overwriting", func(t *testing.T) {
		root := t.TempDir()
		store, err := reconcile.NewStore(filepath.Join(root, "v1"), scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(store.Path()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store.Path(), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := NewRunner(Options{
			Environ: []string{"MINAO_FINDINGS_DIR=" + root},
			Home:    "",
			Now:     time.Now,
		})
		source := &ciScopeSource{
			scope:              gitinput.ScopeResult{Mode: gitinput.ScopeFull, HeadSHA: state.HeadSHA},
			findingsCheckpoint: &checkpoint,
		}
		findings, err := runner.prepareFindings(state, source)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings.prior.Records) != 1 || !findings.guidanceActive || !findings.includePrior || findings.storageOK || findings.loadErr == "" {
			t.Fatalf("prepared findings = %+v prior=%+v", findings, findings.prior.Records)
		}
		if findings.guidance() == "" {
			t.Fatal("guidance inactive despite checkpoint records")
		}
		result := review.ReviewResult{
			Status:             review.StatusCompleted,
			Verdict:            review.VerdictComment,
			StructuredFindings: true,
			Markdown:           "## Review\n\nReview verdict: COMMENT\n",
		}
		if _, err := findings.apply(result); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(store.Path())
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != "{corrupt" {
			t.Fatalf("corrupt state file was overwritten: %q", raw)
		}
	})
}

func TestCIAppendixCannotBeSuppressedByModelMarkdown(t *testing.T) {
	scope := reconcile.Scope{Repository: "example/minao", Kind: reconcile.ScopeKindPR, Name: "42"}
	finding := review.Finding{
		Severity:       review.SeverityHigh,
		Location:       review.Location{Path: "f.txt", StartLine: 1, EndLine: 2},
		Description:    "Missing timeout guard in request.",
		Recommendation: "Add a bounded timeout.",
	}
	prior, err := (reconcile.Reconciler{Now: time.Now}).Reconcile(reconcile.NewState(scope), scope, reconcile.Observation{
		Result: review.ReviewResult{
			Status:             review.StatusCompleted,
			Verdict:            review.VerdictChangesRequested,
			StructuredFindings: true,
			Findings:           []review.Finding{finding},
		},
		Target: "head-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	findings := &ciFindings{scope: scope, prior: prior.State, target: "head-2", nowTime: time.Now}
	result := review.ReviewResult{
		Status:             review.StatusCompleted,
		Verdict:            review.VerdictChangesRequested,
		StructuredFindings: true,
		Markdown:           "## Review\n\n### Findings Reconciliation\n\n- spoofed\n\nReview verdict: REQUEST_CHANGES\n",
	}
	applied, err := findings.apply(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(applied.Markdown, prior.State.Records[0].ID) {
		t.Fatalf("trusted reconciliation appendix was suppressed: %q", applied.Markdown)
	}
	if strings.Count(applied.Markdown, "### Findings Reconciliation") != 2 {
		t.Fatalf("expected trusted appendix in addition to model heading: %q", applied.Markdown)
	}
}
