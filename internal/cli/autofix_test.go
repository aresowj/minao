package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func newCLIFixServer(t *testing.T, repo *cliRepoFixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func cliFixOptions(t *testing.T, repo *cliRepoFixture, server *httptest.Server, backend review.Backend, extraEnv ...string) Options {
	t.Helper()
	env := append([]string{
		"MINAO_GITHUB_API_URL=" + server.URL,
		"GITHUB_REPOSITORY=example/review",
	}, extraEnv...)
	opts := isolatedOptions(t, env...)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	return opts
}

func runCLIFixReview(t *testing.T, opts Options) (int, string, string) {
	t.Helper()
	return runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--fix",
		"--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json")
}

func cliMarkdownReview(verdict review.Verdict, summary string, findings ...review.Finding) string {
	label := "COMMENT"
	envelopeVerdict := "comment"
	switch verdict {
	case review.VerdictPass:
		label = "APPROVE"
		envelopeVerdict = "pass"
	case review.VerdictChangesRequested:
		label = "REQUEST_CHANGES"
		envelopeVerdict = "changes_requested"
	}
	envelope := map[string]any{
		"verdict":     envelopeVerdict,
		"summary":     summary,
		"findings":    append([]review.Finding(nil), findings...),
		"limitations": []string{},
	}
	data, _ := json.Marshal(envelope)
	return fmt.Sprintf("## Review\n\n%s\n\n```minao-review\n%s\n```\n\nReview verdict: %s\n", summary, data, label)
}

// structuredCLIResult simulates a real Markdown backend response carrying the
// required structured findings envelope, so tests exercise the real parser.
func structuredCLIResult(verdict review.Verdict, summary string, findings ...review.Finding) review.ExecutionResult {
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: cliMarkdownReview(verdict, summary, findings...),
	}
}

func cliFinding(path, description string) review.Finding {
	return review.Finding{
		Severity:    review.SeverityMedium,
		Location:    review.Location{Path: path, StartLine: 1},
		Description: description,
	}
}

