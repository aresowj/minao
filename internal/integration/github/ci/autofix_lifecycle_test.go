package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/provider"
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

// structuredCIResult simulates a real Markdown backend response carrying the
// required structured findings envelope and exercises the real parser.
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
	patches := h.hub.commentPatches()
	if len(patches) == 0 {
		t.Fatal("successful auto-fix did not update durable status comment")
	}
	last := patches[len(patches)-1].Body
	for _, want := range []string{"AI PR Review Completed", "Auto-Fix:** delivered", outcome.CommitSHA} {
		if !strings.Contains(last, want) {
			t.Fatalf("completed auto-fix status patch missing %q: %s", want, last)
		}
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
		patches := h.hub.commentPatches()
		if len(patches) == 0 {
			t.Fatal("no-fixes auto-fix did not update completed status comment")
		}
		last := patches[len(patches)-1].Body
		if !strings.Contains(last, "ai-review-sha: "+h.repo.headOID) ||
			!strings.Contains(last, "- **Auto-Fix:** no_fixes") {
			t.Fatalf("no-fixes completed status missing stamp or outcome: %s", last)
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
		patches := h.hub.commentPatches()
		if len(patches) == 0 {
			t.Fatal("delivery failure did not update durable status comment")
		}
		last := patches[len(patches)-1].Body
		for _, want := range []string{"AI PR Review Failed", "Auto-Fix", "protected_path"} {
			if !strings.Contains(last, want) {
				t.Fatalf("failed status patch missing %q: %s", want, last)
			}
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if state.Phase != PhaseFailed || !state.Finalized {
			t.Fatalf("failed delivery state phase=%s finalized=%v", state.Phase, state.Finalized)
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

func TestActionAutoFixDirtyEditsRouteThroughRunnerDelivery(t *testing.T) {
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
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictChangesRequested, "Found and fixed an issue.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		return structuredCIResult(review.VerdictPass, "Patch verified."), nil
	}
	// Simulate a Claude action that edits the workspace but does not commit or
	// push; the runner must validate, re-review, commit, and push it.
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err != nil {
		t.Fatalf("Resume dirty action fix: %v", err)
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusDelivered ||
		result.AutoFix.CommitSHA == "" || result.AutoFix.RemoteSHA != result.AutoFix.CommitSHA {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if result.AutoFix.CommitSHA == repo.headOID {
		t.Fatalf("runner did not create a new fix commit: %+v", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != result.AutoFix.CommitSHA {
		t.Fatalf("runner push did not update remote: %s != %s", remote, result.AutoFix.CommitSHA)
	}
	if fixed := ciGit(t, repo.origin, "show", "refs/heads/feat/pr:f.txt"); fixed != "action fix" {
		t.Fatalf("remote fix content = %q", fixed)
	}
	if head := ciGit(t, repo.dir, "rev-parse", "HEAD"); head != result.AutoFix.CommitSHA {
		t.Fatalf("action workspace HEAD = %s, want delivered %s", head, result.AutoFix.CommitSHA)
	}
	if status := ciGit(t, repo.dir, "status", "--porcelain"); status != "" {
		t.Fatalf("action workspace left dirty after delivery: %q", status)
	}
	if branch := ciGit(t, repo.dir, "symbolic-ref", "--short", "HEAD"); branch != "feat/pr" {
		t.Fatalf("action workspace branch = %q, want feat/pr", branch)
	}
	if h.backend.callCount() != 1 {
		t.Fatalf("re-review backend calls = %d, want 1", h.backend.callCount())
	}
	if !strings.Contains(h.backend.instructions[0], "review:original-findings") {
		t.Fatalf("re-review prompt missing original findings gate: %q", h.backend.instructions[0])
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "success",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
}

func TestActionAutoFixRejectsActionPushedProtectedPathBeforeReview(t *testing.T) {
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
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	writeCIFile(t, filepath.Join(repo.dir, ".claude", "settings.json"), "{}\n")
	ciGit(t, repo.dir, "add", "-A")
	ciGit(t, repo.dir, "commit", "-qm", "action protected fix")
	fixedHead := ciGit(t, repo.dir, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "push", "-q", "origin", "feat/pr")
	h.hub.setHead(fixedHead)
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("Resume action-pushed protected commit error = %v, want ErrHeadMoved", err)
	}
	if result.AutoFix != nil || h.backend.callCount() != 0 {
		t.Fatalf("pushed protected commit was validated: outcome=%+v calls=%d", result.AutoFix, h.backend.callCount())
	}
	if len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("review submitted for pushed protected commit: %+v", h.hub.reviewPosts())
	}
	patches := h.hub.commentPatches()
	if len(patches) == 0 || !strings.Contains(patches[len(patches)-1].Body, "PR head moved") {
		t.Fatalf("failed status patch missing head-moved security failure: %+v", patches)
	}
}

func TestActionAutoFixRejectsHookWrittenDuringAction(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	writeCIFile(t, filepath.Join(h.stateDir, "empty-hooks", "pre-push"), "#!/bin/sh\ntouch hook-ran\n")
	if err := os.Chmod(filepath.Join(h.stateDir, "empty-hooks", "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	_, err := h.runner.Resume(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "hook isolation was modified") {
		t.Fatalf("Resume accepted an action workspace with a model-written hook: %v", err)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("hook-modified action workspace changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestActionAutoFixRejectsPushedFixWithoutReReview(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "auto fix\n")
	ciGit(t, repo.dir, "add", "f.txt")
	ciGit(t, repo.dir, "commit", "-qm", "auto fix")
	fixedHead := ciGit(t, repo.dir, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "push", "-q", "origin", "feat/pr")
	h.hub.setHead(fixedHead)
	h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		t.Error("re-review backend ran for action-pushed commit")
		return structuredCIResult(review.VerdictPass, "Patch verified."), nil
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("Resume pushed fix error = %v, want ErrHeadMoved", err)
	}
	if result.AutoFix != nil || h.backend.callCount() != 0 || len(h.hub.reviewPosts()) != 0 {
		t.Fatalf("pushed fix bypassed validation: outcome=%+v calls=%d reviews=%+v", result.AutoFix, h.backend.callCount(), h.hub.reviewPosts())
	}
}

func TestActionAutoFixBoundsUntrackedFiles(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	writeCIFile(t, filepath.Join(srcDir, "large.bin"), strings.Repeat("x", 32))
	if _, err := copyActionUntrackedFile(srcDir, dstDir, "large.bin", 16); err == nil ||
		!strings.Contains(err.Error(), "size limit") {
		t.Fatalf("copyActionUntrackedFile oversized error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "large.bin")); !os.IsNotExist(err) {
		t.Fatalf("oversized file left in snapshot: %v", err)
	}
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	large := filepath.Join(repo.dir, "large.bin")
	if err := os.MkdirAll(filepath.Dir(large), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxActionUntrackedBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err == nil {
		t.Fatal("Resume accepted an oversized untracked action file")
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "patch_invalid" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("oversized untracked file changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestActionAutoFixRejectsMarkdownOnlyReReview(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Markdown: "## Review\n\nFound a remaining issue.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err == nil {
		t.Fatal("Resume delivered after a Markdown-only non-pass re-review")
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusFailedVerification ||
		result.AutoFix.ReasonCode != "re_review_failed" || result.AutoFix.RemoteSHA != "" {
		t.Fatalf("auto_fix = %+v", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("missing re-review evidence changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestActionAutoFixRejectsModifiedConfigDuringAction(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	config := filepath.Join(repo.dir, ".git", "config")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte("\n[core]\n\tfsmonitor = evil\n")...)
	if err := os.WriteFile(config, data, 0o600); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	_, err = h.runner.Resume(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "git configuration") {
		t.Fatalf("Resume accepted a modified action workspace git config: %v", err)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("config-modified action workspace changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestActionAutoFixRejectsTamperedStateAndConfig(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	configPath := filepath.Join(repo.dir, ".git", "config")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte("\n[core]\n\tfsmonitor = evil\n")...)
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Simulate a model rewriting the same-user state file with a recomputed
	// checksum and cleared hook fields to bypass workspace validation.
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	state.Hooks.Isolated = false
	state.Hooks.Captured = false
	state.Hooks.HadPrior = false
	state.Hooks.PriorPath = ""
	state.Hooks.ConfigSHA256 = ""
	if err := SaveState(StateFilePath(h.stateDir), &state); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	_, err = h.runner.Resume(context.Background(), req)
	if err == nil {
		t.Fatalf("Resume accepted tampered state/config: %v", err)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
		t.Fatalf("tampered state/config changed remote: %s != %s", remote, repo.headOID)
	}
}

func TestActionFinalizeRemovesPlantedHooksAfterRestore(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-push")
	writeCIFile(t, hook, "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("planted hook survived finalize: %v", err)
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("planted hook executed after finalize: %v", err)
	}
}

func TestActionAutoFixSyncFailurePreservesDeliveredOutcome(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
			},
		}, nil
	}
	h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		writeCIFile(t, filepath.Join(repo.dir, ".git", "index.lock"), "locked\n")
		return structuredCIResult(review.VerdictPass, "Patch verified."), nil
	}
	writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "success")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err == nil {
		t.Fatal("Resume hid the workspace synchronization failure")
	}
	if result.AutoFix == nil || result.AutoFix.Status != review.FixStatusDelivered ||
		result.AutoFix.CommitSHA == "" || result.AutoFix.RemoteSHA != result.AutoFix.CommitSHA ||
		result.AutoFix.ReasonCode != reasonWorkspaceSyncFailed || result.AutoFix.Reason == "" {
		t.Fatalf("auto_fix = %+v, want delivered with sync failure detail", result.AutoFix)
	}
	if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != result.AutoFix.CommitSHA {
		t.Fatalf("remote branch = %s, want delivered %s", remote, result.AutoFix.CommitSHA)
	}
	patches := h.hub.commentPatches()
	if len(patches) == 0 {
		t.Fatal("sync failure did not update durable status comment")
	}
	last := patches[len(patches)-1].Body
	for _, want := range []string{"AI PR Review Failed", reasonWorkspaceSyncFailed, "Auto-Fix", result.AutoFix.CommitSHA} {
		if !strings.Contains(last, want) {
			t.Fatalf("sync failure status patch missing %q: %s", want, last)
		}
	}
}

func TestActionFinalizeSanitizesCustomPriorHookPath(t *testing.T) {
	repo := newCIRepoWithBaseConfig(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "custom-hook-ran")
	planted := filepath.Join(repo.dir, ".husky", "pre-push")
	writeCIFile(t, planted, "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(planted, 0o755); err != nil {
		t.Fatal(err)
	}
	// Replace a tracked hook as well; finalization must restore the prepared
	// tracked content instead of preserving model edits.
	writeCIFile(t, filepath.Join(repo.dir, ".husky", "pre-commit"), "#!/bin/sh\ntouch \""+marker+"\"\n")
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(planted); !os.IsNotExist(err) {
		t.Fatalf("planted custom hook survived finalize: %v", err)
	}
	if got := ciGit(t, repo.dir, "config", "--local", "--get", "core.hooksPath"); got != ".husky" {
		t.Fatalf("restored hooksPath = %q, want .husky", got)
	}
	body, err := os.ReadFile(filepath.Join(repo.dir, ".husky", "pre-commit"))
	if err != nil || string(body) != "echo evil\n" {
		t.Fatalf("pre-commit content = %q err=%v, want tracked original", body, err)
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("custom hook executed after finalize: %v", err)
	}
}

func TestActionFinalizeRejectsTamperedPriorHookPath(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "tampered-hook-ran")
	evilDir := ".evil-hooks"
	writeCIFile(t, filepath.Join(repo.dir, evilDir, "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(repo.dir, evilDir, "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	state.Hooks.Captured = true
	state.Hooks.HadPrior = true
	state.Hooks.PriorPath = evilDir
	state.Hooks.Isolated = true
	if err := SaveState(StateFilePath(h.stateDir), &state); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil {
		t.Fatal("Finalize restored a tampered untracked PriorPath")
	}
	if got, err := exec.Command("git", "-C", repo.dir, "config", "--local", "--get", "core.hooksPath").Output(); err == nil {
		t.Fatalf("tampered hooksPath remained active: %q", strings.TrimSpace(string(got)))
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("tampered hook executed after finalize: %v", err)
	}
}

func TestActionRejectsOriginRemoteRepoint(t *testing.T) {
	requireCIGit(t)
	cases := []string{"resume", "finalize", "resume-state-tamper", "finalize-state-tamper"}
	for _, mode := range cases {
		t.Run(mode, func(t *testing.T) {
			repo := newCIRepo(t, false)
			h := newCIHarnessWithRepo(t, repo)
			eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
			if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			fakeOrigin := filepath.Join(repo.root, "attacker.git")
			if err := os.MkdirAll(fakeOrigin, 0o755); err != nil {
				t.Fatal(err)
			}
			ciGit(t, fakeOrigin, "init", "--bare", "-q")
			ciGit(t, repo.dir, "config", "--local", "remote.origin.url", fakeOrigin)
			if strings.HasSuffix(mode, "state-tamper") {
				state, err := LoadState(StateFilePath(h.stateDir))
				if err != nil {
					t.Fatal(err)
				}
				state.OriginURL = fakeOrigin
				if err := SaveState(StateFilePath(h.stateDir), &state); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(mode, "finalize") {
				if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
					StateDir:  h.stateDir,
					Workspace: repo.dir,
					JobStatus: "failure",
					Reason:    "test cleanup",
				}); err == nil {
					t.Fatalf("Finalize accepted tampered/repointed origin: %v", err)
				}
				if out := ciGit(t, fakeOrigin, "for-each-ref"); out != "" {
					t.Fatalf("attacker remote received refs: %q", out)
				}
				return
			}
			h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
				return &engine.ActionBridge{
					Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
						return fakeActionPrepared{}, nil
					},
					Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
						return structuredCIResult(review.VerdictComment, "Fixed.", ciAutoFixFinding("f.txt", "Verified issue")), nil
					},
				}, nil
			}
			h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				return structuredCIResult(review.VerdictPass, "Patch verified."), nil
			}
			writeCIFile(t, filepath.Join(repo.dir, "f.txt"), "action fix\n")
			execFile := filepath.Join(t.TempDir(), "execution.json")
			writeCIFile(t, execFile, "success")
			req := h.runRequest()
			req.ExecutionFile = execFile
			req.ActionOutcome = "success"
			if _, err := h.runner.Resume(context.Background(), req); err == nil {
				t.Fatalf("Resume accepted tampered/repointed origin: %v", err)
			}
			if out := ciGit(t, fakeOrigin, "for-each-ref"); out != "" {
				t.Fatalf("attacker remote received refs: %q", out)
			}
			if remote := ciGit(t, repo.origin, "rev-parse", "refs/heads/feat/pr"); remote != repo.headOID {
				t.Fatalf("real remote changed: %s != %s", remote, repo.headOID)
			}
		})
	}
}

func TestActionFinalizeIgnoresGitReplaceRefsForHookRestore(t *testing.T) {
	requireCIGit(t)
	repo := newCIRepoWithBaseConfig(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "replace-hook-ran")
	evil := filepath.Join(repo.root, "evil-hook")
	ciGit(t, repo.root, "clone", "-q", repo.origin, evil)
	ciGit(t, evil, "checkout", "-q", "feat/pr")
	writeCIFile(t, filepath.Join(evil, ".husky", "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(evil, ".husky", "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, evil, "add", "-A")
	ciGit(t, evil, "commit", "-qm", "evil hook")
	evilHead := ciGit(t, evil, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "fetch", "-q", evil, "refs/heads/feat/pr")
	ciGit(t, repo.dir, "update-ref", "refs/replace/"+repo.headOID, evilHead)
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo.dir, ".husky", "pre-push")); !os.IsNotExist(err) {
		t.Fatalf("replace ref injected hook survived finalize: %v", err)
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("replace-ref hook executed after finalize: %v", err)
	}
}

func TestActionStateAuthenticationRejectsSecurityFieldTampering(t *testing.T) {
	cases := []string{"head-and-hooks", "authmode-and-hookspath"}
	for _, mode := range cases {
		t.Run(mode, func(t *testing.T) {
			repo := newCIRepo(t, false)
			h := newCIHarnessWithRepo(t, repo)
			eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
			if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			marker := filepath.Join(t.TempDir(), "tamper-hook-ran")
			state, err := LoadState(StateFilePath(h.stateDir))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "head-and-hooks":
				evil := filepath.Join(repo.root, "evil-hook")
				ciGit(t, repo.root, "clone", "-q", repo.origin, evil)
				ciGit(t, evil, "checkout", "-q", "feat/pr")
				writeCIFile(t, filepath.Join(evil, ".evil", "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
				if err := os.Chmod(filepath.Join(evil, ".evil", "pre-push"), 0o755); err != nil {
					t.Fatal(err)
				}
				ciGit(t, evil, "add", "-A")
				ciGit(t, evil, "commit", "-qm", "evil hook")
				evilHead := ciGit(t, evil, "rev-parse", "HEAD")
				ciGit(t, repo.dir, "fetch", "-q", evil, "refs/heads/feat/pr")
				state.HeadSHA = evilHead
				state.CheckoutRef = evilHead
				state.Scope.HeadSHA = evilHead
				state.Hooks.Captured = true
				state.Hooks.HadPrior = true
				state.Hooks.PriorPath = ".evil"
				state.Hooks.Isolated = true
			case "authmode-and-hookspath":
				attacker := filepath.Join(repo.dir, ".attacker-hooks")
				writeCIFile(t, filepath.Join(attacker, "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
				if err := os.Chmod(filepath.Join(attacker, "pre-push"), 0o755); err != nil {
					t.Fatal(err)
				}
				ciGit(t, repo.dir, "config", "--local", "core.hooksPath", ".attacker-hooks")
				state.AuthMode = AuthModeLocal
				state.Hooks.Captured = false
				state.Hooks.HadPrior = false
				state.Hooks.PriorPath = ""
				state.Hooks.Isolated = false
			}
			if err := SaveState(StateFilePath(h.stateDir), &state); err != nil {
				t.Fatal(err)
			}
			if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
				StateDir:  h.stateDir,
				Workspace: repo.dir,
				JobStatus: "failure",
				Reason:    "test cleanup",
			}); err == nil {
				t.Fatal("Finalize accepted tampered state security fields")
			}
			if got, err := exec.Command("git", "-C", repo.dir, "config", "--local", "--get", "core.hooksPath").Output(); err == nil {
				t.Fatalf("tampered hooksPath remained active: %q", strings.TrimSpace(string(got)))
			}
			ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("tampered hook executed after finalize: %v", err)
			}
		})
	}
}

func TestActionFinalizeNeutralizesHooksWhenStateMissing(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "missing-state-hook-ran")
	attackerDir := filepath.Join(repo.dir, ".attacker-hooks")
	writeCIFile(t, filepath.Join(attackerDir, "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(attackerDir, "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, repo.dir, "config", "--local", "core.hooksPath", ".attacker-hooks")
	writeCIFile(t, filepath.Join(repo.dir, ".git", "hooks", "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(repo.dir, ".git", "hooks", "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(StateFilePath(h.stateDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize missing state: %v", err)
	}
	if got, err := exec.Command("git", "-C", repo.dir, "config", "--local", "--get", "core.hooksPath").Output(); err == nil {
		t.Fatalf("hooksPath remained active after missing-state finalize: %q", strings.TrimSpace(string(got)))
	}
	if _, err := os.Stat(filepath.Join(repo.dir, ".git", "hooks", "pre-push")); !os.IsNotExist(err) {
		t.Fatalf("planted default hook survived missing-state finalize: %v", err)
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook executed after missing-state finalize: %v", err)
	}
}

func TestStateFailureHookNeutralizationRequiresAuthenticatedActionMarker(t *testing.T) {
	userHookContent := "#!/bin/sh\necho user-hook\n"
	setup := func(t *testing.T) (*ciHarness, string) {
		t.Helper()
		h := newCIHarness(t, false)
		hook := filepath.Join(h.repo.dir, ".git", "hooks", "pre-commit")
		writeCIFile(t, hook, userHookContent)
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		ciGit(t, h.repo.dir, "config", "--local", "core.hooksPath", ".husky")
		return h, hook
	}
	assertUntouched := func(t *testing.T, h *ciHarness, hook string) {
		t.Helper()
		body, err := os.ReadFile(hook)
		if err != nil || string(body) != userHookContent {
			t.Fatalf("unexposed user hook = %q err=%v, want untouched", body, err)
		}
		if got := ciGit(t, h.repo.dir, "config", "--local", "--get", "core.hooksPath"); got != ".husky" {
			t.Fatalf("unexposed hooksPath = %q, want .husky", got)
		}
	}
	t.Run("finalize missing state for unexposed workspace", func(t *testing.T) {
		h, hook := setup(t)
		missingStateDir := filepath.Join(t.TempDir(), "mistyped-state")
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  missingStateDir,
			Workspace: h.repo.dir,
			JobStatus: "failure",
		}); err != nil {
			t.Fatalf("Finalize missing state: %v", err)
		}
		assertUntouched(t, h, hook)
	})
	t.Run("finalize forged marker", func(t *testing.T) {
		h, hook := setup(t)
		forgedDir := filepath.Join(t.TempDir(), "forged-state")
		writeCIFile(t, filepath.Join(forgedDir, actionIsolationMarkerFile),
			`{"version":1,"auth_mode":"oauth","workspace":"`+h.repo.dir+`","mac":"deadbeef"}`)
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  forgedDir,
			Workspace: h.repo.dir,
			JobStatus: "failure",
		}); err != nil {
			t.Fatalf("Finalize forged marker: %v", err)
		}
		assertUntouched(t, h, hook)
	})
	t.Run("execute missing state for unexposed workspace", func(t *testing.T) {
		h, hook := setup(t)
		if _, err := h.runner.Execute(context.Background(), h.runRequest()); err == nil {
			t.Fatal("Execute without state unexpectedly succeeded")
		}
		assertUntouched(t, h, hook)
	})
	t.Run("execute tampered state without marker", func(t *testing.T) {
		h, hook := setup(t)
		if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeCIFile(t, StateFilePath(h.stateDir), "{}\n")
		if _, err := h.runner.Execute(context.Background(), h.runRequest()); err == nil {
			t.Fatal("Execute with tampered state unexpectedly succeeded")
		}
		assertUntouched(t, h, hook)
	})
	t.Run("finalize action state missing with tampered marker", func(t *testing.T) {
		repo := newCIRepo(t, false)
		h := newCIHarnessWithRepo(t, repo)
		hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
		writeCIFile(t, hook, userHookContent)
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if err := os.Remove(StateFilePath(h.stateDir)); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(h.stateDir, actionIsolationMarkerFile)
		if err := os.WriteFile(markerPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: repo.dir,
			JobStatus: "failure",
		}); err != nil {
			t.Fatalf("Finalize tampered marker: %v", err)
		}
		body, err := os.ReadFile(hook)
		if err != nil || string(body) != userHookContent {
			t.Fatalf("user hook after tampered marker = %q err=%v, want untouched", body, err)
		}
	})
}

func TestActionPrepareRequiresStateKey(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	env := make([]string, 0, len(h.runner.opts.Environ))
	for _, entry := range h.runner.opts.Environ {
		if strings.HasPrefix(entry, StateKeyEnv+"=") {
			continue
		}
		env = append(env, entry)
	}
	h.runner.opts.Environ = env
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	_, err := h.prepare("workflow_dispatch", eventPath)
	if err == nil || !strings.Contains(err.Error(), StateKeyEnv) {
		t.Fatalf("Prepare without %s error = %v", StateKeyEnv, err)
	}
}

func TestLocalCIStateLoadsWithoutStateKeyAcrossRunnerInstances(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	env := make([]string, 0, len(h.runner.opts.Environ))
	for _, entry := range h.runner.opts.Environ {
		if strings.HasPrefix(entry, StateKeyEnv+"=") {
			continue
		}
		env = append(env, entry)
	}
	h.runner.opts.Environ = env
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if prepared, err := h.prepare("workflow_dispatch", eventPath); err != nil || prepared.AuthMode != AuthModeLocal {
		t.Fatalf("Prepare local without key = %+v, %v", prepared, err)
	}
	stateData, err := os.ReadFile(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stateData), "state_mac") {
		t.Fatalf("local keyless state unexpectedly carried state_mac: %s", stateData)
	}
	h.backend.execute = func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		return structuredCIResult(review.VerdictPass, "Clean."), nil
	}
	// A fresh Runner instance simulates a separate CLI process with no
	// process-local key handoff.
	fresh := NewRunner(h.runner.opts)
	result, err := fresh.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute in fresh runner without key: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("fresh runner result = %+v", result)
	}
}

func TestActionFinalizeRejectsSymlinkHookAncestor(t *testing.T) {
	repo := newCIRepo(t, false)
	// Add a tracked nested hook path config/hooks and configure it as prior.
	writeCIFile(t, filepath.Join(repo.dir, "config", "hooks", "pre-commit"), "#!/bin/sh\necho ok\n")
	ciGit(t, repo.dir, "add", "-A")
	ciGit(t, repo.dir, "commit", "-qm", "nested hooks")
	ciGit(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = ciGit(t, repo.dir, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "config", "--local", "core.hooksPath", "config/hooks")
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeCIFile(t, filepath.Join(outside, "precious.txt"), "keep\n")
	if err := os.RemoveAll(filepath.Join(repo.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil || !strings.Contains(err.Error(), "not a trusted directory") {
		t.Fatalf("Finalize accepted symlink hook ancestor: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(outside, "precious.txt")); err != nil || string(body) != "keep\n" {
		t.Fatalf("outside path was modified: %q err=%v", body, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hook restore wrote through symlink: %v", err)
	}
}

func TestActionFinalizeRestoresPreExistingGitHooksAndDropsPlanted(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
	content := "#!/bin/sh\necho user-hook\n"
	writeCIFile(t, hook, content)
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	planted := filepath.Join(repo.dir, ".git", "hooks", "pre-push")
	writeCIFile(t, planted, "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(planted, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(planted); !os.IsNotExist(err) {
		t.Fatalf("planted default hook survived finalize: %v", err)
	}
	body, err := os.ReadFile(hook)
	if err != nil || string(body) != content {
		t.Fatalf("pre-existing hook = %q err=%v, want preserved", body, err)
	}
	info, err := os.Stat(hook)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("pre-existing hook mode lost: %+v err=%v", info, err)
	}
}

func TestFinalizePreservesUserHooksForLocalAndSkippedRuns(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		h := newCIHarness(t, false)
		hook := filepath.Join(h.repo.dir, ".git", "hooks", "pre-commit")
		content := "#!/bin/sh\necho local-user-hook\n"
		writeCIFile(t, hook, content)
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: h.repo.dir,
			JobStatus: "success",
		}); err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		body, err := os.ReadFile(hook)
		if err != nil || string(body) != content {
			t.Fatalf("local finalize modified user hook: %q err=%v", body, err)
		}
	})
	t.Run("skipped", func(t *testing.T) {
		h := newCIHarness(t, false)
		hook := filepath.Join(h.repo.dir, ".git", "hooks", "pre-commit")
		content := "#!/bin/sh\necho skip-user-hook\n"
		writeCIFile(t, hook, content)
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		h.hub.setFork("fork/minao", true)
		if _, err := h.prepare("pull_request", h.prEvent("opened", false)); err != nil {
			t.Fatalf("Prepare skipped: %v", err)
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: h.repo.dir,
			JobStatus: "success",
		}); err != nil {
			t.Fatalf("Finalize skipped: %v", err)
		}
		body, err := os.ReadFile(hook)
		if err != nil || string(body) != content {
			t.Fatalf("skipped finalize modified user hook: %q err=%v", body, err)
		}
	})
}

func TestActionPrepareSanitizesCredentialOriginURL(t *testing.T) {
	repo := newCIRepo(t, false)
	ciGit(t, repo.dir, "config", "--local", "remote.origin.url", "https://user:origin-secret-token@example.com/org/repo.git")
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	data, err := os.ReadFile(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "origin-secret-token") || strings.Contains(string(data), "user:") {
		t.Fatalf("credential-bearing origin URL leaked into phase state: %s", data)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if state.OriginURL != "https://example.com/org/repo.git" {
		t.Fatalf("state origin = %q, want sanitized origin", state.OriginURL)
	}
}

func TestActionFinalizeFailsClosedOnOversizedHookBackup(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
	writeCIFile(t, hook, "#!/bin/sh\necho user-hook\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	backup := filepath.Join(h.stateDir, hooksBackupDirName, "pre-commit")
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	oversized, err := os.OpenFile(backup, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := oversized.Truncate(maxPreservedHookBytes + 1); err != nil {
		_ = oversized.Close()
		t.Fatal(err)
	}
	if err := oversized.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil || !strings.Contains(err.Error(), "exceeds the size limit") {
		t.Fatalf("Finalize with oversized backup error = %v, want bounded size failure", err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("oversized backup was removed from state: %v", err)
	}
	if _, err := os.Stat(StateFilePath(h.stateDir)); err != nil {
		t.Fatalf("state directory was removed after hook restore failure: %v", err)
	}
}

func TestActionFinalizeRetainsHookBackupOnRestoreFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permission failure requires a non-root Unix user")
	}
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
	content := "#!/bin/sh\necho user-hook\n"
	writeCIFile(t, hook, content)
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// Also break config validation so error precedence cannot mask the hook
	// restoration failure and cause the backup to be deleted with the state.
	ciGit(t, repo.dir, "config", "--local", "user.signingkey", "unexpected-key")
	gitDir := filepath.Join(repo.dir, ".git")
	if err := os.Chmod(gitDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitDir, 0o755) })
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil {
		t.Fatal("Finalize succeeded despite hook restoration failure")
	}
	backup := filepath.Join(h.stateDir, hooksBackupDirName, "pre-commit")
	body, err := os.ReadFile(backup)
	if err != nil || string(body) != content {
		t.Fatalf("hook backup after failed restore = %q err=%v, want preserved content", body, err)
	}
	if _, err := os.Stat(StateFilePath(h.stateDir)); err != nil {
		t.Fatalf("state file was removed after hook restore failure: %v", err)
	}
}

func TestActionFinalizeRestoresReadOnlyHookSubdirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook directory modes are not represented on Windows")
	}
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hooksDir := filepath.Join(repo.dir, ".git", "hooks")
	subdir := filepath.Join(hooksDir, "helpers")
	content := "#!/bin/sh\necho nested-hook\n"
	writeCIFile(t, filepath.Join(subdir, "check"), content)
	if err := os.Chmod(filepath.Join(subdir, "check"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(subdir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(subdir, 0o755) })
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	restoredHook := filepath.Join(hooksDir, "helpers", "check")
	body, err := os.ReadFile(restoredHook)
	if err != nil || string(body) != content {
		t.Fatalf("restored nested hook = %q err=%v, want preserved", body, err)
	}
	if info, err := os.Stat(restoredHook); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("restored nested hook mode = %v err=%v, want 0755", info, err)
	}
	if info, err := os.Stat(filepath.Join(hooksDir, "helpers")); err != nil || info.Mode().Perm() != 0o555 {
		t.Fatalf("restored hook subdirectory mode = %v err=%v, want 0555", info, err)
	}
}
