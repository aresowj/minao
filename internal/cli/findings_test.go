package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
)

func findingsFinding(path string, line int, severity review.Severity, description string) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: path, StartLine: line, EndLine: line},
		Description:    description,
		Recommendation: "Fix " + description,
	}
}

func findingsEnvelopeMarkdown(verdict string, findings []review.Finding, previous []review.PreviousFinding) string {
	if findings == nil {
		findings = []review.Finding{}
	}
	if previous == nil {
		previous = []review.PreviousFinding{}
	}
	env := struct {
		Version          int                      `json:"version"`
		Verdict          string                   `json:"verdict"`
		Summary          string                   `json:"summary"`
		Findings         []review.Finding         `json:"findings"`
		PreviousFindings []review.PreviousFinding `json:"previous_findings"`
		Limitations      []string                 `json:"limitations"`
	}{
		Version:          1,
		Verdict:          verdict,
		Summary:          "Structured review.",
		Findings:         findings,
		PreviousFindings: previous,
		Limitations:      []string{},
	}
	data, err := json.Marshal(env)
	if err != nil {
		panic(err)
	}
	return "```minao-review\n" + string(data) + "\n```\n"
}

func findingsBackend(response func() (string, []review.Finding, []review.PreviousFinding)) *testBackend {
	return &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			verdict, findings, previous := response()
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: findingsEnvelopeMarkdown(verdict, findings, previous),
			}, nil
		},
	}
}

func testLocalFindingsOptions(t *testing.T, repoDir string, backend *testBackend, env ...string) Options {
	t.Helper()
	opts := isolatedOptions(t, env...)
	opts.WorkDir = repoDir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	return opts
}

