package policy

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func ruleIndex(rules []PermissionRule, action, resource, effect string) int {
	for i, rule := range rules {
		if rule.Action == action && rule.Resource == resource && rule.Effect == effect {
			return i
		}
	}
	return -1
}

func TestOpenCodeReadOnlyPermissions(t *testing.T) {
	rules := OpenCodePermissions(OpenCodePermissionOptions{
		AutoFix:   false,
		DiffBase:  "abc1234",
		DiffTip:   "def5678",
		RangeBase: "bbb2222",
		RangeHead: "def5678",
	})
	if ruleIndex(rules, "external_directory", "*", "deny") < 0 {
		t.Fatal("read-only must deny external_directory")
	}
	if ruleIndex(rules, "shell", "*", "deny") < 0 {
		t.Fatal("read-only must deny shell by default")
	}
	if ruleIndex(rules, "shell", "git diff abc1234..def5678*", "allow") < 0 {
		t.Fatal("read-only must allow the pinned DIFF_BASE..DIFF_TIP diff")
	}
	if ruleIndex(rules, "shell", "git diff --stat abc1234..def5678*", "allow") < 0 ||
		ruleIndex(rules, "shell", "git diff --name-only abc1234..def5678*", "allow") < 0 {
		t.Fatal("read-only must allow pinned diff stat/name-only")
	}
	if ruleIndex(rules, "shell", "git diff bbb2222..def5678*", "allow") < 0 {
		t.Fatal("read-only must allow the incremental range")
	}
	if ruleIndex(rules, "shell", "git diff *", "allow") >= 0 {
		t.Fatal("read-only must not allow unbounded git diff")
	}
	for _, rule := range rules {
		if rule.Action == "shell" {
			if rule.Resource == "git diff abc1234..HEAD*" || strings.HasPrefix(rule.Resource, "git diff aaa1111..") {
				t.Fatalf("unexpected diff range rule: %q", rule.Resource)
			}
			if rule.Resource == "git blame *" {
				t.Fatal("git blame must not be allowed")
			}
		}
	}
	for _, resource := range []string{"git *--no-index*", "git *--output*", "git *--ext-diff*"} {
		if ruleIndex(rules, "shell", resource, "deny") < 0 {
			t.Errorf("read-only must deny %q", resource)
		}
	}
	if ruleIndex(rules, "read", "*.env", "deny") < 0 || ruleIndex(rules, "read", "*.env.*", "deny") < 0 || ruleIndex(rules, "read", "*.env.example", "allow") < 0 {
		t.Fatal("read-only dotenv permissions missing")
	}
	for _, action := range []string{"webfetch", "websearch"} {
		if ruleIndex(rules, action, "*", "deny") < 0 || ruleIndex(rules, action, "*", "allow") >= 0 {
			t.Fatalf("read-only must deny outbound tool %s: %+v", action, rules)
		}
	}
	if ruleIndex(rules, "question", "*", "deny") < 0 {
		t.Fatal("question deny missing")
	}
	subagentDeny := ruleIndex(rules, "subagent", "*", "deny")
	if subagentDeny < 0 {
		t.Fatal("read-only must deny subagents")
	}
	lastAllow := -1
	for i, rule := range rules {
		if rule.Effect == "allow" {
			lastAllow = i
		}
	}
	if subagentDeny <= lastAllow {
		t.Fatalf("subagent deny at %d must come after every allow (last %d)", subagentDeny, lastAllow)
	}
}

func TestOpenCodeAutoFixPermissions(t *testing.T) {
	rules := OpenCodePermissions(OpenCodePermissionOptions{AutoFix: true, DiffBase: "abc1234", DiffTip: "def5678"})
	for _, rule := range rules {
		if rule.Action == "external_directory" && rule.Effect == "deny" {
			t.Fatal("auto-fix must not deny external_directory")
		}
		if rule.Action == "shell" && rule.Effect == "deny" {
			t.Fatalf("auto-fix must not inherit read-only shell denies: %+v", rule)
		}
		if rule.Action == "subagent" {
			t.Fatalf("auto-fix must not deny subagents: %+v", rule)
		}
	}
	if ruleIndex(rules, "shell", "git diff *", "allow") < 0 {
		t.Fatal("auto-fix must allow unbounded git diff")
	}
	for _, action := range []string{"webfetch", "websearch"} {
		if ruleIndex(rules, action, "*", "deny") < 0 || ruleIndex(rules, action, "*", "allow") >= 0 {
			t.Fatalf("auto-fix must deny outbound tool %s: %+v", action, rules)
		}
	}
	if ruleIndex(rules, "question", "*", "deny") < 0 {
		t.Fatal("auto-fix still denies interactive question")
	}
}

