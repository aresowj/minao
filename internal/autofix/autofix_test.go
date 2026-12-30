package autofix

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

func TestChecksForPatchSelectsOnlyStaticChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("doc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	checks, err := ChecksForPatch(dir, base, head, []string{"main.go", "deleted.go", "notes.md", "../evil.go", "nested/missing.go"})
	if err != nil {
		t.Fatalf("ChecksForPatch: %v", err)
	}
	if len(checks) != 2 || checks[0].Name != "git-diff-check" || checks[1].Name != "gofmt" {
		t.Fatalf("checks = %+v", checks)
	}
	if !checks[0].RejectOutput || checks[0].Argv[0] != "git" || !strings.Contains(strings.Join(checks[0].Argv, " "), base+".."+head) {
		t.Fatalf("diff check = %+v", checks[0])
	}
	if len(checks[1].Argv) != 3 || checks[1].Argv[0] != "gofmt" || checks[1].Argv[1] != "-l" || filepath.Base(checks[1].Argv[2]) != "main.go" {
		t.Fatalf("gofmt check = %+v", checks[1])
	}
	if _, err := ChecksForPatch(dir, "short", head, nil); err == nil {
		t.Fatal("ChecksForPatch accepted a short base commit")
	}
}

func TestEvaluateChecksReportsFailuresAndCancellation(t *testing.T) {
	checks := []Check{
		{Name: "ok", Argv: []string{"true"}},
		{Name: "output", Argv: []string{"gofmt"}, RejectOutput: true},
	}
	results, failure, err := EvaluateChecks(context.Background(), checks, time.Second, func(_ context.Context, check Check, _ time.Duration) (runtime.Result, error) {
		if check.Name == "output" {
			return runtime.Result{ExitCode: 0, Stdout: []byte("main.go\n")}, nil
		}
		return runtime.Result{ExitCode: 0}, nil
	})
	if err != nil {
		t.Fatalf("EvaluateChecks: %v", err)
	}
	if failure == nil || failure.Failed.Name != "output" || len(results) != 2 || !results[0].Passed || results[1].Passed {
		t.Fatalf("results = %+v failure = %+v", results, failure)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, failure, err = EvaluateChecks(canceled, []Check{{Name: "fail", Argv: []string{"false"}}}, time.Second, func(context.Context, Check, time.Duration) (runtime.Result, error) {
		return runtime.Result{ExitCode: 1}, nil
	})
	if !errors.Is(err, context.Canceled) || failure == nil {
		t.Fatalf("canceled check err = %v failure = %+v", err, failure)
	}
}

func TestValidatePatchScopeProtectedAndUnrelatedGates(t *testing.T) {
	original := &OriginalReview{
		Findings: []review.Finding{{
			Severity: review.SeverityMedium,
			Location: review.Location{Path: "src/main.go", StartLine: 1},
		}},
		PreviousFindings: []review.PreviousFinding{
			{
				Severity: review.SeverityMedium,
				Location: review.Location{Path: "old.go", StartLine: 1},
				Status:   review.PreviousFindingAddressed,
			},
			{
				Severity: review.SeverityMedium,
				Location: review.Location{Path: "unresolved.go", StartLine: 1},
				Status:   review.PreviousFindingNotAddressed,
			},
		},
	}
	patterns := policy.DefaultProtectedPaths()
	if err := ValidatePatchScope([]string{"src/main.go", "src/main_test.go", "unresolved.go"}, patterns, original); err != nil {
		t.Fatalf("related patch rejected: %v", err)
	}
	if err := ValidatePatchScope([]string{"other.go"}, patterns, original); err == nil {
		t.Fatal("unrelated patch accepted")
	}
	if original.PreviousFindings[0].Status == review.PreviousFindingAddressed {
		if err := ValidatePatchScope([]string{"old.go"}, patterns, original); err == nil {
			t.Fatal("patch for already-addressed previous finding accepted")
		}
	}
	if err := ValidatePatchScope([]string{".github/workflows/ci.yml"}, patterns, original); err == nil || !strings.Contains(err.Error(), "cannot safely") {
		t.Fatalf("protected path error = %v", err)
	}
	if err := ValidatePatchScope([]string{"src/main.go"}, patterns, nil); err == nil {
		t.Fatal("patch without verified original findings accepted")
	}
}

func TestEvaluateReReview(t *testing.T) {
	if got := EvaluateReReview(review.ReviewResult{Status: review.StatusCompleted, Verdict: review.VerdictPass}); got != "" {
		t.Fatalf("passing re-review rejected: %q", got)
	}
	cases := []review.ReviewResult{
		{Status: review.StatusFailed, Verdict: review.VerdictPass},
		{Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested},
		{Status: review.StatusCompleted, Verdict: review.VerdictComment, Limitations: []string{"skipped"}},
		{Status: review.StatusCompleted, Verdict: review.VerdictComment},
		{Status: review.StatusCompleted, Verdict: review.VerdictPass, Findings: []review.Finding{{
			Severity: review.SeverityMedium,
			Location: review.Location{Path: "main.go", StartLine: 1},
		}}},
	}
	for i, tc := range cases {
		if got := EvaluateReReview(tc); got == "" {
			t.Errorf("case %d unexpectedly accepted: %+v", i, tc)
		}
	}
	low := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Findings: []review.Finding{{Severity: review.SeverityLow, Location: review.Location{Path: "main.go", StartLine: 1}}},
	}
	if got := EvaluateReReview(low); got != "" {
		t.Fatalf("low-only re-review rejected: %q", got)
	}
}

