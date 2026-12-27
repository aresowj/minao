package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
)

func TestEnginePathRulesPromptInheritanceOverrideAndPreview(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:     "deepseek",
		Model:        "deepseek/deepseek-flash",
		FallbackList: []provider.FallbackEntry{},
		PathRules: []rules.Rule{
			{ID: "module", Paths: []string{"services/payments/**"}, Instructions: "PROFILE MODULE OVERRIDE"},
			{ID: "migrations", Paths: []string{"db/migrations/**"}, Instructions: "PROFILE MIGRATION RULE"},
		},
	})
	baseRules := []rules.Rule{
		{ID: "module", Paths: []string{"services/payments/**"}, Instructions: "BASE MODULE RULE"},
		{ID: "tests", Paths: []string{"**/*_test.go"}, Instructions: "BASE TEST RULE"},
		{ID: "sensitive", Paths: []string{"internal/auth/**"}, Instructions: "BASE SENSITIVE RULE"},
	}
	material := sampleContext()
	material.Changes = []review.ChangedFile{
		{Status: "A", Path: "services/payments/charge.go"},
		{Status: "R100", Path: "pkg/token.go", OldPath: "internal/auth/token.go"},
		{Status: "D", Path: "db/migrations/001_init.sql"},
		{Status: "M", Path: "README.md"},
	}
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   &profile,
		Prompt:    PromptOptions{PathRules: baseRules},
	})

	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if backend.callCount() != 0 {
		t.Fatal("dry run called backend")
	}
	if outcome.Preview == nil {
		t.Fatal("missing dry-run preview")
	}
	wantIDs := []string{"module", "sensitive", "migrations"}
	if len(outcome.Preview.PathRules) != len(wantIDs) {
		t.Fatalf("preview path rules = %+v", outcome.Preview.PathRules)
	}
	for i, id := range wantIDs {
		if outcome.Preview.PathRules[i].ID != id {
			t.Fatalf("preview rule[%d] = %q, want %q (%+v)", i, outcome.Preview.PathRules[i].ID, id, outcome.Preview.PathRules)
		}
	}
	if got := outcome.Preview.PathRules[0].MatchedPaths; len(got) != 1 || got[0] != "services/payments/charge.go" {
		t.Fatalf("module matched paths = %v", got)
	}
	if got := outcome.Preview.PathRules[1].MatchedPaths; len(got) != 1 || got[0] != "internal/auth/token.go -> pkg/token.go" {
		t.Fatalf("sensitive matched paths = %v", got)
	}
	encoded, err := json.Marshal(outcome.Preview)
	if err != nil {
		t.Fatal(err)
	}
	previewJSON := string(encoded)
	for _, forbidden := range []string{"PROFILE MODULE OVERRIDE", "BASE MODULE RULE", "BASE SENSITIVE RULE", "PROFILE MIGRATION RULE", "BASE TEST RULE"} {
		if strings.Contains(previewJSON, forbidden) {
			t.Fatalf("preview leaked path rule instructions %q: %s", forbidden, previewJSON)
		}
	}
	if !strings.Contains(previewJSON, `"id":"module"`) || !strings.Contains(previewJSON, `"matched_paths"`) {
		t.Fatalf("preview missing rule identification: %s", previewJSON)
	}

	outcome, err = engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || backend.callCount() != 1 {
		t.Fatalf("run result = %+v calls=%d", outcome.Result, backend.callCount())
	}
	instructions := backend.captured()[0].Instructions
	if !strings.Contains(instructions, "## Scope-Specific Review Rules") {
		t.Fatalf("instructions missing path rules section: %s", instructions)
	}
	for _, want := range []string{"### Rule `module`", "PROFILE MODULE OVERRIDE", "### Rule `sensitive`", "BASE SENSITIVE RULE", "### Rule `migrations`", "PROFILE MIGRATION RULE"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions missing %q", want)
		}
	}
	for _, unwanted := range []string{"BASE MODULE RULE", "BASE TEST RULE", "README.md", "services/payments/charge.go"} {
		if strings.Contains(instructions, unwanted) {
			t.Fatalf("trusted instructions included unexpected %q", unwanted)
		}
	}
	if !(strings.Index(instructions, "### Rule `module`") < strings.Index(instructions, "### Rule `sensitive`") &&
		strings.Index(instructions, "### Rule `sensitive`") < strings.Index(instructions, "### Rule `migrations`")) {
		t.Fatal("path rule prompt order is not deterministic")
	}
	if strings.Index(instructions, "## Scope-Specific Review Rules") > strings.Index(instructions, "## Review Intent") {
		t.Fatal("path rules must precede review intent")
	}
}

func TestEnginePathRulesAbsentWithoutChangesAndInvalidRejected(t *testing.T) {
	reg := mustDefaultRegistry(t)
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Prompt: PromptOptions{
			PathRules: []rules.Rule{{ID: "go", Paths: []string{"**/*.go"}, Instructions: "GO RULE"}},
		},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		DryRun:           true,
	}, nil)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(outcome.Preview.PathRules) != 0 {
		t.Fatalf("path rules applied without changed paths: %+v", outcome.Preview.PathRules)
	}
	if _, err := New(Options{
		Registry: reg,
		Prompt: PromptOptions{
			PathRules: []rules.Rule{{ID: "go", Paths: []string{"/abs/**"}, Instructions: "x"}},
		},
	}); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("invalid Prompt pathRules error = %v", err)
	}
}

