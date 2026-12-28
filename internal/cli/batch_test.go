package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestReviewLargeMaterialBatchesBudgetCoverageAndPreview(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	opts.Stdin = strings.NewReader("")
	root := opts.WorkDir
	for i := 0; i < 8; i++ {
		body := fmt.Sprintf("package p%d\n\n// %s\n", i, strings.Repeat("x", 900))
		writeCLIFile(t, filepath.Join(root, fmt.Sprintf("src/file%02d.go", i)), body)
	}
	backend := &testBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 10000, MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"}},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Batch reviewed.",
			}, nil
		},
	}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	// Dry-run reports planned batches, coverage, and budgets without material.
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", filepath.Join(root, "src"), "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--dry-run", "--format", "json", "--max-requests", "2")
	if code != ExitSuccess {
		t.Fatalf("dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 0 {
		t.Fatalf("dry-run called backend %d times", backend.callCount())
	}
	var preview struct {
		Batches []struct {
			Index          int   `json:"index"`
			Units          int   `json:"units"`
			EstimatedBytes int64 `json:"estimated_bytes"`
		} `json:"batches"`
		Coverage *review.Coverage     `json:"coverage"`
		Budget   *review.BudgetReport `json:"budget"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("preview JSON: %v\n%s", err, stdout)
	}
	if preview.Coverage == nil || preview.Coverage.Selected != 8 {
		t.Fatalf("preview coverage = %+v", preview.Coverage)
	}
	if preview.Budget == nil || preview.Budget.MaxRequests != 2 || preview.Budget.MaxRequestBytes <= 0 || preview.Budget.MaxTotalInputBytes <= 0 {
		t.Fatalf("preview budget = %+v", preview.Budget)
	}
	if len(preview.Batches) == 0 || len(preview.Batches) > 2 {
		t.Fatalf("preview batches = %+v", preview.Batches)
	}
	if strings.Contains(stdout, "package p") || strings.Contains(stdout, strings.Repeat("x", 40)) {
		t.Fatalf("preview leaked material: %s", stdout)
	}

	// Real run with a roomy request budget covers every file across batches.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", filepath.Join(root, "src"), "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass || !result.Approved() {
		t.Fatalf("result = %+v", result)
	}
	if result.Coverage == nil || result.Coverage.Selected != 8 || result.Coverage.Reviewed != 8 || result.Coverage.Truncated != 0 || result.Coverage.Failed != 0 {
		t.Fatalf("coverage = %+v", result.Coverage)
	}
	if result.Budget == nil || result.Budget.Batches < 2 || result.Budget.Requests != backend.callCount() || result.Budget.MaxRequestBytes > 10000 {
		t.Fatalf("budget = %+v calls=%d", result.Budget, backend.callCount())
	}
	seen := map[string]int{}
	for _, req := range backend.captured() {
		for _, block := range req.Context.Text {
			if strings.Contains(block.Label, "src/file") {
				seen[block.Label]++
			}
		}
	}
	if len(seen) != 8 {
		t.Fatalf("reviewed file labels = %v", seen)
	}
	for label, count := range seen {
		if count != 1 {
			t.Fatalf("file %q appeared in %d batches", label, count)
		}
	}

	// Budget truncation surfaces a gap and prevents approval.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", filepath.Join(root, "src"), "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json", "--max-requests", "1")
	if code != ExitSuccess {
		t.Fatalf("review truncated = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	truncated := parseReviewJSON(t, stdout)
	if truncated.Verdict != review.VerdictComment || truncated.Approved() {
		t.Fatalf("truncated result must not approve: %+v", truncated)
	}
	if truncated.Coverage == nil || truncated.Coverage.Truncated == 0 || truncated.Coverage.Reviewed >= truncated.Coverage.Selected {
		t.Fatalf("truncated coverage = %+v", truncated.Coverage)
	}
}

func TestReviewPRLargeChangeBatchesAndPublishesOnce(t *testing.T) {
	repo := newCLIRepoFixture(t)
	for i := 0; i < 6; i++ {
		writeCLIFile(t, filepath.Join(repo.dir, fmt.Sprintf("src/p%d.go", i)), fmt.Sprintf("package p%d\n// %s\n", i, strings.Repeat("y", 900)))
	}
	gitCLI(t, repo.dir, "add", "src")
	gitCLI(t, repo.dir, "commit", "-qm", "large pr change")
	gitCLI(t, repo.dir, "push", "-q", "-u", "origin", "feat/pr")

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
				"number": 42, "title": "Large PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": headOIDForTest(t, repo.dir), "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/issues/42/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`{"id":2001,"user":{"login":"github-actions[bot]"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()

	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GITHUB_TOKEN=test-token-value",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 13000, MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"}},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--publish", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass || !result.Approved() {
		t.Fatalf("result = %+v", result)
	}
	if result.Coverage == nil || result.Coverage.Selected != 7 || result.Coverage.Reviewed != 7 {
		t.Fatalf("coverage = %+v", result.Coverage)
	}
	if result.Budget == nil || result.Budget.Batches < 2 || backend.callCount() < 2 {
		t.Fatalf("budget/calls = %+v / %d", result.Budget, backend.callCount())
	}
	mu.Lock()
	defer mu.Unlock()
	reviewPosts, commentPosts := 0, 0
	for _, record := range records {
		if record.Method != http.MethodPost {
			continue
		}
		if strings.HasSuffix(record.Path, "/pulls/42/reviews") {
			reviewPosts++
		}
		if strings.Contains(record.Path, "/issues/42/comments") {
			commentPosts++
		}
	}
	if reviewPosts != 1 || commentPosts != 1 {
		t.Fatalf("publication posts review=%d comment=%d records=%+v", reviewPosts, commentPosts, records)
	}
}

func TestReviewGitDiffAboveLegacyLimitSendsUnitHunksToBackend(t *testing.T) {
	repo := newCLIRepoFixture(t)
	body := "package large\n// LEGACY_LIMIT_MARKER\n" + strings.Repeat("line of code for batching\n", 50000)
	writeCLIFile(t, filepath.Join(repo.dir, "large.txt"), body)
	opts := isolatedOptions(t)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	opts.Stdin = strings.NewReader("")
	backend := &testBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 2 << 20, MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"}},
	}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --changes = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	requests := backend.captured()
	if len(requests) != 1 {
		t.Fatalf("backend calls = %d, want one bounded batch for legacy-limit diff", len(requests))
	}
	joined := ""
	for _, block := range requests[0].Context.Text {
		joined += block.Label + "\n" + block.Text + "\n"
	}
	if !strings.Contains(joined, "LEGACY_LIMIT_MARKER") || !strings.Contains(joined, "diff --git") {
		t.Fatalf("backend did not receive unit hunks above legacy diff limit: %d bytes of text", len(joined))
	}
	result := parseReviewJSON(t, stdout)
	if result.Coverage == nil || result.Coverage.Selected != 1 || result.Coverage.Reviewed != 1 || result.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v", result.Coverage)
	}
}
