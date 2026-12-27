package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

func cliVerificationEnvelope(verdict string, summary string, findings ...review.Finding) review.ExecutionResult {
	data, err := json.Marshal(output.Envelope{
		Verdict:  verdict,
		Summary:  summary,
		Findings: findings,
	})
	if err != nil {
		panic(err)
	}
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: "```minao-review\n" + string(data) + "\n```",
	}
}

func cliVerificationFinding(path string) review.Finding {
	return review.Finding{
		Severity:           review.SeverityHigh,
		Location:           review.Location{Path: path, StartLine: 1, EndLine: 1},
		Description:        "widget value is off by one",
		Evidence:           "line 1 returns the unadjusted value",
		Impact:             "callers receive the wrong count",
		Confidence:         review.ConfidenceHigh,
		Remediation:        "return Value() + 1",
		VerificationStatus: review.VerificationStatusCandidate,
	}
}

func TestCLIVerificationModeFlagAndTrustedProfileSelection(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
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
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir, "DEEPSEEK_API_KEY=test-key")
	opts.Discovery = allAuthDiscovery(t)
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n\nfunc Value() int { return 1 }\n")
	finding := cliVerificationFinding(filepath.ToSlash(inputPath))
	verified := finding
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "independent verifier confirmed line 1"

	backend := &testBackend{id: "opencode", execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		if strings.Contains(request.Instructions, "## Finding Verification Task") {
			return cliVerificationEnvelope("comment", "Verified.", verified), nil
		}
		return cliVerificationEnvelope("comment", "Candidate.", finding), nil
	}}
	opts.Backends = map[string]review.Backend{"deepseek": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "verified", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review profile verification mode = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.VerificationMode != review.VerificationModeStandard {
		t.Fatalf("verification mode = %q", result.VerificationMode)
	}
	if len(result.Findings) != 1 || result.Findings[0].VerificationStatus != review.VerificationStatusVerified {
		t.Fatalf("findings = %+v", result.Findings)
	}
	captured := backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	if !strings.Contains(captured[0].Instructions, "Finding Verification Mode: standard") {
		t.Fatalf("primary prompt missing standard guidance: %q", captured[0].Instructions)
	}
	if !strings.Contains(captured[1].Instructions, "## Finding Verification Task") {
		t.Fatalf("verifier prompt missing task guidance: %q", captured[1].Instructions)
	}

	// An explicit trusted --mode overrides the selected profile without
	// changing provider/model selection.
	fastBackend := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return cliVerificationEnvelope("pass", "Clean."), nil
	}}
	opts.Backends = map[string]review.Backend{"deepseek": fastBackend}
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--profile", "verified", "--mode", "fast", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --mode fast = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.VerificationMode != review.VerificationModeFast || result.Verdict != review.VerdictPass {
		t.Fatalf("fast result = %+v", result)
	}
	if fastBackend.callCount() != 1 {
		t.Fatalf("fast calls = %d, want 1", fastBackend.callCount())
	}

	// Invalid modes fail before any backend call.
	invalidBackend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"deepseek": invalidBackend}
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--mode", "bogus", "--format", "json")
	if code != ExitInvalid || invalidBackend.callCount() != 0 || stdout != "" || stderr == "" {
		t.Fatalf("invalid mode = code %d calls %d stdout=%q stderr=%q", code, invalidBackend.callCount(), stdout, stderr)
	}
}

func TestCLIVerificationModeTopLevelConfigDryRunAndDefaultCompatibility(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "provider": "deepseek",
	  "model": "deepseek/deepseek-flash",
	  "verificationMode": "fast"
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir, "DEEPSEEK_API_KEY=test-key")
	opts.Discovery = allAuthDiscovery(t)
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n\nfunc Value() int { return 1 }\n")
	backend := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return cliVerificationEnvelope("pass", "Clean."), nil
	}}
	opts.Backends = map[string]review.Backend{"deepseek": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--dry-run", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var preview struct {
		VerificationMode string `json:"verification_mode"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("preview JSON: %v\n%s", err, stdout)
	}
	if preview.VerificationMode != "fast" || backend.callCount() != 0 {
		t.Fatalf("preview mode=%q calls=%d", preview.VerificationMode, backend.callCount())
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review top-level mode = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.VerificationMode != review.VerificationModeFast || result.Verdict != review.VerdictPass {
		t.Fatalf("result = %+v", result)
	}
	if backend.callCount() != 1 || !strings.Contains(backend.captured()[0].Instructions, "Finding Verification Mode: fast") {
		t.Fatalf("calls=%d instructions=%q", backend.callCount(), backend.captured()[0].Instructions)
	}

	// No mode anywhere keeps the legacy single review with legacy guidance.
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "provider": "deepseek",
	  "model": "deepseek/deepseek-flash"
	}`)
	legacyBackend := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Review verdict: APPROVE\n"}, nil
	}}
	opts.Backends = map[string]review.Backend{"deepseek": legacyBackend}
	code, stdout, stderr = runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("legacy review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.VerificationMode != "" || result.Verdict != review.VerdictPass {
		t.Fatalf("legacy result = %+v", result)
	}
	if legacyBackend.callCount() != 1 || strings.Contains(legacyBackend.captured()[0].Instructions, "Finding Verification Mode") {
		t.Fatalf("legacy calls=%d instructions=%q", legacyBackend.callCount(), legacyBackend.captured()[0].Instructions)
	}
}