func TestClaudePermissionRules(t *testing.T) {
	readOnlyAllowed := ClaudeAllowedRules(ClaudePermissionOptions{AutoFix: false})
	readOnlyDenied := ClaudeDisallowedRules(ClaudePermissionOptions{AutoFix: false})
	for _, want := range []string{"ScheduleWakeup", "WebFetch", "WebSearch"} {
		if !containsString(readOnlyDenied, want) {
			t.Fatalf("read-only disallowed missing %q: %v", want, readOnlyDenied)
		}
	}
	for _, rule := range readOnlyAllowed {
		for _, banned := range []string{"Edit", "Write", "Bash(git add:*)", "Bash(git commit:*)", "Bash(git push)"} {
			if rule == banned {
				t.Fatalf("read-only allowed rules must not include %q", banned)
			}
		}
	}
	opts := ClaudePermissionOptions{
		AutoFix:      true,
		HomeDir:      "/home/runner/",
		WorkspaceDir: "/home/runner/work/repo/repo",
	}
	allowed := ClaudeAllowedRules(opts)
	denied := ClaudeDisallowedRules(opts)
	for _, want := range []string{
		"Read", "Grep", "Glob", "Edit", "Write", "TodoWrite", "Agent", "Skill",
		"Bash(git status:*)", "Bash(git add:*)", "Bash(git commit:*)",
		"Bash(git rev-parse:*)", "Bash(npm test:*)", "Bash(go test:*)", "Bash(gofmt:*)",
		"Bash(git push)",
	} {
		if !containsString(allowed, want) {
			t.Errorf("auto-fix allowed rules missing %q", want)
		}
	}
	for _, banned := range []string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)", "Bash(node:*)", "Bash(npx:*)"} {
		if containsString(allowed, banned) {
			t.Errorf("auto-fix allowed rules must not include %q", banned)
		}
	}
	for _, want := range []string{
		"ScheduleWakeup", "WebFetch", "WebSearch",
		"Edit(.git/**)", "Edit(**/.git/**)", "Edit(.claude/**)", "Edit(.husky/**)",
		"Edit(.mcp.json)", "Edit(.claude.json)",
		"Edit(.github/actions/**)", "Edit(.github/path-filters.json)",
		"Edit(.github/pr-reviewer-*.json)", "Edit(.github/prompts/**)",
		"Edit(scripts/pr-review*)", "Edit(patches/**)",
		"Edit(//home/runner/.gitconfig)", "Edit(//home/runner/.local/**)",
		"Edit(//home/runner/work/repo/repo/.git/**)",
		"Edit(//home/runner/work/repo/repo/.mcp.json)",
		"Edit(//home/runner/work/repo/repo/scripts/pr-review*)",
		"Bash(curl:*)", "Bash(gh api:*)", "Bash(git checkout:*)",
		"Bash(git push -*)", "Bash(git push origin:*)", "Bash(npm ci:*)", "Bash(npx:*)", "Bash(node:*)",
	} {
		if !containsString(denied, want) {
			t.Errorf("auto-fix denied rules missing %q", want)
		}
	}
	// Deliberately absent: a deny prefix that would shadow the exact bare push
	// allowed by the allowlist.
	if containsString(denied, "Bash(git push:*)") {
		t.Fatal("git push prefix deny would shadow allowed bare git push")
	}
	for _, bad := range []string{"Bash(git push:*)", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"} {
		if containsString(denied, bad) {
			t.Errorf("denied rules must not contain %q", bad)
		}
	}
	var settings map[string]bool
	if err := json.Unmarshal([]byte(DisableHooksSettings), &settings); err != nil {
		t.Fatalf("DisableHooksSettings is not valid JSON: %v", err)
	}
	if !settings["disableAllHooks"] {
		t.Fatalf("DisableHooksSettings = %s", DisableHooksSettings)
	}
	quoted := ClaudeAllowedArgs(opts)
	if len(quoted) != len(allowed) || !containsString(quoted, "'Bash(git push)'") {
		t.Fatalf("ClaudeAllowedArgs mismatch: %v", quoted)
	}
	if len(ClaudeDisallowedArgs(opts)) != len(denied) {
		t.Fatal("ClaudeDisallowedArgs length mismatch")
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestOpenCodeShellModesLocal(t *testing.T) {
	base := OpenCodePermissionOptions{
		DiffBase:  "abc1234",
		DiffTip:   "def5678",
		RangeBase: "bbb2222",
		RangeHead: "def5678",
	}
	defaultRules := OpenCodePermissions(base)
	readOnly := base
	readOnly.ShellMode = "read-only"
	if !reflect.DeepEqual(defaultRules, OpenCodePermissions(readOnly)) {
		t.Fatal("read-only shell mode changed default permission rules")
	}

	allowlist := base
	allowlist.ShellMode = "allowlist"
	allowlist.AllowedShellCommands = []string{"go test *", "npm run lint"}
	rules := OpenCodePermissions(allowlist)
	shellDeny := ruleIndex(rules, "shell", "*", "deny")
	if shellDeny < 0 {
		t.Fatal("allowlist mode must keep shell * deny")
	}
	for _, command := range allowlist.AllowedShellCommands {
		idx := ruleIndex(rules, "shell", command, "allow")
		if idx <= shellDeny {
			t.Errorf("allowlisted %q at %d must follow shell deny %d", command, idx, shellDeny)
		}
		for _, denied := range []string{"git *--no-index*", "git *--output*", "git *--ext-diff*"} {
			denyIdx := ruleIndex(rules, "shell", denied, "deny")
			if denyIdx <= idx {
				t.Errorf("dangerous deny %q at %d must follow allowlisted %q at %d", denied, denyIdx, command, idx)
			}
		}
	}
	for _, resource := range []string{"git diff abc1234..def5678*", "git diff --stat abc1234..def5678*", "git log *", "git show *"} {
		if ruleIndex(rules, "shell", resource, "allow") < 0 {
			t.Errorf("allowlist mode missing pinned read rule %q", resource)
		}
	}
	questionDeny := ruleIndex(rules, "question", "*", "deny")
	subagentDeny := ruleIndex(rules, "subagent", "*", "deny")
	if questionDeny < 0 || subagentDeny <= questionDeny {
		t.Fatalf("allowlist mode denies out of order: question=%d subagent=%d", questionDeny, subagentDeny)
	}
	for _, command := range allowlist.AllowedShellCommands {
		idx := ruleIndex(rules, "shell", command, "allow")
		if idx >= questionDeny {
			t.Errorf("allowlisted %q at %d must precede question deny %d", command, idx, questionDeny)
		}
	}

	full := base
	full.ShellMode = "full"
	fullRules := OpenCodePermissions(full)
	if ruleIndex(fullRules, "shell", "*", "allow") < 0 {
		t.Fatal("full mode must allow shell *")
	}
	if ruleIndex(fullRules, "shell", "*", "deny") >= 0 {
		t.Fatal("full mode must omit shell * deny")
	}
	for _, rule := range fullRules {
		if rule.Action == "shell" && rule.Effect == "deny" {
			t.Errorf("full mode must not include shell denies: %+v", rule)
		}
	}
	if ruleIndex(fullRules, "read", "*.env", "deny") < 0 || ruleIndex(fullRules, "read", "*.env.*", "deny") < 0 ||
		ruleIndex(fullRules, "read", "*.env.example", "allow") < 0 {
		t.Fatal("full mode must keep dotenv read rules")
	}
	if ruleIndex(fullRules, "external_directory", "*", "deny") < 0 {
		t.Fatal("full mode must deny external_directory")
	}
	if ruleIndex(fullRules, "question", "*", "deny") < 0 {
		t.Fatal("full mode must deny question")
	}
	lastAllow := -1
	for i, rule := range fullRules {
		if rule.Effect == "allow" {
			lastAllow = i
		}
	}
	if idx := ruleIndex(fullRules, "subagent", "*", "deny"); idx < 0 || idx <= lastAllow {
		t.Fatalf("full mode subagent deny at %d must follow last allow %d", idx, lastAllow)
	}
}
