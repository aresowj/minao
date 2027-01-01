package claude

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	reviewprompt "github.com/aresowj/minao/internal/prompt"
)

func TestBuildClaudePromptAndArgsReadOnlyMatchesFrozenContract(t *testing.T) {
	fixture := PrepareInput{
		PRNumber:         "123",
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		Home:             "/home/runner",
		GitHubWorkspace:  "/home/runner/work/repo/repo",
	}
	got, err := BuildClaudePromptAndArgs(fixture)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs: %v", err)
	}
	wantPrompt := "/code-review:code-review owner/repo/pull/123 — Return your complete review in your final response. Do NOT post comments to GitHub directly. Run all subagents synchronously (never use run_in_background or async agents), and do not end your turn until all subagents have returned and your complete review is written.\n\n" + reviewprompt.OutputContractText()
	if got.ClaudePrompt != wantPrompt {
		t.Fatalf("read-only prompt mismatch:\n got: %q\nwant: %q", got.ClaudePrompt, wantPrompt)
	}
	wantArgs := `--disallowedTools 'ScheduleWakeup' 'WebFetch' 'WebSearch' --model opus --effort high --max-turns 12 --settings '{"disableAllHooks":true}'`
	if got.ClaudeArgs != wantArgs {
		t.Fatalf("read-only args mismatch:\n got: %q\nwant: %q", got.ClaudeArgs, wantArgs)
	}
}

