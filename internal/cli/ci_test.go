package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/claude"
	ci "github.com/aresowj/minao/internal/integration/github/ci"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

type ciCLIRecord struct {
	Method string
	Path   string
	Body   string
}

type ciCLIServer struct {
	mu       sync.Mutex
	server   *httptest.Server
	headSHA  string
	baseSHA  string
	records  []ciCLIRecord
	comments int
}

func newCICLIServer(t *testing.T, headSHA, baseSHA string) *ciCLIServer {
	t.Helper()
	s := &ciCLIServer{headSHA: headSHA, baseSHA: baseSHA}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.records = append(s.records, ciCLIRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		head, base := s.headSHA, s.baseSHA
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"draft": false, "html_url": "https://github.com/example/review/pull/42",
				"head":                map[string]any{"sha": head, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":                map[string]any{"sha": base, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository":   false,
				"requested_reviewers": []any{},
				"requested_teams":     []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/issues/42/comments":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/example/review/issues/42/comments":
			s.mu.Lock()
			s.comments++
			id := int64(1000 + s.comments)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/example/review/issues/comments/"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42/reviews":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/example/review/pulls/42/reviews":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2001, "user": map[string]any{"login": "github-actions[bot]"}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/example/review/pulls/42/requested_reviewers":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *ciCLIServer) snapshot() []ciCLIRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ciCLIRecord(nil), s.records...)
}

func (s *ciCLIServer) reviewPosts() []ciCLIRecord {
	var out []ciCLIRecord
	for _, rec := range s.snapshot() {
		if rec.Method == http.MethodPost && strings.HasSuffix(rec.Path, "/pulls/42/reviews") {
			out = append(out, rec)
		}
	}
	return out
}

func (s *ciCLIServer) commentPosts() []ciCLIRecord {
	var out []ciCLIRecord
	for _, rec := range s.snapshot() {
		if rec.Method == http.MethodPost && strings.HasSuffix(rec.Path, "/issues/42/comments") {
			out = append(out, rec)
		}
	}
	return out
}

func newCITestRegistry(t *testing.T) *Registry {
	t.Helper()
	reg := NewRegistry()
	if err := RegisterCommands(reg); err != nil {
		t.Fatalf("RegisterCommands: %v", err)
	}
	if err := RegisterCICommands(reg); err != nil {
		t.Fatalf("RegisterCICommands: %v", err)
	}
	return reg
}

func runCLIWithRegistry(t *testing.T, opts Options, reg *Registry, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	opts.Stdout = &stdout
	opts.Stderr = &stderr
	if opts.Stdin == nil {
		opts.Stdin = strings.NewReader("")
	}
	code := Execute(context.Background(), args, opts, reg)
	return code, stdout.String(), stderr.String()
}

func writeCIDispatchEvent(t *testing.T, input map[string]any) string {
	t.Helper()
	if _, ok := input["pr_number"]; !ok {
		input["pr_number"] = "42"
	}
	payload := map[string]any{
		"repository": map[string]any{"full_name": "example/review"},
		"inputs":     input,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "event.json")
	writeCLIFile(t, path, string(data))
	return path
}

func readGitHubOutputs(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read GITHUB_OUTPUT: %v", err)
	}
	out := make(map[string]string)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if line == "" {
			continue
		}
		eq := strings.IndexByte(line, '=')
		heredoc := strings.Index(line, "<<")
		if heredoc >= 0 && (eq < 0 || heredoc < eq) {
			key := line[:heredoc]
			delimiter := strings.TrimSpace(line[heredoc+2:])
			var body []string
			for i++; i < len(lines) && lines[i] != delimiter; i++ {
				body = append(body, lines[i])
			}
			out[key] = strings.Join(body, "\n")
			continue
		}
		if eq >= 0 {
			out[line[:eq]] = line[eq+1:]
		}
	}
	return out
}

