package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/freshayes/internal/integration/github/ci"
	"github.com/aresowj/freshayes/internal/integration/github/intake"
	"github.com/aresowj/freshayes/internal/integration/github/publish"
	"github.com/aresowj/freshayes/internal/output"
	"github.com/aresowj/freshayes/internal/review"
)

func parityRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate repository root %s: %v", root, err)
	}
	return root
}

func buildFreshayesCLI(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool is unavailable for building the CLI fixture")
	}
	root := parityRepoRoot(t)
	name := "freshayes"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, "./cmd/freshayes")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("build freshayes timed out: %v", ctx.Err())
	}
	if err != nil {
		t.Fatalf("go build freshayes: %v\n%s", err, out)
	}
	return bin
}

func parityCLIEnv(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	env := []string{
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TEMP=" + home,
		"TMP=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"FRESHAYES_CONFIG_DIR=" + filepath.Join(home, "freshayes-config"),
		"FRESHAYES_TRUST_PROJECT_CONFIG=false",
		"GITHUB_REPOSITORY=example/freshayes",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, key := range []string{"PATH", "SYSTEMROOT", "WINDIR", "PATHEXT", "COMSPEC"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func runFreshayesCLI(t *testing.T, bin string, env []string, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader("")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("freshayes %v timed out: %v", args, ctx.Err())
	}
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("freshayes %v failed to start: %v", args, err)
		}
	}
	return code, stdout.String(), stderr.String()
}

func triggerWebhookPayload(tp TriggerPayload) map[string]any {
	payload := map[string]any{
		"action":     tp.Action,
		"repository": map[string]any{"full_name": "example/freshayes"},
		"sender":     map[string]any{"login": tp.Actor},
	}
	switch tp.EventName {
	case "issue_comment":
		issue := map[string]any{"number": tp.PRNumber}
		if tp.IsPR {
			issue["pull_request"] = map[string]any{"url": "https://github.com/example/freshayes/pull/42"}
		}
		payload["issue"] = issue
		login := tp.Actor
		if login == "" {
			login = "octocat"
		}
		payload["comment"] = map[string]any{
			"body":               tp.CommentBody,
			"author_association": tp.CommentAuthorAssociation,
			"user":               map[string]any{"login": login, "type": tp.CommentUserType},
		}
	case "pull_request":
		payload["pull_request"] = map[string]any{
			"number": tp.PRNumber,
			"draft":  tp.Draft,
		}
		if tp.Label != "" {
			payload["label"] = map[string]any{"name": tp.Label}
		}
	case "workflow_dispatch":
		payload["inputs"] = map[string]any{"pr_number": strconv.Itoa(tp.DispatchPR)}
	}
	return payload
}

