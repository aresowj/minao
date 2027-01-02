package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeDiscovery struct {
	env               map[string]bool
	home              string
	paths             map[string]bool
	profileAuth       map[string]bool
	probes            map[string]ProbeResult
	defaultProbe      ProbeResult
	probeCalls        []ProbeRequest
	envChecks         []string
	profileAuthChecks []string
}

func newFakeDiscovery() *fakeDiscovery {
	return &fakeDiscovery{
		env:         make(map[string]bool),
		paths:       make(map[string]bool),
		profileAuth: make(map[string]bool),
		probes:      make(map[string]ProbeResult),
	}
}

func (d *fakeDiscovery) HasEnv(name string) bool {
	d.envChecks = append(d.envChecks, name)
	return d.env[name]
}

func (d *fakeDiscovery) HomeDir() (string, error) {
	if d.home == "" {
		return "/home/test-user", nil
	}
	return d.home, nil
}

func fakeDiscoveryPath(path string) string {
	return filepath.ToSlash(path)
}

func (d *fakeDiscovery) Exists(path string) bool {
	return d.paths[fakeDiscoveryPath(path)]
}

func (d *fakeDiscovery) ProfileHasAuth(path, key string) bool {
	normalized := fakeDiscoveryPath(path) + "|" + key
	d.profileAuthChecks = append(d.profileAuthChecks, normalized)
	return d.profileAuth[normalized]
}

func (d *fakeDiscovery) setProfileAuth(path, key string) {
	d.profileAuth[fakeDiscoveryPath(path)+"|"+key] = true
}

func (d *fakeDiscovery) Probe(ctx context.Context, request ProbeRequest) ProbeResult {
	d.probeCalls = append(d.probeCalls, request)
	if result, ok := d.probes[request.Provider+":"+request.Model]; ok {
		return result
	}
	if result, ok := d.probes[request.Provider]; ok {
		return result
	}
	return d.defaultProbe
}

func mustDefaultRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	return reg
}