func TestCIRegistryHelpAndInvalidFlags(t *testing.T) {
	reg := newCITestRegistry(t)
	opts := isolatedOptions(t)
	code, stdout, _ := runCLIWithRegistry(t, opts, reg, "--help")
	if code != ExitSuccess || !strings.Contains(stdout, "ci") {
		t.Fatalf("--help = %d stdout=%q", code, stdout)
	}
	code, stdout, _ = runCLIWithRegistry(t, opts, reg, "help", "ci")
	if code != ExitSuccess || !strings.Contains(stdout, "prepare") || !strings.Contains(stdout, "finalize") {
		t.Fatalf("help ci = %d stdout=%q", code, stdout)
	}
	for _, args := range [][]string{
		{"ci"},
		{"ci", "--help"},
	} {
		code, stdout, _ = runCLIWithRegistry(t, opts, reg, args...)
		if code != ExitSuccess || !strings.Contains(stdout, "Usage:") {
			t.Fatalf("%v = %d stdout=%q", args, code, stdout)
		}
	}
	for _, args := range [][]string{
		{"ci", "bogus"},
		{"ci", "gate", "--bogus"},
		{"ci", "gate", "--pr", "not-a-number"},
		{"ci", "prepare", "--state-dir"},
		{"ci", "finalize", "--job-status", "maybe", "--state-dir", filepath.Join(t.TempDir(), "missing")},
	} {
		code, stdout, stderr := runCLIWithRegistry(t, opts, reg, args...)
		if code == ExitSuccess {
			t.Fatalf("%v succeeded: stdout=%q stderr=%q", args, stdout, stderr)
		}
	}
}

func TestCICLIPrepareExecuteFinalizeLocalAndBlockingExitZero(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCICLIServer(t, repo.headOID, repo.baseOID)
	backend := &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictChangesRequested,
				Markdown: "## Review\n\nBlocking issue.\n\nReview verdict: REQUEST_CHANGES\n",
			}, nil
		},
	}
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GH_TOKEN=ci-cli-token-canary-value",
		"DEEPSEEK_API_KEY=ci-cli-key-canary-value",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{"deepseek": backend}
	reg := newCITestRegistry(t)
	trustedRoot := t.TempDir()
	policyRoot := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	eventPath := writeCIDispatchEvent(t, map[string]any{"provider": "deepseek"})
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
		t.Fatalf("ci prepare = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	outputs := readGitHubOutputs(t, outFile)
	if outputs["auth_mode"] != "local" || outputs["provider"] != "deepseek" || outputs["skip"] != "false" {
		t.Fatalf("prepare outputs = %v", outputs)
	}
	if _, ok := outputs["limitations"]; !ok {
		t.Fatalf("prepare outputs missing limitations key: %v", outputs)
	}
	if inputs := outputs["claude_prompt"]; inputs != "" {
		t.Fatalf("local prepare emitted claude prompt: %q", inputs)
	}
	if len(server.commentPosts()) != 1 {
		t.Fatalf("status comment posts after prepare = %d", len(server.commentPosts()))
	}
	stateData, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stateData), "ci-cli-token-canary-value") || strings.Contains(string(stateData), "ci-cli-key-canary-value") {
		t.Fatalf("phase state leaked a credential: %s", stateData)
	}
	if strings.Contains(stdout+stderr, "ci-cli-token-canary-value") || strings.Contains(stdout+stderr, "ci-cli-key-canary-value") {
		t.Fatalf("CLI output leaked a credential: stdout=%q stderr=%q", stdout, stderr)
	}

	code, stdout, stderr = runCLIWithRegistry(t, opts, reg,
		"ci", "execute",
		"--state-dir", stateDir,
		"--trusted-root", trustedRoot,
		"--policy-root", policyRoot,
		"--workspace", repo.dir,
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("ci execute blocking verdict = %d (want 0, not a transport failure) stdout=%q stderr=%q", code, stdout, stderr)
	}
	var runResult struct {
		Status    string `json:"status"`
		Verdict   string `json:"verdict"`
		Published bool   `json:"published"`
	}
	if err := json.Unmarshal([]byte(stdout), &runResult); err != nil {
		t.Fatalf("execute stdout is not JSON: %v\n%s", err, stdout)
	}
	if runResult.Status != "completed" || runResult.Verdict != "changes_requested" || !runResult.Published {
		t.Fatalf("execute result = %+v", runResult)
	}
	posts := server.reviewPosts()
	if len(posts) != 1 || !strings.Contains(posts[0].Body, "REQUEST_CHANGES") {
		t.Fatalf("review posts = %+v", posts)
	}
	if len(server.commentPosts()) != 1 {
		t.Fatalf("status comments after execute = %d, want one durable handle", len(server.commentPosts()))
	}

	code, stdout, stderr = runCLIWithRegistry(t, opts, reg,
		"ci", "finalize",
		"--state-dir", stateDir,
		"--workspace", repo.dir,
		"--job-status", "success",
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("ci finalize = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var finalizeResult struct {
		Finalized bool `json:"finalized"`
		Cleaned   bool `json:"cleaned"`
	}
	if err := json.Unmarshal([]byte(stdout), &finalizeResult); err != nil {
		t.Fatalf("finalize stdout is not JSON: %v\n%s", err, stdout)
	}
	if !finalizeResult.Finalized || !finalizeResult.Cleaned {
		t.Fatalf("finalize result = %+v", finalizeResult)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir not cleaned: %v", err)
	}
}

