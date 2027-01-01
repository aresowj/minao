// Package claude implements the Claude Code review backend: prompt and
// argument preparation compatible with the legacy on-demand workflow, an
// isolated local-binary adapter (native /review for compatible Git targets,
// headless prompt mode for standalone material), and conservative failure
// classification from the final structured transcript result.
package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/policy"
	reviewprompt "github.com/aresowj/minao/internal/prompt"
)

const (
	// DefaultMaxTurns bounds one review session's assistant turns.
	DefaultMaxTurns = 12
	// DefaultEffort is used when a request leaves effort unset or "default".
	DefaultEffort = "medium"
)

// PromptArgs is the prepare contract consumed by the Claude Code Action. The
// JSON field names match the legacy `pr-review-claude.mjs prepare --json`
// output and GitHub output keys.
type PromptArgs struct {
	ClaudePrompt string `json:"claude_prompt"`
	ClaudeArgs   string `json:"claude_args"`
}

// PrepareInput is the typed port of the environment consumed by the legacy
// buildClaudePromptAndArgs function.
type PrepareInput struct {
	ProjectInstructions  string
	PathRules            string
	Focus                string
	Criteria             string
	PRNumber             string
	AutoFix              bool
	ReviewMode           string
	LastReviewedSHA      string
	ReviewHead           string
	ReviewBase           string
	Model                string
	Effort               string
	GitHubRepository     string
	GitHubWorkspace      string
	Home                 string
	ShellMode            string
	AllowedShellCommands []string
}

// PrepareEnvNames lists the environment variables read by the legacy prepare
// CLI. They are the only inputs that cross the Action preparation boundary.
var PrepareEnvNames = []string{
	"PR_NUMBER",
	"AUTO_FIX",
	"REVIEW_MODE",
	"LAST_REVIEWED_SHA",
	"REVIEW_HEAD",
	"REVIEW_BASE",
	"MODEL",
	"EFFORT",
	"GITHUB_REPOSITORY",
	"GITHUB_WORKSPACE",
	"HOME",
}

// BuildClaudePromptAndArgsFromEnv maps the legacy environment names into
// PrepareInput and builds the prompt and quoted claude_args string.
func BuildClaudePromptAndArgsFromEnv(env map[string]string) (PromptArgs, error) {
	if env == nil {
		env = map[string]string{}
	}
	return BuildClaudePromptAndArgs(PrepareInput{
		PRNumber:         env["PR_NUMBER"],
		AutoFix:          env["AUTO_FIX"] == "true",
		ReviewMode:       env["REVIEW_MODE"],
		LastReviewedSHA:  env["LAST_REVIEWED_SHA"],
		ReviewHead:       env["REVIEW_HEAD"],
		ReviewBase:       env["REVIEW_BASE"],
		Model:            env["MODEL"],
		Effort:           env["EFFORT"],
		GitHubRepository: env["GITHUB_REPOSITORY"],
		GitHubWorkspace:  env["GITHUB_WORKSPACE"],
		Home:             env["HOME"],
	})
}