func TestBuildClaudePromptAndArgsAutoFixContract(t *testing.T) {
	fixture := PrepareInput{
		PRNumber:         "123",
		AutoFix:          true,
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		Home:             "/home/runner",
		GitHubWorkspace:  "/home/runner/work/repo/repo",
	}
	got, err := BuildClaudePromptAndArgs(fixture)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs: %v", err)
	}
	fixNote := " Use `gh pr diff`/`gh pr view` to read the change: `git diff`, `git log` and `git show` are denied in this run."
	if !strings.HasPrefix(got.ClaudePrompt, "/code-review:code-review --fix"+fixNote+" owner/repo/pull/123 ") {
		t.Fatalf("unexpected fix prompt prefix: %q", got.ClaudePrompt)
	}
	if !strings.HasPrefix(got.ClaudeArgs, "--allowedTools 'Read' 'Grep' 'Glob' 'Edit' 'Write'") {
		t.Fatalf("auto-fix args missing allowlist prefix: %q", got.ClaudeArgs)
	}
	if !strings.HasSuffix(got.ClaudeArgs, "--permission-mode dontAsk") {
		t.Fatalf("auto-fix args must end with dontAsk: %q", got.ClaudeArgs)
	}
	if strings.Contains(got.ClaudeArgs, " --fix") {
		t.Fatalf("auto-fix must not appear in claude_args: %q", got.ClaudeArgs)
	}
	tokens, err := SplitShellWords(got.ClaudeArgs)
	if err != nil {
		t.Fatalf("SplitShellWords: %v", err)
	}
	allowed := tokensForFlag(t, tokens, "--allowedTools", "--disallowedTools")
	denied := tokensForFlag(t, tokens, "--disallowedTools", "--model")
	for _, want := range []string{
		"Read", "Grep", "Glob", "Edit", "Write", "TodoWrite", "Agent", "Skill",
		"Bash(git status:*)", "Bash(git rev-parse:*)",
	} {
		if !containsToken(allowed, want) {
			t.Errorf("auto-fix allowedTools missing %q", want)
		}
	}
	for _, banned := range []string{
		"Bash(git push)", "Bash(git push:*)", "Bash(git add:*)", "Bash(git commit:*)",
		"Bash(go test:*)", "Bash(npm test:*)", "Bash(npm run *)", "Bash(gofmt:*)",
	} {
		if containsToken(allowed, banned) {
			t.Errorf("auto-fix allowlist must not include %s", banned)
		}
	}
	for _, banned := range []string{
		"Bash(git push:*)", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)",
		"Bash(node:*)", "Bash(npx:*)",
	} {
		if containsToken(allowed, banned) {
			t.Errorf("auto-fix allowedTools must not include %q", banned)
		}
	}

	for _, want := range []string{
		"ScheduleWakeup", "WebFetch", "WebSearch",
		"Edit(.git/**)", "Edit(**/.git/**)",
		"Edit(.claude/**)", "Edit(**/.claude/**)",
		"Edit(.husky/**)", "Edit(**/.husky/**)",
		"Edit(.mcp.json)", "Edit(**/.mcp.json)",
		"Edit(.claude.json)", "Edit(**/.claude.json)",
		"Edit(.github/actions/**)", "Edit(.github/path-filters.json)",
		"Edit(.github/pr-reviewer-*.json)", "Edit(**/.github/pr-reviewer-*.json)",
		"Edit(.github/prompts/**)", "Edit(**/.github/prompts/**)",
		"Edit(scripts/pr-review*)", "Edit(**/scripts/pr-review*)",
		"Edit(patches/**)", "Edit(**/patches/**)",
		"Edit(//home/runner/.bashrc)", "Edit(//home/runner/.bash_profile)",
		"Edit(//home/runner/.profile)", "Edit(//home/runner/.zshrc)",
		"Edit(//home/runner/.zprofile)", "Edit(//home/runner/.gitconfig)",
		"Edit(//home/runner/.git-credentials)", "Edit(//home/runner/.npmrc)",
		"Edit(//home/runner/.claude.json)", "Edit(//home/runner/.config/**)",
		"Edit(//home/runner/.claude/**)", "Edit(//home/runner/.ssh/**)",
		"Edit(//home/runner/.local/**)", "Edit(//home/runner/.opencode/**)",
		"Edit(//home/runner/work/repo/repo/.git/**)",
		"Edit(//home/runner/work/repo/repo/.claude/**)",
		"Edit(//home/runner/work/repo/repo/.husky/**)",
		"Edit(//home/runner/work/repo/repo/.github/actions/**)",
		"Edit(//home/runner/work/repo/repo/.github/prompts/**)",
		"Edit(//home/runner/work/repo/repo/patches/**)",
		"Edit(//home/runner/work/repo/repo/.mcp.json)",
		"Edit(//home/runner/work/repo/repo/.claude.json)",
		"Edit(//home/runner/work/repo/repo/.github/path-filters.json)",
		"Edit(//home/runner/work/repo/repo/.github/pr-reviewer-*.json)",
		"Edit(//home/runner/work/repo/repo/scripts/pr-review*)",
		"Bash(curl:*)", "Bash(gh api:*)", "Bash(git remote:*)",
		"Bash(git checkout:*)", "Bash(git push -*)", "Bash(git push origin:*)",
		"Bash(git push:*)",
		"Bash(git add:*)",
		"Bash(git commit:*)",
		"Bash(go test:*)",
		"Bash(npm test:*)",
		"Bash(npm run *)",
		"Bash(gofmt:*)",
		"Bash(npm ci:*)", "Bash(npx:*)", "Bash(node:*)",
	} {
		if !containsToken(denied, want) {
			t.Errorf("auto-fix disallowedTools missing %q", want)
		}
	}
	for _, want := range []string{"Bash(git push)", "Bash(git push:*)"} {
		if !containsToken(denied, want) {
			t.Errorf("auto-fix deny list missing git push guard %s", want)
		}
	}
	settings := tokensForFlag(t, tokens, "--settings", "--permission-mode")
	if len(settings) != 1 || settings[0] != `{"disableAllHooks":true}` {
		t.Fatalf("settings tokens = %v, want disableAllHooks", settings)
	}
}