func TestEmbeddedRegistryDefaults(t *testing.T) {
	reg := mustDefaultRegistry(t)
	if reg.Version != RegistryVersion || RegistryVersion != 2 {
		t.Fatalf("version = %d, want 2", reg.Version)
	}
	if reg.DefaultProvider != "opencode" {
		t.Fatalf("defaultProvider = %q", reg.DefaultProvider)
	}
	if reg.AllowCommentModelOverride {
		t.Fatal("allowCommentModelOverride must be false")
	}
	if len(reg.ReviewLabels) == 0 {
		t.Fatal("reviewLabels must be present")
	}
	if _, genericLabel := reg.ReviewLabels["ai-review"]; genericLabel {
		t.Fatal("the generic ai-review label must not be hardcoded to a provider")
	}
	if reg.ReviewLabels["ai-review:anthropic"] != "anthropic" {
		t.Fatalf("ai-review:anthropic = %q", reg.ReviewLabels["ai-review:anthropic"])
	}

	wantProviders := []string{"anthropic", "commandcode", "deepseek", "opencode", "opencode-go", "openrouter", "vercel", "vercel-token-pass"}
	gotProviders := sortedKeys(reg.Providers)
	if strings.Join(gotProviders, ",") != strings.Join(wantProviders, ",") {
		t.Fatalf("providers = %v, want %v", gotProviders, wantProviders)
	}
	wantFallback := []FallbackEntry{
		{Provider: "opencode", Model: "opencode/deepseek-v4.1-flash"},
		{Provider: "commandcode", Model: "commandcode/deepseek/deepseek-v4.1-flash"},
		{Provider: "opencode-go", Model: "opencode-go/deepseek-v4.1-flash"},
		{Provider: "openrouter", Model: "openrouter/deepseek/deepseek-v4.1-flash"},
		{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
		{Provider: "vercel", Model: "vercel/deepseek/deepseek-v4.1-flash"},
		{Provider: "vercel-token-pass", Model: "vercel-token-pass/deepseek/deepseek-v4.1-flash"},
	}
	if len(reg.FallbackList) != len(wantFallback) {
		t.Fatalf("fallbackList len = %d, want %d", len(reg.FallbackList), len(wantFallback))
	}
	for i, want := range wantFallback {
		if reg.FallbackList[i] != want {
			t.Errorf("fallbackList[%d] = %+v, want %+v", i, reg.FallbackList[i], want)
		}
		if want.Provider == "anthropic" || want.Provider == "claude" {
			t.Error("manual-only Anthropic must not be in fallbackList")
		}
	}

	anthropic := reg.Providers["anthropic"]
	if !anthropic.ManualOnly || anthropic.Harness != "claude" || anthropic.OpenWeight || anthropic.Model != "opus" || anthropic.Effort != "medium" {
		t.Fatalf("unexpected anthropic provider: %+v", anthropic)
	}
	expectedModels := map[string]string{
		"commandcode":       "commandcode/deepseek/deepseek-v4.1-flash",
		"deepseek":          "deepseek/deepseek-flash",
		"opencode":          "opencode/deepseek-v4.1-flash",
		"opencode-go":       "opencode-go/deepseek-v4.1-flash",
		"openrouter":        "openrouter/deepseek/deepseek-v4.1-flash",
		"vercel":            "vercel/deepseek/deepseek-v4.1-flash",
		"vercel-token-pass": "vercel-token-pass/deepseek/deepseek-v4.1-flash",
	}
	for name, model := range expectedModels {
		p := reg.Providers[name]
		if p.Model != model {
			t.Errorf("%s model = %q, want %q", name, p.Model, model)
		}
		if p.Harness != "opencode" || !p.OpenWeight {
			t.Errorf("%s must be openWeight on opencode: %+v", name, p)
		}
	}

	for _, name := range []string{"claude", "opencode", "codex", "http"} {
		h, ok := reg.Harnesses[name]
		if !ok {
			t.Fatalf("missing harness %q", name)
		}
		if !h.Capabilities.ReadOnly || h.Capabilities.MaxInputBytes <= 0 || h.Capabilities.MaxTimeoutSeconds <= 0 {
			t.Errorf("harness %q must declare bounded read-only capabilities: %+v", name, h.Capabilities)
		}
	}
	if reg.Harnesses["claude"].OptIn || reg.Harnesses["opencode"].OptIn {
		t.Fatal("legacy harnesses must not be marked opt-in")
	}
	if !reg.Harnesses["codex"].OptIn || reg.Harnesses["codex"].Binary != "codex" {
		t.Fatalf("unexpected codex harness: %+v", reg.Harnesses["codex"])
	}
	if !reg.Harnesses["http"].OptIn || reg.Harnesses["http"].Kind != "http" || reg.Harnesses["http"].Binary != "" {
		t.Fatalf("unexpected http harness: %+v", reg.Harnesses["http"])
	}
	if reg.Harnesses["claude"].InstallNpmVersion != "2.1.330" || reg.Harnesses["opencode"].InstallNpmVersion != "2.4.2" {
		t.Fatal("legacy harness npm pins changed")
	}
	if reg.Harnesses["opencode"].MaxSteps != 20 || reg.Harnesses["claude"].TimeoutSeconds != 1200 {
		t.Fatal("legacy harness budgets changed")
	}

	resolved, err := reg.ValidateProvider("OpenRouter")
	if err != nil {
		t.Fatalf("ValidateProvider(OpenRouter): %v", err)
	}
	if resolved.Name != "openrouter" || resolved.HarnessName != "opencode" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if _, err := reg.ValidateProvider("claude"); err == nil || !strings.Contains(err.Error(), "Unsupported provider") || !strings.Contains(err.Error(), "Supported providers:") {
		t.Fatalf("ValidateProvider(claude) error = %v", err)
	}

	// DefaultRegistry must return fresh data.
	reg.Providers["commandcode"] = Provider{Harness: "claude", Model: "broken"}
	fresh := mustDefaultRegistry(t)
	if fresh.Providers["commandcode"].Harness != "opencode" {
		t.Fatal("DefaultRegistry returned shared mutable state")
	}
}

func TestEmbeddedSkillsDefaults(t *testing.T) {
	manifest, err := DefaultSkills()
	if err != nil {
		t.Fatalf("DefaultSkills: %v", err)
	}
	if manifest.Version != SkillsVersion || len(manifest.Skills) != 4 {
		t.Fatalf("manifest version=%d skills=%d", manifest.Version, len(manifest.Skills))
	}
	want := []string{"pr-review-toolkit", "code-review-and-quality", "security-review", "gha-security-review"}
	for i, skill := range manifest.Skills {
		if skill.Name != want[i] {
			t.Errorf("skills[%d].Name = %q, want %q", i, skill.Name, want[i])
		}
		lower := strings.ToLower(skill.Name + " " + skill.Path + " " + skill.Repo)
		if strings.Contains(lower, "expo") || strings.Contains(lower, "react-native") {
			t.Errorf("Expo-specific pin leaked into generic defaults: %+v", skill)
		}
		if len(skill.Commit) != 40 && len(skill.Commit) != 64 {
			t.Errorf("skill %q commit is not a full SHA: %q", skill.Name, skill.Commit)
		}
	}
	if strings.Contains(strings.ToLower(string(defaultSkillsJSON)), "expo") {
		t.Fatal("embedded skills asset must not contain Expo pins")
	}

	sha256Skill := manifest.Skills[0]
	sha256Skill.Commit = strings.Repeat("b", 64)
	if err := sha256Skill.Validate(); err != nil {
		t.Fatalf("valid SHA-256 skill pin rejected: %v", err)
	}
	badSkill := manifest.Skills[0]
	for _, pin := range []string{strings.Repeat("B", 64), strings.Repeat("a", 63), strings.Repeat("g", 64), strings.Repeat("a", 65)} {
		badSkill.Commit = pin
		if err := badSkill.Validate(); err == nil {
			t.Errorf("accepted invalid pin %q", pin)
		}
	}
	badSkill.Commit = "main"
	if err := badSkill.Validate(); err == nil {
		t.Fatal("non-SHA commit accepted")
	}
	badSkill = manifest.Skills[0]
	badSkill.Path = "../escape"
	if err := badSkill.Validate(); err == nil {
		t.Fatal("parent traversal accepted")
	}
	badSkill = manifest.Skills[0]
	badSkill.Path = "/absolute"
	if err := badSkill.Validate(); err == nil {
		t.Fatal("absolute path accepted")
	}
	badSkill = manifest.Skills[0]
	badSkill.Entrypoint = ""
	if err := badSkill.Validate(); err == nil {
		t.Fatal("empty entrypoint accepted")
	}
	badManifest := manifest
	badManifest.Skills = append(append([]Skill(nil), manifest.Skills...), manifest.Skills[0])
	if err := badManifest.Validate(); err == nil {
		t.Fatal("duplicate skill accepted")
	}
}

func TestProviderValidationAndAliases(t *testing.T) {
	reg := mustDefaultRegistry(t)
	reg.Aliases = map[string]string{"fast": "openrouter"}
	if err := reg.Validate(); err != nil {
		t.Fatalf("valid alias rejected: %v", err)
	}
	resolved, err := reg.ValidateProvider("FAST")
	if err != nil || resolved.Name != "openrouter" {
		t.Fatalf("alias resolution: %+v, %v", resolved, err)
	}

	aliasCases := []struct {
		name   string
		alias  string
		target string
	}{
		{"collides provider", "deepseek", "openrouter"},
		{"collides harness", "claude", "openrouter"},
		{"collides harness opencode", "opencode", "openrouter"},
		{"unknown target", "other", "missing"},
		{"alias chain", "other", "fast"},
		{"invalid name", "Bad Name", "openrouter"},
	}
	for _, tc := range aliasCases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := mustDefaultRegistry(t)
			candidate.Aliases = map[string]string{"fast": "openrouter", tc.alias: tc.target}
			if err := candidate.Validate(); err == nil {
				t.Fatalf("expected alias error for %q -> %q", tc.alias, tc.target)
			}
		})
	}

	t.Run("Claude OAuth cannot be an HTTP probe credential", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		p := candidate.Providers["anthropic"]
		p.ProbeEnvVar = "CLAUDE_CODE_OAUTH_TOKEN"
		p.AuthProbe.EnvVar = p.ProbeEnvVar
		candidate.Providers["anthropic"] = p
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "reserved for Claude Code") {
			t.Fatalf("Validate error = %v", err)
		}
	})

	t.Run("open weight invariant", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		p := candidate.Providers["commandcode"]
		p.Harness = "claude"
		candidate.Providers["commandcode"] = p
		err := candidate.Validate()
		if err == nil || !strings.Contains(err.Error(), "must use the opencode harness") {
			t.Fatalf("Validate error = %v", err)
		}
		if _, err := candidate.ValidateProvider("commandcode"); err == nil || !strings.Contains(err.Error(), "must use the opencode harness") {
			t.Fatalf("ValidateProvider error = %v", err)
		}
	})

	t.Run("missing harness", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		p := candidate.Providers["deepseek"]
		p.Harness = ""
		candidate.Providers["deepseek"] = p
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "does not declare a harness") {
			t.Fatalf("Validate error = %v", err)
		}
	})

	t.Run("manual-only cannot fall back or be default", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		candidate.FallbackList = append(candidate.FallbackList, FallbackEntry{Provider: "anthropic", Model: "opus"})
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "manual-only") {
			t.Fatalf("fallback anthropic error = %v", err)
		}
		candidate = mustDefaultRegistry(t)
		candidate.DefaultProvider = "anthropic"
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "manual-only") {
			t.Fatalf("default anthropic error = %v", err)
		}
	})

	t.Run("opt-in harness cannot be fallback", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		candidate.Providers["local-http"] = Provider{
			Harness: "http", Model: "local/model", BaseURL: "https://example.test/v1", AuthEnvVars: []string{"LOCAL_HTTP_KEY"},
		}
		candidate.FallbackList = append(candidate.FallbackList, FallbackEntry{Provider: "local-http", Model: "local/model"})
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "opt-in harness") {
			t.Fatalf("opt-in fallback error = %v", err)
		}
		candidate = mustDefaultRegistry(t)
		candidate.Providers["local-codex"] = Provider{Harness: "codex", Model: "gpt-5.4-codex", AuthEnvVars: []string{"CODEX_API_KEY"}}
		if err := candidate.Validate(); err != nil {
			t.Fatalf("valid opt-in codex provider rejected: %v", err)
		}
		if _, err := candidate.ValidateProvider("local-codex"); err != nil {
			t.Fatalf("ValidateProvider local-codex: %v", err)
		}
	})

	t.Run("policy fields cannot weaken", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		candidate.AllowCommentModelOverride = true
		if err := candidate.Validate(); err == nil {
			t.Fatal("allowCommentModelOverride=true accepted")
		}
		candidate = mustDefaultRegistry(t)
		candidate.AllowedCommentAssociations = append(candidate.AllowedCommentAssociations, "FIRST_TIME_CONTRIBUTOR")
		if err := candidate.Validate(); err == nil {
			t.Fatal("broadened comment association accepted")
		}
	})

	t.Run("secrets must be env names", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		p := candidate.Providers["openrouter"]
		p.AuthEnvVars = []string{"sk-live-secret-value"}
		candidate.Providers["openrouter"] = p
		err := candidate.Validate()
		if err == nil {
			t.Fatal("literal secret accepted in authEnvVars")
		}
		if strings.Contains(err.Error(), "sk-live-secret-value") {
			t.Fatalf("error leaked secret value: %v", err)
		}
		candidate = mustDefaultRegistry(t)
		p = candidate.Providers["commandcode"]
		p.CandidateEnvVars = []string{"UNDECLARED_KEY"}
		candidate.Providers["commandcode"] = p
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "not declared in authEnvVars") {
			t.Fatalf("undeclared candidate env error = %v", err)
		}
	})

	t.Run("capability and endpoint declarations", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		// Add a valid HTTP provider first.
		baseCaps := candidate.Harnesses["http"].Capabilities
		baseCaps.MaxInputBytes = 1000
		baseCaps.SupportedMediaTypes = []string{"image/png"}
		providerCaps := baseCaps
		providerCaps.SupportedMediaTypes = []string{"image/png"}
		candidate.Providers["local-http"] = Provider{
			Harness: "http", Model: "local/model", BaseURL: "https://example.test/v1",
			Capabilities: &providerCaps,
		}
		if err := candidate.Validate(); err != nil {
			t.Fatalf("valid narrower capability rejected: %v", err)
		}
		gotCaps, err := candidate.Capabilities("local-http")
		if err != nil || gotCaps.MaxInputBytes != 1000 || len(gotCaps.SupportedMediaTypes) != 1 {
			t.Fatalf("Capabilities = %+v, %v", gotCaps, err)
		}

		candidate = mustDefaultRegistry(t)
		wider := candidate.Harnesses["http"].Capabilities
		wider.MaxInputBytes++
		candidate.Providers["local-http"] = Provider{
			Harness: "http", Model: "local/model", BaseURL: "https://example.test/v1", Capabilities: &wider,
		}
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "must not exceed") {
			t.Fatalf("wider capability error = %v", err)
		}

		notReadOnly := baseCaps
		notReadOnly.ReadOnly = false
		candidate = mustDefaultRegistry(t)
		candidate.Providers["local-http"] = Provider{
			Harness: "http", Model: "local/model", BaseURL: "https://example.test/v1", Capabilities: &notReadOnly,
		}
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "read_only") {
			t.Fatalf("read_only=false error = %v", err)
		}

		candidate = mustDefaultRegistry(t)
		candidate.Providers["local-http"] = Provider{Harness: "http", Model: "local/model", BaseURL: "http://example.com/v1"}
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("remote http error = %v", err)
		}
		candidate = mustDefaultRegistry(t)
		candidate.Providers["local-http"] = Provider{Harness: "http", Model: "local/model", BaseURL: "http://127.0.0.1:11434/v1"}
		if err := candidate.Validate(); err != nil {
			t.Fatalf("loopback http rejected: %v", err)
		}
		candidate = mustDefaultRegistry(t)
		candidate.Providers["local-http"] = Provider{Harness: "http", Model: "local/model", BaseURL: "https://user:pass@example.test/v1"}
		if err := candidate.Validate(); err == nil || strings.Contains(err.Error(), "user:pass") {
			t.Fatalf("userinfo URL error = %v", err)
		}
		candidate = mustDefaultRegistry(t)
		candidate.Providers["deepseek"] = Provider{Harness: "opencode", OpenWeight: true, Model: "deepseek/deepseek-flash", BaseURL: "https://example.test/v1"}
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "may not declare baseURL") {
			t.Fatalf("baseURL on opencode error = %v", err)
		}
	})

	t.Run("pinned install versions", func(t *testing.T) {
		candidate := mustDefaultRegistry(t)
		h := candidate.Harnesses["opencode"]
		h.InstallNpmVersion = "latest"
		candidate.Harnesses["opencode"] = h
		if err := candidate.Validate(); err == nil || !strings.Contains(err.Error(), "exact semantic version") {
			t.Fatalf("unpinned npm install error = %v", err)
		}
	})
}