func TestCLISyntheticProcessGateFixtures(t *testing.T) {
	bin := buildFreshayesCLI(t)
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	env := parityCLIEnv(t)
	for _, ex := range b.Expected.Triggers {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			tp := findTriggerPayload(t, b, ex.TriggerID)
			payload, err := json.Marshal(triggerWebhookPayload(tp))
			if err != nil {
				t.Fatal(err)
			}
			eventPath := filepath.Join(t.TempDir(), "event.json")
			if err := os.WriteFile(eventPath, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := runFreshayesCLI(t, bin, env,
				"ci", "gate",
				"--event-name", tp.EventName,
				"--event-path", eventPath,
				"--run-id", tp.RunID,
				"--json",
			)
			if code != 0 {
				t.Fatalf("ci gate exit = %d stderr=%q stdout=%q", code, stderr, stdout)
			}
			var got ci.GateResult
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("decode gate JSON %q: %v", stdout, err)
			}
			if got.ShouldRun != ex.ShouldRun || got.Trigger != ex.Trigger || got.ConcurrencyGroup != ex.ConcurrencyGroup {
				t.Fatalf("gate = %+v, want should_run=%v trigger=%q group=%q",
					got, ex.ShouldRun, ex.Trigger, ex.ConcurrencyGroup)
			}
			if stderr != "" {
				t.Fatalf("successful synthetic gate wrote stderr: %q", stderr)
			}
		})
	}

	// GitHub output mode must mirror the JSON decision.
	tp := findTriggerPayload(t, b, "evt-pr-opened")
	payload, _ := json.Marshal(triggerWebhookPayload(tp))
	eventPath := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(eventPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(t.TempDir(), "github-output")
	code, stdout, stderr := runFreshayesCLI(t, bin, env,
		"ci", "gate", "--event-name", tp.EventName, "--event-path", eventPath,
		"--run-id", tp.RunID, "--github-output="+outputPath)
	if code != 0 || stdout != "" {
		t.Fatalf("ci gate --github-output exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			outputs[key] = value
		}
	}
	if outputs["should_run"] != "true" || outputs["concurrency_group"] != "pr-review-42" || outputs["trigger"] != "pull_request" {
		t.Fatalf("github outputs = %v", outputs)
	}

	// Invalid and missing inputs fail closed with exit 2 and no stdout.
	badJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badJSON, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing event file", []string{"ci", "gate", "--event-name", "workflow_dispatch", "--event-path", filepath.Join(t.TempDir(), "missing.json"), "--run-id", "999"}},
		{"malformed event", []string{"ci", "gate", "--event-name", "workflow_dispatch", "--event-path", badJSON, "--run-id", "999"}},
		{"unknown flag", []string{"ci", "gate", "--bogus"}},
		{"missing event name", []string{"ci", "gate", "--event-path", badJSON}},
		{"invalid pr", []string{"ci", "gate", "--event-name", "workflow_dispatch", "--event-path", badJSON, "--pr", "nope"}},
		// Legacy S review-event CLI is consumer-only; freshayes rejects the
		// unknown subcommand as an invalid request rather than approving.
		{"legacy review-event absent", []string{"review-event", "--file", badJSON}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runFreshayesCLI(t, bin, env, tc.args...)
			if code != 2 {
				t.Fatalf("%v exit = %d, want 2 (stdout=%q stderr=%q)", tc.args, code, stdout, stderr)
			}
			if stdout != "" {
				t.Fatalf("%v wrote stdout: %q", tc.args, stdout)
			}
			if stderr == "" {
				t.Fatalf("%v wrote no diagnostic", tc.args)
			}
		})
	}

	// Providers JSON executes the offline registry through the CLI process.
	code, stdout, stderr = runFreshayesCLI(t, bin, env, "providers", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("providers --json exit=%d stderr=%q", code, stderr)
	}
	var providers struct {
		DefaultProvider string `json:"default_provider"`
		Fallback        []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"fallback"`
		Providers []struct {
			Name       string `json:"name"`
			Harness    string `json:"harness"`
			ManualOnly bool   `json:"manual_only"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(stdout), &providers); err != nil {
		t.Fatalf("providers JSON: %v\n%s", err, stdout)
	}
	if providers.DefaultProvider != "commandcode" || len(providers.Providers) != 6 || len(providers.Fallback) != 5 {
		t.Fatalf("providers output = %+v", providers)
	}
	for _, p := range providers.Fallback {
		if p.Provider == "anthropic" || p.Provider == "claude" {
			t.Fatalf("manual-only anthropic appeared in CLI fallback: %+v", p)
		}
	}
}

func emitReviewExample(t *testing.T, verdict review.Verdict, state string) map[string]any {
	t.Helper()
	markdown := "## Review\n\nSynthetic interoperability example.\n\nReview verdict: " + string(inputEventForVerdict(verdict)) + "\n"
	result := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  verdict,
		Markdown: markdown,
		Attempts: []review.Attempt{{Status: review.StatusCompleted, Verdict: verdict}},
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("example result validate: %v", err)
	}
	event := publish.EventForVerdict(verdict)
	if string(event) != inputEventForVerdict(verdict) {
		t.Fatalf("EventForVerdict(%s) = %s", verdict, event)
	}
	// The review body posted to GitHub is the result Markdown; the rendered
	// report/status markup stays distinct and carries the stamp.
	if _, err := output.RenderMarkdown(result, output.RenderOptions{}); err != nil {
		t.Fatalf("RenderMarkdown: %v", err)
	}
	status, err := publish.RenderStatus(publish.StatusReport{
		Kind: publish.StatusCompleted, Verdict: string(event), SubmittedEvent: string(event),
	})
	if err != nil {
		t.Fatalf("RenderStatus: %v", err)
	}
	stamped := intake.AppendReviewStamp(status, strings.Repeat("3", 40))
	if !strings.Contains(stamped, strings.Repeat("3", 40)) {
		t.Fatal("status example missing review stamp")
	}
	return map[string]any{
		"commit_id":    strings.Repeat("3", 40),
		"state":        state,
		"body":         result.Markdown,
		"user":         map[string]any{"login": "github-actions[bot]"},
		"submitted_at": "2026-01-01T00:01:00Z",
	}
}

