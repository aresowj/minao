package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveRoutingDefaultsEmptyAndBounds(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	originalFallback := append([]FallbackEntry(nil), reg.FallbackList...)

	policy, err := ResolveRouting(reg, ReviewProfile{})
	if err != nil {
		t.Fatalf("ResolveRouting default: %v", err)
	}
	if policy.MaxAttempts != DefaultProfileMaxAttempts || policy.AttemptTimeoutSeconds != 0 || policy.TotalBudgetSeconds != 0 {
		t.Fatalf("default policy = %+v", policy)
	}
	if len(policy.FallbackList) != len(originalFallback) {
		t.Fatalf("default policy fallback = %+v", policy.FallbackList)
	}
	policy.FallbackList[0].Provider = "mutated"
	if reg.FallbackList[0].Provider != originalFallback[0].Provider {
		t.Fatal("ResolveRouting mutated registry fallback")
	}

	empty, err := ResolveRouting(reg, ReviewProfile{FallbackList: []FallbackEntry{}})
	if err != nil {
		t.Fatalf("ResolveRouting explicit empty: %v", err)
	}
	if empty.FallbackList == nil || len(empty.FallbackList) != 0 {
		t.Fatalf("explicit empty policy = %+v", empty)
	}

	profile := ReviewProfile{
		Provider: "local",
		FallbackList: []FallbackEntry{
			{Provider: "localcodex", Model: "codex/model"},
		},
		MaxAttempts:           3,
		AttemptTimeoutSeconds: 90,
		TotalBudgetSeconds:    900,
	}
	explicit, err := ResolveRouting(reg, profile)
	if err != nil {
		t.Fatalf("ResolveRouting profile: %v", err)
	}
	if explicit.MaxAttempts != 3 || explicit.AttemptTimeoutSeconds != 90 || explicit.TotalBudgetSeconds != 900 {
		t.Fatalf("explicit policy = %+v", explicit)
	}
	if len(explicit.FallbackList) != 1 || explicit.FallbackList[0].Provider != "local-codex" {
		t.Fatalf("canonical policy fallback = %+v", explicit.FallbackList)
	}

	resolved, err := ResolveProfile(reg, profile)
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	fromResolved, err := ResolveRouting(reg, resolved)
	if err != nil {
		t.Fatalf("ResolveRouting resolved profile: %v", err)
	}
	if fromResolved.MaxAttempts != 3 || len(fromResolved.FallbackList) != 1 || fromResolved.FallbackList[0].Provider != "local-codex" {
		t.Fatalf("policy from resolved = %+v", fromResolved)
	}
	if _, err := ResolveRouting(reg, "not-a-profile"); err == nil {
		t.Fatal("unsupported profile type accepted")
	}
	var nilPointer *ReviewProfile
	if _, err := ResolveRouting(reg, nilPointer); err == nil {
		t.Fatal("nil profile pointer accepted")
	}

	if err := (RoutingPolicy{}).Validate(reg); err != nil {
		t.Fatalf("zero policy validate: %v", err)
	}
	if err := (RoutingPolicy{FallbackList: []FallbackEntry{}}).Validate(reg); err != nil {
		t.Fatalf("explicit empty policy validate: %v", err)
	}
	bad := []RoutingPolicy{
		{FallbackList: []FallbackEntry{{Provider: "anthropic", Model: "opus"}}},
		{FallbackList: []FallbackEntry{{Provider: "missing", Model: "m"}}},
		{MaxAttempts: MaxProfileMaxAttempts + 1},
		{AttemptTimeoutSeconds: MaxProfileAttemptTimeoutSeconds + 1},
		{TotalBudgetSeconds: MaxProfileTotalBudgetSeconds + 1},
	}
	for i, tc := range bad {
		if err := tc.Validate(reg); err == nil {
			t.Fatalf("bad policy %d accepted: %+v", i, tc)
		}
	}
	if err := (RoutingPolicy{}).Validate(nil); err == nil {
		t.Fatal("nil registry policy validate accepted")
	}
}

