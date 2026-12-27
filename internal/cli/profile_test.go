package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestReviewProfileFlagFileStdinAndConfigShowShareSelectionAndLimits(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "baseline": {
	      "provider": "commandcode",
	      "model": "commandcode/deepseek/deepseek-v4.1-flash",
	      "focus": "baseline focus",
	      "criteria": "baseline criteria",
	      "maxAttempts": 1
	    },
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "effort": "high",
	      "fallbackList": [
	        { "provider": "openrouter", "model": "openrouter/deepseek/deepseek-v4.1-flash" }
	      ],
	      "focus": "security profile focus canary",
	      "criteria": ["security profile criteria canary", "second criterion"],
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 30,
	      "totalBudgetSeconds": 120
	    }
	  },
	  "modelOptions": {
	    "deepseek/deepseek-flash": {
	      "deepseek": { "body": { "token": "config-secret-canary" } }
	    }
	  }
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir, "DEEPSEEK_API_KEY=env-secret-canary")
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{
		"commandcode": backend,
		"deepseek":    backend,
		"openrouter":  backend,
	}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n\nfunc Value() int { return 1 }\n")

	assertRequest := func(t *testing.T, req review.ExecutionRequest) {
		t.Helper()
		if req.Model.Provider != "deepseek" || req.Model.ID != "deepseek/deepseek-flash" || req.Model.Effort != "high" {
			t.Fatalf("profile model = %+v", req.Model)
		}
		if req.TimeoutSeconds != 30 {
			t.Fatalf("profile attempt timeout = %d, want 30", req.TimeoutSeconds)
		}
		for _, want := range []string{"## Focus", "security profile focus canary", "## Additional Review Criteria", "security profile criteria canary\nsecond criterion"} {
			if !strings.Contains(req.Instructions, want) {
				t.Fatalf("instructions missing %q: %s", want, req.Instructions)
			}
		}
	}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "security", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review file --profile = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(captured))
	}
	assertRequest(t, captured[0])
	if strings.Contains(stderr, "security profile focus canary") || strings.Contains(stderr, "security profile criteria canary") ||
		strings.Contains(stderr, "config-secret-canary") || strings.Contains(stderr, "env-secret-canary") {
		t.Fatalf("stderr leaked raw instructions or secrets: %q", stderr)
	}

	stdinOpts := opts
	stdinOpts.Stdin = strings.NewReader("stdin material under review\n")
	code, stdout, stderr = runCLIWithOptions(t, stdinOpts,
		"review", "-", "--profile", "security", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review stdin --profile = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls after stdin = %d, want 2", len(captured))
	}
	assertRequest(t, captured[1])

	previewCode, previewStdout, previewStderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "security", "--dry-run", "--format", "json")
	if previewCode != ExitSuccess {
		t.Fatalf("dry-run --profile = %d stderr=%q stdout=%q", previewCode, previewStderr, previewStdout)
	}
	if strings.Contains(previewStdout, "security profile focus canary") || strings.Contains(previewStdout, "security profile criteria canary") {
		t.Fatalf("preview leaked raw profile instructions: %s", previewStdout)
	}
	var preview struct {
		Profile string `json:"profile"`
		Limits  struct {
			MaxAttempts           int `json:"max_attempts"`
			AttemptTimeoutSeconds int `json:"attempt_timeout_seconds"`
			TotalBudgetSeconds    int `json:"total_budget_seconds"`
		} `json:"limits"`
		Candidates []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(previewStdout), &preview); err != nil {
		t.Fatalf("preview JSON: %v\n%s", err, previewStdout)
	}
	if preview.Profile != "security" || preview.Limits.MaxAttempts != 2 ||
		preview.Limits.AttemptTimeoutSeconds != 30 || preview.Limits.TotalBudgetSeconds != 120 {
		t.Fatalf("preview profile/limits = %+v", preview)
	}
	if len(preview.Candidates) != 2 || preview.Candidates[0].Provider != "deepseek" ||
		preview.Candidates[1].Model != "openrouter/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("preview candidates = %+v", preview.Candidates)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "config", "show", "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("config show = %d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "config-secret-canary") || strings.Contains(stdout, "env-secret-canary") {
		t.Fatalf("config show leaked secret: %s", stdout)
	}
	if strings.Contains(stdout, "security profile focus canary") || strings.Contains(stdout, "security profile criteria canary") {
		t.Fatalf("config show leaked raw profile instructions: %s", stdout)
	}
	var configView struct {
		Profile struct {
			Name     string `json:"name"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Effort   string `json:"effort"`
		} `json:"profile"`
		Routing []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Source   string `json:"source"`
		} `json:"routing"`
		Limits struct {
			MaxAttempts           int `json:"maxAttempts"`
			AttemptTimeoutSeconds int `json:"attemptTimeoutSeconds"`
			TotalBudgetSeconds    int `json:"totalBudgetSeconds"`
		} `json:"limits"`
	}
	if err := json.Unmarshal([]byte(stdout), &configView); err != nil {
		t.Fatalf("config show JSON: %v\n%s", err, stdout)
	}
	// config show reports the same effective profile, routing list and bounds.
	if configView.Profile.Name != "security" || configView.Profile.Provider != "deepseek" ||
		configView.Profile.Model != "deepseek/deepseek-flash" || configView.Profile.Effort != "high" {
		t.Fatalf("config show profile = %+v", configView.Profile)
	}
	if len(configView.Routing) != 2 || configView.Routing[0].Provider != "deepseek" || configView.Routing[0].Source != "primary" ||
		configView.Routing[1].Provider != "openrouter" || configView.Routing[1].Source != "fallback" {
		t.Fatalf("config show routing = %+v", configView.Routing)
	}
	if configView.Limits.MaxAttempts != 2 || configView.Limits.AttemptTimeoutSeconds != 30 ||
		configView.Limits.TotalBudgetSeconds != 120 {
		t.Fatalf("config show limits = %+v", configView.Limits)
	}

	// The explicit --profile flag overrides the configured default profile.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "baseline", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --profile baseline = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	baselineRequests := backend.captured()
	if got := baselineRequests[len(baselineRequests)-1].Model; got.Provider != "commandcode" {
		t.Fatalf("--profile override model = %+v, want commandcode", got)
	}

	overrideCode, overrideStdout, overrideStderr := runCLIWithOptions(t, opts, "config", "show", "--format", "markdown")
	if overrideCode != ExitSuccess || overrideStderr != "" {
		t.Fatalf("config show markdown = %d stderr=%q", overrideCode, overrideStderr)
	}
	if !strings.Contains(overrideStdout, "Profile: security") || strings.Contains(overrideStdout, "security profile criteria canary") {
		t.Fatalf("config show markdown = %q", overrideStdout)
	}
}

func TestReviewUnknownProfileFailsBeforeBackendExecution(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "profiles": {
	    "known": { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	  }
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend, "deepseek": backend}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "missing", "--format", "json")
	if code != ExitInvalid {
		t.Fatalf("unknown profile exit = %d, want %d stderr=%q stdout=%q", code, ExitInvalid, stderr, stdout)
	}
	if backend.callCount() != 0 {
		t.Fatalf("unknown profile executed backend %d times", backend.callCount())
	}
	if !strings.Contains(stderr, "selected profile") {
		t.Fatalf("unknown profile stderr = %q", stderr)
	}
}

func TestInjectedConfigProfileAppliesSelectionAndExplicitPrecedence(t *testing.T) {
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	profile := provider.ReviewProfile{
		Provider: "deepseek",
		Model:    "deepseek/deepseek-flash",
		Effort:   "high",
	}
	resolved, err := provider.ResolveProfile(reg, profile)
	if err != nil {
		t.Fatal(err)
	}
	opts := isolatedOptions(t, "DEEPSEEK_API_KEY=test-key")
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend, "deepseek": backend}
	opts.Config = &provider.Config{
		Registry: reg,
		Settings: provider.Settings{
			Provider: "commandcode",
			Model:    "commandcode/deepseek/deepseek-v4.1-flash",
		},
		Profiles:         map[string]provider.ReviewProfile{"security": profile},
		ResolvedProfiles: map[string]provider.ResolvedProfile{"security": resolved},
	}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "security", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("injected config review --profile = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(captured))
	}
	if got := captured[0].Model; got.Provider != "deepseek" || got.ID != "deepseek/deepseek-flash" || got.Effort != "high" {
		t.Fatalf("injected config profile model = %+v", got)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "security",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--format", "json")
	if code != ExitSuccess {
		t.Fatalf("injected config explicit override = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls after explicit override = %d, want 2", len(captured))
	}
	if got := captured[1].Model; got.Provider != "commandcode" || got.ID != "commandcode/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("injected config explicit model = %+v", got)
	}

	code, _, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "missing", "--format", "json")
	if code != ExitInvalid || !strings.Contains(stderr, "selected profile") || backend.callCount() != 2 {
		t.Fatalf("injected config unknown profile = %d stderr=%q calls=%d", code, stderr, backend.callCount())
	}
}

func TestConfigShowRoutingRespectsTopLevelProviderOverride(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "profile": "security",
	  "provider": "commandcode",
	  "model": "commandcode/deepseek/deepseek-v4.1-flash",
	  "profiles": {
	    "security": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "fallbackList": [
	        { "provider": "openrouter", "model": "openrouter/deepseek/deepseek-v4.1-flash" }
	      ]
	    }
	  }
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	code, stdout, stderr := runCLIWithOptions(t, opts, "config", "show", "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("config show = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var view struct {
		Routing []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Source   string `json:"source"`
		} `json:"routing"`
	}
	if err := json.Unmarshal([]byte(stdout), &view); err != nil {
		t.Fatalf("config show JSON: %v\n%s", err, stdout)
	}
	if len(view.Routing) != 1 || view.Routing[0].Provider != "commandcode" ||
		view.Routing[0].Model != "commandcode/deepseek/deepseek-v4.1-flash" ||
		view.Routing[0].Source != "primary" {
		t.Fatalf("config show override routing = %+v", view.Routing)
	}
}

func TestInjectedConfigWithoutRegistryUsesDefaultRegistry(t *testing.T) {
	opts := isolatedOptions(t, "DEEPSEEK_API_KEY=test-key")
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{
		"commandcode": backend,
		"deepseek":    backend,
	}
	opts.Config = &provider.Config{
		Settings: provider.Settings{
			Provider: "commandcode",
			Model:    "commandcode/deepseek/deepseek-v4.1-flash",
		},
		Profiles: map[string]provider.ReviewProfile{
			"security": {
				Provider: "deepseek",
				Model:    "deepseek/deepseek-flash",
				Effort:   "high",
			},
		},
	}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("injected config nil registry = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "security", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("injected config nil registry --profile = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured := backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	if got := captured[1].Model; got.Provider != "deepseek" || got.ID != "deepseek/deepseek-flash" || got.Effort != "high" {
		t.Fatalf("profile model = %+v", got)
	}
}
