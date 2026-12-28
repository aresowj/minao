package provider

import (
	"encoding/json"
	"strings"
	"testing"
)

func registryWithOptInProfiles(t *testing.T) *Registry {
	t.Helper()
	reg := mustDefaultRegistry(t)
	reg.Providers["local-http"] = Provider{
		Harness:          "http",
		Model:            "local/model",
		BaseURL:          "https://local.example/v1",
		AuthEnvVars:      []string{"LOCAL_HTTP_API_KEY"},
		CandidateEnvVars: []string{"LOCAL_HTTP_API_KEY"},
	}
	reg.Providers["local-codex"] = Provider{
		Harness:          "codex",
		Model:            "codex/model",
		AuthEnvVars:      []string{"CODEX_API_KEY"},
		CandidateEnvVars: []string{"CODEX_API_KEY"},
	}
	reg.Aliases = map[string]string{
		"local":      "local-http",
		"localcodex": "local-codex",
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("registry validate: %v", err)
	}
	return reg
}

func TestResolveProfileCanonicalizesAndDefaults(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	originalFallback := append([]FallbackEntry(nil), reg.FallbackList...)

	resolved, err := ResolveProfile(reg, ReviewProfile{
		Provider: "OpenRouter",
		Effort:   " high ",
		Focus:    "focus on races",
		Criteria: "report exact locations",
	})
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	if resolved.Provider != "openrouter" || resolved.Model != "openrouter/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("canonical selection = %+v", resolved)
	}
	if resolved.Effort != "high" || resolved.Focus != "focus on races" || resolved.Criteria != "report exact locations" {
		t.Fatalf("profile text/effort = %+v", resolved)
	}
	if resolved.MaxAttempts != DefaultProfileMaxAttempts || resolved.AttemptTimeoutSeconds != 0 || resolved.TotalBudgetSeconds != 0 {
		t.Fatalf("default limits = %+v", resolved)
	}
	if len(resolved.FallbackList) != len(reg.FallbackList) {
		t.Fatalf("omitted fallback = %+v, want registry fallback", resolved.FallbackList)
	}
	for i, entry := range resolved.FallbackList {
		if entry != originalFallback[i] {
			t.Fatalf("fallback[%d] = %+v, want %+v", i, entry, originalFallback[i])
		}
	}
	if resolved.FallbackExplicit {
		t.Fatal("omitted fallback marked explicit")
	}

	// A resolved list is a defensive copy; mutating it must not touch the
	// embedded registry.
	resolved.FallbackList[0].Model = "mutated/model"
	if reg.FallbackList[0].Model != originalFallback[0].Model {
		t.Fatal("ResolveProfile mutated registry fallback list")
	}
	cloned := resolved.Clone()
	cloned.FallbackList[0].Model = "clone-mutated"
	if resolved.FallbackList[0].Model != "mutated/model" {
		t.Fatal("ResolvedProfile.Clone shares fallback backing array")
	}

	modelOnly, err := ResolveProfile(reg, ReviewProfile{Model: "deepseek/deepseek-flash", MaxAttempts: 2})
	if err != nil {
		t.Fatalf("model-only profile: %v", err)
	}
	if modelOnly.Provider != "deepseek" || modelOnly.Model != "deepseek/deepseek-flash" || modelOnly.MaxAttempts != 2 {
		t.Fatalf("model-only resolved = %+v", modelOnly)
	}

	aliasFallback, err := ResolveProfile(reg, ReviewProfile{
		Provider: "local",
		FallbackList: []FallbackEntry{
			{Provider: "localcodex", Model: "codex/model"},
			{Provider: "local", Model: "local/model"},
		},
		AttemptTimeoutSeconds: 120,
		TotalBudgetSeconds:    600,
	})
	if err != nil {
		t.Fatalf("opt-in fallback profile: %v", err)
	}
	if aliasFallback.Provider != "local-http" || aliasFallback.Model != "local/model" || len(aliasFallback.FallbackList) != 2 {
		t.Fatalf("alias resolution = %+v", aliasFallback)
	}
	if aliasFallback.FallbackList[0].Provider != "local-codex" || aliasFallback.FallbackList[1].Provider != "local-http" {
		t.Fatalf("fallback providers not canonical: %+v", aliasFallback.FallbackList)
	}
	if !aliasFallback.FallbackExplicit || aliasFallback.AttemptTimeoutSeconds != 120 || aliasFallback.TotalBudgetSeconds != 600 {
		t.Fatalf("explicit routing fields = %+v", aliasFallback)
	}

	empty, err := ResolveProfile(reg, ReviewProfile{FallbackList: []FallbackEntry{}})
	if err != nil {
		t.Fatalf("explicit empty fallback: %v", err)
	}
	if !empty.FallbackExplicit || empty.FallbackList == nil || len(empty.FallbackList) != 0 {
		t.Fatalf("explicit empty fallback = %+v", empty)
	}
	emptyClone := empty.Clone()
	if emptyClone.FallbackList == nil || len(emptyClone.FallbackList) != 0 {
		t.Fatalf("clone lost explicit empty fallback: %+v", emptyClone)
	}

	input := ReviewProfile{FallbackList: []FallbackEntry{{Provider: "deepseek", Model: "deepseek/deepseek-flash"}}}
	fromInput, err := ResolveProfile(reg, input)
	if err != nil {
		t.Fatalf("explicit input fallback: %v", err)
	}
	input.FallbackList[0].Model = "changed/after"
	if fromInput.FallbackList[0].Model != "deepseek/deepseek-flash" {
		t.Fatal("ResolveProfile retained caller fallback backing array")
	}
}

