package autofix

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

func writeAutofixFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSelectChecksIsStaticAndRunnerOwned(t *testing.T) {
	dir := t.TempDir()
	goFile := filepath.Join(dir, "internal", "app", "main.go")
	writeAutofixFile(t, goFile, "package app\n")
	checks, err := SelectChecks(dir, []string{"internal/app/main.go"})
	if err != nil {
		t.Fatalf("SelectChecks: %v", err)
	}
	if len(checks) != 1 || checks[0].Name != "gofmt" || !checks[0].RejectOutput ||
		len(checks[0].Argv) != 3 || checks[0].Argv[0] != "gofmt" || checks[0].Argv[1] != "-l" || checks[0].Argv[2] != goFile {
		t.Fatalf("go checks = %+v", checks)
	}
	for _, file := range []string{"README.md", "internal/app/main.ts", "package.json", "removed.go"} {
		unrelated, err := SelectChecks(dir, []string{file})
		if err != nil || len(unrelated) != 0 {
			t.Fatalf("unrelated %q checks = %+v err=%v", file, unrelated, err)
		}
	}
	// Repository manifests and scripts never select executable checks.
	writeAutofixFile(t, filepath.Join(dir, "go.mod"), "module example.test/fixture\n")
	writeAutofixFile(t, filepath.Join(dir, "package.json"), `{"scripts":{"test":"touch should-not-run"}}`+"\n")
	for _, file := range []string{"package.json", "index.ts"} {
		checks, err := SelectChecks(dir, []string{file})
		if err != nil || len(checks) != 0 {
			t.Fatalf("manifest %q selected checks = %+v err=%v", file, checks, err)
		}
	}
	patchChecks, err := ChecksForPatch(dir, "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222", []string{"internal/app/main.go"})
	if err != nil {
		t.Fatalf("ChecksForPatch: %v", err)
	}
	if len(patchChecks) != 2 || patchChecks[0].Name != "git-diff-check" || patchChecks[1].Name != "gofmt" {
		t.Fatalf("patch checks = %+v", patchChecks)
	}
}

func TestPatchContextAndReReviewRequest(t *testing.T) {
	patch := workspace.FixPatch{
		BaseSHA: "1111111111111111111111111111111111111111",
		HeadSHA: "2222222222222222222222222222222222222222",
		Files:   []string{"a.go", "b.go"},
		Stat:    " a.go | 1 +\n",
		Diff:    "+fixed\n",
	}
	original := &OriginalReview{
		Summary: "Found a verified issue.",
		Verdict: review.VerdictChangesRequested,
		Findings: []review.Finding{{
			Severity:    review.SeverityMedium,
			Location:    review.Location{Path: "a.go", StartLine: 1},
			Description: "Verified issue in a.go",
		}},
	}
	ctx := PatchContext("/tmp/work", patch, original)
	if err := ctx.Validate(); err != nil {
		t.Fatalf("PatchContext invalid: %v", err)
	}
	if ctx.Workspace != "/tmp/work" || ctx.Git == nil || ctx.Git.BaseSHA != patch.BaseSHA || ctx.Git.HeadSHA != patch.HeadSHA {
		t.Fatalf("PatchContext = %+v", ctx)
	}
	if len(ctx.Text) != 4 || ctx.Text[0].Label != "git:changed-files" ||
		ctx.Text[1].Label != "review:original-findings" ||
		!strings.Contains(ctx.Text[1].Text, "a.go") ||
		!strings.Contains(ctx.Text[1].Text, "Verified issue") ||
		!strings.Contains(ctx.Text[3].Text, "+fixed") {
		t.Fatalf("PatchContext text = %+v", ctx.Text)
	}
	base := review.ReviewRequest{
		ID:           "review-1",
		Repository:   "example/repo",
		Subject:      "pull request #42",
		Title:        "Title",
		Instructions: "Original trusted intent.",
		Metadata:     map[string]string{"input_mode": "pr"},
	}
	request := ReReviewRequest(base, patch)
	if err := request.Validate(); err != nil {
		t.Fatalf("ReReviewRequest invalid: %v", err)
	}
	if request.ID != "review-1-fix-rereview" || request.Metadata["input_mode"] != "auto-fix-re-review" {
		t.Fatalf("ReReviewRequest metadata = %+v", request)
	}
	for _, want := range []string{"Re-review the guarded auto-fix patch", patch.BaseSHA, patch.HeadSHA, "review:original-findings", "Reject unrelated", "read-only verification review"} {
		if !strings.Contains(request.Instructions, want) {
			t.Fatalf("ReReviewRequest instructions missing %q", want)
		}
	}
	if rejection := UnrelatedPatchRejection([]string{"a.go", "a_test.go"}, original); rejection != "" {
		t.Fatalf("related patch rejected: %q", rejection)
	}
	if rejection := UnrelatedPatchRejection([]string{"unrelated.go"}, original); rejection == "" || !strings.Contains(rejection, "unrelated.go") {
		t.Fatalf("unrelated patch rejection = %q", rejection)
	}
	if rejection := UnrelatedPatchRejection([]string{"a.go"}, &OriginalReview{}); rejection == "" {
		t.Fatal("patch without original findings was accepted")
	}
}

func TestDeliverSurfacesChangesErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
		full = append(full, args...)
		cmd := exec.Command(realGit, full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "init", "--bare", "-q")
	repo := filepath.Join(root, "repo")
	runGit(root, "clone", "-q", origin, repo)
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "base\n")
	runGit(repo, "add", "f.txt")
	runGit(repo, "commit", "-qm", "base")
	runGit(repo, "branch", "-M", "main")
	runGit(repo, "push", "-q", "-u", "origin", "main")
	runGit(repo, "checkout", "-qb", "feat/fix")
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "head\n")
	runGit(repo, "commit", "-qam", "head")
	runGit(repo, "push", "-q", "-u", "origin", "feat/fix")
	head := runGit(repo, "rev-parse", "HEAD")

	marker := filepath.Join(t.TempDir(), "fail-status")
	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"status\" ] && [ -f \"" + marker + "\" ]; then\n    echo \"status failed\" >&2\n    exit 2\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot, err := workspace.NewSnapshot(context.Background(), workspace.SnapshotOptions{
		SourceDir:  repo,
		HeadOID:    head,
		OriginURL:  origin,
		TempParent: t.TempDir(),
		GitPath:    wrapper,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	grant := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: head}
	if got, err := snapshot.EnableFix(context.Background(), workspace.FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "opencode",
		Grant:      grant,
		SkipSetup:  true,
	}); err != nil || !got.AllowFix {
		t.Fatalf("EnableFix = %+v, %v", got, err)
	}
	if err := os.WriteFile(marker, []byte("fail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reReviewCalled := false
	result := Deliver(context.Background(), Options{
		Snapshot: snapshot,
		Grant:    grant,
		ReReview: func(context.Context, workspace.FixPatch, *OriginalReview) (review.ReviewResult, error) {
			reReviewCalled = true
			return review.ReviewResult{}, nil
		},
	})
	if result.Err == nil {
		t.Fatal("Deliver did not surface Changes error")
	}
	if result.Outcome.Status != review.FixStatusFailedVerification ||
		result.Outcome.ReasonCode != ReasonChangesFailed ||
		!strings.Contains(result.Outcome.Reason, "change inspection failed") {
		t.Fatalf("outcome = %+v", result.Outcome)
	}
	if reReviewCalled {
		t.Fatal("re-review ran after Changes error")
	}
}

func TestEvaluateReReviewRejectsNonPassWithoutStructuredFindings(t *testing.T) {
	if rejection := EvaluateReReview(review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: "## Review\n\nFound a medium issue.\n\nReview verdict: COMMENT\n",
	}); rejection == "" {
		t.Fatal("Markdown-only COMMENT re-review was accepted without structured findings")
	}
	if rejection := EvaluateReReview(review.ReviewResult{
		Status:  review.StatusCompleted,
		Verdict: review.VerdictPass,
	}); rejection != "" {
		t.Fatalf("clean pass re-review rejected: %q", rejection)
	}
}