func pathRuleSet(prefix string, count int, paths ...string) []rules.Rule {
	if len(paths) == 0 {
		paths = []string{"services/payments/**"}
	}
	out := make([]rules.Rule, count)
	for i := range out {
		out[i] = rules.Rule{
			ID:           fmt.Sprintf("%s-%02d", prefix, i),
			Paths:        append([]string(nil), paths...),
			Instructions: fmt.Sprintf("%s instruction %d", prefix, i),
		}
	}
	return out
}

func TestEngineNewAcceptsMergedEffectivePathRulesUpTo64(t *testing.T) {
	reg := mustDefaultRegistry(t)
	merged40, err := rules.Merge(pathRuleSet("personal", 20), pathRuleSet("project", 20))
	if err != nil {
		t.Fatalf("merge 40 rules: %v", err)
	}
	if len(merged40) != 40 {
		t.Fatalf("merged40 len = %d", len(merged40))
	}
	if _, err := New(Options{Registry: reg, Prompt: PromptOptions{PathRules: merged40}}); err != nil {
		t.Fatalf("New rejected valid 40-rule merged settings: %v", err)
	}

	merged64, err := rules.Merge(pathRuleSet("layer", 32), pathRuleSet("policy", 32))
	if err != nil {
		t.Fatalf("merge 64 rules: %v", err)
	}
	if _, err := New(Options{Registry: reg, Prompt: PromptOptions{PathRules: merged64}}); err != nil {
		t.Fatalf("New rejected valid 64-rule effective settings: %v", err)
	}

	overflow := pathRuleSet("overflow", rules.MaxEffectiveRules+1)
	if _, err := New(Options{Registry: reg, Prompt: PromptOptions{PathRules: overflow}}); err == nil ||
		review.ErrorClassOf(err) != review.ClassInvalidRequest || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("New overflow error = %v, want effective limit", err)
	}
}

func TestEnginePathRulesMatched64AfterProfileInheritance(t *testing.T) {
	reg := mustDefaultRegistry(t)
	base := pathRuleSet("base", rules.MaxRulesPerList)
	profileRules := pathRuleSet("profile", rules.MaxRulesPerList)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:     "deepseek",
		Model:        "deepseek/deepseek-flash",
		FallbackList: []provider.FallbackEntry{},
		PathRules:    profileRules,
	})
	material := sampleContext()
	material.Changes = []review.ChangedFile{{Status: "M", Path: "services/payments/charge.go"}}
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   &profile,
		Prompt:    PromptOptions{PathRules: base},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("dry run with 64 inherited matched rules: %v", err)
	}
	if outcome.Preview == nil || len(outcome.Preview.PathRules) != rules.MaxEffectiveRules {
		t.Fatalf("preview matched rules = %+v", outcome.Preview)
	}

	// A base effective set at the 64-rule cap cannot inherit an additional
	// distinct profile rule.
	base64, err := rules.Merge(pathRuleSet("layer", 32), pathRuleSet("policy", 32))
	if err != nil {
		t.Fatal(err)
	}
	overflowProfile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:     "deepseek",
		Model:        "deepseek/deepseek-flash",
		FallbackList: []provider.FallbackEntry{},
		PathRules:    pathRuleSet("extra", 1),
	})
	overflowEngine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   &overflowProfile,
		Prompt:    PromptOptions{PathRules: base64},
	})
	if _, err := overflowEngine.Run(context.Background(), sampleRequest(), RunOptions{DryRun: true}, nil); err == nil ||
		review.ErrorClassOf(err) != review.ClassInvalidRequest || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("overflow inherited rules error = %v, want effective limit", err)
	}
}

func TestEnginePathRulesProfileSnapshotDefaultsClone(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		PathRules: []rules.Rule{{ID: "go", Paths: []string{"**/*.go"}, Instructions: "GO RULE"}},
	})
	callerRules := []rules.Rule{{ID: "base", Paths: []string{"base/**"}, Instructions: "BASE RULE"}}
	engine := mustEngine(t, Options{
		Registry: reg,
		Profile:  &profile,
		Prompt:   PromptOptions{PathRules: callerRules},
	})
	profile.PathRules[0].Instructions = "MUTATED"
	callerRules[0].Instructions = "MUTATED"
	defaults := engine.Defaults()
	if defaults.Profile == nil || defaults.Profile.PathRules[0].Instructions != "GO RULE" {
		t.Fatalf("engine profile path rules mutated: %+v", defaults.Profile)
	}
	if defaults.Prompt.PathRules[0].Instructions != "BASE RULE" {
		t.Fatalf("engine base path rules mutated: %+v", defaults.Prompt.PathRules)
	}
	defaults.Prompt.PathRules[0].Instructions = "MUTATED"
	again := engine.Defaults()
	if again.Prompt.PathRules[0].Instructions != "BASE RULE" {
		t.Fatalf("Defaults did not clone base path rules: %+v", again.Prompt.PathRules)
	}
}
