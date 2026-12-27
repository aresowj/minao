package ci

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestCILocalAutoFixDeliversDirtyFixAndReReviews(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "auto_fix": "true"})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeLocal || !prepared.AutoFix {
		t.Fatalf("prepared = %+v", prepared)
	}
	var mu sync.Mutex
	calls := 0
	var workspace string
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			workspace = request.Context.Workspace
			writeCIFile(t, filepath.Join(workspace, "f.txt"), "fixed by ci\n")
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "## Review\n\nFixed it.\n\nReview verdict: COMMENT\n",
			}, nil
		}
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictPass,
			Markdown: "## Review\n\nPatch verified.\n\nReview verdict: APPROVE\n",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.AutoFix == nil {
		t.Fatalf("result = %+v", result)
	}
	outcome := result.AutoFix
	if outcome.Status != review.FixStatusDelivered || outcome.CommitSHA == "" ||
		outcome.RemoteSHA != outcome.CommitSHA || outcome.ReReviewVerdict != review.VerdictPass ||
		len(outcome.ChangedFiles) != 1 || outcome.ChangedFiles[0] != "f.txt" {
		t.Fatalf("auto_fix = %+v", outcome)
	}
	if h.backend.callCount() != 2 {
		t.Fatalf("backend calls = %d, want 2", h.backend.callCount())
	}
	for i, instruction := range h.backend.instructions {
		if i == 0 && (!strings.Contains(instruction, "Guarded Auto-Fix Review Instructions") ||
			strings.Contains(instruction, "high-signal, read-only review") ||
			strings.Contains(instruction, "Do not modify files")) {
			t.Fatalf("fix prompt not explicitly authorized: %q", instruction)
		}
		if i == 1 && (!strings.Contains(instruction, "high-signal, read-only review") ||
			!strings.Contains(instruction, "Re-review the guarded auto-fix patch")) {
			t.Fatalf("re-review prompt not read-only: %q", instruction)
		}
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != outcome.CommitSHA {
		t.Fatalf("origin feat/pr = %s, want %s", remote, outcome.CommitSHA)
	}
	if fixed := ciGit(t, repo.origin, "show", "refs/heads/feat/pr:f.txt"); fixed != "fixed by ci" {
		t.Fatalf("remote f.txt = %q", fixed)
	}
	if source := ciGit(t, repo.dir, "show", "HEAD:f.txt"); source != "head change" || ciGit(t, repo.dir, "status", "--porcelain") != "" {
		t.Fatalf("source checkout changed: f.txt=%q status=%q", source, ciGit(t, repo.dir, "status", "--porcelain"))
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{StateDir: h.stateDir, Workspace: repo.dir, JobStatus: "success"}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestCILocalAutoFixNoFixesAndValidationFailure(t *testing.T) {
	t.Run("no fixes", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "auto_fix": "true"})
		if prepared, err := h.prepare("workflow_dispatch", eventPath); err != nil || !prepared.AutoFix {
			t.Fatalf("Prepare = %+v, %v", prepared, err)
		}
		result, err := h.runner.Execute(context.Background(), h.runRequest())
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusNoFixes {
			t.Fatalf("auto_fix = %+v", result.AutoFix)
		}
		if remote := ciGit(t, h.repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != h.repo.headOID {
			t.Fatalf("no-op changed remote: %s != %s", remote, h.repo.headOID)
		}
		if h.backend.callCount() != 1 {
			t.Fatalf("backend calls = %d, want 1", h.backend.callCount())
		}
	})
	t.Run("protected path", func(t *testing.T) {
		h := newCIHarness(t, false)
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "auto_fix": "true"})
		if prepared, err := h.prepare("workflow_dispatch", eventPath); err != nil || !prepared.AutoFix {
			t.Fatalf("Prepare = %+v, %v", prepared, err)
		}
		h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			writeCIFile(t, filepath.Join(request.Context.Workspace, ".claude", "settings.json"), "{}\n")
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "## Review\n\nEdited protected config.\n\nReview verdict: COMMENT\n",
			}, nil
		}
		result, err := h.runner.Execute(context.Background(), h.runRequest())
		if err == nil {
			t.Fatal("Execute accepted protected-path fix")
		}
		if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
			result.AutoFix.ReasonCode != "protected_path" || result.AutoFix.RemoteSHA != "" {
			t.Fatalf("auto_fix = %+v", result.AutoFix)
		}
		if h.backend.callCount() != 1 {
			t.Fatalf("re-review ran after validation failure: calls=%d", h.backend.callCount())
		}
		if remote := ciGit(t, h.repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != h.repo.headOID {
			t.Fatalf("invalid fix changed remote: %s != %s", remote, h.repo.headOID)
		}
	})
}

func TestCILocalAutoFixStaleRemoteRefusesPush(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek", "auto_fix": "true"})
	if prepared, err := h.prepare("workflow_dispatch", eventPath); err != nil || !prepared.AutoFix {
		t.Fatalf("Prepare = %+v, %v", prepared, err)
	}
	var mu sync.Mutex
	calls := 0
	advancedSHA := ""
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			writeCIFile(t, filepath.Join(request.Context.Workspace, "f.txt"), "fixed\n")
			advance := filepath.Join(repo.root, "remote-advance")
			ciGit(t, repo.root, "clone", "-q", repo.origin, advance)
			ciGit(t, advance, "checkout", "-q", "feat/pr")
			writeCIFile(t, filepath.Join(advance, "f.txt"), "remote advance\n")
			ciGit(t, advance, "commit", "-qam", "remote advance")
			ciGit(t, advance, "push", "-q", "origin", "feat/pr")
			advancedSHA = ciGit(t, advance, "rev-parse", "HEAD")
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "## Review\n\nFixed.\n\nReview verdict: COMMENT\n",
			}, nil
		}
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictPass,
			Markdown: "## Review\n\nPatch verified.\n\nReview verdict: APPROVE\n",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err == nil {
		t.Fatal("Execute pushed over stale remote branch")
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "stale_branch" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != advancedSHA {
		t.Fatalf("stale push changed remote: %s != advanced %s", remote, advancedSHA)
	}
}

func TestActionAutoFixUncommittedEditsAreFailedVerification(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth || !prepared.AutoFix {
		t.Fatalf("prepared = %+v", prepared)
	}
	// Simulate a Claude action that edits the workspace but leaves the change
	// uncommitted and unpushed.
	writeCIFile(t, filepath.Join(repo.dir, "fix.txt"), "uncommitted\n")
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err == nil {
		t.Fatal("Resume accepted uncommitted auto-fix edits")
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "patch_invalid" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("uncommitted action fix changed remote: %s != %s", remote, repo.headOID)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}
