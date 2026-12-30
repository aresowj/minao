package policy

import (
	"path/filepath"
	"strings"
)

// PermissionRule is an OpenCode permission rule rendered into generated
// backend configuration. Rules are evaluated last-match-wins.
type PermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// OpenCodePermissionOptions configures generated OpenCode permissions.
type OpenCodePermissionOptions struct {
	// AutoFix enables the guarded fix permission set. The zero value is the
	// bounded read-only review policy.
	AutoFix bool
	// ShellMode is the trusted review shell policy: "" or "read-only"
	// (default), "allowlist", or "full". It only applies when AutoFix is false.
	ShellMode string
	// AllowedShellCommands are the trusted shell allow patterns used when
	// ShellMode is "allowlist".
	AllowedShellCommands []string
	// DiffBase and DiffTip pin the allowed read-only git diff range.
	DiffBase string
	DiffTip  string
	// RangeBase and RangeHead optionally add the incremental review range.
	RangeBase string
	RangeHead string
}

// OpenCodePermissions returns the complete permission rule list for an
// OpenCode run. Read-only reviews deny shell, external directories, and
// subagents, allowing only the bounded git read commands. Auto-fix keeps the
// permissive defaults only through the explicit rules generated here.
func OpenCodePermissions(opts OpenCodePermissionOptions) []PermissionRule {
	readOnly := !opts.AutoFix
	shellMode := strings.TrimSpace(opts.ShellMode)
	if shellMode == "" {
		shellMode = "read-only"
	}
	rules := []PermissionRule{
		{Action: "read", Resource: "*", Effect: "allow"},
		{Action: "read", Resource: "*.env", Effect: "deny"},
		{Action: "read", Resource: "*.env.*", Effect: "deny"},
		{Action: "read", Resource: "*.env.example", Effect: "allow"},
		{Action: "glob", Resource: "*", Effect: "allow"},
		{Action: "grep", Resource: "*", Effect: "allow"},
		{Action: "skill", Resource: "*", Effect: "allow"},
	}
	if readOnly {
		rules = append(rules, PermissionRule{Action: "external_directory", Resource: "*", Effect: "deny"})
	} else {
		rules = append(rules, PermissionRule{Action: "external_directory", Resource: "*", Effect: "allow"})
	}
	if readOnly {
		if shellMode == "full" {
			rules = append(rules, PermissionRule{Action: "shell", Resource: "*", Effect: "allow"})
		} else {
			rules = append(rules, PermissionRule{Action: "shell", Resource: "*", Effect: "deny"})
		}
	}

	diffRanges := make([]string, 0, 2)
	if opts.DiffBase != "" {
		tip := strings.TrimSpace(opts.DiffTip)
		if tip == "" {
			tip = "HEAD"
		}
		diffRanges = append(diffRanges, opts.DiffBase+".."+tip)
	}
	if opts.RangeBase != "" && opts.RangeHead != "" {
		rangeSpec := opts.RangeBase + ".." + opts.RangeHead
		if len(diffRanges) == 0 || diffRanges[0] != rangeSpec {
			diffRanges = append(diffRanges, rangeSpec)
		}
	}

	if readOnly {
		for _, spec := range diffRanges {
			rules = append(rules,
				PermissionRule{Action: "shell", Resource: "git diff " + spec + "*", Effect: "allow"},
				PermissionRule{Action: "shell", Resource: "git diff --stat " + spec + "*", Effect: "allow"},
				PermissionRule{Action: "shell", Resource: "git diff --name-only " + spec + "*", Effect: "allow"},
			)
		}
	} else {
		rules = append(rules, PermissionRule{Action: "shell", Resource: "git diff *", Effect: "allow"})
	}
	rules = append(rules,
		PermissionRule{Action: "shell", Resource: "git log *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git show *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git status *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git rev-parse *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git ls-files *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git merge-base *", Effect: "allow"},
	)
	if readOnly && shellMode == "allowlist" {
		for _, command := range opts.AllowedShellCommands {
			rules = append(rules, PermissionRule{Action: "shell", Resource: strings.TrimSpace(command), Effect: "allow"})
		}
	}
	if readOnly && shellMode != "full" {
		rules = append(rules,
			PermissionRule{Action: "shell", Resource: "git *--no-index*", Effect: "deny"},
			PermissionRule{Action: "shell", Resource: "git *--output*", Effect: "deny"},
			PermissionRule{Action: "shell", Resource: "git *--ext-diff*", Effect: "deny"},
		)
	}
	// Arbitrary outbound agent tools are denied by default in every mode.
	// Intended provider API transport is unaffected by tool permission rules.
	rules = append(rules,
		PermissionRule{Action: "webfetch", Resource: "*", Effect: "deny"},
		PermissionRule{Action: "websearch", Resource: "*", Effect: "deny"},
	)
	rules = append(rules, PermissionRule{Action: "question", Resource: "*", Effect: "deny"})
	if readOnly {
		// Keep this deny after every allow rule: OpenCode evaluates last match.
		rules = append(rules, PermissionRule{Action: "subagent", Resource: "*", Effect: "deny"})
	}
	return rules
}

