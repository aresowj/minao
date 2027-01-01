package cli

import (
	"context"
	"encoding/json"
	"fmt"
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
		strings.Contains(captured[0].Instructions, "high-signal, read-only review") {
		t.Fatalf("fix prompt did not explicitly authorize edits: %q", captured[0].Instructions)
	}
	if !strings.Contains(captured[1].Instructions, "high-signal, read-only review") ||
		!strings.Contains(captured[1].Instructions, "Re-review the guarded auto-fix patch") {
		t.Fatalf("re-review prompt was not read-only: %q", captured[1].Instructions)
	}
	if captured[1].Context.Git == nil || captured[1].Context.Git.BaseSHA != repo.headOID {
		t.Fatalf("re-review context Git = %+v", captured[1].Context.Git)
	}
	headAfter := captured[1].Context.Git.HeadSHA
	if headAfter == repo.headOID {
		t.Fatal("re-review did not target a candidate fix commit")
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
	if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != headAfter {
		t.Fatalf("origin feat/pr = %s, want delivered %s", remote, headAfter)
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

func TestReviewPRGuardedFixRejectsFailedVerificationBeforePush(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, repo *cliRepoFixture) *testBackend
	}{
		{
			name: "protected path",
			setup: func(t *testing.T, repo *cliRepoFixture) *testBackend {
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					writeCLIFile(t, filepath.Join(request.Context.Workspace, ".claude", "settings.json"), "{}\n")
					return structuredCLIResult(review.VerdictComment, "Changed config.", cliFinding("f.txt", "Protected edit")), nil
				}
				return backend
			},
		},
		{
			name: "unrelated patch",
			setup: func(t *testing.T, repo *cliRepoFixture) *testBackend {
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					writeCLIFile(t, filepath.Join(request.Context.Workspace, "other.txt"), "unrelated\n")
					return structuredCLIResult(review.VerdictComment, "Edited unrelated file.", cliFinding("f.txt", "Verified issue elsewhere")), nil
				}
				return backend
			},
		},
		{
			name: "branch switched",
			setup: func(t *testing.T, repo *cliRepoFixture) *testBackend {
				backend := &testBackend{id: "opencode"}
				backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					writeCLIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
					gitCLI(t, request.Context.Workspace, "checkout", "-qb", "other")
					return structuredCLIResult(review.VerdictComment, "Changed branch.", cliFinding("f.txt", "Fix needed")), nil
				}
				return backend
			},
		},
		{
			name: "re-review rejects",
			setup: func(t *testing.T, repo *cliRepoFixture) *testBackend {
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
				return backend
			},
		},
		{
			name: "stale remote branch",
			setup: func(t *testing.T, repo *cliRepoFixture) *testBackend {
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
						return structuredCLIResult(review.VerdictComment, "Fixed.", cliFinding("f.txt", "Fix needed")), nil
					}
					return structuredCLIResult(review.VerdictPass, "Patch verified."), nil
				}
				return backend
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCLIRepoFixture(t)
			backend := tc.setup(t, repo)
			server := newCLIFixServer(t, repo)
			opts := cliFixOptions(t, repo, server, backend)
			code, stdout, stderr := runCLIFixReview(t, opts)
			if code != ExitExecution {
				t.Fatalf("failed verification exit = %d, want %d stderr=%q stdout=%q", code, ExitExecution, stderr, stdout)
			}
			if strings.Contains(stdout, "Auto-Fix") {
				t.Fatalf("stdout unexpectedly includes deferred auto-fix reporting: %q", stdout)
			}
			if tc.name == "stale remote branch" {
				if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote == repo.headOID {
					t.Fatalf("stale remote branch did not advance in fixture")
				}
			} else {
				if remote := gitCLI(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
					t.Fatalf("failed verification changed remote: %s != %s", remote, repo.headOID)
				}
			}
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