func TestInferProviderForModel(t *testing.T) {
	reg := mustDefaultRegistry(t)
	if reg.Aliases == nil {
		reg.Aliases = map[string]string{}
	}
	reg.Aliases["fast"] = "openrouter"
	cases := map[string]string{
		"opus":                                     "anthropic",
		"deepseek/deepseek-flash":                  "deepseek",
		"opencode/deepseek-v4.1-flash":             "opencode",
		"opencode-go/deepseek-v4.1-flash":          "opencode-go",
		"openrouter/deepseek/deepseek-v4.1-flash":  "openrouter",
		"commandcode/deepseek/deepseek-v4.1-flash": "commandcode",
		"vercel/deepseek/deepseek-v4.1-flash":      "vercel",
		"vercel-token-pass/custom-model":           "vercel-token-pass",
		"ai-gateway/custom-model":                  "vercel",
		"vercel-ai-gateway/custom-model":           "vercel",
		"openrouter/custom/model#high":             "openrouter",
		"anthropic/opus":                           "anthropic",
		"fast/custom-model":                        "openrouter",
		"unknown-namespace/unknown-model":          "opencode",
	}
	for model, want := range cases {
		if got := reg.InferProviderForModel(model); got != want {
			t.Errorf("InferProviderForModel(%q) = %q, want %q", model, got, want)
		}
		if got := InferProviderForModel(reg, model); got != want {
			t.Errorf("package InferProviderForModel(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestResolveProviderExplicitAndRepo(t *testing.T) {
	reg := mustDefaultRegistry(t)
	reg.Aliases = map[string]string{"fast": "openrouter"}
	discovery := newFakeDiscovery()

	selection, err := ResolveProvider(context.Background(), reg, ResolveInput{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/custom",
		RepoProvider:     "opencode",
	}, discovery)
	if err != nil {
		t.Fatalf("explicit resolve: %v", err)
	}
	if selection.Provider != "deepseek" || selection.Harness != "opencode" || selection.Model != "deepseek/custom" ||
		selection.Source != "explicit" || selection.FallbackUsed || selection.Effort != "default" {
		t.Fatalf("selection = %+v", selection)
	}
	if len(discovery.envChecks) != 0 || len(discovery.probeCalls) != 0 {
		t.Fatal("explicit selection must not probe discovery")
	}

	selection, err = ResolveProvider(context.Background(), reg, ResolveInput{
		ExplicitModel: "deepseek/deepseek-flash",
	}, discovery)
	if err != nil || selection.Provider != "deepseek" || selection.Source != "explicit" {
		t.Fatalf("model-only infer: %+v, %v", selection, err)
	}

	selection, err = ResolveProvider(context.Background(), reg, ResolveInput{ExplicitProvider: "openrouter"}, discovery)
	if err != nil || selection.Model != "openrouter/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("provider-only default model: %+v, %v", selection, err)
	}

	selection, err = ResolveProvider(context.Background(), reg, ResolveInput{ExplicitProvider: "FAST"}, discovery)
	if err != nil || selection.Provider != "openrouter" {
		t.Fatalf("alias selection: %+v, %v", selection, err)
	}

	selection, err = ResolveProvider(context.Background(), reg, ResolveInput{
		RepoProvider: "opencode",
		RepoModel:    "opencode/deepseek-v4.1-flash",
	}, discovery)
	if err != nil || selection.Provider != "opencode" || selection.Source != "repo_var" || selection.FallbackUsed {
		t.Fatalf("repo selection: %+v, %v", selection, err)
	}

	selection, err = ResolveProvider(context.Background(), reg, ResolveInput{ExplicitProvider: "anthropic"}, discovery)
	if err != nil || selection.Provider != "anthropic" || selection.Harness != "claude" || selection.Effort != "medium" || selection.Source != "explicit" {
		t.Fatalf("manual anthropic pin: %+v, %v", selection, err)
	}

	if _, err := ResolveProvider(context.Background(), reg, ResolveInput{ExplicitProvider: "missing"}, discovery); err == nil || !strings.Contains(err.Error(), "Unsupported provider") {
		t.Fatalf("unknown provider error = %v", err)
	}
	if _, err := ResolveProvider(context.Background(), reg, ResolveInput{ExplicitProvider: "deepseek", ExplicitModel: "has space"}, discovery); err == nil {
		t.Fatal("malformed model accepted")
	}

	emptyFallback := reg.Clone()
	emptyFallback.FallbackList = nil
	if _, err := ResolveProvider(context.Background(), emptyFallback, ResolveInput{}, discovery); err == nil || !strings.Contains(err.Error(), "fallbackList is empty") {
		t.Fatalf("empty fallback error = %v", err)
	}
	if _, err := ResolveProvider(context.Background(), emptyFallback, ResolveInput{ExplicitProvider: "deepseek"}, discovery); err != nil {
		t.Fatalf("explicit selection should work with empty fallback: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ResolveProvider(cancelled, reg, ResolveInput{ExplicitProvider: "deepseek"}, discovery); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
}

func TestResolveProviderFallbackAndAttempts(t *testing.T) {
	reg := mustDefaultRegistry(t)

	t.Run("first candidate", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["OPENCODE_API_KEY"] = true
		selection, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if selection.Provider != "opencode" || selection.Model != "opencode/deepseek-v4.1-flash" ||
			selection.Harness != "opencode" || selection.Source != "fallback" || !selection.FallbackUsed {
			t.Fatalf("selection = %+v", selection)
		}
		if len(selection.Attempts) != 1 || !selection.Attempts[0].OK {
			t.Fatalf("attempts = %+v", selection.Attempts)
		}
		if strings.Contains(selection.Attempts[0].Reason, "secret") {
			t.Fatal("attempt reason leaked a credential")
		}
	})

	t.Run("commandcode follows unavailable opencode", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["COMMANDCODE_API_KEY"] = true
		selection, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err != nil || selection.Provider != "commandcode" || len(selection.Attempts) != 2 {
			t.Fatalf("selection = %+v, %v", selection, err)
		}
	})

	t.Run("openrouter fallback order", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["OPENROUTER_API_KEY"] = true
		selection, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if selection.Provider != "openrouter" || len(selection.Attempts) != 4 {
			t.Fatalf("selection = %+v", selection)
		}
		for i, attempt := range selection.Attempts[:3] {
			if attempt.OK {
				t.Fatalf("attempt %d unexpectedly ok: %+v", i, attempt)
			}
			if attempt.Reason == "" {
				t.Fatalf("attempt %d missing reason", i)
			}
		}
	})

	t.Run("deepseek zero-token probe", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["DEEPSEEK_API_KEY"] = true
		discovery.probes["deepseek"] = ProbeResult{OK: true, Reason: "credential valid (balance available)"}
		selection, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if selection.Provider != "deepseek" || len(selection.Attempts) != 5 || len(discovery.probeCalls) != 1 {
			t.Fatalf("selection=%+v probes=%+v", selection, discovery.probeCalls)
		}
		if discovery.probeCalls[0].Provider != "deepseek" || discovery.probeCalls[0].Probe.Kind != "balance" {
			t.Fatalf("probe request = %+v", discovery.probeCalls[0])
		}
	})

	t.Run("probe failures never leak and exhaustive failure", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["DEEPSEEK_API_KEY"] = true
		discovery.defaultProbe = ProbeResult{OK: false, Reason: "account has no available balance"}
		discovery.env["CLAUDE_CODE_OAUTH_TOKEN"] = true
		_, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err == nil {
			t.Fatal("expected no usable provider error")
		}
		var noUsable *NoUsableProviderError
		if !errors.As(err, &noUsable) {
			t.Fatalf("error type = %T %v", err, err)
		}
		if len(noUsable.Attempts) != 7 {
			t.Fatalf("attempts = %d, want 7", len(noUsable.Attempts))
		}
		for _, attempt := range noUsable.Attempts {
			if attempt.Provider == "anthropic" || attempt.Provider == "claude" {
				t.Fatalf("manual-only provider offered by fallback: %+v", attempt)
			}
		}
		if !strings.Contains(err.Error(), "No usable provider/model found in fallbackList:") ||
			!strings.Contains(err.Error(), "account has no available balance") {
			t.Fatalf("error text = %v", err)
		}
		if strings.Contains(err.Error(), "sk-") || strings.Contains(err.Error(), "oauth") {
			t.Fatalf("error leaked credential details: %v", err)
		}
	})

	t.Run("profile auth and isolation options", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.setProfileAuth("/home/test-user/.local/share/opencode/auth.json", "deepseek")
		selection, err := ResolveProvider(context.Background(), reg, ResolveInput{}, discovery)
		if err != nil || selection.Provider != "deepseek" {
			t.Fatalf("profile auth fallback: %+v, %v", selection, err)
		}
		if len(discovery.probeCalls) != 0 {
			t.Fatal("profile auth should avoid the probe")
		}
		discovery = newFakeDiscovery()
		discovery.setProfileAuth("/home/test-user/.local/share/opencode/auth.json", "deepseek")
		if _, err := ResolveProvider(context.Background(), reg, ResolveInput{Check: CheckOptions{FreshOpenCode: true}}, discovery); err == nil {
			t.Fatal("fresh OpenCode must ignore profile auth")
		}
		discovery = newFakeDiscovery()
		discovery.setProfileAuth("/home/test-user/.local/share/opencode/auth.json", "deepseek")
		if _, err := ResolveProvider(context.Background(), reg, ResolveInput{Check: CheckOptions{DisableProfileAuth: true}}, discovery); err == nil {
			t.Fatal("disabled profile auth must be ignored")
		}
	})

	t.Run("invalid registry candidate skipped", func(t *testing.T) {
		broken := reg.Clone()
		p := broken.Providers["commandcode"]
		p.Harness = "claude"
		broken.Providers["commandcode"] = p
		broken.FallbackList = []FallbackEntry{{Provider: "commandcode", Model: "commandcode/deepseek/deepseek-v4.1-flash"}}
		_, err := ResolveProvider(context.Background(), broken, ResolveInput{}, newFakeDiscovery())
		if err == nil || !strings.Contains(err.Error(), "must use the opencode harness") {
			t.Fatalf("broken fallback error = %v", err)
		}
	})

	t.Run("cancel during fallback", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ResolveProvider(cancelled, reg, ResolveInput{}, newFakeDiscovery()); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error = %v", err)
		}
	})
}

