package ci

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func ciVerificationMainResult() review.ExecutionResult {
	return review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictComment,
		Summary:        "Finding.",
		Findings: []review.Finding{{
			Severity:    review.SeverityMedium,
			Location:    review.Location{Path: "f.txt", StartLine: 1, EndLine: 1},
			Description: "changed line issue",
		}},
	}
}

func ciVerificationVerifyResult() review.ExecutionResult {
	return review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictComment,
		Summary:        "Refuted.",
		Limitations:    []string{"Refuted candidate 1: contradicting test"},
	}
}

func TestCIVerifyFindingsPinnedAcrossPrepareAndExecute(t *testing.T) {
	h := newCIHarness(t, false)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "verifyFindings": true
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !state.VerifyFindings {
		t.Fatalf("prepared state did not pin verify_findings: %+v", state)
	}

	// Remove the opt-in from live configuration after prepare. The pinned
	// phase state must still run verification.
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash"
	    }
	  }
	}`)
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if strings.Contains(request.Instructions, "## Independent Verification Task") {
			return ciVerificationVerifyResult(), nil
		}
		return ciVerificationMainResult(), nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("execute result = %+v", result)
	}
	if h.backend.callCount() != 2 {
		t.Fatalf("backend calls = %d, want 2", h.backend.callCount())
	}
	if len(h.backend.instructions) != 2 || !strings.Contains(h.backend.instructions[1], "## Independent Verification Task") {
		t.Fatalf("verification prompt not used: %+v", h.backend.instructions)
	}
	posts := h.hub.reviewPosts()
	if len(posts) != 1 || strings.Contains(posts[0].Body, "changed line issue") {
		t.Fatalf("published review did not reflect verification: %+v", posts)
	}
}

func TestCIActionResumeUsesPinnedVerifyFindingsWithReadOnlyBackend(t *testing.T) {
	h := newCIHarness(t, false)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "action-profile",
	  "profiles": {
	    "action-profile": {
	      "provider": "anthropic",
	      "model": "opus",
	      "effort": "high",
	      "verifyFindings": true
	    }
	  }
	}`)
	var actionCalls int
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				actionCalls++
				return ciVerificationMainResult(), nil
			},
		}, nil
	}
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth {
		t.Fatalf("prepared auth mode = %q, want oauth", prepared.AuthMode)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil || !state.VerifyFindings {
		t.Fatalf("prepared state = %+v, err=%v", state, err)
	}
	// Remove the opt-in after prepare to prove the pinned state controls resume.
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "action-profile",
	  "profiles": {
	    "action-profile": {
	      "provider": "anthropic",
	      "model": "opus",
	      "effort": "high"
	    }
	  }
	}`)
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if !strings.Contains(request.Instructions, "## Independent Verification Task") {
			t.Fatalf("read-only resume backend was not called for verification")
		}
		return ciVerificationVerifyResult(), nil
	}
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "action output")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || actionCalls != 1 || h.backend.callCount() != 1 {
		t.Fatalf("result=%+v actionCalls=%d verifyCalls=%d", result, actionCalls, h.backend.callCount())
	}
	posts := h.hub.reviewPosts()
	if len(posts) != 1 || strings.Contains(posts[0].Body, "changed line issue") {
		t.Fatalf("published review did not reflect action verification: %+v", posts)
	}
}
