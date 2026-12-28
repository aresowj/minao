package ci

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestCILargePRBatchesReviewsAndPublishesOnce(t *testing.T) {
	requireCIGit(t)
	repo := newCIRepo(t, false)
	for i := 0; i < 6; i++ {
		writeCIFile(t, filepath.Join(repo.dir, fmt.Sprintf("src/p%d.go", i)), fmt.Sprintf("package p%d\n// %s\n", i, strings.Repeat("z", 900)))
	}
	ciGit(t, repo.dir, "add", "src")
	ciGit(t, repo.dir, "commit", "-qm", "large change")
	ciGit(t, repo.dir, "push", "-q", "-u", "origin", "feat/pr")
	repo.headOID = ciGit(t, repo.dir, "rev-parse", "HEAD")

	h := newCIHarnessWithRepo(t, repo)
	h.backend.caps = review.Capabilities{
		ReadOnly: true, NetworkAccess: true, MaxInputBytes: 13000, MaxTimeoutSeconds: 1200,
		SupportedMediaTypes: []string{"image/png", "image/jpeg", "image/webp"},
	}
	h.backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Batch complete.",
		}, nil
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.backend.callCount() < 2 {
		t.Fatalf("backend calls = %d, want batched requests", h.backend.callCount())
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictPass) || !result.Published {
		t.Fatalf("result = %+v", result)
	}
	if result.Coverage == nil || result.Coverage.Selected != 7 || result.Coverage.Reviewed != 7 || result.Coverage.Failed != 0 || result.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v", result.Coverage)
	}
	if result.Budget == nil || result.Budget.Batches < 2 || result.Budget.Requests != h.backend.callCount() {
		t.Fatalf("budget = %+v calls=%d", result.Budget, h.backend.callCount())
	}
	if posts := h.hub.reviewPosts(); len(posts) != 1 {
		t.Fatalf("review posts = %d, want 1", len(posts))
	}
	posts := h.hub.commentPosts()
	if len(posts) != 1 {
		t.Fatalf("status comment posts = %d, want 1", len(posts))
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.Result == nil || state.Result.Coverage == nil || state.Result.Coverage.Reviewed != 7 {
		t.Fatalf("state result = %+v", state.Result)
	}
}