func TestCLILocalIncrementalStateSkipsAndPreservesBlockers(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	finding := findingsFinding("f.txt", 1, review.SeverityMedium, "Missing timeout validation in request.")
	duplicate := findingsFinding("f.txt", 1, review.SeverityHigh, "missing timeout validation in request")
	duplicate.Recommendation = "Add a bounded context timeout to every outbound request."

	var responseMarkdown string
	var responseFindings []review.Finding
	var responsePrevious []review.PreviousFinding
	backend := &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: findingsEnvelopeMarkdown(responseMarkdown, responseFindings, responsePrevious),
			}, nil
		},
	}
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	args := []string{
		"review", "--changes", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}

	// First review: model says comment with duplicate high finding; dedup keeps
	// one high finding and central severity policy escalates to changes_requested.
	responseMarkdown = "comment"
	responseFindings = []review.Finding{finding, duplicate}
	responsePrevious = nil
	code, stdout, stderr := runCLIWithOptions(t, opts, args...)
	if code != ExitBlocking {
		t.Fatalf("initial incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	first := parseReviewJSON(t, stdout)
	if first.Status != review.StatusCompleted || first.Verdict != review.VerdictChangesRequested {
		t.Fatalf("first result = %+v", first)
	}
	if len(first.Findings) != 1 || first.Findings[0].Severity != review.SeverityHigh {
		t.Fatalf("deduplicated findings = %+v", first.Findings)
	}
	if !strings.Contains(first.Markdown, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("first Markdown not canonical: %q", first.Markdown)
	}
	if backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", backend.callCount())
	}
	id := reconcile.Fingerprint(finding)
	code, listOut, stderr := runCLIWithOptions(t, opts, "findings", "list", "--scope", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("findings list = %d stderr=%q", code, stderr)
	}
	var listed struct {
		Version string             `json:"version"`
		Scopes  []reconcile.Report `json:"scopes"`
	}
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("findings list JSON: %v\n%s", err, listOut)
	}
	if len(listed.Scopes) != 1 || len(listed.Scopes[0].Findings) != 1 || listed.Scopes[0].Findings[0].ID != id {
		t.Fatalf("listed state = %+v", listed)
	}

	// Unchanged diff skips the model but preserves findings and blocking exit.
	code, stdout, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitBlocking {
		t.Fatalf("unchanged incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 1 {
		t.Fatalf("unchanged incremental called backend %d times", backend.callCount())
	}
	skipped := parseReviewJSON(t, stdout)
	if skipped.Status != review.StatusSkipped || len(skipped.Findings) != 1 {
		t.Fatalf("skipped result = %+v", skipped)
	}
	wantSkippedMarkdown := output.CanonicalReviewMarkdown(review.VerdictChangesRequested, skipped.Summary, skipped.Findings, nil, skipped.Limitations)
	if skipped.Markdown != wantSkippedMarkdown {
		t.Fatalf("skipped Markdown not canonical:\n got: %q\nwant: %q", skipped.Markdown, wantSkippedMarkdown)
	}

	// Changed diff with no previous_findings reported preserves the prior
	// blocking finding as unresolved instead of silently dropping it.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty two\n")
	responseMarkdown = "pass"
	responseFindings = nil
	responsePrevious = nil
	code, stdout, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitBlocking {
		t.Fatalf("unreported previous blocker = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	preserved := parseReviewJSON(t, stdout)
	if preserved.Verdict != review.VerdictChangesRequested || len(preserved.PreviousFindings) != 1 ||
		preserved.PreviousFindings[0].Status != review.PreviousFindingUnclear {
		t.Fatalf("preserved previous blocker result = %+v", preserved)
	}
	if backend.callCount() != 2 {
		t.Fatalf("backend calls = %d, want 2", backend.callCount())
	}
	if !strings.Contains(joinText(backend.captured()[1].Context.Text, "local:previous-review"), finding.Description) {
		t.Fatalf("previous review context missing prior finding: %+v", backend.captured()[1].Context.Text)
	}

	// Explicitly addressed previous finding clears active state.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty three\n")
	responseMarkdown = "pass"
	responseFindings = nil
	responsePrevious = []review.PreviousFinding{{
		Severity:       finding.Severity,
		Location:       finding.Location,
		Description:    finding.Description,
		Recommendation: finding.Recommendation,
		Status:         review.PreviousFindingAddressed,
		Evidence:       "Timeout validation added.",
	}}
	code, stdout, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess {
		t.Fatalf("addressed incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	addressed := parseReviewJSON(t, stdout)
	if addressed.Status != review.StatusCompleted || addressed.Verdict != review.VerdictPass {
		t.Fatalf("addressed result = %+v", addressed)
	}
	if backend.callCount() != 3 {
		t.Fatalf("backend calls = %d, want 3", backend.callCount())
	}
	code, listOut, stderr = runCLIWithOptions(t, opts, "findings", "list", "--scope", "changes", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("findings list after clear = %d stderr=%q", code, stderr)
	}
	if !strings.Contains(listOut, `"findings": []`) {
		t.Fatalf("state not cleared after addressed finding: %s", listOut)
	}
}

func TestCLILocalIncrementalSkipHonorsProfileBlockingSeverity(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Missing timeout validation in request.")
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "profile": "critical-only",
	  "profiles": {
	    "critical-only": {
	      "provider": "commandcode",
	      "model": "commandcode/deepseek/deepseek-v4.1-flash",
	      "blockingSeverity": "critical"
	    }
	  }
	}`)
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "comment", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend, "MINAO_CONFIG_DIR="+configDir)
	args := []string{"review", "--changes", "--incremental", "--format", "json"}
	code, stdout, stderr := runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess {
		t.Fatalf("first critical-only review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Verdict != review.VerdictComment {
		t.Fatalf("first verdict = %q, want comment under critical threshold", result.Verdict)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitSuccess {
		t.Fatalf("skip critical-only review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	skipped := parseReviewJSON(t, stdout)
	if skipped.Status != review.StatusSkipped || len(skipped.Findings) != 1 {
		t.Fatalf("skipped result = %+v", skipped)
	}
	if skipped.Markdown != output.CanonicalReviewMarkdown(review.VerdictComment, skipped.Summary, skipped.Findings, nil, skipped.Limitations) {
		t.Fatalf("skipped Markdown did not use critical threshold policy: %q", skipped.Markdown)
	}
}

func TestCLIHookPreCommitSkipsUnchangedStagedAndBlocks(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "staged one\n")
	gitCLI(t, repo.dir, "add", "f.txt")
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Unsafe deserialization of staged input.")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "changes_requested", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	args := []string{"hook", "pre-commit", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"}
	code, stdout, stderr := runCLIWithOptions(t, opts, args...)
	if code != ExitBlocking {
		t.Fatalf("pre-commit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if first := parseReviewJSON(t, stdout); len(first.Findings) != 1 {
		t.Fatalf("pre-commit findings = %+v", first.Findings)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, args...)
	if code != ExitBlocking || backend.callCount() != 1 {
		t.Fatalf("repeated pre-commit = %d calls=%d stderr=%q stdout=%q", code, backend.callCount(), stderr, stdout)
	}
	skipped := parseReviewJSON(t, stdout)
	if skipped.Status != review.StatusSkipped || len(skipped.Findings) != 1 {
		t.Fatalf("repeated pre-commit result = %+v", skipped)
	}
	code, listOut, stderr := runCLIWithOptions(t, opts, "findings", "list", "--scope", "staged", "--format", "json")
	if code != ExitSuccess || !strings.Contains(listOut, finding.Description) {
		t.Fatalf("staged findings list = %d stderr=%q out=%s", code, stderr, listOut)
	}
}

func TestCLIFindingsStateLoadErrorIsReportedAndPreservesFile(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "pass", nil, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	root, err := reconcile.RootFromEnv(opts.Environ, "")
	if err != nil {
		t.Fatal(err)
	}
	repoKey, err := filepath.EvalSymlinks(repo.dir)
	if err != nil {
		repoKey = repo.dir
	}
	store, err := reconcile.NewStore(root, reconcile.Scope{Repository: filepath.Clean(repoKey), Name: "changes"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(store.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review with corrupt state = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if !strings.Contains(strings.Join(result.Limitations, " "), "could not be read") {
		t.Fatalf("missing state load limitation: %v", result.Limitations)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "{corrupt" {
		t.Fatalf("corrupt state file was overwritten: %q", raw)
	}
}

func TestCLIFindingsContractRejectsRemovedSurface(t *testing.T) {
	opts := isolatedOptions(t)
	for _, args := range [][]string{
		{"findings", "feedback", "f-0123456789abcdef", "--accepted-risk"},
		{"findings", "transfer", "--pr", "42"},
		{"findings", "apply", "--scope", "changes"},
		{"review", "--pr", "42", "--incremental"},
		{"review", "--pr", "42", "--transfer-local"},
	} {
		code, _, _ := runCLIWithOptions(t, opts, args...)
		if code != ExitInvalid {
			t.Fatalf("%v = %d, want ExitInvalid", args, code)
		}
	}
	for _, args := range [][]string{
		{"findings", "--help"},
		{"watch", "--help"},
		{"hook", "--help"},
	} {
		code, stdout, stderr := runCLIWithOptions(t, opts, args...)
		if code != ExitSuccess || !strings.Contains(stdout, "Usage:") || stderr != "" {
			t.Fatalf("%v = %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestCLIDryRunBypassesIncrementalSkip(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Missing timeout validation in request.")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "changes_requested", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	args := []string{
		"review", "--changes", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}
	if code, stdout, stderr := runCLIWithOptions(t, opts, args...); code != ExitBlocking {
		t.Fatalf("seed incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	code, stdout, stderr := runCLIWithOptions(t, opts, append(args, "--dry-run")...)
	if code != ExitSuccess {
		t.Fatalf("dry-run incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, `"status": "skipped"`) || !strings.Contains(stdout, `"prompt_sha256"`) {
		t.Fatalf("dry-run did not return a preview: %s", stdout)
	}
}

func TestCLIBaseDryRunIncludesPreviousReviewContext(t *testing.T) {
	repo := newCLIRepoFixture(t)
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Head change misses validation.")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "changes_requested", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	baseArgs := []string{
		"review", "--base", "main", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}
	if code, stdout, stderr := runCLIWithOptions(t, opts, baseArgs...); code != ExitBlocking {
		t.Fatalf("seed base incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	code, stdout, stderr := runCLIWithOptions(t, opts, append(append([]string(nil), baseArgs...), "--dry-run")...)
	if code != ExitSuccess {
		t.Fatalf("base dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, `"status": "skipped"`) || !strings.Contains(stdout, `"prompt_sha256"`) {
		t.Fatalf("base dry-run did not return a preview: %s", stdout)
	}
	if !strings.Contains(stdout, "local:previous-review") {
		t.Fatalf("base dry-run preview omitted previous-review context: %s", stdout)
	}
}

func TestCLIAttachmentReviewDoesNotPoisonSkip(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty one\n")
	imagePath := filepath.Join(t.TempDir(), "pixel.png")
	writeTestPNG(t, imagePath)
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Missing timeout validation in request.")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "changes_requested", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	baseArgs := []string{
		"review", "--changes", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}
	if code, stdout, stderr := runCLIWithOptions(t, opts, append(append([]string(nil), baseArgs...), "--attach", imagePath)...); code != ExitBlocking {
		t.Fatalf("attachment review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	code, stdout, stderr := runCLIWithOptions(t, opts, baseArgs...)
	if code != ExitBlocking {
		t.Fatalf("no-attachment follow-up = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status == review.StatusSkipped {
		t.Fatalf("follow-up skipped after attachment review: %+v", result)
	}
	if backend.callCount() != 2 {
		t.Fatalf("backend calls = %d, want 2 (attachment state must not poison skip)", backend.callCount())
	}
}

func TestCLIBaseIncrementalSkipAndWatchRerun(t *testing.T) {
	repo := newCLIRepoFixture(t)
	finding := findingsFinding("f.txt", 1, review.SeverityHigh, "Head change misses validation.")
	backend := findingsBackend(func() (string, []review.Finding, []review.PreviousFinding) {
		return "changes_requested", []review.Finding{finding}, nil
	})
	opts := testLocalFindingsOptions(t, repo.dir, backend)
	baseArgs := []string{
		"review", "--base", "main", "--incremental",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json",
	}
	code, stdout, stderr := runCLIWithOptions(t, opts, baseArgs...)
	if code != ExitBlocking {
		t.Fatalf("base incremental = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, baseArgs...)
	if code != ExitBlocking {
		t.Fatalf("base incremental skip = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	skipped := parseReviewJSON(t, stdout)
	if skipped.Status != review.StatusSkipped || len(skipped.Findings) != 1 || backend.callCount() != 1 {
		t.Fatalf("base skip = %+v calls=%d", skipped, backend.callCount())
	}
	code, listOut, stderr := runCLIWithOptions(t, opts, "findings", "list", "--scope", "base:main", "--format", "json")
	if code != ExitSuccess || !strings.Contains(listOut, finding.Description) {
		t.Fatalf("base findings list = %d stderr=%q out=%s", code, stderr, listOut)
	}

	// Watch reruns when the local diff changes and stops at max runs.
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "watch initial\n")
	watchCalls := 0
	watchBackend := &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			watchCalls++
			if watchCalls == 1 {
				writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "watch changed\n")
			}
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: findingsEnvelopeMarkdown("pass", nil, nil),
			}, nil
		},
	}
	watchOpts := testLocalFindingsOptions(t, repo.dir, watchBackend)
	code, stdout, stderr = runCLIWithOptions(t, watchOpts,
		"watch", "--changes", "--format", "json", "--watch-interval", "10ms", "--watch-max-runs", "2",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash")
	if code != ExitSuccess {
		t.Fatalf("watch = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if watchCalls != 2 || strings.Count(stdout, `"status": "completed"`) < 2 {
		t.Fatalf("watch calls=%d output=%s", watchCalls, stdout)
	}
}

func TestAppendUniqueLimitationKeepsValidUTF8(t *testing.T) {
	value := "a" + strings.Repeat("é", 300)
	got := appendUniqueLimitation(nil, value)
	if len(got) != 1 || len(got[0]) > 512 || !utf8.ValidString(got[0]) {
		t.Fatalf("truncated limitation invalid: len=%d valid=%v value=%q", len(got[0]), utf8.ValidString(got[0]), got)
	}
}
