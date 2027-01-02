package intake

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/provider"
)

func mustPolicyTestRegistry(t *testing.T) *provider.Registry {
	t.Helper()
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	return reg
}

func addPolicyCustomProvider(t *testing.T, reg *provider.Registry) {
	t.Helper()
	reg.Providers["custom-http"] = provider.Provider{
		DisplayName: "Custom HTTP",
		Harness:     "http",
		Model:       "custom-model",
		AuthEnvVars: []string{"CUSTOM_HTTP_KEY"},
		BaseURL:     "http://127.0.0.1:9/v1",
	}
	if reg.Aliases == nil {
		reg.Aliases = map[string]string{}
	}
	reg.Aliases["local"] = "custom-http"
	if err := reg.Validate(); err != nil {
		t.Fatalf("custom registry validate: %v", err)
	}
}

func mustPolicy(t *testing.T, reg *provider.Registry) TriggerPolicy {
	t.Helper()
	policy, err := NewTriggerPolicy(reg)
	if err != nil {
		t.Fatalf("NewTriggerPolicy: %v", err)
	}
	return policy
}

func TestTriggerPolicyBuildsImmutableCatalog(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	addPolicyCustomProvider(t, reg)
	reg.ReviewLabels["ai-review:local"] = "local"
	if err := reg.Validate(); err != nil {
		t.Fatalf("custom registry validate: %v", err)
	}
	policy := mustPolicy(t, reg)
	if policy.DefaultProvider() != "opencode" {
		t.Fatalf("DefaultProvider() = %q", policy.DefaultProvider())
	}
	wantProviders := []string{"anthropic", "commandcode", "custom-http", "deepseek", "opencode", "opencode-go", "openrouter", "vercel", "vercel-token-pass"}
	if got := policy.Providers(); !reflect.DeepEqual(got, wantProviders) {
		t.Fatalf("Providers() = %v, want %v", got, wantProviders)
	}
	if canonical, ok := policy.ResolveProvider("LOCAL"); !ok || canonical != "custom-http" {
		t.Fatalf("alias LOCAL = %q, %v", canonical, ok)
	}
	if canonical, ok := policy.ResolveProvider("custom-http"); !ok || canonical != "custom-http" {
		t.Fatalf("canonical custom-http = %q, %v", canonical, ok)
	}
	if _, ok := policy.ResolveProvider("missing"); ok {
		t.Fatal("unknown provider resolved")
	}
	if labelProvider, ok := policy.ProviderForReviewLabel("ai-review:local"); !ok || labelProvider != "custom-http" {
		t.Fatalf("custom label = %q, %v", labelProvider, ok)
	}
	if labelProvider, ok := policy.ProviderForReviewLabel("ai-review"); !ok || labelProvider != "" {
		t.Fatalf("generic label = %q, %v", labelProvider, ok)
	}
	if _, ok := policy.ProviderForReviewLabel("ai-review:missing"); ok {
		t.Fatal("unmapped label resolved")
	}
	if !policy.AllowsCommentAssociation("OWNER") || !policy.AllowsCommentAssociation("MEMBER") ||
		!policy.AllowsCommentAssociation("COLLABORATOR") || policy.AllowsCommentAssociation("NONE") {
		t.Fatalf("allowed associations = %v", policy.AllowedCommentAssociations())
	}
	if got := policy.AllowedCommentAssociations(); !reflect.DeepEqual(got, []string{"OWNER", "MEMBER", "COLLABORATOR"}) {
		t.Fatalf("AllowedCommentAssociations() = %v", got)
	}

	// Mutating the source registry or copies of policy data must not change
	// the immutable snapshot.
	reg.Aliases["late"] = "custom-http"
	reg.Providers["late-provider"] = reg.Providers["custom-http"]
	reg.ReviewLabels["ai-review:late"] = "late"
	reg.AllowedCommentAssociations = []string{"OWNER"}
	if _, ok := policy.ResolveProvider("late"); ok {
		t.Fatal("policy observed registry alias mutation")
	}
	if _, ok := policy.ProviderForReviewLabel("ai-review:late"); ok {
		t.Fatal("policy observed registry label mutation")
	}
	providers := policy.Providers()
	providers[0] = "mutated"
	if policy.Providers()[0] != "anthropic" {
		t.Fatal("Providers returned aliased mutable slice")
	}
	labels := policy.ReviewLabels()
	labels["ai-review:local"] = "mutated"
	if got, _ := policy.ProviderForReviewLabel("ai-review:local"); got != "custom-http" {
		t.Fatalf("ReviewLabels returned aliased map: %q", got)
	}
	associations := policy.AllowedCommentAssociations()
	associations[0] = "NONE"
	if !policy.AllowsCommentAssociation("OWNER") || !policy.AllowsCommentAssociation("MEMBER") ||
		!policy.AllowsCommentAssociation("COLLABORATOR") {
		t.Fatal("AllowedCommentAssociations returned aliased slice")
	}
}

