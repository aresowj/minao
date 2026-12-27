package ci

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func ciVerificationEnvelope(verdict string, summary string, findings ...review.Finding) review.ExecutionResult {
	data, err := json.Marshal(output.Envelope{Verdict: verdict, Summary: summary, Findings: findings})
	if err != nil {
		panic(err)
	}
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: "```minao-review\n" + string(data) + "\n```",
	}
}

func ciVerificationFinding() review.Finding {
	return review.Finding{
		Severity:           review.SeverityHigh,
		Location:           review.Location{Path: "f.txt", StartLine: 1, EndLine: 1},
		Description:        "changed line drops validation",
		Evidence:           "pinned diff replaces base with unvalidated head change",
		Impact:             "invalid input reaches the caller",
		Confidence:         review.ConfidenceHigh,
		Remediation:        "validate the changed value before use",
		VerificationStatus: review.VerificationStatusCandidate,
	}
}

func TestCIVerificationModeIsTrustedPinnedAndPublishesOnce(t *testing.T) {
	h := newCIHarness(t, false)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "verified",
	  "profiles": {
	    "verified": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "verificationMode": "standard"
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Provider != "deepseek" {
		t.Fatalf("prepared = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.VerificationMode != "standard" || state.ProfileSnapshot == nil || state.ProfileSnapshot.VerificationMode != "standard" {
		t.Fatalf("prepared verification state = %q snapshot=%+v", state.VerificationMode, state.ProfileSnapshot)
	}

	// Changing the trusted config between prepare and execute must not alter
	// the pinned verification mode.
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "verified",
	  "profiles": {
	    "verified": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "verificationMode": "fast"
	    }
	  }
	}`)

	finding := ciVerificationFinding()
	verified := finding
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "pinned diff and workspace confirm the dropped validation"
	var verifyCalls int
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if strings.Contains(request.Instructions, "## Finding Verification Task") {
			verifyCalls++
			if !strings.Contains(request.Instructions, "Finding Verification Task") {
				t.Fatal("missing verifier prompt")
			}
			return ciVerificationEnvelope("comment", "Verified.", verified), nil
		}
		return ciVerificationEnvelope("comment", "Candidate.", finding), nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictComment) {
		t.Fatalf("result = %+v", result)
	}
	if h.backend.callCount() != 2 || verifyCalls != 1 {
		t.Fatalf("backend calls=%d verify=%d, want 2/1", h.backend.callCount(), verifyCalls)
	}
	if !strings.Contains(h.backend.instructions[0], "Finding Verification Mode: standard") {
		t.Fatalf("primary prompt missing standard guidance: %q", h.backend.instructions[0])
	}
	// One review submission and one status finalization happen in a single
	// publication step after verification.
	state, err = LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState after execute: %v", err)
	}
	if state.Phase != PhaseCompleted || !state.Finalized || state.VerificationMode != "standard" {
		t.Fatalf("executed state = phase=%q finalized=%v mode=%q", state.Phase, state.Finalized, state.VerificationMode)
	}
	scanDirFor(t, h.stateDir, "verificationMode")
}

func TestCITopLevelVerificationModeAndActionPlannerPropagation(t *testing.T) {
	t.Run("top-level mode persists without a selected profile", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
		  "version": 2,
		  "provider": "deepseek",
		  "model": "deepseek/deepseek-flash",
		  "verificationMode": "standard"
		}`)
		eventPath := h.dispatchEvent(nil)
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatalf("LoadState: %v", err)
		}
		if state.Profile != "" || state.VerificationMode != "standard" {
			t.Fatalf("state profile=%q mode=%q", state.Profile, state.VerificationMode)
		}
		finding := ciVerificationFinding()
		verified := finding
		verified.VerificationStatus = review.VerificationStatusVerified
		h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if strings.Contains(request.Instructions, "## Finding Verification Task") {
				return ciVerificationEnvelope("comment", "Verified.", verified), nil
			}
			return ciVerificationEnvelope("comment", "Candidate.", finding), nil
		}
		if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if h.backend.callCount() != 2 {
			t.Fatalf("backend calls = %d, want 2", h.backend.callCount())
		}
	})

	t.Run("claude action planner receives verification mode", func(t *testing.T) {
		h := newCIHarness(t, false)
		writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), `{
		  "version": 2,
		  "profile": "action-verified",
		  "profiles": {
		    "action-verified": {
		      "provider": "anthropic",
		      "model": "opus",
		      "effort": "high",
		      "fallbackList": [],
		      "verificationMode": "deep"
		    }
		  }
		}`)
		var plannerInput ActionPlanInput
		h.runner.opts.ActionPlanner = func(in ActionPlanInput) (ActionPlan, error) {
			plannerInput = in
			return ActionPlan{Prompt: "/code-review:code-review example/minao/pull/" + in.PRNumber, Args: "--model " + in.Model + " --effort " + in.Effort}, nil
		}
		h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
			return &engine.ActionBridge{
				Prepare: func(context.Context, review.ExecutionRequest) (engine.PreparedAction, error) {
					return fakeActionPrepared{}, nil
				},
				Resume: func(context.Context, review.ExecutionRequest, engine.PreparedAction, engine.ActionCompletion) (review.ExecutionResult, error) {
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT\n"}, nil
				},
			}, nil
		}
		eventPath := h.dispatchEvent(nil)
		prepared, err := h.prepare("workflow_dispatch", eventPath)
		if err != nil {
			t.Fatalf("Prepare action: %v", err)
		}
		if prepared.AuthMode != AuthModeOAuth || plannerInput.VerificationMode != "deep" {
			t.Fatalf("prepared auth=%q planner verification mode=%q", prepared.AuthMode, plannerInput.VerificationMode)
		}
		state, err := LoadState(StateFilePath(h.stateDir))
		if err != nil {
			t.Fatalf("LoadState action: %v", err)
		}
		if state.VerificationMode != "deep" || state.ProfileSnapshot == nil || state.ProfileSnapshot.VerificationMode != "deep" {
			t.Fatalf("action state mode=%q snapshot=%+v", state.VerificationMode, state.ProfileSnapshot)
		}
	})
}
