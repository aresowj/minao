package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func cliVerificationResponse(context context.Context, request review.ExecutionRequest, observer review.Observer, mainFinding review.Finding) (review.ExecutionResult, error) {
	if strings.Contains(request.Instructions, "## Independent Verification Task") {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "Refuted.",
			Limitations:    []string{"Refuted candidate 1: focused test covers the path"},
		}, nil
	}
	return review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictComment,
		Summary:        "Finding.",
		Findings:       []review.Finding{mainFinding},
	}, nil
}

func TestCLIVerifyFindingsFlagAndCallCounts(t *testing.T) {
	inputPath := filepath.Join(t.TempDir(), "sample.go")
	inputBody := "package sample\n\nfunc Value() int { return 1 }\n"
	writeCLIFile(t, inputPath, inputBody)
	finding := review.Finding{
		Severity:    review.SeverityMedium,
		Location:    review.Location{Path: filepath.ToSlash(inputPath), StartLine: 1, EndLine: 1},
		Description: "nil map write",
	}
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	backend.execute = func(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
		return cliVerificationResponse(ctx, request, observer, finding)
	}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("default review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 1 {
		t.Fatalf("default calls = %d, want 1", backend.callCount())
	}
	if result := parseReviewJSON(t, stdout); len(result.Findings) != 1 {
		t.Fatalf("default result findings = %+v", result.Findings)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--verify-findings", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("verify review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 3 {
		t.Fatalf("calls after --verify-findings = %d, want 3", backend.callCount())
	}
	result := parseReviewJSON(t, stdout)
	if len(result.Findings) != 0 || len(result.Attempts) != 2 {
		t.Fatalf("verified result = %+v", result)
	}
	captured := backend.captured()
	if !strings.Contains(captured[2].Instructions, "## Independent Verification Task") ||
		!strings.Contains(captured[2].Instructions, "Refuted candidate <n>") {
		t.Fatalf("verification prompt missing instructions")
	}

	// Config opt-in and explicit CLI disable both work with trusted
	// precedence; dry-run preview reports the effective opt-in without a call.
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "provider": "commandcode",
	  "model": "commandcode/deepseek/deepseek-v4.1-flash",
	  "verifyFindings": true
	}`)
	configOpts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	configOpts.Discovery = allAuthDiscovery(t)
	cfgBackend := &testBackend{id: "opencode"}
	cfgBackend.execute = func(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
		return cliVerificationResponse(ctx, request, observer, finding)
	}
	configOpts.Backends = map[string]review.Backend{"commandcode": cfgBackend}

	code, stdout, stderr = runCLIWithOptions(t, configOpts, "review", inputPath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("config verify review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if cfgBackend.callCount() != 2 {
		t.Fatalf("config verify calls = %d, want 2", cfgBackend.callCount())
	}
	code, stdout, stderr = runCLIWithOptions(t, configOpts, "review", inputPath, "--verify-findings=false", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("config disable review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if cfgBackend.callCount() != 3 {
		t.Fatalf("calls after --verify-findings=false = %d, want 3", cfgBackend.callCount())
	}
	code, stdout, _ = runCLIWithOptions(t, configOpts, "review", inputPath, "--dry-run", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("dry-run verify = %d", code)
	}
	if !strings.Contains(stdout, `"verify_findings": true`) {
		t.Fatalf("preview missing verify_findings: %s", stdout)
	}
	if cfgBackend.callCount() != 3 {
		t.Fatalf("dry-run executed backend: calls=%d", cfgBackend.callCount())
	}
}

func TestCLIV1ConfigRejectsVerifyFindings(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 1,
	  "provider": "commandcode",
	  "model": "commandcode/deepseek/deepseek-v4.1-flash",
	  "verifyFindings": true
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
	if code != ExitInvalid || !strings.Contains(stderr, "verifyFindings requires config version 2") {
		t.Fatalf("v1 verifyFindings = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend ran after invalid v1 config: calls=%d", backend.callCount())
	}
}