// ClaudePermissionOptions configures Claude's explicit tool allow/deny lists.
type ClaudePermissionOptions struct {
	AutoFix bool
	// HomeDir and WorkspaceDir expand absolute Edit deny rules so a tool
	// argument arriving as an absolute path cannot bypass the relative rules.
	HomeDir      string
	WorkspaceDir string
}

// DisableHooksSettings is the trusted Claude settings JSON that prevents a
// target repository from loading executable hooks in headless mode.
const DisableHooksSettings = `{"disableAllHooks":true}`

// ClaudeAllowedRules returns the exact allowlist used with --allowedTools for
// an auto-fix run. Read-only runs do not pass an allowlist.
func ClaudeAllowedRules(opts ClaudePermissionOptions) []string {
	rules := []string{
		"Read",
		"Grep",
		"Glob",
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
		"Bash(npm test:*)",
		"Bash(npm run test)",
		"Bash(npm run lint)",
		"Bash(npm run typecheck)",
		"Bash(npm run test:behaviors)",
		"Bash(npm run test:e2e)",
		"Bash(npm run test:preflight)",
		"Bash(npm run test:release-tools)",
		"Bash(go test:*)",
		"Bash(gofmt:*)",
	}
	if opts.AutoFix {
		rules = append(rules,
			"Edit",
			"Write",
			"Bash(git add:*)",
			"Bash(git commit:*)",
		)
		// The exact bare push is admitted; prefix rules could admit a refspec
		// targeting the base branch or force flags.
		rules = append(rules, "Bash(git push)")
	}
	return rules
}

// ClaudeDisallowedRules returns the deny list passed via --disallowedTools.
// Denies apply in both modes; the broader mutation/network denies apply to
// auto-fix runs.
func ClaudeDisallowedRules(opts ClaudePermissionOptions) []string {
	rules := []string{"ScheduleWakeup", "WebFetch", "WebSearch"}
	if !opts.AutoFix {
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
	if root := absoluteRuleRoot(opts.HomeDir); root != "" {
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
			rules = append(rules, "Edit("+root+"/"+homeFile+")")
		}
		for _, homeDir := range []string{".config", ".claude", ".ssh", ".local", ".opencode"} {
			rules = append(rules, "Edit("+root+"/"+homeDir+"/**)")
		}
	}
	if root := absoluteRuleRoot(opts.WorkspaceDir); root != "" {
		for _, sensitiveDir := range []string{
			".git",
			".claude",
			".husky",
			".github/actions",
			".github/prompts",
			".github/workflows",
			"patches",
		} {
			rules = append(rules, "Edit("+root+"/"+sensitiveDir+"/**)")
		}
		for _, sensitiveFile := range []string{
			".mcp.json",
			".claude.json",
			".github/path-filters.json",
			"opencode.json",
			"opencode.jsonc",
		} {
			rules = append(rules, "Edit("+root+"/"+sensitiveFile+")")
		}
		rules = append(rules,
			"Edit("+root+"/.github/pr-reviewer-*.json)",
			"Edit("+root+"/scripts/pr-review*)",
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

// ClaudeAllowedArgs returns one shell-quoted token per allow rule. Rules must
// remain single tokens because the Claude Action re-parses claude_args.
func ClaudeAllowedArgs(opts ClaudePermissionOptions) []string {
	return quoteRules(ClaudeAllowedRules(opts))
}

// ClaudeDisallowedArgs returns one shell-quoted token per deny rule.
func ClaudeDisallowedArgs(opts ClaudePermissionOptions) []string {
	return quoteRules(ClaudeDisallowedRules(opts))
}

func quoteRules(rules []string) []string {
	out := make([]string, len(rules))
	for i, rule := range rules {
		out[i] = "'" + strings.ReplaceAll(rule, "'", `'\''`) + "'"
	}
	return out
}

func absoluteRuleRoot(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	normalized := filepath.ToSlash(dir)
	normalized = strings.TrimRight(normalized, "/")
	if normalized == "" {
		return ""
	}
	return "//" + strings.TrimLeft(normalized, "/")
}
