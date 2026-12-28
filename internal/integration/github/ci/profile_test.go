package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestCIProfileSnapshotCarriesThroughExecuteAfterConfigChange(t *testing.T) {
	h := newCIHarness(t, false)
	var diagnostics bytes.Buffer
	h.runner.opts.Stderr = &diagnostics
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "effort": "high",
	      "fallbackList": [
	        { "provider": "openrouter", "model": "openrouter/deepseek/deepseek-v4.1-flash" }
	      ],
	      "focus": "ci original focus canary",
	      "criteria": "ci original criteria canary",
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 30,
	      "totalBudgetSeconds": 120
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Provider != "deepseek" || prepared.Model != "deepseek/deepseek-flash" || prepared.Effort != "high" {
		t.Fatalf("prepared route = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	snapshot := state.ProfileSnapshot
	if state.Profile != "security" || !state.ProfileRoute || snapshot == nil {
		t.Fatalf("profile state = %+v snapshot=%+v", state, snapshot)
	}
	if snapshot.Provider != "deepseek" || snapshot.Model != "deepseek/deepseek-flash" || snapshot.Effort != "high" ||
		snapshot.MaxAttempts != 2 || snapshot.AttemptTimeoutSeconds != 30 || snapshot.TotalBudgetSeconds != 120 ||
		len(snapshot.FallbackList) != 1 || snapshot.FallbackList[0].Provider != "openrouter" ||
		snapshot.Focus != "ci original focus canary" || snapshot.Criteria != "ci original criteria canary" {
		t.Fatalf("profile snapshot = %+v", snapshot)
	}
	scanDirFor(t, h.stateDir, "ghp_ci_secret_canary_123456")
	scanDirFor(t, h.stateDir, "ci-canary-deepseek-secret")

	// Change the trusted profile definition between prepare and execute. The
	// checksummed snapshot must keep the prepared selection, limits, and text.
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "effort": "low",
	      "fallbackList": [],
	      "focus": "changed focus must not run",
	      "criteria": "changed criteria must not run",
	      "maxAttempts": 1,
	      "attemptTimeoutSeconds": 5,
	      "totalBudgetSeconds": 10
	    }
	  }
	}`)
	var capturedReq review.ExecutionRequest
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
		review.NotifyObserver(observer, review.Progress{Stage: "opencode.error", Message: "provider failed ci-canary-deepseek-secret"})
		capturedReq = request
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("execute result = %+v", result)
	}
	if h.backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", h.backend.callCount())
	}
	req := capturedReq
	if req.Model.Provider != "deepseek" || req.Model.ID != "deepseek/deepseek-flash" || req.Model.Effort != "high" {
		t.Fatalf("profile execute model = %+v", req.Model)
	}
	if req.TimeoutSeconds != 30 {
		t.Fatalf("profile execute timeout = %d, want 30", req.TimeoutSeconds)
	}
	for _, want := range []string{"ci original focus canary", "ci original criteria canary"} {
		if !strings.Contains(req.Instructions, want) {
			t.Fatalf("instructions missing %q: %s", want, req.Instructions)
		}
	}
	for _, unwanted := range []string{"changed focus must not run", "changed criteria must not run"} {
		if strings.Contains(req.Instructions, unwanted) {
			t.Fatalf("instructions used changed profile %q: %s", unwanted, req.Instructions)
		}
	}
	output := diagnostics.String()
	if !strings.Contains(output, "minao ci: opencode.error: provider failed") {
		t.Fatalf("missing provider stderr: %s", output)
	}
	for _, leak := range []string{
		"ghp_ci_secret_canary_123456",
		"ci-canary-deepseek-secret",
		"ci original focus canary",
		"ci original criteria canary",
		"changed focus must not run",
		"changed criteria must not run",
	} {
		if strings.Contains(output, leak) {
			t.Fatalf("diagnostics leaked %q: %s", leak, output)
		}
	}
}

func TestCIProfileSnapshotCarriesThroughClaudeActionResume(t *testing.T) {
	h := newCIHarness(t, false)
	var diagnostics bytes.Buffer
	h.runner.opts.Stderr = &diagnostics
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "action-profile",
	  "profiles": {
	    "action-profile": {
	      "provider": "anthropic",
	      "model": "opus",
	      "effort": "high",
	      "fallbackList": [
	        { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	      ],
	      "focus": "action original focus canary",
	      "criteria": "action original criteria canary",
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 45,
	      "totalBudgetSeconds": 180
	    }
	  }
	}`)
	var plannerInput ActionPlanInput
	h.runner.opts.ActionPlanner = func(in ActionPlanInput) (ActionPlan, error) {
		plannerInput = in
		return ActionPlan{
			Prompt: "/code-review:code-review example/minao/pull/" + in.PRNumber +
				"\n\n## Additional Review Criteria\n\n" + in.Criteria,
			Args: "--model " + in.Model + " --effort " + in.Effort,
		}, nil
	}
	var prepareReq, resumeReq review.ExecutionRequest
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				prepareReq = request
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				resumeReq = request
				return review.ExecutionResult{
					Status:   review.StatusCompleted,
					Verdict:  review.VerdictComment,
					Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
				}, nil
			},
		}, nil
	}
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare action profile: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth || prepared.Model != "opus" {
		t.Fatalf("prepared action = %+v", prepared)
	}
	if plannerInput.Criteria != "action original criteria canary" || plannerInput.Focus != "action original focus canary" ||
		plannerInput.Model != "opus" || plannerInput.Effort != "high" {
		t.Fatalf("action planner input = %+v", plannerInput)
	}
	if !strings.Contains(prepared.ClaudePrompt, "action original criteria canary") {
		t.Fatalf("action prompt missing profile criteria: %q", prepared.ClaudePrompt)
	}

	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "action-profile",
	  "profiles": {
	    "action-profile": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "effort": "low",
	      "fallbackList": [],
	      "focus": "changed action focus must not run",
	      "criteria": "changed action criteria must not run",
	      "maxAttempts": 1,
	      "attemptTimeoutSeconds": 9,
	      "totalBudgetSeconds": 20
	    }
	  }
	}`)
	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "action output")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err != nil {
		t.Fatalf("Resume action profile: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictComment) {
		t.Fatalf("resume result = %+v", result)
	}
	if prepareReq.Model.Provider != "anthropic" || prepareReq.Model.ID != "opus" || prepareReq.Model.Effort != "high" || prepareReq.TimeoutSeconds != 45 {
		t.Fatalf("action prepare request = %+v timeout=%d", prepareReq.Model, prepareReq.TimeoutSeconds)
	}
	if resumeReq.Model != prepareReq.Model || resumeReq.TimeoutSeconds != prepareReq.TimeoutSeconds {
		t.Fatalf("resume request diverged from prepare: prepare=%+v/%d resume=%+v/%d",
			prepareReq.Model, prepareReq.TimeoutSeconds, resumeReq.Model, resumeReq.TimeoutSeconds)
	}
	for _, want := range []string{"action original focus canary", "action original criteria canary"} {
		if !strings.Contains(resumeReq.Instructions, want) {
			t.Fatalf("resume instructions missing %q: %s", want, resumeReq.Instructions)
		}
	}
	if strings.Contains(resumeReq.Instructions, "changed action") {
		t.Fatalf("resume used changed profile instructions: %s", resumeReq.Instructions)
	}
	output := diagnostics.String()
	for _, leak := range []string{
		"ghp_ci_secret_canary_123456",
		"ci-canary-oauth-secret",
		"action original focus canary",
		"action original criteria canary",
		"changed action focus must not run",
		"changed action criteria must not run",
	} {
		if strings.Contains(output, leak) {
			t.Fatalf("action diagnostics leaked %q: %s", leak, output)
		}
	}
}

func TestStateProfileSnapshotContractAndUnprofiledCompatibility(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := StateFilePath(dir)
	unprofiled := sampleState(t, dir)
	if err := SaveState(path, &unprofiled); err != nil {
		t.Fatalf("SaveState unprofiled: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "profile_snapshot") {
		t.Fatalf("unprofiled state emitted profile_snapshot: %s", raw)
	}
	if _, err := LoadState(path); err != nil {
		t.Fatalf("LoadState unprofiled: %v", err)
	}

	// A profile selection without the optional snapshot is rejected before
	// execution rather than silently falling back to live configuration.
	missingSnapshot := sampleState(t, dir)
	missingSnapshot.Profile = "security"
	missingSnapshot.ProfileSnapshot = nil
	sum, err := checksumState(&missingSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	missingSnapshot.Integrity = sum
	invalidData, err := json.MarshalIndent(&missingSnapshot, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, invalidData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); !errors.Is(err, ErrStateInvalid) || !strings.Contains(err.Error(), "profile_snapshot") {
		t.Fatalf("LoadState missing snapshot error = %v", err)
	}
	if err := SaveState(path, &missingSnapshot); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("SaveState missing snapshot error = %v", err)
	}

	profiled := sampleState(t, dir)
	profiled.Profile = "security"
	profiled.ProfileRoute = true
	profiled.ProfileSnapshot = &ProfileSnapshot{
		Name:                  "security",
		Provider:              "deepseek",
		Model:                 "deepseek/deepseek-flash",
		Effort:                "high",
		FallbackList:          []provider.FallbackEntry{{Provider: "openrouter", Model: "openrouter/deepseek/deepseek-v4.1-flash"}},
		Focus:                 "state profile focus",
		Criteria:              "state profile criteria",
		MaxAttempts:           2,
		AttemptTimeoutSeconds: 30,
		TotalBudgetSeconds:    120,
	}
	profiled.Integrity = ""
	if err := SaveState(path, &profiled); err != nil {
		t.Fatalf("SaveState profiled: %v", err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState profiled: %v", err)
	}
	if loaded.ProfileSnapshot == nil || loaded.ProfileSnapshot.Name != "security" ||
		loaded.ProfileSnapshot.MaxAttempts != 2 || loaded.ProfileSnapshot.TotalBudgetSeconds != 120 ||
		loaded.ProfileSnapshot.Criteria != "state profile criteria" {
		t.Fatalf("loaded profile snapshot = %+v", loaded.ProfileSnapshot)
	}
	resolved := loaded.ProfileSnapshot.resolvedProfile()
	if resolved.Provider != "deepseek" || !resolved.FallbackExplicit || len(resolved.FallbackList) != 1 {
		t.Fatalf("resolved snapshot profile = %+v", resolved)
	}
}

func writeLegacyV1StateFile(t *testing.T, path string, state PhaseState) {
	t.Helper()
	state.Version = legacyStateVersionV1
	if key := lookupRegisteredStateKey(filepath.Dir(path)); len(key) > 0 {
		if err := saveAuthenticatedState(path, &state, key); err != nil {
			t.Fatalf("save legacy v1 state: %v", err)
		}
		return
	}
	state.Integrity = ""
	sum, err := checksumState(&state)
	if err != nil {
		t.Fatalf("checksum legacy v1 state: %v", err)
	}
	state.Integrity = sum
	data, err := json.MarshalIndent(&state, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy v1 state: %v", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write legacy v1 state: %v", err)
	}
}

func TestLegacyV1ProfileStateLoadsAndMigratesFromTrustedConfig(t *testing.T) {
	h := newCIHarness(t, false)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "effort": "high",
	      "focus": "legacy migrated focus",
	      "criteria": "legacy migrated criteria",
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 30,
	      "totalBudgetSeconds": 120
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	statePath := StateFilePath(h.stateDir)
	state, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState prepared: %v", err)
	}
	// Simulate state written by a prior binary before profile snapshots existed.
	state.ProfileSnapshot = nil
	writeLegacyV1StateFile(t, statePath, state)
	legacy, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState legacy v1: %v", err)
	}
	if legacy.Version != legacyStateVersionV1 || legacy.Profile != "security" || legacy.ProfileSnapshot != nil {
		t.Fatalf("legacy state = %+v", legacy)
	}
	if err := SaveState(statePath, &legacy); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("SaveState legacy v1 profile without migration error = %v, want ErrStateInvalid", err)
	}

	var captured review.ExecutionRequest
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		captured = request
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil || result.Status != string(review.StatusCompleted) {
		t.Fatalf("Execute legacy v1: result=%+v err=%v", result, err)
	}
	if h.backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", h.backend.callCount())
	}
	if captured.Model.Provider != "deepseek" || captured.Model.ID != "deepseek/deepseek-flash" || captured.TimeoutSeconds != 30 {
		t.Fatalf("legacy migrated request model = %+v timeout=%d", captured.Model, captured.TimeoutSeconds)
	}
	for _, want := range []string{"legacy migrated focus", "legacy migrated criteria"} {
		if !strings.Contains(captured.Instructions, want) {
			t.Fatalf("legacy migrated instructions missing %q: %s", want, captured.Instructions)
		}
	}
	migrated, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState migrated: %v", err)
	}
	if migrated.Version != StateVersion || migrated.ProfileSnapshot == nil ||
		migrated.ProfileSnapshot.Name != "security" || migrated.ProfileSnapshot.MaxAttempts != 2 {
		t.Fatalf("migrated state = version=%q snapshot=%+v", migrated.Version, migrated.ProfileSnapshot)
	}
}

func TestLegacyV1ProfileStateFailsClosedWhenProfileDisabled(t *testing.T) {
	h := newCIHarness(t, false)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	statePath := StateFilePath(h.stateDir)
	state, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState prepared: %v", err)
	}
	state.ProfileSnapshot = nil
	writeLegacyV1StateFile(t, statePath, state)
	writeCIFile(t, configPath, `{"version": 2}`)

	_, err = h.runner.Execute(context.Background(), h.runRequest())
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest || !strings.Contains(err.Error(), "selected profile") {
		t.Fatalf("Execute legacy v1 with removed profile error = %v, want invalid selected profile", err)
	}
	if h.backend.callCount() != 0 {
		t.Fatalf("backend calls = %d, want 0", h.backend.callCount())
	}
}

func TestLegacyV1StateRejectsProfileSnapshot(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	state := sampleState(t, dir)
	state.Version = legacyStateVersionV1
	state.Profile = "security"
	state.ProfileSnapshot = &ProfileSnapshot{
		Name:         "security",
		FallbackList: []provider.FallbackEntry{},
	}
	state.Integrity = ""
	sum, err := checksumState(&state)
	if err != nil {
		t.Fatal(err)
	}
	state.Integrity = sum
	data, err := json.MarshalIndent(&state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := StateFilePath(dir)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); !errors.Is(err, ErrStateInvalid) || !strings.Contains(err.Error(), "profile_snapshot requires state version") {
		t.Fatalf("LoadState v1 with snapshot error = %v", err)
	}
}

func TestCIProfileSnapshotDoesNotPinProviderDefaultEffortOnFallback(t *testing.T) {
	h := newCIHarness(t, false, "ALPHA_KEY", "BETA_KEY")
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, `{
	  "version": 2,
	  "profile": "security",
	  "providers": {
	    "alpha": {
	      "displayName": "Alpha",
	      "harness": "http",
	      "model": "alpha/primary-model",
	      "effort": "high",
	      "baseURL": "http://127.0.0.1:9/v1",
	      "authEnvVars": ["ALPHA_KEY"],
	      "candidateEnvVars": ["ALPHA_KEY"]
	    },
	    "beta": {
	      "displayName": "Beta",
	      "harness": "http",
	      "model": "beta/fallback-model",
	      "effort": "low",
	      "baseURL": "http://127.0.0.1:9/v1",
	      "authEnvVars": ["BETA_KEY"],
	      "candidateEnvVars": ["BETA_KEY"]
	    }
	  },
	  "profiles": {
	    "security": {
	      "provider": "alpha",
	      "model": "alpha/primary-model",
	      "fallbackList": [
	        { "provider": "beta", "model": "beta/fallback-model" }
	      ],
	      "maxAttempts": 2
	    }
	  }
	}`)
	eventPath := h.dispatchEvent(nil)
	prepared, err := h.prepare("workflow_dispatch", eventPath)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Provider != "alpha" || prepared.Effort != "high" {
		t.Fatalf("prepared profile = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.ProfileSnapshot == nil || state.ProfileSnapshot.Effort != "" {
		t.Fatalf("profile snapshot pinned provider-default effort: %+v", state.ProfileSnapshot)
	}
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if request.Model.Provider == "alpha" {
			return review.ExecutionResult{}, review.WrapError(review.ClassUnavailable, "test.execute", errors.New("quota exhausted"))
		}
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil || result.Status != string(review.StatusCompleted) {
		t.Fatalf("Execute: result=%+v err=%v", result, err)
	}
	h.backend.mu.Lock()
	models := append([]review.Model(nil), h.backend.models...)
	h.backend.mu.Unlock()
	if len(models) != 2 {
		t.Fatalf("backend models = %+v, want primary and fallback", models)
	}
	if models[0].Provider != "alpha" || models[0].Effort != "high" {
		t.Fatalf("primary attempt model = %+v, want alpha default high", models[0])
	}
	if models[1].Provider != "beta" || models[1].Effort != "low" {
		t.Fatalf("fallback attempt model = %+v, want beta default low", models[1])
	}
}
