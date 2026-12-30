package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func hasRule(rules []PermissionRule, action, resource, effect string) bool {
	for _, rule := range rules {
		if rule.Action == action && rule.Resource == resource && rule.Effect == effect {
			return true
		}
	}
	return false
}

func ruleIndex(rules []PermissionRule, action, resource, effect string) int {
	for i, rule := range rules {
		if rule.Action == action && rule.Resource == resource && rule.Effect == effect {
			return i
		}
	}
	return -1
}

func TestBuildConfigReadOnlyPolicy(t *testing.T) {
	config, err := BuildConfig(ConfigOptions{
		MaxSteps:  20,
		DiffBase:  "abc1234",
		DiffTip:   "def5678",
		RangeBase: "bbb2222",
		RangeHead: "def5678",
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if got := config.Websearch["provider"]; got != "exa" {
		t.Fatalf("websearch provider = %q, want exa", got)
	}
	build := config.Agents["build"]
	if build.Steps != 20 {
		t.Fatalf("build steps = %d, want 20", build.Steps)
	}
	if !hasRule(build.Permissions, "question", "*", "deny") {
		t.Fatalf("build agent must deny questions: %+v", build.Permissions)
	}
	for _, action := range []string{"read", "glob", "grep", "skill"} {
		if !hasRule(config.Permissions, action, "*", "allow") {
			t.Errorf("missing allow rule for %s", action)
		}
	}
	for _, action := range []string{"webfetch", "websearch"} {
		if hasRule(config.Permissions, action, "*", "allow") {
			t.Errorf("outbound tool %s must not be allowed by default", action)
		}
		if !hasRule(config.Permissions, action, "*", "deny") {
			t.Errorf("missing deny rule for outbound tool %s", action)
		}
		deny := ruleIndex(config.Permissions, action, "*", "deny")
		lastAllow := -1
		for i, rule := range config.Permissions {
			if rule.Effect == "allow" {
				lastAllow = i
			}
		}
		if deny <= lastAllow {
			t.Errorf("%s deny index %d must follow last allow %d", action, deny, lastAllow)
		}
	}
	if !hasRule(config.Permissions, "external_directory", "*", "deny") {
		t.Error("read-only reviews must deny external directories")
	}
	if !hasRule(config.Permissions, "read", "*.env", "deny") {
		t.Error("expected dotenv read deny")
	}
	if !hasRule(config.Permissions, "read", "*.env.example", "allow") {
		t.Error("expected dotenv example allow")
	}
	if !hasRule(config.Permissions, "question", "*", "deny") {
		t.Error("expected global question deny for subagents")
	}
	rules := config.Permissions
	shellDeny := ruleIndex(rules, "shell", "*", "deny")
	if shellDeny < 0 {
		t.Fatal("read-only review must deny shell by default")
	}
	for _, command := range []string{"git log", "git show", "git status", "git rev-parse", "git ls-files", "git merge-base"} {
		allow := ruleIndex(rules, "shell", command+" *", "allow")
		if allow <= shellDeny {
			t.Errorf("%s allow index %d must follow shell deny %d", command, allow, shellDeny)
		}
	}
	for _, prefix := range []string{"git diff abc1234..def5678*", "git diff --stat abc1234..def5678*", "git diff --name-only abc1234..def5678*", "git diff bbb2222..def5678*", "git diff --stat bbb2222..def5678*"} {
		idx := ruleIndex(rules, "shell", prefix, "allow")
		if idx <= shellDeny {
			t.Errorf("bounded diff rule %q index %d must follow shell deny", prefix, idx)
		}
	}
	if hasRule(rules, "shell", "git diff *", "allow") {
		t.Error("read-only review must not allow unbounded git diff")
	}
	if hasRule(rules, "shell", "git blame *", "allow") {
		t.Error("git blame must not be allowed")
	}
	lastAllow := -1
	for i, rule := range rules {
		if rule.Effect == "allow" {
			lastAllow = i
		}
	}
	for _, resource := range []string{"git *--no-index*", "git *--output*", "git *--ext-diff*"} {
		idx := ruleIndex(rules, "shell", resource, "deny")
		if idx < 0 || idx <= lastAllow {
			t.Errorf("%s deny index %d must follow last allow %d", resource, idx, lastAllow)
		}
	}
	subagentDeny := ruleIndex(rules, "subagent", "*", "deny")
	if subagentDeny < 0 || subagentDeny <= lastAllow {
		t.Errorf("subagent deny index %d must follow last allow %d", subagentDeny, lastAllow)
	}
}

func TestBuildConfigAutoFixPolicy(t *testing.T) {
	config, err := BuildConfig(ConfigOptions{AutoFix: true})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if !hasRule(config.Permissions, "external_directory", "*", "allow") {
		t.Error("auto-fix should allow external directories")
	}
	if hasRule(config.Permissions, "shell", "*", "deny") {
		t.Error("auto-fix must not inherit read-only shell deny")
	}
	if !hasRule(config.Permissions, "shell", "git diff *", "allow") {
		t.Error("auto-fix must keep unbounded git diff")
	}
	for _, rule := range config.Permissions {
		if rule.Action == "subagent" {
			t.Errorf("auto-fix must not deny subagents: %+v", rule)
		}
		if rule.Action == "shell" && rule.Effect == "deny" {
			t.Errorf("auto-fix must not deny shell: %+v", rule)
		}
	}
	for _, action := range []string{"webfetch", "websearch"} {
		if !hasRule(config.Permissions, action, "*", "deny") {
			t.Errorf("auto-fix must deny outbound tool %s", action)
		}
		if hasRule(config.Permissions, action, "*", "allow") {
			t.Errorf("auto-fix must not allow outbound tool %s", action)
		}
	}
	if config.Agents["build"].Steps != DefaultMaxSteps {
		t.Fatalf("default steps = %d", config.Agents["build"].Steps)
	}
}

func TestBuildConfigModelOptions(t *testing.T) {
	model := "openrouter/deepseek/deepseek-v4.1-flash"
	body := map[string]any{
		"provider":      map[string]any{"order": []any{"DeepSeek"}, "allow_fallbacks": false},
		"transforms":    []any{"middle-out"},
		"max_tokens":    json.Number("4096"),
		"temperature":   json.Number("0"),
		"unknown_extra": true,
	}
	options := map[string]any{model: map[string]any{"openrouter": body}}
	config, err := BuildConfig(ConfigOptions{Model: model, Provider: "openrouter", ModelOptions: options})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	models := config.Providers["openrouter"].(map[string]any)["models"].(map[string]any)
	got, ok := models["deepseek/deepseek-v4.1-flash"]
	if !ok {
		t.Fatalf("missing model config: %#v", models)
	}
	wantBody := map[string]any{}
	encoded, _ := json.Marshal(body)
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	_ = decoder.Decode(&wantBody)
	if !reflect.DeepEqual(got, map[string]any{"body": wantBody}) {
		t.Fatalf("model body = %#v, want %#v", got, map[string]any{"body": wantBody})
	}

	structured := map[string]any{
		model: map[string]any{
			"openrouter": map[string]any{
				"settings": map[string]any{"reasoningEffort": "high"},
				"headers":  map[string]any{"X-Team": "review"},
				"body":     map[string]any{"provider": map[string]any{"sort": "price"}},
			},
		},
	}
	config, err = BuildConfig(ConfigOptions{Model: model, Provider: "openrouter", ModelOptions: structured})
	if err != nil {
		t.Fatalf("BuildConfig structured: %v", err)
	}
	models = config.Providers["openrouter"].(map[string]any)["models"].(map[string]any)
	wantStructured := structured[model].(map[string]any)["openrouter"].(map[string]any)
	if !reflect.DeepEqual(models["deepseek/deepseek-v4.1-flash"], wantStructured) {
		t.Fatalf("structured config = %#v, want %#v", models["deepseek/deepseek-v4.1-flash"], wantStructured)
	}

	config, err = BuildConfig(ConfigOptions{
		Model:        model + "#high",
		Provider:     "openrouter",
		Effort:       "high",
		ModelOptions: options,
	})
	if err != nil {
		t.Fatalf("BuildConfig variant: %v", err)
	}
	models = config.Providers["openrouter"].(map[string]any)["models"].(map[string]any)
	if _, exists := models["deepseek/deepseek-v4.1-flash"]; !exists {
		t.Fatalf("variant suffix must be stripped from config key: %#v", models)
	}
	if _, exists := models["deepseek/deepseek-v4.1-flash#high"]; exists {
		t.Fatal("variant suffix leaked into config key")
	}
}

func TestBuildConfigModelOptionsErrors(t *testing.T) {
	validModel := "openrouter/deepseek/deepseek-v4.1-flash"
	cases := []struct {
		name    string
		options any
		want    string
	}{
		{name: "invalid JSON", options: "not-json", want: "PR_REVIEW_MODEL_OPTIONS must be a JSON object"},
		{name: "array root", options: []any{"x"}, want: "PR_REVIEW_MODEL_OPTIONS must be a JSON object"},
		{name: "non-object provider value", options: map[string]any{validModel: map[string]any{"openrouter": "bad"}}, want: "must be an object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildConfig(ConfigOptions{Model: validModel, Provider: "openrouter", ModelOptions: tc.options})
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, review.ErrInvalidRequest) {
				t.Fatalf("error class = %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
	if options, err := ParseModelOptions(""); err != nil || options != nil {
		t.Fatalf("ParseModelOptions empty = %#v, %v", options, err)
	}
	if options, err := ParseModelOptions(`{"m":{"p":{"body":{}}}}`); err != nil || options == nil {
		t.Fatalf("ParseModelOptions valid = %#v, %v", options, err)
	}
	if _, err := ParseModelOptions("[]"); err == nil {
		t.Fatal("ParseModelOptions array should fail")
	}
}

func TestBuildConfigContentJSONAndRedaction(t *testing.T) {
	content, err := BuildConfigContent(ConfigOptions{MaxSteps: 7, DiffBase: "aaaaaaa", DiffTip: "bbbbbbb"})
	if err != nil {
		t.Fatalf("BuildConfigContent: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("config content is not JSON: %v", err)
	}
	if decoded["websearch"].(map[string]any)["provider"] != "exa" {
		t.Fatalf("unexpected config: %#v", decoded)
	}

	secretConfig := map[string]any{
		"headers": map[string]any{"Authorization": "Bearer manifest-secret"},
		"body": map[string]any{
			"apiKey":          "manifest-secret",
			"authToken":       "manifest-secret",
			"secretKey":       "manifest-secret",
			"private_key":     "manifest-secret",
			"access_key_id":   "manifest-secret",
			"secretAccessKey": "manifest-secret",
			"passphrase":      "manifest-secret",
			"temperature":     0,
			"maxTokens":       4096,
		},
	}
	redacted := RedactHarnessConfig(secretConfig).(map[string]any)
	headers := redacted["headers"].(map[string]any)
	if headers["Authorization"] != "<redacted>" {
		t.Fatalf("header not redacted: %#v", headers)
	}
	body := redacted["body"].(map[string]any)
	for _, key := range []string{"apiKey", "authToken", "secretKey", "private_key", "access_key_id", "secretAccessKey", "passphrase"} {
		if body[key] != "<redacted>" {
			t.Errorf("%s not redacted: %#v", key, body[key])
		}
	}
	if fmt.Sprint(body["temperature"]) != "0" || fmt.Sprint(body["maxTokens"]) != "4096" {
		t.Errorf("non-secret fields altered: %#v", body)
	}
	encodedRedacted, _ := json.Marshal(redacted)
	if strings.Contains(string(encodedRedacted), "manifest-secret") {
		t.Fatalf("redacted config leaked secret: %s", encodedRedacted)
	}
	if secretConfig["body"].(map[string]any)["apiKey"] != "manifest-secret" {
		t.Fatal("RedactHarnessConfig mutated its input")
	}
}

func TestBuildConfigShellModesLocal(t *testing.T) {
	base := ConfigOptions{DiffBase: "abc1234", DiffTip: "def5678"}
	readOnly := base
	readOnly.ShellMode = "read-only"
	defaultConfig, err := BuildConfig(base)
	if err != nil {
		t.Fatalf("BuildConfig default: %v", err)
	}
	readOnlyConfig, err := BuildConfig(readOnly)
	if err != nil {
		t.Fatalf("BuildConfig read-only: %v", err)
	}
	if !reflect.DeepEqual(defaultConfig.Permissions, readOnlyConfig.Permissions) {
		t.Fatal("read-only shell mode changed default OpenCode permissions")
	}

	allowlist := base
	allowlist.ShellMode = "allowlist"
	allowlist.AllowedShellCommands = []string{" go test * ", "npm run lint"}
	allowConfig, err := BuildConfig(allowlist)
	if err != nil {
		t.Fatalf("BuildConfig allowlist: %v", err)
	}
	rules := allowConfig.Permissions
	shellDeny := ruleIndex(rules, "shell", "*", "deny")
	if shellDeny < 0 {
		t.Fatal("allowlist must keep shell * deny")
	}
	lastAllowed := -1
	for _, command := range []string{"go test *", "npm run lint"} {
		idx := ruleIndex(rules, "shell", command, "allow")
		if idx <= shellDeny {
			t.Errorf("allowlisted %q index %d must follow shell deny %d", command, idx, shellDeny)
		}
		lastAllowed = idx
	}
	for _, denied := range []string{"git *--no-index*", "git *--output*", "git *--ext-diff*"} {
		idx := ruleIndex(rules, "shell", denied, "deny")
		if idx <= lastAllowed {
			t.Errorf("dangerous deny %q index %d must follow allowlist rules", denied, idx)
		}
	}
	if ruleIndex(rules, "shell", "git diff abc1234..def5678*", "allow") < 0 {
		t.Fatal("allowlist must keep pinned diff rule")
	}
	if ruleIndex(rules, "question", "*", "deny") < 0 || ruleIndex(rules, "subagent", "*", "deny") < 0 {
		t.Fatal("allowlist must keep question and subagent denies")
	}

	full := base
	full.ShellMode = "full"
	fullConfig, err := BuildConfig(full)
	if err != nil {
		t.Fatalf("BuildConfig full: %v", err)
	}
	fullRules := fullConfig.Permissions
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
	if ruleIndex(fullRules, "external_directory", "*", "deny") < 0 ||
		ruleIndex(fullRules, "question", "*", "deny") < 0 ||
		ruleIndex(fullRules, "subagent", "*", "deny") < 0 {
		t.Fatal("full mode must keep external_directory, question, and subagent denies")
	}

	for _, invalid := range []ConfigOptions{
		{ShellMode: "unknown"},
		{ShellMode: "allowlist"},
		{ShellMode: "read-only", AllowedShellCommands: []string{"go test *"}},
		{ShellMode: "allowlist", AllowedShellCommands: []string{"*"}},
	} {
		if _, err := BuildConfig(invalid); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("BuildConfig(%+v) error = %v, want invalid request", invalid, err)
		}
	}
}
