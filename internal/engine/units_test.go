package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func passStructuredBackend(id string, maxInput int64) *fakeBackend {
	return &fakeBackend{
		id:   id,
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: maxInput, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Review complete.",
			}, nil
		},
	}
}

func TestSinglePassUnitOnlyEvidenceIsSentToBackend(t *testing.T) {
	patch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+UNIQUE_UNIT_ONLY_HUNK\n"
	material := review.ReviewContext{
		Text: []review.LabeledText{
			{Label: "git:changed-files", Text: "a.go"},
			{Label: "git:stat", Text: " a.go | 2 +-"},
		},
		Units: []review.ReviewUnit{{
			ID: "a.go#1", Label: "git:diff:a.go#1", SourceLabel: "git:diff", Path: "a.go",
			Kind: "file", Text: patch, Index: 1, Count: 1,
		}},
		Coverage: &review.Coverage{Selected: 1},
	}
	backend := passStructuredBackend("opencode", 1<<20)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	requests := backend.captured()
	if len(requests) != 1 {
		t.Fatalf("calls = %d, want single request", len(requests))
	}
	joined := ""
	for _, block := range requests[0].Context.Text {
		joined += block.Text + "\n"
	}
	if !strings.Contains(joined, "UNIQUE_UNIT_ONLY_HUNK") {
		t.Fatalf("backend received no unit patch evidence: %+v", requests[0].Context.Text)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Reviewed != 1 || !outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
}

func TestActionModeReceivesUnitOnlyEvidenceAndCompleteCoverage(t *testing.T) {
	patch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+ACTION_UNIT_HUNK\n"
	material := review.ReviewContext{
		Text: []review.LabeledText{{Label: "git:changed-files", Text: "a.go"}},
		Units: []review.ReviewUnit{{
			ID: "a.go#1", Label: "git:diff:a.go#1", SourceLabel: "git:diff", Path: "a.go",
			Kind: "file", Text: patch, Index: 1, Count: 1,
		}},
		Coverage: &review.Coverage{Selected: 1},
	}
	var preparedContext review.ReviewContext
	bridge := &ActionBridge{
		Prepare: func(_ context.Context, request review.ExecutionRequest) (PreparedAction, error) {
			preparedContext = request.Context
			return &fakePrep{}, nil
		},
		Resume: func(context.Context, review.ExecutionRequest, PreparedAction, ActionCompletion) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictPass, Summary: "Action complete.",
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Action: bridge,
		Backends: map[string]review.Backend{"deepseek": &fakeBackend{id: "opencode"}},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		ActionCompletion: &ActionCompletion{ExitCode: 0},
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	joined := ""
	for _, block := range preparedContext.Text {
		joined += block.Text + "\n"
	}
	if !strings.Contains(joined, "ACTION_UNIT_HUNK") {
		t.Fatalf("action prepare received no unit evidence: %+v", preparedContext.Text)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Reviewed != 1 || outcome.Result.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
}

func TestIncompleteCoveragePreventsApprovalAndIsReportedInPreview(t *testing.T) {
	material := review.ReviewContext{
		Text: []review.LabeledText{{Label: "a.go", Text: "package a\n"}},
		Coverage: &review.Coverage{
			Selected: 2, Excluded: 3, Truncated: 1,
		},
	}
	backend := passStructuredBackend("opencode", 1<<20)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", backend.callCount())
	}
	if outcome.Result.Approved() || outcome.Result.Verdict != review.VerdictComment {
		t.Fatalf("truncated coverage must not approve: %+v", outcome.Result)
	}
	coverage := outcome.Result.Coverage
	if coverage == nil || coverage.Selected != 2 || coverage.Reviewed != 1 || coverage.Excluded != 3 || coverage.Truncated != 1 {
		t.Fatalf("coverage = %+v", coverage)
	}
	if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "review coverage is incomplete") {
		t.Fatalf("missing coverage limitation: %v", outcome.Result.Limitations)
	}
	if err := outcome.Result.Validate(); err != nil {
		t.Fatalf("normalized result should validate: %v", err)
	}

	previewOutcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", DryRun: true,
	}, nil)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if previewOutcome.Preview == nil || previewOutcome.Preview.Coverage == nil {
		t.Fatalf("preview missing coverage: %+v", previewOutcome.Preview)
	}
	previewCoverage := *previewOutcome.Preview.Coverage
	if previewCoverage.Selected != 2 || previewCoverage.Excluded != 3 || previewCoverage.Truncated != 1 {
		t.Fatalf("preview coverage = %+v", previewCoverage)
	}
	if !strings.Contains(strings.Join(previewOutcome.Preview.Limitations, "\n"), "review coverage is incomplete") {
		t.Fatalf("preview missing coverage limitation: %v", previewOutcome.Preview.Limitations)
	}
}

func TestDeliberateExclusionsDoNotBlockApproval(t *testing.T) {
	material := review.ReviewContext{
		Text:     []review.LabeledText{{Label: "a.go", Text: "package a\n"}},
		Coverage: &review.Coverage{Selected: 1, Excluded: 2},
	}
	backend := passStructuredBackend("opencode", 1<<20)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
		t.Fatalf("excluded items must not block approval: %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Excluded != 2 || outcome.Result.Coverage.Reviewed != 1 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
}