func TestPatchContextAndTruncation(t *testing.T) {
	long := strings.Repeat("finding ", 4096)
	original := &OriginalReview{
		Verdict:  review.VerdictChangesRequested,
		Summary:  "summary",
		Findings: []review.Finding{{Severity: review.SeverityHigh, Location: review.Location{Path: "main.go", StartLine: 2}, Description: long}},
	}
	ctx := PatchContext("/workspace", workspace.FixPatch{
		BaseSHA: strings.Repeat("a", 40),
		HeadSHA: strings.Repeat("b", 40),
		Files:   []string{"main.go"},
		Stat:    " main.go | 2 +-",
		Diff:    "+fixed",
	}, original)
	if ctx.Workspace != "/workspace" || ctx.Git == nil || len(ctx.Git.BaseSHA) != 40 {
		t.Fatalf("context = %+v", ctx)
	}
	foundDiff, foundFindings, foundTruncated := false, false, false
	for _, block := range ctx.Text {
		if block.Label == "git:diff" && strings.Contains(block.Text, "+fixed") {
			foundDiff = true
		}
		if block.Label == "review:original-findings" && strings.Contains(block.Text, "main.go") {
			foundFindings = true
		}
	}
	for _, limitation := range ctx.Limitations {
		if strings.Contains(limitation, "truncated") {
			foundTruncated = true
		}
	}
	if !foundDiff || !foundFindings || !foundTruncated {
		t.Fatalf("context diff=%v findings=%v truncated=%v text=%+v limitations=%v",
			foundDiff, foundFindings, foundTruncated, ctx.Text, ctx.Limitations)
	}
	if err := ctx.Validate(); err != nil {
		t.Fatalf("PatchContext produced invalid context: %v", err)
	}
	base := review.ReviewRequest{ID: "req", Repository: "example/repo", Subject: "pull request #1", Instructions: "Review this change."}
	request := ReReviewRequest(base, workspace.FixPatch{BaseSHA: ctx.Git.BaseSHA, HeadSHA: ctx.Git.HeadSHA})
	if request.ID != "req-fix-rereview" || request.Metadata["input_mode"] != "auto-fix-re-review" ||
		!strings.Contains(request.Instructions, "read-only") {
		t.Fatalf("re-review request = %+v", request)
	}
}

func TestDeliverRejectsMissingSnapshot(t *testing.T) {
	if err := Deliver(context.Background(), Options{}); err == nil {
		t.Fatal("Deliver accepted a nil snapshot")
	}
}