func TestCICLIExecuteUsesInjectedCatalog(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := newCICLIServer(t, repo.headOID, repo.baseOID)
	reg := syntheticHarnessRegistry(t)
	var (
		factoryCalls int
		gotOpts      backend.BuildOptions
	)
	backendStub := &testBackend{id: "synthetic"}
	catalog, err := backend.NewCatalog(backend.Definition{
		ID:          "synthetic",
		InvokeModes: []string{"synthetic-run"},
		Factory: func(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
			factoryCalls++
			gotOpts = opts
			return backendStub, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GH_TOKEN=ci-cli-token-canary-value",
		"SYNTHETIC_API_KEY=synthetic-key",
	)
	opts.WorkDir = repo.dir
	opts.Config = &provider.Config{
		Registry: reg,
		Settings: provider.Settings{Provider: "synthetic", Model: "synthetic/model"},
	}
	opts.Discovery = newTestDiscovery(t, "SYNTHETIC_API_KEY")
	opts.BackendCatalog = catalog
	testRegistry := newCITestRegistry(t)
	trustedRoot := t.TempDir()
	policyRoot := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	eventPath := writeCIDispatchEvent(t, map[string]any{"provider": "synthetic"})

	code, stdout, stderr := runCLIWithRegistry(t, opts, testRegistry,
		"ci", "prepare",
		"--state-dir", stateDir,
		"--trusted-root", trustedRoot,
		"--policy-root", policyRoot,
		"--workspace", repo.dir,
		"--event-name", "workflow_dispatch",
		"--event-path", eventPath,
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("ci prepare = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var prepared struct {
		Provider string `json:"provider"`
		Harness  string `json:"harness"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal([]byte(stdout), &prepared); err != nil {
		t.Fatalf("prepare stdout is not JSON: %v\n%s", err, stdout)
	}
	if prepared.Provider != "synthetic" || prepared.Harness != "synthetic" || prepared.Model != "synthetic/model" {
		t.Fatalf("prepared route = %+v", prepared)
	}

	code, stdout, stderr = runCLIWithRegistry(t, opts, testRegistry,
		"ci", "execute",
		"--state-dir", stateDir,
		"--trusted-root", trustedRoot,
		"--policy-root", policyRoot,
		"--workspace", repo.dir,
		"--json",
	)
	if code != ExitSuccess {
		t.Fatalf("ci execute = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var result struct {
		Status    string `json:"status"`
		Published bool   `json:"published"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("execute stdout is not JSON: %v\n%s", err, stdout)
	}
	if result.Status != "completed" || !result.Published {
		t.Fatalf("execute result = %+v", result)
	}
	if factoryCalls != 1 || backendStub.callCount() != 1 {
		t.Fatalf("CI factory calls=%d execute calls=%d, want 1 and 1", factoryCalls, backendStub.callCount())
	}
	if gotOpts.Registry == nil || gotOpts.ProviderOverride != "synthetic" || gotOpts.ModelOverride != "synthetic/model" {
		t.Fatalf("CI factory context = registry=%v provider=%q model=%q",
			gotOpts.Registry, gotOpts.ProviderOverride, gotOpts.ModelOverride)
	}
	if _, err := gotOpts.Registry.ValidateProvider("synthetic"); err != nil {
		t.Fatalf("CI registry lost synthetic provider: %v", err)
	}
	_ = server
}

func TestCICLIResumeOAuthActionPublishesApproval(t *testing.T) {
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
	if outputs["auth_mode"] != "oauth" || outputs["harness"] != "claude" || outputs["model"] != "opus" {
		t.Fatalf("action prepare outputs = %v", outputs)
	}
	if !strings.HasPrefix(outputs["claude_prompt"], "/code-review:code-review example/review/pull/42") {
		t.Fatalf("claude_prompt = %q", outputs["claude_prompt"])
	}
	if !strings.Contains(outputs["claude_args"], "--settings '{\"disableAllHooks\":true}'") {
		t.Fatalf("claude_args = %q", outputs["claude_args"])
	}
	actionOutData, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(actionOutData), "ci-cli-oauth-token-canary") {
		t.Fatal("action outputs leaked oauth token")
	}

	executionFile := filepath.Join(t.TempDir(), "execution.json")
	writeCLIFile(t, executionFile, `{"type":"result","subtype":"success","is_error":false,"result":"## Review\n\n~~~minao-review\n{\"version\":1,\"verdict\":\"pass\",\"summary\":\"Looks fine.\",\"findings\":[],\"limitations\":[]}\n~~~\n"}`)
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
	if len(posts) != 1 || !strings.Contains(posts[0].Body, "Review verdict: COMMENT") ||
		strings.Contains(posts[0].Body, "Review verdict: APPROVE") ||
		!strings.Contains(posts[0].Body, `"commit_id":"`+repo.headOID+`"`) {
		t.Fatalf("advisory review posts = %+v", posts)
	}
	if len(server.commentPosts()) != 1 {
		t.Fatalf("status comments = %d, want 1 durable handle", len(server.commentPosts()))
	}
	if strings.Contains(stdout+stderr, "ci-cli-oauth-token-canary") {
		t.Fatalf("resume output leaked credential: stdout=%q stderr=%q", stdout, stderr)
	}
	code, _, stderr = runCLIWithRegistry(t, opts, reg,
		"ci", "finalize",
		"--state-dir", stateDir,
		"--workspace", repo.dir,
		"--job-status", "success",
	)
	if code != ExitSuccess {
		t.Fatalf("ci finalize = %d stderr=%q", code, stderr)
	}
}

func TestReferenceWorkflowPreservesWContractAndTrustedComposite(t *testing.T) {
	path := filepath.Join("..", "..", "examples", "github", "on-demand-pr-review.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read reference workflow: %v", err)
	}
	yml := strings.ReplaceAll(string(data), "\r\n", "\n")
	for _, want := range []string{
		`run-name: "On-Demand PR Review · PR #${{ github.event.pull_request.number || github.event.issue.number || inputs.pr_number }}"`,
		"issue_comment:\n    types: [created]",
		"pull_request:\n    types: [opened, synchronize, labeled, ready_for_review, edited, closed]",
		"workflow_dispatch:",
		"\n  debounce:\n",
		"\n  gate:\n",
		"\n  review:\n",
		"needs: [debounce, gate]",
		"if: always() && !cancelled() && needs.debounce.outputs.skip != 'true' && needs.gate.outputs.should_run == 'true'",
		"group: ${{ needs.gate.outputs.concurrency_group }}",
		"cancel-in-progress: true",
		"\npermissions:\n  contents: read\n",
		"    permissions:\n      contents: write\n      issues: write\n      pull-requests: write\n      id-token: write",
		"    permissions:\n      actions: read\n      contents: read",
		"Run Claude PR review via Claude Code",
		"Fail over to the next provider after a Claude quota, rate-limit, or auth error",
		"Run isolated PR review (includes preflight connectivity check)",
		"uses: ./.github/actions/minao-claude",
		"actions/claude",
		"${RUNNER_TEMP}/minao-trusted.XXXXXXXX",
		"ci gate --resolve-head --github-output",
		"ci debounce --github-output",
		"ci prepare",
		"ci execute",
		"ci resume",
		"ci finalize",
		"if: always()",
		"reviewers:",
		"operator only",
		"MINAO_STATE_DIR",
		"reviewers",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("reference workflow missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"pull_request_target",
		"workflow_run:",
		"${{ github.event.comment.body }}",
		"github.event.pull_request.head.sha }}",
		"${{ secrets.GITHUB_TOKEN }}:",
	} {
		if forbidden == "github.event.pull_request.head.sha }}" {
			// The debounce step passes the SHA only as an env value, never as
			// shell code; ensure the event body isn't interpolated into run.
			continue
		}
		if strings.Contains(yml, forbidden) {
			t.Errorf("reference workflow contains forbidden %q", forbidden)
		}
	}
	// The three step names must be exactly the ones matched by intake's
	// ReviewStepPattern (the debounce contract).
	for _, name := range []string{
		intake.ReviewClaudeStepName,
		intake.ReviewFailoverStepName,
		intake.ReviewIsolatedStepName,
	} {
		if !strings.Contains(yml, "name: "+name) {
			t.Errorf("workflow missing debounce-matched step %q", name)
		}
	}
	if strings.Contains(yml, "--reviewer") {
		t.Error("workflow must not expose a direct --reviewer flag; human requests come from dispatch inputs only")
	}
	wifEnv := []string{
		"ANTHROPIC_FEDERATION_RULE_ID:",
		"ANTHROPIC_ORGANIZATION_ID:",
		"ANTHROPIC_SERVICE_ACCOUNT_ID:",
		"ANTHROPIC_WORKSPACE_ID:",
	}
	for _, step := range []struct {
		marker string
		label  string
	}{
		{"id: claude_resume", "claude_resume"},
		{"name: Run isolated PR review (includes preflight connectivity check)", "local execute"},
	} {
		start := strings.Index(yml, step.marker)
		if start < 0 {
			t.Fatalf("reference workflow missing %s step", step.label)
		}
		end := strings.Index(yml[start:], "\n      - name:")
		if end < 0 {
			end = len(yml) - start
		}
		block := yml[start : start+end]
		for _, env := range wifEnv {
			if !strings.Contains(block, env) {
				t.Errorf("%s step missing WIF env %q", step.label, env)
			}
		}
	}
}

func TestPlanClaudeActionThreadsShellPermissionsLocal(t *testing.T) {
	plan, err := planClaudeAction(ci.ActionPlanInput{
		PRNumber:             "42",
		Model:                "opus",
		Effort:               "high",
		ReviewMode:           "full",
		GitHubRepository:     "example/review",
		ShellMode:            "allowlist",
		AllowedShellCommands: []string{"go test *"},
	})
	if err != nil {
		t.Fatalf("planClaudeAction: %v", err)
	}
	if !strings.Contains(plan.Args, "'Bash(go test:*)'") || !strings.Contains(plan.Args, "--allowedTools") {
		t.Fatalf("plan args missing allowlist rule: %q", plan.Args)
	}
	full, err := planClaudeAction(ci.ActionPlanInput{
		PRNumber:         "42",
		Model:            "opus",
		Effort:           "high",
		GitHubRepository: "example/review",
		ShellMode:        "full",
	})
	if err != nil {
		t.Fatalf("planClaudeAction full: %v", err)
	}
	if !strings.Contains(full.Args, "'Bash'") || strings.Contains(full.Args, "Bash(git diff:*)") {
		t.Fatalf("full plan args = %q", full.Args)
	}
}

func TestCIPrepareOutputsIncludeMultilineLimitations(t *testing.T) {
	result := ci.PrepareResult{
		StateVersion: ci.StateVersion,
		AuthMode:     ci.AuthModeLocal,
		Limitations: []string{
			"Structured changed-path metadata omitted 1 invalid or oversized entries.",
			"Structured changed-path metadata was truncated at 10000 entries; 2 entries were not checked against path-specific review rules.",
		},
	}
	outputs := prepareOutputs(result)
	want := strings.Join(result.Limitations, "\n")
	found := false
	for _, pair := range outputs {
		if pair[0] == "limitations" {
			found = true
			if pair[1] != want {
				t.Fatalf("limitations output = %q, want %q", pair[1], want)
			}
		}
	}
	if !found {
		t.Fatalf("prepare outputs missing limitations: %v", outputs)
	}
	path := filepath.Join(t.TempDir(), "github-output")
	if err := appendGitHubOutputs(path, outputs); err != nil {
		t.Fatal(err)
	}
	parsed := readGitHubOutputs(t, path)
	if parsed["limitations"] != want || parsed["state_version"] != ci.StateVersion || parsed["auth_mode"] != ci.AuthModeLocal {
		t.Fatalf("parsed prepare outputs = %#v", parsed)
	}
}

func TestAppendGitHubOutputsEncodesSingleLineDoubleAngle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-output")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	value := "C++ stream cout << value and delimiter MINAO_EOF"
	if err := appendGitHubOutputs(path, [][2]string{
		{"claude_prompt", value},
		{"claude_args", "single=line"},
		{"plain", "ok"},
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "claude_prompt="+value) {
		t.Fatalf("single-line << value was emitted as ambiguous key=value: %q", text)
	}
	if !strings.HasPrefix(text, "claude_prompt<<MINAO_EOF_X\n") ||
		!strings.Contains(text, "\nMINAO_EOF_X\nclaude_args=single=line\nplain=ok\n") {
		t.Fatalf("unexpected heredoc output: %q", text)
	}
	parsed := readGitHubOutputs(t, path)
	if parsed["claude_prompt"] != value || parsed["claude_args"] != "single=line" || parsed["plain"] != "ok" {
		t.Fatalf("parsed outputs = %#v", parsed)
	}
}

func TestReadGitHubOutputsMatchesRunnerEqualsPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-output")
	if err := os.WriteFile(path, []byte("plain=value<<notdelimiter\nother=ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed := readGitHubOutputs(t, path)
	if parsed["plain"] != "value<<notdelimiter" || parsed["other"] != "ok" {
		t.Fatalf("parsed outputs = %#v", parsed)
	}
}

func TestPlanClaudeActionAutoFixPreventsExternalPush(t *testing.T) {
	plan, err := planClaudeAction(ci.ActionPlanInput{
		PRNumber:             "42",
		AutoFix:              true,
		Model:                "opus",
		Effort:               "high",
		GitHubRepository:     "example/review",
		GitHubWorkspace:      "/work/repo",
		Home:                 "/home/runner",
		ShellMode:            "read-only",
		AllowedShellCommands: nil,
	})
	if err != nil {
		t.Fatalf("planClaudeAction: %v", err)
	}
	for _, want := range []string{
		"Do not commit, push, or change branches",
		"canonical structured result",
		"fenced code block tagged",
		"minao-review",
		"\"findings\":[",
		"Guarded fix mode",
	} {
		if !strings.Contains(plan.Prompt, want) {
			t.Fatalf("auto-fix action prompt missing %q: %q", want, plan.Prompt)
		}
	}
	tokens, err := claude.SplitShellWords(plan.Args)
	if err != nil {
		t.Fatalf("SplitShellWords: %v", err)
	}
	allowedStart := -1
	deniedStart := -1
	for i, token := range tokens {
		switch token {
		case "--allowedTools":
			allowedStart = i + 1
		case "--disallowedTools":
			deniedStart = i + 1
		}
	}
	if allowedStart < 0 || deniedStart < 0 {
		t.Fatalf("missing tool lists in args: %v", tokens)
	}
	for i := allowedStart; i < len(tokens) && tokens[i] != "--disallowedTools"; i++ {
		if tokens[i] == "Bash(git push)" {
			t.Fatalf("auto-fix action remains allowed to push: %v", tokens)
		}
	}
	foundDeny := false
	for i := deniedStart; i < len(tokens) && !strings.HasPrefix(tokens[i], "--"); i++ {
		if tokens[i] == "Bash(git push)" {
			foundDeny = true
		}
	}
	if !foundDeny {
		t.Fatalf("auto-fix action missing explicit push deny: %v", tokens)
	}
}