func TestResolveProviderWithRouting(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	ctx := context.Background()
	discovery := newFakeDiscovery()
	discovery.env["DEEPSEEK_API_KEY"] = true
	discovery.probes["deepseek"] = ProbeResult{OK: true, Reason: "credential valid"}

	policy := RoutingPolicy{FallbackList: []FallbackEntry{
		{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
	}}
	selection, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{}, discovery, policy)
	if err != nil {
		t.Fatalf("ResolveProviderWithRouting fallback: %v", err)
	}
	if selection.Provider != "deepseek" || selection.Model != "deepseek/deepseek-flash" ||
		selection.Source != "fallback" || !selection.FallbackUsed {
		t.Fatalf("fallback selection = %+v", selection)
	}
	if len(reg.FallbackList) != 5 {
		t.Fatalf("registry fallback mutated: %+v", reg.FallbackList)
	}

	// Explicit and repository selections keep legacy precedence and never fall
	// back even when the policy list is explicitly empty.
	emptyPolicy := RoutingPolicy{FallbackList: []FallbackEntry{}}
	explicit, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
	}, discovery, emptyPolicy)
	if err != nil || explicit.Provider != "deepseek" || explicit.Source != "explicit" {
		t.Fatalf("explicit selection = %+v, %v", explicit, err)
	}
	repo, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{RepoProvider: "openrouter"}, discovery, emptyPolicy)
	if err != nil || repo.Provider != "openrouter" || repo.Source != "repo_var" {
		t.Fatalf("repo selection = %+v, %v", repo, err)
	}
	if _, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{ExplicitProvider: "missing"}, discovery, emptyPolicy); err == nil {
		t.Fatal("explicit unknown provider fell back")
	}

	if _, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{}, discovery, emptyPolicy); err == nil ||
		!strings.Contains(err.Error(), "fallbackList is empty") {
		t.Fatalf("explicit empty fallback error = %v", err)
	}

	// Opt-in configured provider fallback is usable only through an explicit
	// policy and still passes normal capability/auth checks.
	discovery.env["LOCAL_HTTP_API_KEY"] = true
	optInPolicy := RoutingPolicy{FallbackList: []FallbackEntry{
		{Provider: "local-http", Model: "local/model"},
	}}
	optIn, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{}, discovery, optInPolicy)
	if err != nil || optIn.Provider != "local-http" || optIn.Harness != "http" {
		t.Fatalf("opt-in policy selection = %+v, %v", optIn, err)
	}

	// Missing credentials still produce secret-free attempts.
	noAuth := newFakeDiscovery()
	_, err = ResolveProviderWithRouting(ctx, reg, ResolveInput{}, noAuth, optInPolicy)
	var noUsable *NoUsableProviderError
	if !errors.As(err, &noUsable) || len(noUsable.Attempts) != 1 || noUsable.Attempts[0].OK {
		t.Fatalf("no-auth error = %v", err)
	}

	// Zero policy uses the embedded fallback list for legacy compatibility.
	discovery.env["COMMANDCODE_API_KEY"] = true
	def, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{}, discovery, RoutingPolicy{})
	if err != nil || def.Provider != "commandcode" {
		t.Fatalf("zero policy selection = %+v, %v", def, err)
	}

	// Context cancellation is surfaced.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ResolveProviderWithRouting(canceled, reg, ResolveInput{}, discovery, policy); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
}