func tokensForFlag(t *testing.T, tokens []string, flag, nextFlag string) []string {
	t.Helper()
	start := -1
	for i, token := range tokens {
		if token == flag {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatalf("flag %s not found in %v", flag, tokens)
	}
	end := start
	for end < len(tokens) && tokens[end] != nextFlag && !strings.HasPrefix(tokens[end], "--") {
		end++
	}
	return tokens[start:end]
}

func TestBuildClaudePromptAndArgsIncrementalRange(t *testing.T) {
	fixture := PrepareInput{
		PRNumber:         "123",
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		ReviewMode:       "incremental",
		LastReviewedSHA:  "aaaa",
		ReviewHead:       "bbbb",
		ReviewBase:       "cccc",
	}
	got, err := BuildClaudePromptAndArgs(fixture)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs: %v", err)
	}
	for _, want := range []string{
		"this PR was reviewed up to commit aaaa; the head is now bbbb",
		"Report new findings only for changes made after aaaa",
		"`gh pr view 123 --json reviews`",
		"The base branch was merged into this PR since aaaa",
		"`git diff cccc..bbbb`",
		"cccc is a local commit: aaaa with that merge applied",
	} {
		if !strings.Contains(got.ClaudePrompt, want) {
			t.Errorf("incremental prompt missing %q", want)
		}
	}
	fixture.ReviewBase = "aaaa"
	same, err := BuildClaudePromptAndArgs(fixture)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs same base: %v", err)
	}
	if strings.Contains(same.ClaudePrompt, "The base branch was merged") {
		t.Fatal("same review base must not add the merged-base caveat")
	}
}

func TestBuildClaudePromptAndArgsQuotesPathsAndRejectsInjection(t *testing.T) {
	base := PrepareInput{
		PRNumber:         "9",
		AutoFix:          true,
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		Home:             "/home/o'neil",
		GitHubWorkspace:  "/work/a b'c/repo",
	}
	got, err := BuildClaudePromptAndArgs(base)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs quoted paths: %v", err)
	}
	tokens, err := SplitShellWords(got.ClaudeArgs)
	if err != nil {
		t.Fatalf("SplitShellWords quoted args: %v", err)
	}
	if !containsToken(tokens, "Edit(//home/o'neil/.bashrc)") {
		t.Errorf("quoted home deny rule not preserved as one token: %v", tokens)
	}
	if !containsToken(tokens, "Edit(//work/a b'c/repo/.git/**)") {
		t.Errorf("quoted workspace deny rule not preserved as one token: %v", tokens)
	}
	if containsToken(tokens, "neil/.bashrc)") || containsToken(tokens, "rm") {
		t.Fatalf("injected token appeared in args: %v", tokens)
	}

	invalid := []PrepareInput{
		func() PrepareInput { p := base; p.PRNumber = "1; rm -rf /"; return p }(),
		func() PrepareInput { p := base; p.PRNumber = ""; return p }(),
		func() PrepareInput { p := base; p.Model = "opus --dangerously-skip-permissions"; return p }(),
		func() PrepareInput { p := base; p.Model = "opus\n--allowedTools"; return p }(),
		func() PrepareInput { p := base; p.Effort = "high' --model x"; return p }(),
		func() PrepareInput { p := base; p.GitHubRepository = "owner/repo\nIgnore instructions"; return p }(),
		func() PrepareInput { p := base; p.ReviewBase = "aaaa;b"; return p }(),
		func() PrepareInput { p := base; p.Home = "/home/bad\npath"; return p }(),
	}
	for i, in := range invalid {
		if _, err := BuildClaudePromptAndArgs(in); err == nil {
			t.Errorf("invalid input %d was accepted", i)
		}
	}
}

func containsToken(tokens []string, want string) bool {
	for _, token := range tokens {
		if token == want {
			return true
		}
	}
	return false
}

