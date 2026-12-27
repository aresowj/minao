package cli

import (
	"context"
	"encoding/json"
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
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "## Review\n\nFound an issue and fixed it.\n\nReview verdict: COMMENT\n",
			}, nil
		default:
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictPass,
				Markdown: "## Review\n\nPatch is correct.\n\nReview verdict: APPROVE\n",
			}, nil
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
	for _, block := range captured[1].Context.Text {
		if block.Label == "git:diff" && strings.Contains(block.Text, "+fixed by backend") {
			foundDiff = true
		}
	}
	if !foundDiff {
		t.Fatalf("re-review context missing fix diff: %+v", captured[1].Context.Text)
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
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "## Review\n\nCommitted a fix.\n\nReview verdict: COMMENT\n",
			}, nil
		}
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictPass,
			Markdown: "## Review\n\nLooks good.\n\nReview verdict: APPROVE\n",
		}, nil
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
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "## Review\n\nChanged config.\n\nReview verdict: COMMENT\n"}, nil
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
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "## Review\n\nChanged branch.\n\nReview verdict: COMMENT\n"}, nil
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
						return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "## Review\n\nFixed.\n\nReview verdict: COMMENT\n"}, nil
					}
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested, Markdown: "## Review\n\nStill broken.\n\nReview verdict: REQUEST_CHANGES\n"}, nil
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
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "## Review\n\nFixed.\n\nReview verdict: COMMENT\n"}, nil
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
	writeCLIFile(t, filepath.Join(repo.dir, "go.mod"), "module example.test/fixture\n\ngo 1.22\n")
	writeCLIFile(t, filepath.Join(repo.dir, "main.go"), "package main\n\nfunc main() {}\n")
	gitCLI(t, repo.dir, "add", "-A")
	gitCLI(t, repo.dir, "commit", "-qm", "go fixture")
	gitCLI(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = gitCLI(t, repo.dir, "rev-parse", "HEAD")
	server := newCLIFixServer(t, repo)
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "go.log")
	writeCLIFile(t, filepath.Join(bin, "go"), "#!/bin/sh\necho \"$@\" >> \""+logPath+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := 0
	backend := &testBackend{id: "opencode"}
	backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		calls++
		if calls == 1 {
			writeCLIFile(t, filepath.Join(request.Context.Workspace, "main.go"), "package main\n\nfunc main() { println(1) }\n")
		}
		return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "## Review\n\nDone.\n\nReview verdict: APPROVE\n"}, nil
	}
	opts := cliFixOptions(t, repo, server, backend, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, stdout, stderr := runCLIFixReview(t, opts)
	if code != ExitExecution {
		t.Fatalf("check failure exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "check_failed" || len(result.AutoFix.Checks) != 1 ||
		result.AutoFix.Checks[0].Name != "go-test" || result.AutoFix.Checks[0].Passed ||
		result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if calls != 1 {
		t.Fatalf("re-review ran after failed check: calls=%d", calls)
	}
	data, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(data), "test -count=1 ./...") {
		t.Fatalf("trusted go check log = %q err=%v", data, err)
	}
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("failed check changed remote: %s != %s", remote, repo.headOID)
	}
}
