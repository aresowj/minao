package cli

import (
	"context"
	"encoding/json"
	"os"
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

func TestCLICIActionResumeVerificationModeStructuredEnvelopeApproves(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCICLIServer(t, repo.headOID, repo.baseOID)
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GH_TOKEN=ci-cli-oauth-canary",
		"CLAUDE_CODE_OAUTH_TOKEN=ci-cli-oauth-token-canary",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	reg := newCITestRegistry(t)
	trustedRoot := t.TempDir()
	writeCLIFile(t, filepath.Join(trustedRoot, "actions", "claude", "action.yml"), "name: bundled\n")
	policyRoot := t.TempDir()
	writeCLIFile(t, filepath.Join(policyRoot, ".minao", "config.json"), `{
	  "version": 2,
	  "verificationMode": "fast"
	}`)
	stateDir := filepath.Join(t.TempDir(), "state")
	eventPath := writeCIDispatchEvent(t, map[string]any{"provider": "anthropic"})
	outFile := filepath.Join(t.TempDir(), "github-output")

	code, stdout, stderr := runCLIWithRegistry(t, opts, reg,
		"ci", "prepare",
		"--state-dir", stateDir,
		"--trusted-root", trustedRoot,
		"--policy-root", policyRoot,
		"--workspace", repo.dir,
		"--event-name", "workflow_dispatch",
		"--event-path", eventPath,
		"--github-output="+outFile,
	)
	if code != ExitSuccess {
		t.Fatalf("ci prepare action = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	outputs := readGitHubOutputs(t, outFile)
	if outputs["auth_mode"] != "oauth" || outputs["harness"] != "claude" {
		t.Fatalf("action prepare outputs = %v", outputs)
	}
	actionOutputs, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(actionOutputs), "Finding Verification Mode: fast") ||
		!strings.Contains(string(actionOutputs), "minao-review") {
		t.Fatalf("action prompt missing verification guidance: %q", actionOutputs)
	}

	envelope, err := json.Marshal(map[string]any{"verdict": "pass", "summary": "Structured clean action review."})
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := json.Marshal([]map[string]any{{
		"type": "result", "subtype": "success", "is_error": false, "result": string(envelope),
	}})
	if err != nil {
		t.Fatal(err)
	}
	executionFile := filepath.Join(t.TempDir(), "execution.json")
	writeCLIFile(t, executionFile, string(transcript))

	code, stdout, stderr = runCLIWithRegistry(t, opts, reg,
		"ci", "resume",
		"--state-dir", stateDir,
		"--trusted-root", trustedRoot,
		"--policy-root", policyRoot,
		"--workspace", repo.dir,
		"--execution-file", executionFile,
		"--action-outcome", "success",
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("ci resume = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var runResult struct {
		Status    string `json:"status"`
		Verdict   string `json:"verdict"`
		Published bool   `json:"published"`
	}
	if err := json.Unmarshal([]byte(stdout), &runResult); err != nil {
		t.Fatalf("resume stdout is not JSON: %v\n%s", err, stdout)
	}
	if runResult.Status != "completed" || runResult.Verdict != "pass" || !runResult.Published {
		t.Fatalf("resume result = %+v", runResult)
	}
	posts := server.reviewPosts()
	if len(posts) != 1 || !strings.Contains(posts[0].Body, "Structured clean action review.") {
		t.Fatalf("review posts = %+v", posts)
	}
	for _, body := range []string{posts[0].Body, stdout, stderr} {
		if strings.Contains(body, "review verdict missing or ambiguous") {
			t.Fatalf("structured action approval included missing-verdict limitation: %q", body)
		}
	}
}