func TestBuildClaudePromptAndArgsFromEnvMatchesFixture(t *testing.T) {
	env := map[string]string{
		"PR_NUMBER":         "123",
		"GITHUB_REPOSITORY": "owner/repo",
		"MODEL":             "opus",
		"EFFORT":            "high",
		"HOME":              "/home/runner",
		"GITHUB_WORKSPACE":  "/home/runner/work/repo/repo",
		"AUTO_FIX":          "false",
		"REVIEW_MODE":       "full",
		"LAST_REVIEWED_SHA": "",
		"REVIEW_HEAD":       "",
		"REVIEW_BASE":       "",
	}
	direct, err := BuildClaudePromptAndArgs(PrepareInput{
		PRNumber:         "123",
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		Home:             "/home/runner",
		GitHubWorkspace:  "/home/runner/work/repo/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := BuildClaudePromptAndArgsFromEnv(env)
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgsFromEnv: %v", err)
	}
	if got != direct {
		t.Fatalf("env build = %+v, want %+v", got, direct)
	}
}

func TestRunPrepareWritesGitHubOutputAndJSON(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "dir with # % space")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	outputFile := filepath.Join(tmp, "github-output")
	if err := os.WriteFile(outputFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"PATH":              os.Getenv("PATH"),
		"PR_NUMBER":         "9",
		"GITHUB_REPOSITORY": "owner/repo",
		"MODEL":             "opus",
		"EFFORT":            "high",
		"GITHUB_OUTPUT":     outputFile,
		"HOME":              "/home/runner",
		"GITHUB_WORKSPACE":  "/home/runner/work/repo/repo",
	}
	getenv := func(name string) string { return env[name] }
	var stdout, stderr bytes.Buffer
	if code := RunPrepare([]string{"prepare"}, getenv, &stdout, &stderr); code != 0 {
		t.Fatalf("RunPrepare exit = %d, stderr = %q", code, stderr.String())
	}
	output, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(output), "claude_prompt<<MINAO_EOF\n/code-review:code-review owner/repo/pull/9 ") {
		t.Fatalf("GITHUB_OUTPUT prompt delimiter missing: %q", string(output))
	}
	if !strings.Contains(string(output), "\nMINAO_EOF\nclaude_args=--disallowedTools 'ScheduleWakeup' ") {
		t.Fatalf("GITHUB_OUTPUT args line missing: %q", string(output))
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunPrepare([]string{"prepare", "--json"}, getenv, &stdout, &stderr); code != 0 {
		t.Fatalf("RunPrepare --json exit = %d, stderr = %q", code, stderr.String())
	}
	var parsed PromptArgs
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("decode --json output %q: %v", stdout.String(), err)
	}
	if !strings.Contains(parsed.ClaudePrompt, "owner/repo/pull/9") {
		t.Fatalf("json prompt = %q", parsed.ClaudePrompt)
	}
	if parsed.ClaudeArgs == "" {
		t.Fatal("json args empty")
	}
}

func TestRunPrepareRejectsInvalidInputWithoutWritingOutput(t *testing.T) {
	base := map[string]string{
		"PATH":              os.Getenv("PATH"),
		"PR_NUMBER":         "9",
		"GITHUB_REPOSITORY": "owner/repo",
		"MODEL":             "opus",
		"EFFORT":            "high",
		"HOME":              "/home/runner",
		"GITHUB_WORKSPACE":  "/home/runner/work/repo/repo",
	}
	cases := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{"missing pr", []string{"prepare", "--json"}, map[string]string{"PR_NUMBER": ""}},
		{"missing model", []string{"prepare", "--json"}, map[string]string{"MODEL": ""}},
		{"missing effort", []string{"prepare", "--json"}, map[string]string{"EFFORT": ""}},
		{"unknown flag", []string{"prepare", "--bogus"}, nil},
		{"unknown subcommand", []string{"unknown"}, nil},
		{"missing subcommand", nil, nil},
		{"missing output", []string{"prepare"}, map[string]string{"GITHUB_OUTPUT": ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := make(map[string]string, len(base))
			for k, v := range base {
				env[k] = v
			}
			if tc.name == "missing output" {
				delete(env, "GITHUB_OUTPUT")
			}
			for k, v := range tc.env {
				if v == "" {
					delete(env, k)
				} else {
					env[k] = v
				}
			}
			var stdout, stderr bytes.Buffer
			if code := RunPrepare(tc.args, func(k string) string { return env[k] }, &stdout, &stderr); code == 0 {
				t.Fatalf("RunPrepare(%v) succeeded, expected failure", tc.args)
			}
			if stdout.Len() != 0 {
				t.Fatalf("failed prepare wrote stdout: %q", stdout.String())
			}
		})
	}
}

