package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func ciMarkdownReview(verdict review.Verdict, summary string, findings ...review.Finding) string {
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

func structuredCIResult(verdict review.Verdict, summary string, findings ...review.Finding) review.ExecutionResult {
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: ciMarkdownReview(verdict, summary, findings...),
	}
}

func ciAutoFixFinding(path, description string) review.Finding {
	return review.Finding{
		Severity:    review.SeverityMedium,
		Location:    review.Location{Path: path, StartLine: 1},
		Description: description,
	}
}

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
			return structuredCIResult(review.VerdictComment, "Fixed it.", ciAutoFixFinding("f.txt", "Verified issue")), nil
		}
		return structuredCIResult(review.VerdictPass, "Patch verified."), nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || !result.Published {
		t.Fatalf("result = %+v", result)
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
	remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr")
	if remote == repo.headOID {
		t.Fatal("auto-fix did not push a candidate commit")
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

func TestCILocalAutoFixNoFixesAndProtectedPathFailure(t *testing.T) {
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
		if result.Status != string(review.StatusCompleted) {
			t.Fatalf("result = %+v", result)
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
			return structuredCIResult(review.VerdictComment, "Edited protected config.", ciAutoFixFinding("f.txt", "Protected edit")), nil
		}
		if _, err := h.runner.Execute(context.Background(), h.runRequest()); err == nil {
			t.Fatal("Execute accepted protected-path fix")
		}
		if h.backend.callCount() != 1 {
			t.Fatalf("re-review ran after validation failure: calls=%d", h.backend.callCount())
		}
		if remote := ciGit(t, h.repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != h.repo.headOID {
			t.Fatalf("invalid fix changed remote: %s != %s", remote, h.repo.headOID)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if state.Phase != PhaseFailed {
			t.Fatalf("failed delivery state phase=%s", state.Phase)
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
			return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
		}
		return structuredCIResult(review.VerdictPass, "Patch verified."), nil
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err == nil {
		t.Fatal("Execute pushed over stale remote branch")
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != advancedSHA {
		t.Fatalf("stale push changed remote: %s != advanced %s", remote, advancedSHA)
	}
}