func inputEventForVerdict(v review.Verdict) string {
	switch v {
	case review.VerdictPass:
		return "APPROVE"
	case review.VerdictChangesRequested:
		return "REQUEST_CHANGES"
	default:
		return "COMMENT"
	}
}

func locateAgentsRepo() string {
	for _, envName := range []string{"FRESHAYES_AGENTS_REPO", "AGENTS_REPO"} {
		if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
			if _, err := os.Stat(filepath.Join(value, "scripts", "orchestrate-prs.mjs")); err == nil {
				return value
			}
		}
	}
	candidates := []string{filepath.Join("/workspace", "agents")}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "agents"))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(filepath.Join(candidate, "scripts", "orchestrate-prs.mjs")); err == nil {
			return candidate
		}
	}
	return ""
}

func TestAgentsOrchestratorInteropOptional(t *testing.T) {
	agentsDir := locateAgentsRepo()
	if agentsDir == "" {
		t.Skip("agents A checkout unavailable; standalone CI keeps this optional fixture self-contained")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; optional agents interop fixture skipped")
	}
	scriptPath := filepath.Join(agentsDir, "scripts", "orchestrate-prs.mjs")
	head := strings.Repeat("3", 40)
	approve := emitReviewExample(t, review.VerdictPass, "APPROVED")
	changes := emitReviewExample(t, review.VerdictChangesRequested, "CHANGES_REQUESTED")
	comment := emitReviewExample(t, review.VerdictComment, "COMMENTED")
	states := []map[string]any{
		{
			"id": "approve",
			"args": map[string]any{
				"headSha": head, "reviews": []any{approve}, "workflowRuns": []any{},
			},
		},
		{
			"id": "request_changes",
			"args": map[string]any{
				"headSha": head, "reviews": []any{changes}, "workflowRuns": []any{},
			},
		},
		{
			"id": "comment_triage",
			"args": map[string]any{
				"headSha": head, "reviews": []any{comment}, "workflowRuns": []any{},
				"commentRounds": 0, "maxCommentRounds": 1,
			},
		},
		{
			"id": "comment_exhausted",
			"args": map[string]any{
				"headSha": head, "reviews": []any{comment}, "workflowRuns": []any{},
				"commentRounds": 1, "maxCommentRounds": 1,
			},
		},
		{
			"id": "succeeded_no_reviews",
			"args": map[string]any{
				"headSha": head, "reviews": []any{},
				"workflowRuns": []any{map[string]any{
					"head_sha": head, "status": "completed", "conclusion": "success",
					"updated_at": "2026-01-01T00:00:00Z",
				}},
				"nowMs": 2000000000000, "debounceGraceMs": 20000,
			},
		},
		{
			"id": "failed_run",
			"args": map[string]any{
				"headSha": head, "reviews": []any{},
				"workflowRuns": []any{map[string]any{
					"head_sha": head, "status": "completed", "conclusion": "failure",
				}},
			},
		},
	}
	dispatch := []map[string]any{
		{"id": "branch", "workflow": "on-demand-pr-review.yml", "branch": "feat/synthetic", "prNumber": 42},
		{"id": "default_branch", "workflow": "on-demand-pr-review.yml", "branch": "", "prNumber": 42},
	}
	input := map[string]any{"states": states, "dispatch": dispatch}
	inputData, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(t.TempDir(), "agents-input.json")
	if err := os.WriteFile(inputPath, inputData, 0o600); err != nil {
		t.Fatal(err)
	}
	driver := `import fs from 'node:fs';
import { pathToFileURL } from 'node:url';
const [scriptPath, inputPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(scriptPath).href);
const input = JSON.parse(fs.readFileSync(inputPath, 'utf8'));
const states = input.states.map((entry) => ({ id: entry.id, result: mod.evaluateReviewState(entry.args) }));
const dispatch = input.dispatch.map((entry) => ({ id: entry.id, args: mod.buildWorkflowDispatchArgs(entry.workflow, entry.branch, entry.prNumber) }));
process.stdout.write(JSON.stringify({ states, dispatch }));
`
	driverPath := filepath.Join(t.TempDir(), "agents-driver.mjs")
	if err := os.WriteFile(driverPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, driverPath, scriptPath, inputPath)
	cmd.Env = append(parityCLIEnv(t), "NODE_NO_WARNINGS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("agents interop driver failed: %v\nstderr=%s", err, stderr.String())
	}
	var got struct {
		States []struct {
			ID     string         `json:"id"`
			Result map[string]any `json:"result"`
		} `json:"states"`
		Dispatch []struct {
			ID   string   `json:"id"`
			Args []string `json:"args"`
		} `json:"dispatch"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &got); err != nil {
		t.Fatalf("decode agents interop output: %v\n%s", err, stdout.String())
	}
	statesByID := map[string]map[string]any{}
	for _, entry := range got.States {
		statesByID[entry.ID] = entry.Result
	}
	if statesByID["approve"]["action"] != "ready_to_merge" || statesByID["approve"]["verdict"] != "APPROVE" {
		t.Fatalf("agents evaluateReviewState approve = %+v", statesByID["approve"])
	}
	if statesByID["request_changes"]["action"] != "request_changes" {
		t.Fatalf("agents evaluateReviewState blocking = %+v", statesByID["request_changes"])
	}
	if statesByID["comment_triage"]["action"] != "comment_triage" {
		t.Fatalf("agents evaluateReviewState comment = %+v", statesByID["comment_triage"])
	}
	if statesByID["comment_exhausted"]["action"] != "ready_to_merge" || statesByID["comment_exhausted"]["verdict"] != "COMMENT" {
		t.Fatalf("agents evaluateReviewState exhausted = %+v", statesByID["comment_exhausted"])
	}
	if statesByID["succeeded_no_reviews"]["action"] != "ready_to_merge" {
		t.Fatalf("agents evaluateReviewState succeeded run = %+v", statesByID["succeeded_no_reviews"])
	}
	if statesByID["failed_run"]["action"] != "blocked" {
		t.Fatalf("agents evaluateReviewState failed run = %+v", statesByID["failed_run"])
	}
	dispatchByID := map[string][]string{}
	for _, entry := range got.Dispatch {
		dispatchByID[entry.ID] = entry.Args
	}
	wantBranch := []string{"workflow", "run", "on-demand-pr-review.yml", "--ref", "feat/synthetic", "-f", "pr_number=42"}
	if strings.Join(dispatchByID["branch"], "\x00") != strings.Join(wantBranch, "\x00") {
		t.Fatalf("agents buildWorkflowDispatchArgs branch = %v, want %v", dispatchByID["branch"], wantBranch)
	}
	wantDefault := []string{"workflow", "run", "on-demand-pr-review.yml", "-f", "pr_number=42"}
	if strings.Join(dispatchByID["default_branch"], "\x00") != strings.Join(wantDefault, "\x00") {
		t.Fatalf("agents buildWorkflowDispatchArgs default = %v, want %v", dispatchByID["default_branch"], wantDefault)
	}
	docs, err := os.ReadFile(filepath.Join(parityRepoRoot(t), "docs", "parity.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docs), "gh "+strings.Join(wantBranch, " ")) {
		t.Fatal("docs/parity.md missing the emitted workflow dispatch CLI example")
	}
}