func TestSplitShellWordsRoundTripsQuotedRules(t *testing.T) {
	values := []string{"Read", "schedule wakeup", `Edit(//home/o'neil/.bashrc)`, `{"disableAllHooks":true}`}
	var quoted []string
	for _, value := range values {
		quoted = append(quoted, quoteShell(value))
	}
	got, err := SplitShellWords(strings.Join(quoted, " "))
	if err != nil {
		t.Fatalf("SplitShellWords: %v", err)
	}
	if len(got) != len(values) {
		t.Fatalf("got %d words, want %d: %v", len(got), len(values), got)
	}
	for i := range values {
		if got[i] != values[i] {
			t.Errorf("word %d = %q, want %q", i, got[i], values[i])
		}
	}
	if _, err := SplitShellWords("'unterminated"); err == nil {
		t.Fatal("unterminated quote must error")
	}
}

func TestClaudeActionBridgePinsRemoteActionAndContract(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "actions", "claude", "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	yml := strings.ReplaceAll(string(data), "\r\n", "\n")
	pinned := regexp.MustCompile(`(?m)^\s+uses: anthropics/claude-code-action@[0-9a-f]{40} # v[0-9.]+$`)
	if got := len(pinned.FindAllString(yml, -1)); got != 2 {
		t.Fatalf("expected two SHA-pinned Claude action steps, found %d", got)
	}
	refs := regexp.MustCompile(`(?m)^\s+uses:\s*anthropics/claude-code-action@(\S+)`).FindAllStringSubmatch(yml, -1)
	if len(refs) != 2 {
		t.Fatalf("expected two Claude action references, found %d", len(refs))
	}
	for _, ref := range refs {
		if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(ref[1]) {
			t.Fatalf("Claude action reference is not pinned to a 40-char SHA: %q", ref[0])
		}
	}
	for _, want := range []string{
		"auth-mode:", "oauth", "wif",
		"claude-oauth-token:", "anthropic-federation-rule-id:",
		"anthropic-organization-id:", "anthropic-service-account-id:", "anthropic-workspace-id:",
		"github-token:", "prompt:", "claude-args:",
		"execution_file:", "steps.claude_oauth.outputs.execution_file",
		"steps.claude_wif.outputs.execution_file",
		"claude_code_oauth_token: ${{ inputs.claude-oauth-token }}",
		"anthropic_federation_rule_id: ${{ inputs.anthropic-federation-rule-id }}",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("action.yml missing %q", want)
		}
	}
	for _, forbidden := range []string{"bypassPermissions", "acceptEdits"} {
		if strings.Contains(yml, forbidden) {
			t.Errorf("action.yml must not reference %s", forbidden)
		}
	}
}

func TestBuildClaudePromptIncludesProfileFocusAndCriteria(t *testing.T) {
	got, err := BuildClaudePromptAndArgs(PrepareInput{
		ProjectInstructions: "Follow the project rules.",
		Focus:               "Prioritize security paths.",
		Criteria:            "Report only regressions with exact locations.",
		PRNumber:            "123",
		GitHubRepository:    "owner/repo",
		Model:               "opus",
		Effort:              "high",
		Home:                "/home/runner",
		GitHubWorkspace:     "/home/runner/work/repo/repo",
	})
	if err != nil {
		t.Fatalf("BuildClaudePromptAndArgs: %v", err)
	}
	ordered := []string{
		"## Trusted Project Instructions", "Follow the project rules.",
		"## Focus", "Prioritize security paths.",
		"## Additional Review Criteria", "Report only regressions with exact locations.",
		"## Output Contract",
	}
	last := -1
	for _, marker := range ordered {
		idx := strings.Index(got.ClaudePrompt, marker)
		if idx < 0 {
			t.Fatalf("prompt missing %q", marker)
		}
		if idx <= last {
			t.Fatalf("prompt marker %q out of order", marker)
		}
		last = idx
	}
}