var (
	safeModelRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@:+-]*$`)
	safeRefRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	repoSlugRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	digitsRe     = regexp.MustCompile(`^[0-9]+$`)
	effortValues = map[string]bool{
		"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
	}
)

// BuildClaudePromptAndArgs builds the legacy `/code-review:code-review`
// prompt and the shell-quoted `claude_args` string for the Claude Code
// Action. Normal inputs are byte-identical to the legacy implementation;
// values that could split or inject arguments are rejected, and every
// generated token is quoted for the Action's shell-quote parser.
func BuildClaudePromptAndArgs(in PrepareInput) (PromptArgs, error) {
	if strings.TrimSpace(in.PRNumber) == "" {
		return PromptArgs{}, errors.New("PR_NUMBER is required")
	}
	if !digitsRe.MatchString(in.PRNumber) || in.PRNumber == "0" {
		return PromptArgs{}, errors.New("PR_NUMBER must be a positive integer")
	}
	if strings.TrimSpace(in.Model) == "" {
		return PromptArgs{}, errors.New("MODEL is required")
	}
	if !safeModelRe.MatchString(in.Model) || len(in.Model) > 128 {
		return PromptArgs{}, fmt.Errorf("MODEL contains unsupported characters: %q", in.Model)
	}
	if strings.TrimSpace(in.Effort) == "" {
		return PromptArgs{}, errors.New("EFFORT is required")
	}
	if !safeModelRe.MatchString(in.Effort) || len(in.Effort) > 64 {
		return PromptArgs{}, fmt.Errorf("EFFORT contains unsupported characters: %q", in.Effort)
	}
	if in.GitHubRepository != "" && (!repoSlugRe.MatchString(in.GitHubRepository) || len(in.GitHubRepository) > 200) {
		return PromptArgs{}, fmt.Errorf("GITHUB_REPOSITORY must be owner/name: %q", in.GitHubRepository)
	}
	for name, value := range map[string]string{
		"LAST_REVIEWED_SHA": in.LastReviewedSHA,
		"REVIEW_HEAD":       in.ReviewHead,
		"REVIEW_BASE":       in.ReviewBase,
	} {
		if value == "" {
			continue
		}
		if !safeRefRe.MatchString(value) || len(value) > 128 {
			return PromptArgs{}, fmt.Errorf("%s contains unsupported characters", name)
		}
	}
	if err := validatePathValue("HOME", in.Home); err != nil {
		return PromptArgs{}, err
	}
	if err := validatePathValue("GITHUB_WORKSPACE", in.GitHubWorkspace); err != nil {
		return PromptArgs{}, err
	}
	shellMode, allowedShellCommands, err := policy.NormalizeShellPermissions(in.ShellMode, in.AllowedShellCommands)
	if err != nil {
		return PromptArgs{}, err
	}
	in.ShellMode = shellMode
	in.AllowedShellCommands = allowedShellCommands

	prompt := "/code-review:code-review"
	if in.AutoFix {
		prompt += " --fix"
		// `dontAsk` has nobody to approve a denied call, so say up front which
		// read commands are unavailable and what to use instead.
		prompt += " Use `gh pr diff`/`gh pr view` to read the change: `git diff`, `git log` and `git show` are denied in this run."
	}
	prompt += fmt.Sprintf(" %s/pull/%s — Return your complete review in your final response. Do NOT post comments to GitHub directly. Run all subagents synchronously (never use run_in_background or async agents), and do not end your turn until all subagents have returned and your complete review is written.", in.GitHubRepository, in.PRNumber)
	if in.ReviewMode == "incremental" {
		prompt += fmt.Sprintf(" INCREMENTAL REVIEW: this PR was reviewed up to commit %s; the head is now %s. Report new findings only for changes made after %s. Then check each finding of the previous AI review (read it with `gh pr view %s --json reviews`) and record it in the structured previous_findings array with its previous-context location, description, status (addressed, not_addressed, or unclear), and evidence. Keep unresolved blockers in the verdict. Report missing review history as a limitation.", in.LastReviewedSHA, in.ReviewHead, in.LastReviewedSHA, in.PRNumber)
		if in.ReviewBase != "" && in.ReviewBase != in.LastReviewedSHA {
			prompt += fmt.Sprintf(" The base branch was merged into this PR since %s, so `git log %s..%s` also lists the base branch's own commits. Those belong to other PRs: do not review or report findings on them. The PR's own changes since the last review are exactly `git diff %s..%s` (%s is a local commit: %s with that merge applied); conflict resolutions in the merge commit are in scope.", in.LastReviewedSHA, in.LastReviewedSHA, in.ReviewHead, in.ReviewBase, in.ReviewHead, in.ReviewBase, in.LastReviewedSHA)
		} else {
			diffBase := in.ReviewBase
			if diffBase == "" {
				diffBase = in.LastReviewedSHA
			}
			if diffBase != "" && in.ReviewHead != "" && diffBase != in.ReviewHead {
				prompt += fmt.Sprintf(" The PR's own changes since the last review are exactly `git diff %s..%s`.", diffBase, in.ReviewHead)
			}
		}
	}
	policy := strings.TrimSpace(in.ProjectInstructions)
	if policy != "" {
		prompt += "\n\n## Trusted Project Instructions\n\n" + policy
	}
	if focus := strings.TrimSpace(in.Focus); focus != "" {
		prompt += "\n\n## Focus\n\n" + focus
	}
	if criteria := strings.TrimSpace(in.Criteria); criteria != "" {
		prompt += "\n\n## Additional Review Criteria\n\n" + criteria
	}
	pathRules := strings.TrimSpace(in.PathRules)
	if pathRules != "" {
		prompt += "\n\n## Scope-Specific Review Rules\n\n" + pathRules
	}
	if in.AutoFix {
		prompt += "\n\n" + reviewprompt.OutputContractTextForFix()
	} else {
		prompt += "\n\n" + reviewprompt.OutputContractText()
	}

	args := buildClaudeArgsString(in)
	return PromptArgs{ClaudePrompt: prompt, ClaudeArgs: args}, nil
}

func validatePathValue(name, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > 4096 {
		return fmt.Errorf("%s is too long", name)
	}
	for _, r := range value {
		if r == 0 || r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s contains control characters", name)
		}
	}
	return nil
}

func buildClaudeArgsString(in PrepareInput) string {
	var parts []string
	shellMode := strings.TrimSpace(in.ShellMode)
	widenedReview := !in.AutoFix && (shellMode == "allowlist" || shellMode == "full")
	switch {
	case in.AutoFix:
		parts = append(parts, "--allowedTools")
		for _, rule := range claudeAllowedRules() {
			parts = append(parts, quoteShell(rule))
		}
		parts = append(parts, "--disallowedTools")
		for _, rule := range claudeDisallowedRules(true, in.Home, in.GitHubWorkspace) {
			parts = append(parts, quoteShell(rule))
		}
	case widenedReview:
		allowed, disallowed := claudeActionReviewRules(in)
		parts = append(parts, "--allowedTools")
		for _, rule := range allowed {
			parts = append(parts, quoteShell(rule))
		}
		parts = append(parts, "--disallowedTools")
		for _, rule := range disallowed {
			parts = append(parts, quoteShell(rule))
		}
	default:
		parts = append(parts, "--disallowedTools")
		for _, rule := range claudeDisallowedRules(false, in.Home, in.GitHubWorkspace) {
			parts = append(parts, quoteShell(rule))
		}
	}
	// Model and effort are validated to safe tokens and emitted unquoted, as
	// in the frozen legacy contract. All rules and the settings JSON are
	// emitted as single-quoted tokens.
	parts = append(parts,
		"--model", in.Model,
		"--effort", in.Effort,
		"--max-turns", strconv.Itoa(DefaultMaxTurns),
		"--settings", quoteShell(claudeSettingsJSON),
	)
	if in.AutoFix || widenedReview {
		parts = append(parts, "--permission-mode", "dontAsk")
	}
	return strings.Join(parts, " ")
}

// claudeActionReviewRules returns the explicit tool allow/deny lists for the
// Claude action review path. Unlike the local native review helper, the action
// prompt and /code-review command need gh pr inspection and a few bounded
// exact git read commands. Allowlist mode never grants broad git diff/log/show
// rules: exact head/base ranges come from the validated review scope, and
// dangerous git flags remain denied as defense in depth.
func claudeActionReviewRules(in PrepareInput) ([]string, []string) {
	allowed := []string{
		"Read",
		"Grep",
		"Glob",
		"TodoWrite",
		"Agent",
		"Skill",
		"Bash(git status:*)",
		"Bash(git rev-parse:*)",
		"Bash(git merge-base:*)",
		"Bash(git ls-files:*)",
		"Bash(gh pr view:*)",
		"Bash(gh pr diff:*)",
		"Bash(gh pr list:*)",
	}
	disallowed := []string{"ScheduleWakeup", "WebFetch", "WebSearch"}
	switch strings.TrimSpace(in.ShellMode) {
	case "allowlist":
		// Allow only the exact bounded commands named by the trusted review
		// prompt, never broad git diff/log/show patterns that could carry
		// dangerous flags past textual checks.
		if in.LastReviewedSHA != "" && in.ReviewHead != "" && in.LastReviewedSHA != in.ReviewHead {
			allowed = append(allowed, "Bash(git log "+in.LastReviewedSHA+".."+in.ReviewHead+")")
		}
		diffBase := in.ReviewBase
		if diffBase == "" {
			diffBase = in.LastReviewedSHA
		}
		if diffBase != "" && in.ReviewHead != "" && diffBase != in.ReviewHead {
			allowed = append(allowed, "Bash(git diff "+diffBase+".."+in.ReviewHead+")")
		}
		for _, command := range in.AllowedShellCommands {
			allowed = append(allowed, claudeShellRule(command))
		}
		disallowed = append(disallowed,
			"Bash(git *--no-index*)",
			"Bash(git *--output*)",
			"Bash(git *--ext-diff*)",
		)
	case "full":
		allowed = append(allowed, "Bash")
	}
	return allowed, disallowed
}

const claudeSettingsJSON = `{"disableAllHooks":true}`

// claudeAllowedRules lists the tools available for candidate edits.
// The runner owns commit and push operations.
func claudeAllowedRules() []string {
	rules := []string{
		"Read",
		"Grep",
		"Glob",
		"Edit",
		"Write",
		"TodoWrite",
		"Agent",
		"Skill",
		"Bash(git status:*)",
		"Bash(gh pr view:*)",
		"Bash(gh pr diff:*)",
		"Bash(gh pr list:*)",
		"Bash(git rev-parse:*)",
		"Bash(git merge-base:*)",
		"Bash(git ls-files:*)",
	}
	return rules
}

// claudeDisallowedRules returns the deny list from the legacy contract.
// Outbound web tools and ScheduleWakeup are denied in every mode; auto-fix
// adds mutation, network, and persistence guards.
func claudeDisallowedRules(autoFix bool, home, workspace string) []string {
	rules := []string{"ScheduleWakeup", "WebFetch", "WebSearch"}
	if !autoFix {
		return rules
	}
	rules = append(rules,
		"Edit(.git/**)",
		"Edit(**/.git/**)",
		"Edit(.claude/**)",
		"Edit(**/.claude/**)",
		"Edit(.husky/**)",
		"Edit(**/.husky/**)",
		"Edit(.mcp.json)",
		"Edit(**/.mcp.json)",
		"Edit(.claude.json)",
		"Edit(**/.claude.json)",
		"Edit(.github/actions/**)",
		"Edit(.github/path-filters.json)",
		"Edit(.github/pr-reviewer-*.json)",
		"Edit(**/.github/pr-reviewer-*.json)",
		"Edit(.github/prompts/**)",
		"Edit(**/.github/prompts/**)",
		"Edit(.github/workflows/**)",
		"Edit(**/.github/workflows/**)",
		"Edit(opencode.json)",
		"Edit(opencode.jsonc)",
		"Edit(**/opencode.json)",
		"Edit(**/opencode.jsonc)",
		"Edit(.opencode/**)",
		"Edit(**/.opencode/**)",
		"Edit(scripts/pr-review*)",
		"Edit(**/scripts/pr-review*)",
		"Edit(patches/**)",
		"Edit(**/patches/**)",
		"Bash(curl:*)",
		"Bash(wget:*)",
		"Bash(ssh:*)",
		"Bash(scp:*)",
		"Bash(nc:*)",
		"Bash(git add:*)",
		"Bash(git commit:*)",
		"Bash(git push:*)",
		"Bash(git push)",
		"Bash(npm test:*)",
		"Bash(npm run *)",
		"Bash(go test:*)",
		"Bash(gofmt:*)",
		"Bash(gh api:*)",
		"Bash(gh secret:*)",
		"Bash(gh workflow:*)",
		"Bash(gh auth:*)",
		"Bash(git remote:*)",
		"Bash(git config:*)",
		"Bash(docker:*)",
		"Bash(podman:*)",
		"Bash(kubectl:*)",
		"Bash(git push -*)",
		"Bash(git push origin:*)",
		"Bash(git checkout:*)",
		"Bash(git switch:*)",
		"Bash(git reset:*)",
		"Bash(git rebase:*)",
		"Bash(git merge:*)",
		"Bash(git cherry-pick:*)",
		"Bash(git restore:*)",
		"Bash(git branch -D:*)",
		"Bash(git fetch:*)",
		"Bash(git clone:*)",
		"Bash(git submodule:*)",
		"Bash(npm install:*)",
		"Bash(npm ci:*)",
		"Bash(npm exec:*)",
		"Bash(npm publish:*)",
		"Bash(npm run -*)",
		"Bash(npm run-script:*)",
		"Bash(npx:*)",
		"Bash(node:*)",
	)
	if home != "" {
		homeRoot := "//" + strings.TrimPrefix(home, "/")
		for _, homeFile := range []string{
			".bashrc",
			".bash_profile",
			".profile",
			".zshrc",
			".zprofile",
			".gitconfig",
			".git-credentials",
			".npmrc",
			".claude.json",
		} {
			rules = append(rules, fmt.Sprintf("Edit(%s/%s)", homeRoot, homeFile))
		}
		for _, homeDir := range []string{".config", ".claude", ".ssh", ".local", ".opencode"} {
			rules = append(rules, fmt.Sprintf("Edit(%s/%s/**)", homeRoot, homeDir))
		}
	}
	if workspace != "" {
		workspaceRoot := "//" + strings.TrimPrefix(workspace, "/")
		for _, sensitiveDir := range []string{
			".git",
			".claude",
			".husky",
			".github/actions",
			".github/prompts",
			".github/workflows",
			"patches",
		} {
			rules = append(rules, fmt.Sprintf("Edit(%s/%s/**)", workspaceRoot, sensitiveDir))
		}
		for _, sensitiveFile := range []string{
			".mcp.json",
			".claude.json",
			".github/path-filters.json",
			"opencode.json",
			"opencode.jsonc",
		} {
			rules = append(rules, fmt.Sprintf("Edit(%s/%s)", workspaceRoot, sensitiveFile))
		}
		rules = append(rules,
			fmt.Sprintf("Edit(%s/.github/pr-reviewer-*.json)", workspaceRoot),
			fmt.Sprintf("Edit(%s/scripts/pr-review*)", workspaceRoot),
		)
	}
	writeRules := make([]string, 0, len(rules))
	for _, rule := range rules {
		if strings.HasPrefix(rule, "Edit(") {
			writeRules = append(writeRules, "Write("+strings.TrimPrefix(rule, "Edit("))
		}
	}
	rules = append(rules, writeRules...)
	return rules
}

// quoteShell returns a single-quoted POSIX shell word. Reading it with
// SplitShellWords reproduces the original string exactly.
func quoteShell(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// SplitShellWords parses the simple POSIX quoting emitted by the prepare
// contract. It is intended for tests and consumers that need argv tokens from
// claude_args without spawning a shell.
func SplitShellWords(value string) ([]string, error) {
	var (
		words   []string
		current strings.Builder
		started bool
	)
	flush := func() {
		if started {
			words = append(words, current.String())
			current.Reset()
			started = false
		}
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			flush()
		case '\'':
			started = true
			i++
			closed := false
			for i < len(value) {
				if value[i] == '\'' {
					closed = true
					break
				}
				current.WriteByte(value[i])
				i++
			}
			if !closed {
				return nil, errors.New("unterminated single quote")
			}
		case '"':
			started = true
			i++
			closed := false
			for i < len(value) {
				if value[i] == '"' {
					closed = true
					break
				}
				if value[i] == '\\' && i+1 < len(value) {
					i++
				}
				current.WriteByte(value[i])
				i++
			}
			if !closed {
				return nil, errors.New("unterminated double quote")
			}
		case '\\':
			started = true
			if i+1 >= len(value) {
				return nil, errors.New("trailing backslash")
			}
			i++
			current.WriteByte(value[i])
		default:
			started = true
			current.WriteByte(c)
		}
	}
	flush()
	return words, nil
}

// RunPrepare implements the legacy `prepare [--json]` CLI contract using the
// supplied getenv and writers. It returns the process exit code: 0 on success,
// 2 on usage or validation errors.
func RunPrepare(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if len(args) == 0 || args[0] != "prepare" {
		writeUsage(stderr)
		return 2
	}
	jsonMode := false
	for _, arg := range args[1:] {
		if arg == "--json" {
			jsonMode = true
			continue
		}
		fmt.Fprintf(stderr, "ERROR: Unsupported prepare option '%s'.\n", arg)
		writeUsage(stderr)
		return 2
	}
	env := make(map[string]string, len(PrepareEnvNames))
	for _, name := range PrepareEnvNames {
		env[name] = getenv(name)
	}
	prepared, err := BuildClaudePromptAndArgsFromEnv(env)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: prepare failed: %v\n", err)
		return 2
	}
	if jsonMode {
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(prepared); err != nil {
			fmt.Fprintf(stderr, "ERROR: prepare failed: %v\n", err)
			return 2
		}
		return 0
	}
	outputPath := getenv("GITHUB_OUTPUT")
	if outputPath == "" {
		fmt.Fprintln(stderr, "ERROR: prepare requires GITHUB_OUTPUT (or --json for stdout).")
		return 2
	}
	f, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: prepare failed: %v\n", err)
		return 2
	}
	_, writeErr := writeGitHubOutputValues(f, prepared.ClaudePrompt, prepared.ClaudeArgs)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		if writeErr != nil {
			fmt.Fprintf(stderr, "ERROR: prepare failed: %v\n", writeErr)
		} else {
			fmt.Fprintf(stderr, "ERROR: prepare failed: %v\n", closeErr)
		}
		return 2
	}
	return 0
}

func writeUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: prepare [--json]")
}

func writeGitHubOutputValues(w io.Writer, prompt, args string) (int, error) {
	var b bytes.Buffer
	writeValue := func(key, value string) {
		// GitHub output parsers reserve key<<delimiter for multiline values.
		// Heredoc-encode whenever the value contains CR/LF or "<<" so a
		// single-line value containing "<<" can never be reinterpreted.
		if !strings.ContainsAny(value, "\r\n") && !strings.Contains(value, "<<") {
			fmt.Fprintf(&b, "%s=%s\n", key, value)
			return
		}
		delimiter := "MINAO_EOF"
		for strings.Contains(value, delimiter) {
			delimiter += "_X"
		}
		fmt.Fprintf(&b, "%s<<%s\n%s\n%s\n", key, delimiter, value, delimiter)
	}
	writeValue("claude_prompt", prompt)
	writeValue("claude_args", args)
	n, err := w.Write(b.Bytes())
	return n, err
}