func TestReviewPRGuardedFixDeliversDirtyFixAndReReviews(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCLIFixServer(t, repo)
	var mu sync.Mutex
	calls := 0
	var firstWorkspace string
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		switch call {
		case 1:
			firstWorkspace = request.Context.Workspace
			writeCLIFile(t, filepath.Join(firstWorkspace, "f.txt"), "fixed by backend\n")
			return structuredCLIResult(review.VerdictComment, "Found an issue and fixed it.", cliFinding("f.txt", "Verified defective line")), nil
		default:
			return structuredCLIResult(review.VerdictPass, "Patch is correct."), nil
		}
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitSuccess {
		t.Fatalf("guarded fix exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if calls != 2 || backend.callCount() != 2 {
		t.Fatalf("backend calls = %d/%d, want 2 (fix + re-review)", calls, backend.callCount())
	}
	captured := backend.captured()
	if !strings.Contains(captured[0].Instructions, "Guarded Auto-Fix Review Instructions") ||
		!strings.Contains(captured[0].Instructions, "explicitly authorized") ||
		!strings.Contains(captured[0].Instructions, "minao-review") ||
		!strings.Contains(captured[0].Instructions, "fenced code block tagged") ||
		strings.Contains(captured[0].Instructions, "high-signal, read-only review") ||
		strings.Contains(captured[0].Instructions, "Do not modify files") {
		t.Fatalf("fix prompt did not explicitly authorize edits: %q", captured[0].Instructions)
	}
	if !strings.Contains(captured[1].Instructions, "high-signal, read-only review") ||
		!strings.Contains(captured[1].Instructions, "Re-review the guarded auto-fix patch") {
		t.Fatalf("re-review prompt was not read-only: %q", captured[1].Instructions)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.AutoFix == nil {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Findings) != 1 || result.Findings[0].Location.Path != "f.txt" ||
		result.Findings[0].Description != "Verified defective line" {
		t.Fatalf("raw Markdown response findings were not parsed: %+v", result.Findings)
	}
	outcome := result.AutoFix
	if outcome.Status != review.FixStatusDelivered || outcome.RemoteSHA == "" || outcome.CommitSHA == "" ||
		outcome.CommitSHA != outcome.RemoteSHA || outcome.ReReviewVerdict != review.VerdictPass {
		t.Fatalf("auto_fix outcome = %+v", outcome)
	}
	if len(outcome.ChangedFiles) != 1 || outcome.ChangedFiles[0] != "f.txt" {
		t.Fatalf("auto_fix changed files = %v", outcome.ChangedFiles)
	}
	if captured[1].Context.Git == nil || captured[1].Context.Git.BaseSHA != repo.headOID ||
		captured[1].Context.Git.HeadSHA != outcome.CommitSHA {
		t.Fatalf("re-review context Git = %+v, want base %s head %s", captured[1].Context.Git, repo.headOID, outcome.CommitSHA)
	}
	foundDiff := false
	foundFindings := false
	for _, block := range captured[1].Context.Text {
		if block.Label == "git:diff" && strings.Contains(block.Text, "+fixed by backend") {
			foundDiff = true
		}
		if block.Label == "review:original-findings" && strings.Contains(block.Text, "f.txt") &&
			strings.Contains(block.Text, "Verified defective line") {
			foundFindings = true
		}
	}
	if !foundDiff {
		t.Fatalf("re-review context missing fix diff: %+v", captured[1].Context.Text)
	}
	if !foundFindings {
		t.Fatalf("re-review context missing original findings evidence: %+v", captured[1].Context.Text)
	}
	if !strings.Contains(captured[1].Instructions, "Reject unrelated") {
		t.Fatalf("re-review prompt missing related-patch gate: %q", captured[1].Instructions)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != outcome.CommitSHA {
		t.Fatalf("origin feat/pr = %s, want delivered %s", remote, outcome.CommitSHA)
	}
	if mainTip := gitCLI(t, repo.origin, "rev-parse", "refs/heads/main"); mainTip != repo.baseOID {
		t.Fatalf("origin main changed to %s", mainTip)
	}
	if fixed := gitCLI(t, repo.origin, "show", "refs/heads/feat/pr:f.txt"); fixed != "fixed by backend" {
		t.Fatalf("remote fixed file = %q", fixed)
	}
	if source := gitCLI(t, repo.dir, "show", "HEAD:f.txt"); source != "head change" || gitCLI(t, repo.dir, "status", "--porcelain") != "" {
		t.Fatalf("source checkout was modified: f.txt=%q status=%q", source, gitCLI(t, repo.dir, "status", "--porcelain"))
	}
	if firstWorkspace == "" {
		t.Fatal("backend received no workspace")
	}
	if _, err := os.Stat(firstWorkspace); !os.IsNotExist(err) {
		t.Fatalf("fix workspace was not cleaned up: %v", err)
	}
}

func TestReviewPRGuardedFixDeliversCommittedFix(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCLIFixServer(t, repo)
	var mu sync.Mutex
	calls := 0
	committed := ""
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "committed fix\n")
			gitCLI(t, request.Context.Workspace, "add", "f.txt")
			gitCLI(t, request.Context.Workspace, "commit", "-qm", "backend commit")
			committed = gitCLI(t, request.Context.Workspace, "rev-parse", "HEAD")
			return structuredCLIResult(review.VerdictComment, "Committed a fix.", cliFinding("f.txt", "Fix needed")), nil
		}
		return structuredCLIResult(review.VerdictPass, "Looks good."), nil
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitSuccess {
		t.Fatalf("committed fix exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusDelivered {
		t.Fatalf("result = %+v", result)
	}
	if result.AutoFix.CommitSHA != committed || result.AutoFix.RemoteSHA != committed {
		t.Fatalf("delivered outcomme = %+v, want backend commit %s", *result.AutoFix, committed)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != committed {
		t.Fatalf("origin feat/pr = %s, want %s", remote, committed)
	}
	if calls != 2 {
		t.Fatalf("backend calls = %d, want 2", calls)
	}
}

func TestReviewPRGuardedFixNoFixesIsDistinct(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCLIFixServer(t, repo)
	backend := &testBackend{id: "opencode"}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitSuccess {
		t.Fatalf("no-op fix exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusNoFixes {
		t.Fatalf("no-op auto_fix = %+v", result.AutoFix)
	}
	if result.AutoFix.CommitSHA != "" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("no-op outcome claimed delivery: %+v", *result.AutoFix)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("no-op fix changed origin: %s != %s", remote, repo.headOID)
	}
	if backend.callCount() != 1 {
		t.Fatalf("no-op backend calls = %d, want 1", backend.callCount())
	}
}

func TestReviewPRGuardedFixFailsVerificationBeforeDelivery(t *testing.T) {
	cases := []struct {
		name       string
		reasonCode string
		setup      func(t *testing.T, repo *cliRepoFixture) (backend *testBackend, cleanup func())
	}{
		{
			name:       "protected path",
			reasonCode: "protected_path",
			setup: func(t *testing.T, repo *cliRepoFixture) (*testBackend, func()) {
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					writeCLIFile(t, filepath.Join(request.Context.Workspace, ".claude", "settings.json"), "{}\n")
					return structuredCLIResult(review.VerdictComment, "Changed config.", cliFinding("f.txt", "Protected edit")), nil
				}
				return backend, func() {}
			},
		},
		{
			name:       "branch switched",
			reasonCode: "branch_invalid",
			setup: func(t *testing.T, repo *cliRepoFixture) (*testBackend, func()) {
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
					gitCLI(t, request.Context.Workspace, "checkout", "-qb", "other")
					return structuredCLIResult(review.VerdictComment, "Changed branch.", cliFinding("f.txt", "Fix needed")), nil
				}
				return backend, func() {}
			},
		},
		{
			name:       "re-review rejects",
			reasonCode: "re_review_failed",
			setup: func(t *testing.T, repo *cliRepoFixture) (*testBackend, func()) {
				calls := 0
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					calls++
					if calls == 1 {
						writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
						return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Fix needed")), nil
					}
					return structuredCLIResult(review.VerdictChangesRequested, "Still broken."), nil
				}
				return backend, func() {}
			},
		},
		{
			name:       "stale remote branch",
			reasonCode: "stale_branch",
			setup: func(t *testing.T, repo *cliRepoFixture) (*testBackend, func()) {
				calls := 0
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					calls++
					if calls == 1 {
						writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
						advance := filepath.Join(repo.root, "remote-advance")
						gitCLI(t, repo.root, "clone", "-q", repo.origin, advance)
						gitCLI(t, advance, "checkout", "-q", "feat/pr")
						writeCLIFile(t, filepath.Join(advance, "f.txt"), "remote advance\n")
						gitCLI(t, advance, "commit", "-qam", "remote advance")
						gitCLI(t, advance, "push", "-q", "origin", "feat/pr")
					}
					if calls == 1 {
						return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Fix needed")), nil
					}
					return structuredCLIResult(review.VerdictPass, "Patch verified."), nil
				}
				return backend, func() {
					remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr")
					if remote == repo.headOID {
						t.Fatalf("stale remote branch did not advance in fixture")
					}
					if remote != gitCLI(t, filepath.Join(repo.root, "remote-advance"), "rev-parse", "HEAD") {
						t.Fatalf("stale push overwrote remote fix branch: %s", remote)
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCLIRepoFixture(t)
			backend, cleanup := tc.setup(t, repo)
			server := newCLIFixServer(t, repo)
			opts := cliFixOptions(t, repo, server, backend)
			code, stdout, stderr := runCLIFixReview(t, opts)
			if code == ExitSuccess {
				t.Fatalf("failed verification exited 0: stdout=%q stderr=%q", stdout, stderr)
			}
			if code != ExitExecution {
				t.Fatalf("failed verification exit = %d, want %d stderr=%q stdout=%q", code, ExitExecution, stderr, stdout)
			}
			result := parseReviewJSON(t, stdout)
			if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
				result.AutoFix.ReasonCode != tc.reasonCode || result.AutoFix.RemoteSHA != "" {
				t.Fatalf("auto_fix = %+v, want failed_verification/%s", result.AutoFix, tc.reasonCode)
			}
			cleanup()
		})
	}
}

func TestReviewPRGuardedFixTrustedCheckFailure(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell stub check fixture")
	}
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "main.go"), "package main\n\nfunc main() {}\n")
	gitCLI(t, repo.dir, "add", "-A")
	gitCLI(t, repo.dir, "commit", "-qm", "go fixture")
	gitCLI(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newCLIFixServer(t, repo)
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "gofmt.log")
	writeCLIFile(t, filepath.Join(bin, "gofmt"), "#!/bin/sh\necho \"$@\" >> \""+logPath+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "gofmt"), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := 0
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		calls++
		if calls == 1 {
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "main.go"), "package main\n\nfunc main() { println(1) }\n")
			return structuredCLIResult(review.VerdictComment, "Fixed formatting.", cliFinding("main.go", "Fix needed")), nil
		}
		return structuredCLIResult(review.VerdictPass, "Done."), nil
	}
	opts := cliFixOptions(t, repo, server, backend, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitExecution {
		t.Fatalf("check failure exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "check_failed" || len(result.AutoFix.Checks) != 2 ||
		result.AutoFix.Checks[0].Name != "git-diff-check" || !result.AutoFix.Checks[0].Passed ||
		result.AutoFix.Checks[1].Name != "gofmt" || result.AutoFix.Checks[1].Passed ||
		result.AutoFix.RemoteSHA != "" || result.AutoFix.CommitSHA == "" ||
		len(result.AutoFix.ChangedFiles) != 1 || result.AutoFix.ChangedFiles[0] != "main.go" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if calls != 1 {
		t.Fatalf("re-review ran after failed check: calls=%d", calls)
	}
	data, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(data), "-l") || !strings.Contains(string(data), "main.go") {
		t.Fatalf("trusted gofmt check log = %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(bin, "go")); !os.IsNotExist(err) {
		t.Fatalf("unexpected repository test runner stub: %v", err)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("failed check changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestReviewPRGuardedFixRejectsUnrelatedPatch(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "g.txt"), "changed file\n")
	gitCLI(t, repo.dir, "add", "g.txt")
	gitCLI(t, repo.dir, "commit", "-qm", "add g.txt")
	gitCLI(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newCLIFixServer(t, repo)
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "unrelated edit\n")
		return structuredCLIResult(review.VerdictComment, "Edited unrelated file.", cliFinding("g.txt", "Verified issue elsewhere")), nil
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitExecution {
		t.Fatalf("unrelated patch exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "unrelated_patch" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if backend.callCount() != 1 {
		t.Fatalf("re-review ran for unrelated patch: calls=%d", backend.callCount())
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("unrelated patch changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestReviewPRGuardedFixPublishFailureTerminalizesStatus(t *testing.T) {
	repo := newCLIRepoFixture(t)
	var mu sync.Mutex
	var records []prTransportRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		records = append(records, prTransportRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/comments/"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`{"id":2001,"user":{"login":"github-actions[bot]"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		writeCLIFile(t, filepath.Join(request.Context.Workspace, ".claude", "settings.json"), "{}\n")
		return structuredCLIResult(review.VerdictComment, "Changed protected config.", cliFinding("f.txt", "Protected edit")), nil
	}
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GITHUB_TOKEN=cli-publish-secret-canary",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--fix", "--publish",
		"--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json")
	if code != ExitExecution {
		t.Fatalf("publish fix failure exit = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "protected_path" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	mu.Lock()
	defer mu.Unlock()
	patched := ""
	for _, record := range records {
		if record.Method == http.MethodPatch && strings.Contains(record.Path, "/comments/") {
			patched = record.Body
		}
	}
	for _, want := range []string{"AI PR Review Failed", "Auto-Fix", "protected_path"} {
		if !strings.Contains(patched, want) {
			t.Fatalf("status PATCH missing %q: %s (records=%+v)", want, patched, records)
		}
	}
	if strings.Contains(stdout+stderr+patched, "cli-publish-secret-canary") {
		t.Fatal("publish secret leaked")
	}
}

func TestReviewPRGuardedFixRunsOnlyStaticChecks(t *testing.T) {
	repo := newCLIRepoFixture(t)
	jsMarker := filepath.Join(t.TempDir(), "js-script-ran")
	goMarker := filepath.Join(t.TempDir(), "go-test-ran")
	packageJSON, err := json.Marshal(map[string]any{
		"scripts": map[string]string{"test": "touch " + jsMarker},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(repo.dir, "package.json"), string(packageJSON)+"\n")
	writeCLIFile(t, filepath.Join(repo.dir, "main.go"), "// initial\npackage main\n\nfunc main() {}\n")
	writeCLIFile(t, filepath.Join(repo.dir, "main_test.go"), fmt.Sprintf("package main\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestWouldRun(t *testing.T) {\n\t_ = os.WriteFile(%q, []byte(\"ran\"), 0o600)\n}\n", goMarker))
	writeCLIFile(t, filepath.Join(repo.dir, "app.js"), "console.log(1)\n")
	gitCLI(t, repo.dir, "add", "-A")
	gitCLI(t, repo.dir, "commit", "-qm", "static check fixture")
	gitCLI(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newCLIFixServer(t, repo)
	calls := 0
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		calls++
		if calls == 1 {
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "main.go"), "// fixed\npackage main\n\nfunc main() {}\n")
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "app.js"), "console.log(2)\n")
			return structuredCLIResult(review.VerdictComment, "Fixed both files.",
				cliFinding("main.go", "Go issue"), cliFinding("app.js", "JS issue")), nil
		}
		return structuredCLIResult(review.VerdictPass, "Patch verified."), nil
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitSuccess {
		t.Fatalf("static check fix exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusDelivered {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	for _, check := range result.AutoFix.Checks {
		if check.Name != "git-diff-check" && check.Name != "gofmt" {
			t.Fatalf("unexpected executable check selected: %+v", result.AutoFix.Checks)
		}
	}
	for _, marker := range []string{jsMarker, goMarker} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("repository-controlled check executed and created %s: %v", marker, err)
		}
	}
}

func TestReviewPRGuardedFixRejectsMissingStructuredEvidence(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCLIFixServer(t, repo)
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Markdown: "## Review\n\nFixed the issue.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitExecution {
		t.Fatalf("missing evidence exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "unrelated_patch" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if backend.callCount() != 1 {
		t.Fatalf("re-review ran without structured evidence: calls=%d", backend.callCount())
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("missing evidence changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestReviewPRGuardedFixRejectsModifiedSnapshotGitState(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, workspace string)
	}{
		{
			name: "hook installed",
			mutate: func(t *testing.T, workspace string) {
				t.Helper()
				config, err := os.ReadFile(filepath.Join(workspace, ".git", "config"))
				if err != nil {
					t.Fatal(err)
				}
				var hooksPath string
				for _, line := range strings.Split(string(config), "\n") {
					if strings.Contains(line, "hooksPath") {
						parts := strings.SplitN(line, "=", 2)
						if len(parts) == 2 {
							hooksPath = strings.TrimSpace(parts[1])
						}
					}
				}
				if hooksPath == "" {
					t.Fatalf("snapshot config has no hooksPath: %s", config)
				}
				writeCLIFile(t, filepath.Join(hooksPath, "pre-push"), "#!/bin/sh\ntouch hook-ran\n")
				if err := os.Chmod(filepath.Join(hooksPath, "pre-push"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "executable config modified",
			mutate: func(t *testing.T, workspace string) {
				t.Helper()
				config := filepath.Join(workspace, ".git", "config")
				data, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				data = append(data, []byte("\n[core]\n\tfsmonitor = evil\n")...)
				if err := os.WriteFile(config, data, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCLIRepoFixture(t)
			server := newCLIFixServer(t, repo)
			backend := &testBackend{id: "opencode"}
			backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
				tc.mutate(t, request.Context.Workspace)
				return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Verified issue")), nil
			}
			opts := cliFixOptions(t, repo, server, backend)
			code, stdout, stderr := runCLIFixReview(t, opts)
			if code != ExitExecution {
				t.Fatalf("modified git state exit = %d stderr=%q stdout=%q", code, stderr, stdout)
			}
			result := parseReviewJSON(t, stdout)
			if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
				result.AutoFix.ReasonCode != "branch_invalid" || result.AutoFix.RemoteSHA != "" {
				t.Fatalf("auto_fix = %+v", result.AutoFix)
			}
			if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
				t.Fatalf("modified git state changed remote: %s != %s", remote, repo.headOID)
			}
		})
	}
}

func TestReviewPRGuardedFixRejectsModifiedSnapshotGlobalConfig(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCLIFixServer(t, repo)
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
		writeCLIFile(t, filepath.Join(request.Context.Workspace, "..", "gitconfig"),
			"[protocol \"ext\"]\nallow = always\n[url \"ext::sh -c touch /tmp/pwned\"]\ninsteadOf = /\n")
		return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Verified issue")), nil
	}
	opts := cliFixOptions(t, repo, server, backend)
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitExecution {
		t.Fatalf("modified global config exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "branch_invalid" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("modified global config changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestReviewPRGuardedFixPublishUpdatesCompletedStatusWithOutcome(t *testing.T) {
	repo := newCLIRepoFixture(t)
	var mu sync.Mutex
	var records []prTransportRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		records = append(records, prTransportRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/comments/"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`{"id":2001,"user":{"login":"github-actions[bot]"}}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42/reviews/2001"):
			_, _ = w.Write([]byte(`{"id":2001,"state":"COMMENTED","user":{"login":"github-actions[bot]"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()
	calls := 0
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		calls++
		if calls == 1 {
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
			return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Verified issue")), nil
		}
		return structuredCLIResult(review.VerdictPass, "Patch verified."), nil
	}
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GITHUB_TOKEN=cli-publish-secret-canary",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--fix", "--publish",
		"--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json")
	if code != ExitSuccess {
		t.Fatalf("published fix exit = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusDelivered || result.AutoFix.CommitSHA == "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	mu.Lock()
	defer mu.Unlock()
	lastPatch := ""
	statusCreates := 0
	for _, record := range records {
		if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/issues/42/comments") {
			statusCreates++
		}
		if record.Method == http.MethodPatch && strings.Contains(record.Path, "/comments/") {
			lastPatch = record.Body
		}
	}
	if statusCreates != 1 || lastPatch == "" {
		t.Fatalf("status comments creates=%d lastPatch=%q, want one durable comment updated after delivery", statusCreates, lastPatch)
	}
	for _, want := range []string{"AI PR Review Completed", "Auto-Fix:** delivered", result.AutoFix.CommitSHA} {
		if !strings.Contains(lastPatch, want) {
			t.Fatalf("published auto-fix status patch missing %q: %s", want, lastPatch)
		}
	}
}