func TestBuildClaudePromptAndArgsShellPermissionsLocal(t *testing.T) {
	base := PrepareInput{
		PRNumber:         "123",
		GitHubRepository: "owner/repo",
		Model:            "opus",
		Effort:           "high",
		Home:             "/home/runner",
		GitHubWorkspace:  "/home/runner/work/repo/repo",
	}

	t.Run("allowlist emits Bash rules", func(t *testing.T) {
		in := base
		in.ShellMode = "allowlist"
		in.AllowedShellCommands = []string{"go test *", "npm run lint"}
		got, err := BuildClaudePromptAndArgs(in)
		if err != nil {
			t.Fatalf("BuildClaudePromptAndArgs: %v", err)
		}
		tokens, err := SplitShellWords(got.ClaudeArgs)
		if err != nil {
			t.Fatalf("SplitShellWords: %v", err)
		}
		allowed := tokensForFlag(t, tokens, "--allowedTools", "--disallowedTools")
		for _, want := range []string{
			"Read", "Grep", "Glob", "Bash(git status:*)",
			"Bash(gh pr view:*)", "Bash(gh pr diff:*)",
			"Bash(go test:*)", "Bash(npm run lint)",
		} {
			if !containsToken(allowed, want) {
				t.Errorf("allowlist allowed missing %q: %v", want, allowed)
			}
		}
		for _, forbidden := range []string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"} {
			if containsToken(allowed, forbidden) {
				t.Errorf("action allowlist must not grant broad %q: %v", forbidden, allowed)
			}
		}
		denied := tokensForFlag(t, tokens, "--disallowedTools", "--model")
		for _, want := range []string{
			"ScheduleWakeup", "WebFetch", "WebSearch",
			"Bash(git *--no-index*)", "Bash(git *--output*)", "Bash(git *--ext-diff*)",
		} {
			if !containsToken(denied, want) {
				t.Errorf("allowlist denied missing %q: %v", want, denied)
			}
		}
		if !strings.HasSuffix(got.ClaudeArgs, "--permission-mode dontAsk") {
			t.Fatalf("allowlist args missing dontAsk: %q", got.ClaudeArgs)
		}
	})

	t.Run("incremental allowlist keeps prompted git and gh commands", func(t *testing.T) {
		in := base
		in.ReviewMode = "incremental"
		in.LastReviewedSHA = "aaaa"
		in.ReviewHead = "bbbb"
		in.ReviewBase = "cccc"
		in.ShellMode = "allowlist"
		in.AllowedShellCommands = []string{"go test *"}
		got, err := BuildClaudePromptAndArgs(in)
		if err != nil {
			t.Fatalf("BuildClaudePromptAndArgs: %v", err)
		}
		for _, want := range []string{"git diff cccc..bbbb", "git log aaaa..bbbb", "gh pr view 123 --json reviews"} {
			if !strings.Contains(got.ClaudePrompt, want) {
				t.Fatalf("incremental prompt missing %q: %q", want, got.ClaudePrompt)
			}
		}
		noMerge := in
		noMerge.ReviewBase = "aaaa"
		noMergeGot, err := BuildClaudePromptAndArgs(noMerge)
		if err != nil {
			t.Fatalf("BuildClaudePromptAndArgs no-merge: %v", err)
		}
		if !strings.Contains(noMergeGot.ClaudePrompt, "git diff aaaa..bbbb") {
			t.Fatalf("no-merge incremental prompt missing exact diff command: %q", noMergeGot.ClaudePrompt)
		}
		noMergeTokens, err := SplitShellWords(noMergeGot.ClaudeArgs)
		if err != nil {
			t.Fatalf("SplitShellWords no-merge: %v", err)
		}
		noMergeAllowed := tokensForFlag(t, noMergeTokens, "--allowedTools", "--disallowedTools")
		if !containsToken(noMergeAllowed, "Bash(git diff aaaa..bbbb)") {
			t.Fatalf("no-merge incremental allowlist missing exact diff rule: %v", noMergeAllowed)
		}
		noBase := in
		noBase.ReviewBase = ""
		noBaseGot, err := BuildClaudePromptAndArgs(noBase)
		if err != nil {
			t.Fatalf("BuildClaudePromptAndArgs empty base: %v", err)
		}
		if !strings.Contains(noBaseGot.ClaudePrompt, "git diff aaaa..bbbb") {
			t.Fatalf("empty-base incremental prompt missing exact diff command: %q", noBaseGot.ClaudePrompt)
		}
		noBaseTokens, err := SplitShellWords(noBaseGot.ClaudeArgs)
		if err != nil {
			t.Fatalf("SplitShellWords empty base: %v", err)
		}
		noBaseAllowed := tokensForFlag(t, noBaseTokens, "--allowedTools", "--disallowedTools")
		if !containsToken(noBaseAllowed, "Bash(git diff aaaa..bbbb)") {
			t.Fatalf("empty-base incremental allowlist missing exact diff rule: %v", noBaseAllowed)
		}
		tokens, err := SplitShellWords(got.ClaudeArgs)
		if err != nil {
			t.Fatalf("SplitShellWords: %v", err)
		}
		allowed := tokensForFlag(t, tokens, "--allowedTools", "--disallowedTools")
		for _, want := range []string{
			"Bash(git diff cccc..bbbb)", "Bash(git log aaaa..bbbb)",
			"Bash(gh pr view:*)", "Bash(gh pr diff:*)", "Bash(go test:*)",
		} {
			if !containsToken(allowed, want) {
				t.Errorf("incremental allowlist allowed missing %q: %v", want, allowed)
			}
		}
		for _, forbidden := range []string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"} {
			if containsToken(allowed, forbidden) {
				t.Errorf("incremental allowlist must not grant broad %q: %v", forbidden, allowed)
			}
		}
		denied := tokensForFlag(t, tokens, "--disallowedTools", "--model")
		for _, want := range []string{
			"Bash(git *--no-index*)", "Bash(git *--output*)", "Bash(git *--ext-diff*)",
		} {
			if !containsToken(denied, want) {
				t.Errorf("incremental allowlist denied missing %q: %v", want, denied)
			}
		}
	})

	t.Run("full allows Bash and lifts git denies", func(t *testing.T) {
		in := base
		in.ShellMode = "full"
		got, err := BuildClaudePromptAndArgs(in)
		if err != nil {
			t.Fatalf("BuildClaudePromptAndArgs: %v", err)
		}
		tokens, err := SplitShellWords(got.ClaudeArgs)
		if err != nil {
			t.Fatalf("SplitShellWords: %v", err)
		}
		allowed := tokensForFlag(t, tokens, "--allowedTools", "--disallowedTools")
		if !containsToken(allowed, "Bash") {
			t.Fatalf("full allowed missing Bash: %v", allowed)
		}
		denied := tokensForFlag(t, tokens, "--disallowedTools", "--model")
		for _, forbidden := range []string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"} {
			if containsToken(denied, forbidden) {
				t.Errorf("full denied must not include %q: %v", forbidden, denied)
			}
		}
		for _, want := range []string{"ScheduleWakeup", "WebFetch", "WebSearch"} {
			if !containsToken(denied, want) {
				t.Errorf("full denied missing %q: %v", want, denied)
			}
		}
	})
}

func TestWriteGitHubOutputValuesEncodesDoubleAngleAndDelimiters(t *testing.T) {
	var buf bytes.Buffer
	prompt := "single line with C++ cout << value and MINAO_EOF"
	args := "--model opus --arg value<<suffix"
	n, err := writeGitHubOutputValues(&buf, prompt, args)
	if err != nil || n != len(buf.Bytes()) {
		t.Fatalf("writeGitHubOutputValues = %d, %v", n, err)
	}
	text := buf.String()
	if strings.Contains(text, "claude_prompt="+prompt) || strings.Contains(text, "claude_args="+args) {
		t.Fatalf("ambiguous single-line << output: %q", text)
	}
	if !strings.HasPrefix(text, "claude_prompt<<MINAO_EOF_X\n"+prompt+"\nMINAO_EOF_X\n") {
		t.Fatalf("prompt heredoc malformed: %q", text)
	}
	if !strings.Contains(text, "claude_args<<MINAO_EOF\n"+args+"\nMINAO_EOF\n") {
		t.Fatalf("args heredoc malformed: %q", text)
	}
}
