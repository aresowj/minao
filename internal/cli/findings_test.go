package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
)

func structuredFindingsBackend(fn func() ([]review.Finding, []review.FindingUpdate, review.Verdict)) *testBackend {
	return &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			findings, updates, verdict := fn()
			if verdict == "" {
				verdict = review.VerdictComment
			}
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        verdict,
				Summary:        "Reviewed structured findings.",
				Findings:       findings,
				FindingUpdates: updates,
			}, nil
		},
	}
}

func findingForF(path, description string, severity review.Severity) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: path, StartLine: 1, EndLine: 2},
		Description:    description,
		Recommendation: "Add validation.",
	}
}

func testFindingsOpts(t *testing.T, repoDir string, backend review.Backend) Options {
	t.Helper()
	opts := isolatedOptions(t)
	opts.WorkDir = repoDir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	return opts
}

func decodeFindingsList(t *testing.T, stdout string) struct {
	Version string             `json:"version"`
	Scopes  []reconcile.Report `json:"scopes"`
} {
	t.Helper()
	var out struct {
		Version string             `json:"version"`
		Scopes  []reconcile.Report `json:"scopes"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("findings JSON: %v\n%s", err, stdout)
	}
	return out
}

func TestCLILocalFindingsLifecycleFeedbackAndIncrementalSkip(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	var mu sync.Mutex
	var current []review.Finding
	verdict := review.VerdictChangesRequested
	backend := structuredFindingsBackend(func() ([]review.Finding, []review.FindingUpdate, review.Verdict) {
		mu.Lock()
		defer mu.Unlock()
		return append([]review.Finding(nil), current...), nil, verdict
	})
	opts := testFindingsOpts(t, repo.dir, backend)
	reviewArgs := func(extra ...string) []string {
		args := []string{"review", "--changes", "--incremental", "--provider", "commandcode",
			"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"}
		return append(args, extra...)
	}

	finding := findingForF("f.txt", "Missing request timeout validation.", review.SeverityHigh)
	mu.Lock()
	current = []review.Finding{finding}
	mu.Unlock()

	// 1. new
	code, stdout, stderr := runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitBlocking {
		t.Fatalf("first incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	first := parseReviewJSON(t, stdout)
	if len(first.Findings) != 1 || first.Findings[0].State != string(reconcile.StatusNew) || first.Findings[0].ID == "" || first.Findings[0].Feedback != "" {
		t.Fatalf("first findings = %+v", first.Findings)
	}
	id := first.Findings[0].ID
	if !first.StructuredFindings {
		t.Fatal("result did not record structured findings")
	}

	// Unchanged staged/diff target -> incremental skip and no extra model call.
	code, stdout, stderr = runCLIWithOptions(t, opts, reviewArgs("--incremental")...)
	if code != ExitSuccess || !strings.Contains(stdout, `"status": "skipped"`) {
		t.Fatalf("unchanged incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 1 {
		t.Fatalf("unchanged incremental called backend %d times", backend.callCount())
	}

	// 2. confirmed after content change with shifted line.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty two\n")
	moved := finding
	moved.Location.StartLine = 5
	moved.Location.EndLine = 7
	mu.Lock()
	current = []review.Finding{moved}
	mu.Unlock()
	code, stdout, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitBlocking {
		t.Fatalf("confirmed = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	second := parseReviewJSON(t, stdout)
	if len(second.Findings) != 1 || second.Findings[0].ID != id || second.Findings[0].State != string(reconcile.StatusConfirmed) {
		t.Fatalf("second findings = %+v id=%s", second.Findings, id)
	}

	// 3. addressed on changed target with empty structured findings.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "fixed one\n")
	mu.Lock()
	current = nil
	verdict = review.VerdictPass
	mu.Unlock()
	code, _, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitSuccess {
		t.Fatalf("addressed review = %d stderr=%q", code, stderr)
	}
	code, listOut, stderr := runCLIWithOptions(t, opts, "findings", "list", "--scope", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("findings list = %d stderr=%q", code, stderr)
	}
	listed := decodeFindingsList(t, listOut)
	if len(listed.Scopes) != 1 || len(listed.Scopes[0].Findings) != 1 || listed.Scopes[0].Findings[0].State != reconcile.StatusAddressed {
		t.Fatalf("addressed report = %s", listOut)
	}

	// 4. verified after another changed target still without finding.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "fixed two\n")
	code, _, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitSuccess {
		t.Fatalf("verified review = %d stderr=%q", code, stderr)
	}
	_, listOut, _ = runCLIWithOptions(t, opts, "findings", "list", "--scope", "changes", "--format", "json")
	if got := decodeFindingsList(t, listOut).Scopes[0].Findings[0].State; got != reconcile.StatusVerified {
		t.Fatalf("expected verified, got %s", got)
	}

	// 5. reopened when the finding returns.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty three\n")
	mu.Lock()
	current = []review.Finding{finding}
	verdict = review.VerdictChangesRequested
	mu.Unlock()
	code, stdout, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitBlocking {
		t.Fatalf("reopened = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	reopened := parseReviewJSON(t, stdout)
	if reopened.Findings[0].ID != id || reopened.Findings[0].State != string(reconcile.StatusReopened) {
		t.Fatalf("reopened findings = %+v", reopened.Findings)
	}

	// Explicit human feedback suppresses blocking and survives reconciliation.
	code, feedbackOut, stderr := runCLIWithOptions(t, opts, "findings", "feedback", id, "--accepted-risk", "--note", "tracked in SEC-1", "--scope", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("feedback = %d stderr=%q stdout=%q", code, stderr, feedbackOut)
	}
	if !strings.Contains(feedbackOut, "accepted_risk") || !strings.Contains(feedbackOut, "tracked in SEC-1") {
		t.Fatalf("feedback output = %s", feedbackOut)
	}
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty four\n")
	code, stdout, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitSuccess {
		t.Fatalf("suppressed review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	suppressed := parseReviewJSON(t, stdout)
	if suppressed.Verdict != review.VerdictComment || len(suppressed.Findings) != 1 || suppressed.Findings[0].Feedback != string(reconcile.FeedbackAcceptedRisk) {
		t.Fatalf("suppressed result = %+v", suppressed)
	}

	// Clear feedback -> blocking returns.
	code, _, stderr = runCLIWithOptions(t, opts, "findings", "feedback", id, "--clear", "--scope", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("clear feedback = %d stderr=%q", code, stderr)
	}
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty five\n")
	code, _, stderr = runCLIWithOptions(t, opts, reviewArgs()...)
	if code != ExitBlocking {
		t.Fatalf("cleared feedback review = %d stderr=%q", code, stderr)
	}
}

func TestCLIIncrementalBaseNarrowsSinceLastLocalRun(t *testing.T) {
	repo := newCLIRepoFixture(t)
	backend := structuredFindingsBackend(func() ([]review.Finding, []review.FindingUpdate, review.Verdict) {
		return nil, nil, review.VerdictPass
	})
	opts := testFindingsOpts(t, repo.dir, backend)
	args := []string{"review", "--base", "main", "--incremental", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"}
	code, _, stderr := runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess {
		t.Fatalf("initial base incremental = %d stderr=%q", code, stderr)
	}
	oldHead := repo.headOID
	writeCLIFile(t, filepath.Join(repo.dir, "new.txt"), "second commit\n")
	gitCLI(t, repo.dir, "add", "new.txt")
	gitCLI(t, repo.dir, "commit", "-qm", "second change")

	code, _, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess {
		t.Fatalf("second base incremental = %d stderr=%q", code, stderr)
	}
	captured := backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	second := captured[1]
	if second.Context.Git == nil || second.Context.Git.BaseSHA != oldHead {
		t.Fatalf("incremental base scope = %+v, want base %s", second.Context.Git, oldHead)
	}
	var diff string
	for _, block := range second.Context.Text {
		if block.Label == "git:diff" {
			diff = block.Text
		}
	}
	if !strings.Contains(diff, "+second commit") || strings.Contains(diff, "+head change") {
		t.Fatalf("incremental diff = %q", diff)
	}
	// No new commits -> third run skips without a model call.
	code, stdout, stderr := runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess || !strings.Contains(stdout, `"status": "skipped"`) {
		t.Fatalf("no-change base incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 2 {
		t.Fatalf("no-change incremental called backend %d times", backend.callCount())
	}
}

func TestCLITransferLocalFindingsIntoPRAndApplyOfflineEnvelope(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	finding := findingForF("f.txt", "Missing authorization check.", review.SeverityHigh)
	backend := structuredFindingsBackend(func() ([]review.Finding, []review.FindingUpdate, review.Verdict) {
		return []review.Finding{finding}, nil, review.VerdictChangesRequested
	})
	opts := testFindingsOpts(t, repo.dir, backend)
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--incremental", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitBlocking {
		t.Fatalf("local review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	local := parseReviewJSON(t, stdout)
	id := local.Findings[0].ID

	code, transferOut, stderr := runCLIWithOptions(t, opts,
		"findings", "transfer", "--pr", "42", "--repo", "example/review", "--from", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("transfer = %d stderr=%q stdout=%q", code, stderr, transferOut)
	}
	var transfer struct {
		Sources  []string                 `json:"sources"`
		Transfer reconcile.TransferReport `json:"transfer"`
	}
	if err := json.Unmarshal([]byte(transferOut), &transfer); err != nil {
		t.Fatalf("transfer JSON: %v\n%s", err, transferOut)
	}
	if transfer.Transfer.Imported != 1 || len(transfer.Transfer.IDs) != 1 || transfer.Transfer.IDs[0] != id {
		t.Fatalf("transfer report = %+v", transfer)
	}
	code, listOut, stderr := runCLIWithOptions(t, opts,
		"findings", "list", "--pr", "42", "--repo", "example/review", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("PR findings list = %d stderr=%q", code, stderr)
	}
	listed := decodeFindingsList(t, listOut)
	if len(listed.Scopes) != 1 || len(listed.Scopes[0].Findings) != 1 || listed.Scopes[0].Findings[0].ID != id || listed.Scopes[0].Findings[0].Origin != "local_transfer" {
		t.Fatalf("transferred PR list = %s", listOut)
	}

	// Standalone structured envelope reconciliation through `findings apply`.
	envelopePath := filepath.Join(t.TempDir(), "envelope.json")
	envelope := `{"verdict":"changes_requested","summary":"Envelope review","findings":[{"severity":"high","location":{"path":"f.txt","start_line":1,"end_line":2},"description":"Missing authorization check."}],"finding_updates":[{"id":"` + id + `","status":"verified"}],"markdown":"## Review\n\nEnvelope review.\n\nReview verdict: REQUEST_CHANGES\n"}`
	if err := os.WriteFile(envelopePath, []byte(envelope), 0o600); err != nil {
		t.Fatal(err)
	}
	code, applyOut, stderr := runCLIWithOptions(t, opts,
		"findings", "apply", "--scope", "changes", "--input", envelopePath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("findings apply = %d stderr=%q stdout=%q", code, stderr, applyOut)
	}
	if !strings.Contains(applyOut, `"findings_structured": true`) {
		t.Fatalf("apply did not reuse structured envelope: %s", applyOut)
	}
}

func TestCLIWatchDetectsLocalChangeAndStopsAtBound(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "watch initial\n")
	gitCLI(t, repo.dir, "add", "f.txt")
	var mu sync.Mutex
	calls := 0
	backend := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "watch changed\n")
			gitCLI(t, repo.dir, "add", "f.txt")
		}
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "watch ok",
		}, nil
	}}
	opts := testFindingsOpts(t, repo.dir, backend)
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"watch", "--staged", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json", "--watch-interval", "10ms", "--watch-max-runs", "2")
	if code != ExitSuccess {
		t.Fatalf("watch = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 2 {
		t.Fatalf("watch backend calls = %d, want 2", got)
	}
	if strings.Count(stdout, `"status": "completed"`) < 2 {
		t.Fatalf("watch did not stream two results: %s", stdout)
	}
}

func TestCLIHookPreCommitRunsIncrementalStagedReview(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "staged change\n")
	gitCLI(t, repo.dir, "add", "f.txt")
	finding := findingForF("f.txt", "Unsafe deserialization of staged input.", review.SeverityHigh)
	backend := structuredFindingsBackend(func() ([]review.Finding, []review.FindingUpdate, review.Verdict) {
		return []review.Finding{finding}, nil, review.VerdictChangesRequested
	})
	opts := testFindingsOpts(t, repo.dir, backend)
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"hook", "pre-commit", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitBlocking {
		t.Fatalf("pre-commit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if len(result.Findings) != 1 || result.Findings[0].State != string(reconcile.StatusNew) {
		t.Fatalf("pre-commit findings = %+v", result.Findings)
	}
	// Accept risk and change the staged content; hook passes with comment verdict.
	code, _, stderr = runCLIWithOptions(t, opts, "findings", "feedback", result.Findings[0].ID,
		"--accepted-risk", "--scope", "staged", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("feedback = %d stderr=%q", code, stderr)
	}
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "staged change two\n")
	gitCLI(t, repo.dir, "add", "f.txt")
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"hook", "pre-commit", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("suppressed pre-commit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if got := parseReviewJSON(t, stdout); got.Verdict != review.VerdictComment {
		t.Fatalf("suppressed pre-commit verdict = %q", got.Verdict)
	}
}

func TestCLIReviewPRTransferLocalFindingsIntoPromptAndState(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	finding := findingForF("f.txt", "Missing rate limit on endpoint.", review.SeverityHigh)
	backend := structuredFindingsBackend(func() ([]review.Finding, []review.FindingUpdate, review.Verdict) {
		return []review.Finding{finding}, nil, review.VerdictChangesRequested
	})
	opts := testFindingsOpts(t, repo.dir, backend)
	code, localOut, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--incremental", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitBlocking {
		t.Fatalf("local review = %d stderr=%q stdout=%q", code, stderr, localOut)
	}
	id := parseReviewJSON(t, localOut).Findings[0].ID

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":            42,
				"title":             "Transfer PR",
				"user":              map[string]any{"login": "octocat"},
				"draft":             false,
				"html_url":          "https://github.com/example/review/pull/42",
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()
	prOpts := opts
	prOpts.Environ = append(append([]string(nil), opts.Environ...),
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_TOKEN=test-token",
	)
	prOpts.Backends = map[string]review.Backend{"commandcode": backend}
	code, prOut, stderr := runCLIWithOptions(t, prOpts,
		"review", "--pr", "42", "--repo", "example/review", "--transfer-local", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitBlocking {
		t.Fatalf("PR review = %d stderr=%q stdout=%q", code, stderr, prOut)
	}
	prResult := parseReviewJSON(t, prOut)
	if len(prResult.Findings) != 1 || prResult.Findings[0].ID != id || prResult.Findings[0].State != string(reconcile.StatusConfirmed) {
		t.Fatalf("PR findings = %+v id=%s", prResult.Findings, id)
	}
	captured := backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	sawPrior := false
	for _, block := range captured[1].Context.Text {
		if block.Label == "findings:prior" && strings.Contains(block.Text, finding.Description) {
			sawPrior = true
		}
	}
	if !sawPrior {
		t.Fatalf("PR review did not receive transferred prior finding: %+v", captured[1].Context.Text)
	}
	code, listOut, stderr := runCLIWithOptions(t, prOpts,
		"findings", "list", "--pr", "42", "--repo", "example/review", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("list PR findings = %d stderr=%q stdout=%q", code, stderr, listOut)
	}
	listed := decodeFindingsList(t, listOut)
	if len(listed.Scopes) != 1 || len(listed.Scopes[0].Findings) != 1 || listed.Scopes[0].Findings[0].Origin != "local_transfer" {
		t.Fatalf("PR finding state = %s", listOut)
	}
}