func TestNextProviderWithRouting(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	ctx := context.Background()
	discovery := newFakeDiscovery()
	discovery.env["DEEPSEEK_API_KEY"] = true
	discovery.env["OPENROUTER_API_KEY"] = true
	discovery.probes["deepseek"] = ProbeResult{OK: true, Reason: "credential valid"}

	policy := RoutingPolicy{FallbackList: []FallbackEntry{
		{Provider: "openrouter", Model: "openrouter/deepseek/deepseek-v4.1-flash"},
		{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
	}}
	first, err := NextProviderWithRouting(ctx, reg, nil, discovery, CheckOptions{}, policy)
	if err != nil || first.Provider != "openrouter" {
		t.Fatalf("first next selection = %+v, %v", first, err)
	}
	second, err := NextProviderWithRouting(ctx, reg, []string{"openrouter:openrouter/deepseek/deepseek-v4.1-flash"}, discovery, CheckOptions{}, policy)
	if err != nil || second.Provider != "deepseek" {
		t.Fatalf("second next selection = %+v, %v", second, err)
	}
	if _, err := NextProviderWithRouting(ctx, reg, []string{
		"openrouter:openrouter/deepseek/deepseek-v4.1-flash",
		"deepseek:deepseek/deepseek-flash",
	}, discovery, CheckOptions{}, policy); err == nil || !strings.Contains(err.Error(), "no usable fallback provider remains") {
		t.Fatalf("exhausted next error = %v", err)
	}

	emptyPolicy := RoutingPolicy{FallbackList: []FallbackEntry{}}
	if _, err := NextProviderWithRouting(ctx, reg, nil, discovery, CheckOptions{}, emptyPolicy); err == nil {
		t.Fatal("explicit empty policy returned candidate")
	}

	// Manual-only providers stay excluded from routing policies.
	if _, err := NextProviderWithRouting(ctx, reg, nil, discovery, CheckOptions{}, RoutingPolicy{
		FallbackList: []FallbackEntry{{Provider: "anthropic", Model: "opus"}},
	}); err == nil || !strings.Contains(err.Error(), "manual-only") {
		t.Fatalf("manual-only policy error = %v", err)
	}

	// Zero policy preserves legacy embedded fallback order.
	legacy, err := NextProviderWithRouting(ctx, reg, nil, discovery, CheckOptions{}, RoutingPolicy{})
	if err != nil || legacy.Provider != "commandcode" {
		// commandcode has no fake env here unless set; set it and recheck.
		discovery.env["COMMANDCODE_API_KEY"] = true
		legacy, err = NextProviderWithRouting(ctx, reg, nil, discovery, CheckOptions{}, RoutingPolicy{})
		if err != nil || legacy.Provider != "commandcode" {
			t.Fatalf("zero policy next = %+v, %v", legacy, err)
		}
	}

	// Legacy wrappers continue to use the embedded registry fallback list.
	discovery.env["OPENCODE_API_KEY"] = true
	legacyNext, err := NextProvider(ctx, reg, []string{"commandcode:" + reg.Providers["commandcode"].Model}, discovery, CheckOptions{})
	if err != nil || legacyNext.Provider != "opencode-go" {
		t.Fatalf("legacy NextProvider = %+v, %v", legacyNext, err)
	}
}

func TestResolveProviderWithRoutingProfilePrimaryAndFallback(t *testing.T) {
	reg := registryWithOptInProfiles(t)
	ctx := context.Background()
	discovery := newFakeDiscovery()
	discovery.env["DEEPSEEK_API_KEY"] = true
	discovery.probes["deepseek"] = ProbeResult{OK: true, Reason: "credential valid"}
	policy := RoutingPolicy{FallbackList: []FallbackEntry{
		{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
	}}

	// Missing primary credentials fall back to the policy fallback list and
	// preserve the primary attempt.
	selection, err := ResolveProviderWithRouting(ctx, reg, ResolveInput{
		ProfileProvider: "openrouter",
		ProfileModel:    "openrouter/deepseek/deepseek-v4.1-flash",
	}, discovery, policy)
	if err != nil {
		t.Fatalf("profile primary fallback: %v", err)
	}
	if selection.Provider != "deepseek" || selection.Source != "fallback" || !selection.FallbackUsed ||
		len(selection.Attempts) != 2 || selection.Attempts[0].Provider != "openrouter" {
		t.Fatalf("profile fallback selection = %+v", selection)
	}

	discovery.env["OPENROUTER_API_KEY"] = true
	selection, err = ResolveProviderWithRouting(ctx, reg, ResolveInput{
		ProfileProvider: "openrouter",
		ProfileModel:    "openrouter/deepseek/deepseek-v4.1-flash",
	}, discovery, policy)
	if err != nil || selection.Provider != "openrouter" || selection.Source != "profile" || selection.FallbackUsed {
		t.Fatalf("profile primary selection = %+v, %v", selection, err)
	}

	// Explicit overrides still win over the profile primary and never fall back.
	selection, err = ResolveProviderWithRouting(ctx, reg, ResolveInput{
		ProfileProvider:  "openrouter",
		ProfileModel:     "openrouter/deepseek/deepseek-v4.1-flash",
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
	}, newFakeDiscovery(), policy)
	if err != nil || selection.Provider != "deepseek" || selection.Source != "explicit" {
		t.Fatalf("explicit override selection = %+v, %v", selection, err)
	}

	// An explicit empty fallback list stops after an unusable primary.
	_, err = ResolveProviderWithRouting(ctx, reg, ResolveInput{
		ProfileProvider: "openrouter",
		ProfileModel:    "openrouter/deepseek/deepseek-v4.1-flash",
	}, newFakeDiscovery(), RoutingPolicy{FallbackList: []FallbackEntry{}})
	var noUsable *NoUsableProviderError
	if !errors.As(err, &noUsable) || len(noUsable.Attempts) != 1 || noUsable.Attempts[0].Provider != "openrouter" {
		t.Fatalf("closed profile fallback error = %v", err)
	}
}
