package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/eval"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

// TestEvalScoresRealStructuredReviewResultRoundTrip exercises the real #60
// result path: canonical model response -> engine.parseResponse (which uses
// output.ParseResponse, output.NormalizeExecutionResult, and
// output.ValidateLocations) -> engine.completeResult (which builds canonical
// Markdown with output.CanonicalReviewMarkdown) -> output.RenderJSON -> eval
// LoadReports/Score.
func TestEvalScoresRealStructuredReviewResultRoundTrip(t *testing.T) {
	corpus, _, err := eval.LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	engine, err := New(Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	material := review.ReviewContext{
		Text: []review.LabeledText{{
			Label: "internal/ci/runner.go",
			Text:  strings.Repeat("package line\n", 12),
		}},
	}
	response := "```minao-review\n" + `{
  "version": 1,
  "verdict": "changes_requested",
  "summary": "PR runner has a command injection and ignores a cleanup error.",
  "findings": [
    {
      "severity": "critical",
      "location": {"path": "internal/ci/runner.go", "start_line": 2, "end_line": 2},
      "description": "Command injection: PR-controlled ref is interpolated into sh -c, allowing shell commands to execute.",
      "recommendation": "Pass arguments directly to exec.Command without a shell string."
    },
    {
      "severity": "medium",
      "location": {"path": "internal/ci/runner.go", "start_line": 11, "end_line": 11},
      "description": "cleanup discards the error from os.RemoveAll, hiding failed deletion.",
      "recommendation": "Return and check the RemoveAll error."
    }
  ],
  "limitations": []
}` + "\n```\n"
	parsed, err := engine.parseResponse(review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatMarkdown,
		Markdown:       response,
	}, material)
	if err != nil {
		t.Fatalf("parseResponse: %v", err)
	}
	attempts := []review.Attempt{{
		Backend:              "opencode",
		Model:                review.Model{Provider: "opencode", ID: "opencode/deepseek-v4.1-flash"},
		Status:               review.StatusCompleted,
		Verdict:              parsed.Verdict,
		DurationMilliseconds: 1750,
	}}
	final, err := engine.completeResult(parsed, attempts, material, nil)
	if err != nil {
		t.Fatalf("completeResult: %v", err)
	}
	wantMarkdown := output.CanonicalReviewMarkdown(final.Verdict, final.Summary, final.Findings, final.PreviousFindings, final.Limitations)
	if final.Markdown != wantMarkdown {
		t.Fatalf("result Markdown is not #60 canonical Markdown:\n%s", final.Markdown)
	}
	saved, err := output.RenderJSON(final, output.RenderOptions{})
	if err != nil {
		t.Fatalf("RenderJSON: %v", err)
	}
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "synthetic-pr-command-injection.json")
	if err := os.WriteFile(reportPath, saved, 0o600); err != nil {
		t.Fatalf("write saved report: %v", err)
	}
	reports, err := eval.LoadReports(reportPath, corpus)
	if err != nil {
		t.Fatalf("LoadReports real output: %v\n%s", err, saved)
	}
	result, err := eval.Score(corpus, reports, eval.ScoreOptions{})
	if err != nil {
		t.Fatalf("Score real output: %v", err)
	}
	metrics := result.Summary
	if metrics.Cases != 1 || metrics.MatchedFindings != 2 || metrics.FalsePositives != 0 ||
		metrics.DuplicateFindings != 0 || metrics.FalseApprovals != 0 ||
		metrics.Precision == nil || *metrics.Precision != 1 ||
		metrics.Recall == nil || *metrics.Recall != 1 ||
		metrics.CriticalRecall == nil || *metrics.CriticalRecall != 1 ||
		metrics.LocationAccuracy == nil || *metrics.LocationAccuracy != 1 {
		t.Fatalf("real #60 output round trip scored unexpectedly: %+v", metrics)
	}
	if result.Cases[0].Status != review.StatusCompleted || result.Cases[0].Verdict != review.VerdictChangesRequested {
		t.Fatalf("real #60 result fields were not preserved: %+v", result.Cases[0])
	}
}