func TestCheckCandidateUsabilityDiscoveryRules(t *testing.T) {
	reg := mustDefaultRegistry(t)
	ctx := context.Background()

	t.Run("vercel credentials and fallback order", func(t *testing.T) {
		discovery := newFakeDiscovery()
		if ok, reason := CheckCandidateUsability(ctx, reg, "vercel", "", discovery, CheckOptions{}); ok || !strings.Contains(reason, "AI_GATEWAY_API_KEY") {
			t.Fatalf("vercel without credentials = %v, %q", ok, reason)
		}
		if ok, reason := CheckCandidateUsability(ctx, reg, "vercel-token-pass", "", discovery, CheckOptions{}); ok || !strings.Contains(reason, "VERCEL_TOKEN_PASS_API_KEY") {
			t.Fatalf("vercel-token-pass without credentials = %v, %q", ok, reason)
		}
		discovery.env["VERCEL_OIDC_TOKEN"] = true
		if ok, _ := CheckCandidateUsability(ctx, reg, "vercel", "", discovery, CheckOptions{}); !ok {
			t.Fatal("vercel rejected OIDC credential")
		}
		if ok, _ := CheckCandidateUsability(ctx, reg, "vercel-token-pass", "", discovery, CheckOptions{}); !ok {
			t.Fatal("vercel-token-pass rejected OIDC credential")
		}
		discovery.env["AI_GATEWAY_API_KEY"] = true
		selection, err := ResolveProvider(ctx, reg, ResolveInput{}, discovery)
		if err != nil || selection.Provider != "vercel" || selection.Model != reg.Providers["vercel"].Model {
			t.Fatalf("vercel fallback selection = %+v, %v", selection, err)
		}
		discovery.env["VERCEL_TOKEN_PASS_API_KEY"] = true
		selection, err = ResolveProvider(ctx, reg, ResolveInput{ExplicitProvider: "vercel-token-pass"}, discovery)
		if err != nil || selection.Provider != "vercel-token-pass" || selection.Model != reg.Providers["vercel-token-pass"].Model {
			t.Fatalf("vercel-token-pass explicit selection = %+v, %v", selection, err)
		}
	})

	t.Run("commandcode env and profile", func(t *testing.T) {
		discovery := newFakeDiscovery()
		ok, reason := CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{})
		if ok || !strings.Contains(reason, "missing") {
			t.Fatalf("ok=%v reason=%q", ok, reason)
		}
		discovery.env["COMMANDCODE_API_KEY"] = true
		ok, reason = CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{})
		if !ok || !strings.Contains(reason, "COMMANDCODE_API_KEY") {
			t.Fatalf("ok=%v reason=%q", ok, reason)
		}
		discovery = newFakeDiscovery()
		discovery.home = "/isolated"
		discovery.setProfileAuth("/isolated/.local/share/opencode/auth.json", "commandcode")
		ok, _ = CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{})
		if !ok {
			t.Fatal("profile auth should satisfy commandcode")
		}
		ok, _ = CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{FreshOpenCode: true})
		if ok {
			t.Fatal("fresh opencode must not use auth.json")
		}
		ok, _ = CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{DisableProfileAuth: true})
		if ok {
			t.Fatal("disabled profile auth must not use auth.json")
		}
		// profilePaths are only discovery paths for opencode providers, not auth proof.
		discovery = newFakeDiscovery()
		discovery.paths["/home/test-user/.config/opencode"] = true
		ok, _ = CheckCandidateUsability(ctx, reg, "commandcode", "", discovery, CheckOptions{})
		if ok {
			t.Fatal("profile directory presence must not authenticate an opencode provider")
		}
	})

	t.Run("deepseek profile first then probe", func(t *testing.T) {
		discovery := newFakeDiscovery()
		discovery.env["DEEPSEEK_API_KEY"] = true
		discovery.defaultProbe = ProbeResult{OK: false, Reason: "credential probe failed (HTTP 401)"}
		ok, reason := CheckCandidateUsability(ctx, reg, "deepseek", "", discovery, CheckOptions{})
		if ok || !strings.Contains(reason, "HTTP 401") {
			t.Fatalf("ok=%v reason=%q", ok, reason)
		}
		discovery = newFakeDiscovery()
		discovery.setProfileAuth("/home/test-user/.local/share/opencode/auth.json", "deepseek")
		discovery.env["DEEPSEEK_API_KEY"] = true
		discovery.defaultProbe = ProbeResult{OK: false, Reason: "credential probe failed (HTTP 401)"}
		ok, _ = CheckCandidateUsability(ctx, reg, "deepseek", "", discovery, CheckOptions{})
		if !ok {
			t.Fatal("deepseek profile auth should be usable before probing")
		}
		if len(discovery.probeCalls) != 0 {
			t.Fatal("deepseek profile auth must short-circuit probe")
		}
		discovery = newFakeDiscovery()
		ok, reason = CheckCandidateUsability(ctx, reg, "deepseek", "", discovery, CheckOptions{})
		if ok || !strings.Contains(reason, "DEEPSEEK_API_KEY") {
			t.Fatalf("missing env: ok=%v reason=%q", ok, reason)
		}
	})

	t.Run("anthropic manual credentials", func(t *testing.T) {
		for _, env := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_FEDERATION_RULE_ID"} {
			discovery := newFakeDiscovery()
			discovery.env[env] = true
			ok, _ := CheckCandidateUsability(ctx, reg, "anthropic", "", discovery, CheckOptions{})
			if !ok {
				t.Fatalf("%s should satisfy anthropic", env)
			}
			if len(discovery.probeCalls) != 0 {
				t.Fatalf("%s must not probe", env)
			}
		}
		discovery := newFakeDiscovery()
		discovery.env["ANTHROPIC_API_KEY"] = true
		discovery.defaultProbe = ProbeResult{OK: true, Reason: "credential valid"}
		ok, _ := CheckCandidateUsability(ctx, reg, "anthropic", "opus", discovery, CheckOptions{})
		if !ok || len(discovery.probeCalls) != 1 || discovery.probeCalls[0].Probe.Header != "x-api-key" ||
			discovery.probeCalls[0].Probe.EnvVar != "ANTHROPIC_API_KEY" {
			t.Fatalf("anthropic api probe: ok=%v calls=%+v", ok, discovery.probeCalls)
		}
		// A failed API-key probe fails even if a Claude profile path exists.
		discovery = newFakeDiscovery()
		discovery.env["ANTHROPIC_API_KEY"] = true
		discovery.defaultProbe = ProbeResult{OK: false, Reason: "credential probe failed (HTTP 401)"}
		discovery.paths["/home/test-user/.claude"] = true
		ok, reason := CheckCandidateUsability(ctx, reg, "anthropic", "opus", discovery, CheckOptions{})
		if ok || !strings.Contains(reason, "HTTP 401") {
			t.Fatalf("api probe failure: ok=%v reason=%q", ok, reason)
		}
		// Profile presence works when no API key is present.
		discovery = newFakeDiscovery()
		discovery.paths["/home/test-user/.claude.json"] = true
		ok, reason = CheckCandidateUsability(ctx, reg, "anthropic", "opus", discovery, CheckOptions{})
		if !ok || !strings.Contains(reason, "profile present") {
			t.Fatalf("profile presence: ok=%v reason=%q", ok, reason)
		}
		ok, _ = CheckCandidateUsability(ctx, reg, "anthropic", "opus", discovery, CheckOptions{DisableProfileAuth: true})
		if ok {
			t.Fatal("disabled profile auth must not accept claude profile directory")
		}
		ok, _ = CheckCandidateUsability(ctx, reg, "anthropic", "opus", discovery, CheckOptions{FreshOpenCode: true})
		if !ok {
			t.Fatal("fresh OpenCode does not disable Claude profile discovery")
		}
	})

	t.Run("unknown and nil discovery", func(t *testing.T) {
		ok, reason := CheckCandidateUsability(ctx, reg, "missing", "", newFakeDiscovery(), CheckOptions{})
		if ok || !strings.Contains(reason, "Unsupported provider") {
			t.Fatalf("unknown provider: ok=%v reason=%q", ok, reason)
		}
		ok, reason = CheckCandidateUsability(ctx, reg, "deepseek", "", nil, CheckOptions{})
		if ok || reason != "discovery unavailable" {
			t.Fatalf("nil discovery: ok=%v reason=%q", ok, reason)
		}
	})
}