func TestResolveProfileValidationAndBounds(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	var nilRegistry *Registry
	if _, err := ResolveProfile(nilRegistry, ReviewProfile{}); err == nil || !strings.Contains(err.Error(), "registry is nil") {
		t.Fatalf("nil registry error = %v", err)
	}
	cases := []struct {
		name    string
		profile ReviewProfile
		want    string
	}{
		{"unknown provider", ReviewProfile{Provider: "missing"}, "Unsupported provider"},
		{"unknown fallback provider", ReviewProfile{FallbackList: []FallbackEntry{{Provider: "missing", Model: "m"}}}, "Unsupported provider"},
		{"manual only fallback", ReviewProfile{FallbackList: []FallbackEntry{{Provider: "anthropic", Model: "opus"}}}, "manual-only"},
		{"fallback missing provider", ReviewProfile{FallbackList: []FallbackEntry{{Model: "m"}}}, "provider is required"},
		{"fallback missing model", ReviewProfile{FallbackList: []FallbackEntry{{Provider: "deepseek"}}}, "model is required"},
		{"invalid model", ReviewProfile{Provider: "deepseek", Model: "bad model"}, "selected model"},
		{"invalid effort", ReviewProfile{Effort: "not valid"}, "selected effort"},
		{"negative attempts", ReviewProfile{MaxAttempts: -1}, "maxAttempts"},
		{"too many attempts", ReviewProfile{MaxAttempts: MaxProfileMaxAttempts + 1}, "maxAttempts"},
		{"negative attempt timeout", ReviewProfile{AttemptTimeoutSeconds: -1}, "attemptTimeoutSeconds"},
		{"huge attempt timeout", ReviewProfile{AttemptTimeoutSeconds: MaxProfileAttemptTimeoutSeconds + 1}, "attemptTimeoutSeconds"},
		{"negative total budget", ReviewProfile{TotalBudgetSeconds: -1}, "totalBudgetSeconds"},
		{"huge total budget", ReviewProfile{TotalBudgetSeconds: MaxProfileTotalBudgetSeconds + 1}, "totalBudgetSeconds"},
		{"huge focus", ReviewProfile{Focus: strings.Repeat("x", MaxProfileFocusBytes+1)}, "focus"},
		{"nul focus", ReviewProfile{Focus: "bad\x00focus"}, "focus"},
		{"huge criteria", ReviewProfile{Criteria: strings.Repeat("x", MaxProfileCriteriaBytes+1)}, "criteria"},
		{"nul criteria", ReviewProfile{Criteria: "bad\x00criteria"}, "criteria"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveProfile(reg, tc.profile)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestReviewProfileJSONStrictAndCriteriaForms(t *testing.T) {
	var fromString ReviewProfile
	if err := json.Unmarshal([]byte(`{
	  "provider": "deepseek",
	  "criteria": "check races",
	  "maxAttempts": 0
	}`), &fromString); err != nil {
		t.Fatalf("unmarshal string criteria: %v", err)
	}
	if fromString.Criteria != "check races" || fromString.MaxAttempts != 0 {
		t.Fatalf("string profile = %+v", fromString)
	}
	var fromList ReviewProfile
	if err := json.Unmarshal([]byte(`{
	  "criteria": ["first criterion", "second criterion"]
	}`), &fromList); err != nil {
		t.Fatalf("unmarshal list criteria: %v", err)
	}
	if fromList.Criteria != "first criterion\nsecond criterion" {
		t.Fatalf("list criteria = %q", fromList.Criteria)
	}
	var fromEmptyList ReviewProfile
	if err := json.Unmarshal([]byte(`{"criteria": [], "fallbackList": []}`), &fromEmptyList); err != nil {
		t.Fatalf("unmarshal empty list: %v", err)
	}
	if fromEmptyList.Criteria != "" || fromEmptyList.FallbackList == nil || len(fromEmptyList.FallbackList) != 0 {
		t.Fatalf("empty list profile = %+v", fromEmptyList)
	}
	var nullProfile *ReviewProfile
	if err := json.Unmarshal([]byte(`null`), nullProfile); err == nil {
		t.Fatal("null profile pointer should fail")
	}
	tooMany := `{"criteria":[` + strings.Repeat(`"x",`, maxProfileCriteriaArrayEntries) + `"x"]}`
	tooLongEntry := `{"criteria":["` + strings.Repeat("x", maxProfileCriteriaArrayEntryChars+1) + `"]}`
	for _, raw := range []string{
		`{"command":"/bin/sh"}`,
		`{"criteria": 1}`,
		`{"criteria": [1]}`,
		`{"criteria": {"x": true}}`,
		`{"provider":"deepseek"} trailing`,
		tooMany,
		tooLongEntry,
	} {
		var profile ReviewProfile
		if err := json.Unmarshal([]byte(raw), &profile); err == nil {
			t.Fatalf("unexpected unmarshal success for %s", raw)
		}
	}
}

func TestProfileResultPolicyFields(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := ResolveProfile(reg, ReviewProfile{Provider: "deepseek", Model: "deepseek/deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if defaults.BlockingSeverity != DefaultBlockingSeverity || defaults.IncompleteReview != IncompleteReviewComment {
		t.Fatalf("default policy = %q/%q", defaults.BlockingSeverity, defaults.IncompleteReview)
	}
	explicit, err := ResolveProfile(reg, ReviewProfile{
		Provider:         "deepseek",
		Model:            "deepseek/deepseek-flash",
		BlockingSeverity: " CRITICAL ",
		IncompleteReview: " FAIL ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if explicit.BlockingSeverity != "critical" || explicit.IncompleteReview != IncompleteReviewFail {
		t.Fatalf("explicit policy = %q/%q", explicit.BlockingSeverity, explicit.IncompleteReview)
	}
	var decoded ReviewProfile
	if err := json.Unmarshal([]byte(`{"blockingSeverity":"medium","incompleteReview":"fail"}`), &decoded); err != nil {
		t.Fatalf("unmarshal policy fields: %v", err)
	}
	if decoded.BlockingSeverity != "medium" || decoded.IncompleteReview != "fail" {
		t.Fatalf("decoded policy = %+v", decoded)
	}
	for _, raw := range []ReviewProfile{
		{Provider: "deepseek", Model: "deepseek/deepseek-flash", BlockingSeverity: "bogus"},
		{Provider: "deepseek", Model: "deepseek/deepseek-flash", IncompleteReview: "ignore"},
	} {
		if _, err := ResolveProfile(reg, raw); err == nil {
			t.Fatalf("ResolveProfile(%+v) succeeded, want validation error", raw)
		}
	}
}