func TestOriginalReviewIncludesPreviousFindingsAndTruncationLimitation(t *testing.T) {
	result := review.ReviewResult{
		Status:  review.StatusCompleted,
		Verdict: review.VerdictChangesRequested,
		PreviousFindings: []review.PreviousFinding{{
			Severity:    review.SeverityHigh,
			Location:    review.Location{Path: "f.txt", StartLine: 1},
			Description: "Previous unresolved issue",
			Status:      review.PreviousFindingNotAddressed,
			Evidence:    "Still present in current head",
		}},
	}
	original := OriginalReviewFromResult(result)
	if len(original.PreviousFindings) != 1 || original.PreviousFindings[0].Status != review.PreviousFindingNotAddressed {
		t.Fatalf("previous findings = %+v", original.PreviousFindings)
	}
	if rejection := UnrelatedPatchRejection([]string{"f.txt"}, original); rejection != "" {
		t.Fatalf("unresolved previous finding did not authorize patch: %q", rejection)
	}
	addressed := &OriginalReview{PreviousFindings: []review.PreviousFinding{{
		Severity:    review.SeverityHigh,
		Location:    review.Location{Path: "f.txt"},
		Description: "Already fixed",
		Status:      review.PreviousFindingAddressed,
	}}}
	if rejection := UnrelatedPatchRejection([]string{"f.txt"}, addressed); rejection == "" {
		t.Fatal("addressed previous finding authorized unrelated patch")
	}
	patch := workspace.FixPatch{
		BaseSHA: "1111111111111111111111111111111111111111",
		HeadSHA: "2222222222222222222222222222222222222222",
		Files:   []string{"f.txt"},
		Diff:    "+fixed\n",
	}
	context := PatchContext("/tmp/work", patch, original)
	foundPrevious := false
	for _, block := range context.Text {
		if block.Label == "review:original-findings" {
			foundPrevious = strings.Contains(block.Text, "Previous findings") &&
				strings.Contains(block.Text, "NOT_ADDRESSED") &&
				strings.Contains(block.Text, "Previous unresolved issue") &&
				strings.Contains(block.Text, "Still present")
		}
	}
	if !foundPrevious {
		t.Fatalf("re-review context missing previous findings: %+v", context.Text)
	}
	if len(context.Limitations) != 0 {
		t.Fatalf("unexpected limitations on small review: %+v", context.Limitations)
	}

	oversized := &OriginalReview{
		Summary: "Large review",
		Findings: []review.Finding{{
			Severity:    review.SeverityHigh,
			Location:    review.Location{Path: "f.txt", StartLine: 1},
			Description: strings.Repeat("é", 10000),
		}},
	}
	truncated := PatchContext("/tmp/work", patch, oversized)
	if len(truncated.Limitations) == 0 {
		t.Fatal("truncated original findings did not add a limitation")
	}
	for _, block := range truncated.Text {
		if block.Label == "review:original-findings" && !utf8.ValidString(block.Text) {
			t.Fatal("truncated original findings split a UTF-8 rune")
		}
	}
	if rejection := EvaluateReReview(review.ReviewResult{
		Status:      review.StatusCompleted,
		Verdict:     review.VerdictPass,
		Limitations: truncated.Limitations,
	}); rejection == "" {
		t.Fatal("re-review with truncation limitation was accepted")
	}
}

func TestDeliverRetainsPushedCommitOnPostPushVerificationFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
		full = append(full, args...)
		cmd := exec.Command(realGit, full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "init", "--bare", "-q")
	repo := filepath.Join(root, "repo")
	runGit(root, "clone", "-q", origin, repo)
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "base\n")
	runGit(repo, "add", "f.txt")
	runGit(repo, "commit", "-qm", "base")
	runGit(repo, "branch", "-M", "main")
	runGit(repo, "push", "-q", "-u", "origin", "main")
	runGit(repo, "checkout", "-qb", "feat/fix")
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "head\n")
	runGit(repo, "commit", "-qam", "head")
	runGit(repo, "push", "-q", "-u", "origin", "feat/fix")
	head := runGit(repo, "rev-parse", "HEAD")

	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"ls-remote\" ]; then\n    echo \"ls-remote unavailable\" >&2\n    exit 2\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot, err := workspace.NewSnapshot(context.Background(), workspace.SnapshotOptions{
		SourceDir:  repo,
		HeadOID:    head,
		OriginURL:  origin,
		TempParent: t.TempDir(),
		GitPath:    wrapper,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	grant := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: head}
	if got, err := snapshot.EnableFix(context.Background(), workspace.FixRequest{
		Requested: true, Authorized: true, BackendID: "opencode", Grant: grant, SkipSetup: true,
	}); err != nil || !got.AllowFix {
		t.Fatalf("EnableFix = %+v, %v", got, err)
	}
	writeAutofixFile(t, filepath.Join(snapshot.Dir(), "f.txt"), "fixed\n")
	original := &OriginalReview{
		Verdict: review.VerdictChangesRequested,
		PreviousFindings: []review.PreviousFinding{{
			Severity:    review.SeverityHigh,
			Location:    review.Location{Path: "f.txt", StartLine: 1},
			Description: "Previous unresolved issue in f.txt",
			Status:      review.PreviousFindingNotAddressed,
			Evidence:    "Still present before fix",
		}},
	}
	result := Deliver(context.Background(), Options{
		Snapshot:       snapshot,
		Grant:          grant,
		OriginalReview: original,
		ReReview: func(context.Context, workspace.FixPatch, *OriginalReview) (review.ReviewResult, error) {
			return review.ReviewResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictPass,
				Attempts: []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
			}, nil
		},
	})
	if result.Err == nil {
		t.Fatal("post-push verification failure was not surfaced")
	}
	if result.Outcome.Status != review.FixStatusFailedVerification ||
		result.Outcome.ReasonCode != ReasonRemoteSHAMismatch ||
		result.Outcome.CommitSHA == "" || result.Outcome.RemoteSHA != result.Outcome.CommitSHA {
		t.Fatalf("outcome = %+v", result.Outcome)
	}
	if tip := runGit(origin, "rev-parse", "refs/heads/feat/fix"); tip != result.Outcome.CommitSHA {
		t.Fatalf("remote tip = %s, want pushed commit %s", tip, result.Outcome.CommitSHA)
	}
}