func TestNextProvider(t *testing.T) {
	reg := mustDefaultRegistry(t)
	ctx := context.Background()

	discovery := newFakeDiscovery()
	discovery.env["COMMANDCODE_API_KEY"] = true
	selection, err := NextProvider(ctx, reg, nil, discovery, CheckOptions{})
	if err != nil {
		t.Fatalf("NextProvider: %v", err)
	}
	if selection.Provider != "commandcode" || selection.Model != "commandcode/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("selection = %+v", selection)
	}

	discovery = newFakeDiscovery()
	discovery.env["OPENROUTER_API_KEY"] = true
	selection, err = NextProvider(ctx, reg, []string{
		"commandcode:commandcode/deepseek/deepseek-v4.1-flash",
		"opencode-go:opencode-go/deepseek-v4.1-flash",
		"opencode:opencode/deepseek-v4.1-flash",
	}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "openrouter" {
		t.Fatalf("excluded selection = %+v, %v", selection, err)
	}

	_, err = NextProvider(ctx, reg, []string{"openrouter:openrouter/deepseek/deepseek-v4.1-flash"}, discovery, CheckOptions{})
	if err == nil || !strings.Contains(err.Error(), "no usable fallback provider remains") {
		t.Fatalf("no next error = %v", err)
	}

	discovery = newFakeDiscovery()
	discovery.env["CLAUDE_CODE_OAUTH_TOKEN"] = true
	if _, err := NextProvider(ctx, reg, nil, discovery, CheckOptions{}); err == nil {
		t.Fatal("NextProvider must never offer anthropic")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := NextProvider(cancelled, reg, nil, newFakeDiscovery(), CheckOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
}

func TestOSDiscoveryOffline(t *testing.T) {
	t.Setenv("MINAO_TEST_ENV_PRESENT", "value")
	t.Setenv("MINAO_TEST_ENV_EMPTY", "")
	discovery := NewOSDiscovery()
	if !discovery.HasEnv("MINAO_TEST_ENV_PRESENT") || discovery.HasEnv("MINAO_TEST_ENV_EMPTY") {
		t.Fatal("HasEnv did not respect non-empty values")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(`{"deepseek":{"type":"api"},"opencode-go":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !discovery.Exists(path) || !discovery.ProfileHasAuth(path, "deepseek") || !discovery.ProfileHasAuth(path, "opencode-go") {
		t.Fatal("ProfileHasAuth did not read entries")
	}
	if discovery.ProfileHasAuth(path, "missing") {
		t.Fatal("ProfileHasAuth found an absent key")
	}
	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if discovery.ProfileHasAuth(path, "deepseek") {
		t.Fatal("ProfileHasAuth accepted malformed JSON")
	}
	if home, err := discovery.HomeDir(); err != nil || home == "" {
		t.Fatalf("HomeDir = %q, %v", home, err)
	}

	var sawAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/user/balance":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"is_available":true}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()

	t.Setenv("MINAO_TEST_KEY", "fixture-secret")
	t.Setenv("MINAO_TEST_BASE", server.URL)
	probe := AuthProbe{
		Kind: "balance", EnvVar: "MINAO_TEST_KEY", BaseURLEnvVar: "MINAO_TEST_BASE",
		DefaultBaseURL: "https://example.invalid", Path: "/user/balance", Header: "Authorization", Prefix: "Bearer ",
	}
	result := discovery.Probe(context.Background(), ProbeRequest{Provider: "deepseek", Model: "m", Probe: probe})
	if !result.OK {
		t.Fatalf("Probe balance = %+v", result)
	}
	if sawAuth != "Bearer fixture-secret" {
		t.Fatalf("auth header = %q", sawAuth)
	}
	if strings.Contains(result.Reason, "fixture-secret") {
		t.Fatal("Probe result leaked secret")
	}

	probe.Path = "/unauthorized"
	result = discovery.Probe(context.Background(), ProbeRequest{Provider: "deepseek", Model: "m", Probe: probe})
	if result.OK || !strings.Contains(result.Reason, "HTTP 401") || strings.Contains(result.Reason, "fixture-secret") {
		t.Fatalf("Probe unauthorized = %+v", result)
	}

	probe.DefaultBaseURL = "http://remote.example/v1"
	probe.BaseURLEnvVar = ""
	result = discovery.Probe(context.Background(), ProbeRequest{Provider: "deepseek", Model: "m", Probe: probe})
	if result.OK || result.Reason != "invalid probe base URL" {
		t.Fatalf("Probe invalid base = %+v", result)
	}

	// Timeout is classified without leaking the credential.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"is_available":true}`))
	}))
	defer slow.Close()
	t.Setenv("MINAO_TEST_BASE", slow.URL)
	probe = AuthProbe{
		Kind: "balance", EnvVar: "MINAO_TEST_KEY", BaseURLEnvVar: "MINAO_TEST_BASE",
		DefaultBaseURL: "https://example.invalid", Path: "/user/balance", Header: "Authorization", Prefix: "Bearer ",
	}
	discovery.ProbeTimeout = 20 * time.Millisecond
	result = discovery.Probe(context.Background(), ProbeRequest{Provider: "deepseek", Model: "m", Probe: probe})
	if result.OK || !strings.Contains(result.Reason, "timed out") || strings.Contains(result.Reason, "fixture-secret") {
		t.Fatalf("Probe timeout = %+v", result)
	}
}

func TestRegistryJSONRoundTrip(t *testing.T) {
	reg := mustDefaultRegistry(t)
	data, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Registry
	if err := decodeStrictJSON(data, &decoded); err != nil {
		t.Fatalf("decode registry JSON: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("round-tripped registry invalid: %v", err)
	}
}