func TestTriggerPolicyRequiresFixedGateCommentAssociations(t *testing.T) {
	for _, tc := range []struct {
		name string
		list []string
	}{
		{"narrowed", []string{"OWNER", "MEMBER"}},
		{"empty", []string{}},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := mustPolicyTestRegistry(t)
			reg.AllowedCommentAssociations = tc.list
			if err := reg.Validate(); err != nil {
				t.Fatalf("registry validate should still accept the legacy subset: %v", err)
			}
			if _, err := NewTriggerPolicy(reg); err == nil || !strings.Contains(err.Error(), "fixed gate associations") {
				t.Fatalf("NewTriggerPolicy error = %v, want fixed gate associations rejection", err)
			}
		})
	}
	// Registry validation rejects associations outside the fixed gate set.
	reg := mustPolicyTestRegistry(t)
	reg.AllowedCommentAssociations = []string{"OWNER", "MEMBER", "COLLABORATOR", "FIRST_TIME_CONTRIBUTOR"}
	if err := reg.Validate(); err == nil {
		t.Fatal("registry validation accepted a broadened association")
	}
}

func TestTriggerPolicyDefaultSelectionAndValidation(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	reg.DefaultProvider = "fast"
	reg.Aliases = map[string]string{"fast": "deepseek"}
	if err := reg.Validate(); err != nil {
		t.Fatalf("registry with alias default: %v", err)
	}
	policy := mustPolicy(t, reg)
	if policy.DefaultProvider() != "deepseek" {
		t.Fatalf("aliased default = %q, want deepseek", policy.DefaultProvider())
	}
	cmd, err := ParseCommentWithPolicy("/review --fix", policy)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Provider != "deepseek" || cmd.ExplicitProvider || !cmd.AutoFix {
		t.Fatalf("default comment parse = %+v", cmd)
	}
	dispatch, err := ResolveTriggerWithPolicy(Event{
		Name:     EventWorkflowDispatch,
		Dispatch: DispatchInputs{PRNumber: 7},
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.Provider != "" || dispatch.ExplicitProvider {
		t.Fatalf("dispatch without provider pinned one: %+v", dispatch)
	}

	if _, err := NewTriggerPolicy(nil); err == nil {
		t.Fatal("nil registry accepted")
	}
	manualDefault := mustPolicyTestRegistry(t)
	manualDefault.DefaultProvider = "anthropic"
	if _, err := NewTriggerPolicy(manualDefault); err == nil {
		t.Fatal("manual-only default provider accepted")
	}
}

func TestParseCommentWithPolicyCustomProvidersAliasesAndUnknowns(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	addPolicyCustomProvider(t, reg)
	policy := mustPolicy(t, reg)

	cases := []struct {
		body     string
		provider string
		explicit bool
		ignored  bool
		autoFix  bool
	}{
		{"/review", "opencode", false, false, false},
		{"/review provider=local", "custom-http", true, false, false},
		{"/review --provider LOCAL", "custom-http", true, false, false},
		{"/review custom-http", "custom-http", true, false, false},
		{"/review --provider=local --fix", "custom-http", true, false, true},
		{"/review provider=local model=evil effort=high", "custom-http", true, true, false},
		{"/review provider=anthropic", "anthropic", true, false, false},
	}
	for _, tc := range cases {
		got, err := ParseCommentWithPolicy(tc.body, policy)
		if err != nil {
			t.Fatalf("ParseCommentWithPolicy(%q): %v", tc.body, err)
		}
		want := CommentCommand{
			Provider:               tc.provider,
			ExplicitProvider:       tc.explicit,
			IgnoredCommentOverride: tc.ignored,
			AutoFix:                tc.autoFix,
		}
		if got != want {
			t.Fatalf("ParseCommentWithPolicy(%q) = %+v, want %+v", tc.body, got, want)
		}
	}
	for _, body := range []string{"/review provider=missing", "/review --provider=commandcode-extra"} {
		_, err := ParseCommentWithPolicy(body, policy)
		if !errors.Is(err, ErrUnsupportedProvider) || !strings.Contains(err.Error(), "Unsupported provider") {
			t.Fatalf("ParseCommentWithPolicy(%q) error = %v, want unsupported provider", body, err)
		}
	}
}

func TestResolveTriggerWithPolicyAuthorizationAndCustomRouting(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	addPolicyCustomProvider(t, reg)
	policy := mustPolicy(t, reg)

	commentEvent := func(association, userType, actor, body string) Event {
		return Event{
			Name:               EventIssueComment,
			IssueNumber:        42,
			IssueIsPullRequest: true,
			Actor:              actor,
			Comment: Comment{
				UserType:          userType,
				AuthorAssociation: association,
				Body:              body,
			},
		}
	}

	res, err := ResolveTriggerWithPolicy(commentEvent("OWNER", "User", "octocat",
		"/review provider=local --fix model=evil effort=high"), policy)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "custom-http" || !res.ExplicitProvider || !res.AutoFix ||
		!res.IgnoredCommentOverride || res.ModelOverride != "" || res.EffortOverride != "" {
		t.Fatalf("authorized custom comment resolution = %+v", res)
	}

	for _, tc := range []struct {
		name string
		ev   Event
	}{
		{"unprivileged association", commentEvent("NONE", "User", "octocat", "/review provider=local")},
		{"bot user type", commentEvent("OWNER", "Bot", "octocat", "/review provider=local")},
		{"bot actor suffix", commentEvent("OWNER", "User", "dependabot[bot]", "/review provider=local")},
		{"comment not on PR", func() Event {
			ev := commentEvent("OWNER", "User", "octocat", "/review provider=local")
			ev.IssueIsPullRequest = false
			return ev
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ResolveTriggerWithPolicy(tc.ev, policy); !errors.Is(err, ErrUnauthorizedComment) {
				t.Fatalf("error = %v, want ErrUnauthorizedComment", err)
			}
		})
	}
	if _, err := ResolveTriggerWithPolicy(commentEvent("OWNER", "User", "octocat", "/review provider=missing"), policy); !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("unknown comment provider error = %v", err)
	}

	dispatch, err := ResolveTriggerWithPolicy(Event{
		Name: EventWorkflowDispatch,
		Dispatch: DispatchInputs{
			PRNumber:       7,
			Provider:       "local",
			ModelOverride:  "custom-model",
			EffortOverride: "high",
			AutoFix:        true,
		},
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if dispatch.PRNumber != 7 || dispatch.Provider != "custom-http" || !dispatch.ExplicitProvider ||
		dispatch.ModelOverride != "custom-model" || dispatch.EffortOverride != "high" || !dispatch.AutoFix {
		t.Fatalf("alias dispatch resolution = %+v", dispatch)
	}
	if _, err := ResolveTriggerWithPolicy(Event{
		Name:     EventWorkflowDispatch,
		Dispatch: DispatchInputs{PRNumber: 7, Provider: "missing"},
	}, policy); !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("unknown dispatch provider error = %v", err)
	}

	// Automatic triggers never pin a provider, even with custom providers in
	// the trusted catalog.
	for _, action := range []string{ActionOpened, ActionSynchronize, ActionReadyForReview} {
		res, err := ResolveTriggerWithPolicy(Event{Name: EventPullRequest, Action: action, PRNumber: 42}, policy)
		if err != nil {
			t.Fatalf("automatic %s: %v", action, err)
		}
		if res.Provider != "" || res.ExplicitProvider {
			t.Fatalf("automatic %s pinned provider: %+v", action, res)
		}
	}
}

func TestResolveTriggerWithPolicyLabelsAndLegacyWrappers(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	addPolicyCustomProvider(t, reg)
	reg.ReviewLabels["ai-review:local"] = "local"
	if err := reg.Validate(); err != nil {
		t.Fatalf("custom registry validate: %v", err)
	}
	policy := mustPolicy(t, reg)

	labeled, err := ResolveTriggerWithPolicy(Event{
		Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "ai-review:local",
	}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if labeled.Provider != "custom-http" || !labeled.ExplicitProvider {
		t.Fatalf("custom label resolution = %+v", labeled)
	}
	generic, err := ResolveTriggerWithPolicy(Event{
		Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "ai-review",
	}, policy)
	if err != nil || generic.Provider != "" || generic.ExplicitProvider {
		t.Fatalf("generic label resolution = %+v, err=%v", generic, err)
	}
	if _, err := ResolveTriggerWithPolicy(Event{
		Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "ai-review:missing",
	}, policy); !errors.Is(err, ErrLabelNotMapped) {
		t.Fatalf("unmapped label error = %v", err)
	}

	// Legacy wrappers stay on the embedded default policy catalog.
	wantProviders := []string{"anthropic", "commandcode", "deepseek", "opencode", "opencode-go", "openrouter", "vercel", "vercel-token-pass"}
	if got := SupportedProviders(); !reflect.DeepEqual(got, wantProviders) {
		t.Fatalf("SupportedProviders() = %v, want %v", got, wantProviders)
	}
	if IsSupportedProvider("custom-http") {
		t.Fatal("legacy wrapper accepted custom provider")
	}
	if _, ok := ProviderForReviewLabel("ai-review:local"); ok {
		t.Fatal("legacy wrapper accepted custom label")
	}
	legacy, err := ResolveTrigger(Event{
		Name:               EventIssueComment,
		IssueNumber:        42,
		IssueIsPullRequest: true,
		Actor:              "octocat",
		Comment:            Comment{UserType: "User", AuthorAssociation: "OWNER", Body: "/review provider=deepseek"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Provider != "deepseek" || !legacy.ExplicitProvider {
		t.Fatalf("legacy comment resolution = %+v", legacy)
	}
}

func TestTriggerPolicyRejectsCustomNonEligibleReviewLabels(t *testing.T) {
	reg := mustPolicyTestRegistry(t)
	reg.ReviewLabels["custom-label"] = "deepseek"
	if err := reg.Validate(); err == nil || !strings.Contains(err.Error(), "reviewLabels") {
		t.Fatalf("Registry.Validate custom label error = %v, want rejection", err)
	}
	if _, err := NewTriggerPolicy(reg); err == nil || !strings.Contains(err.Error(), "reviewLabels") {
		t.Fatalf("NewTriggerPolicy custom label error = %v, want rejection", err)
	}

	policy := mustPolicy(t, mustPolicyTestRegistry(t))
	if _, err := ResolveTriggerWithPolicy(Event{
		Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "custom-label",
	}, policy); !errors.Is(err, ErrLabelNotMapped) {
		t.Fatalf("ResolveTriggerWithPolicy custom label error = %v, want ErrLabelNotMapped", err)
	}
}
