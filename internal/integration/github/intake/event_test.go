package intake

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestEvaluateGateMatchesWorkflowContract(t *testing.T) {
	comment := Event{
		Name:               EventIssueComment,
		RunID:              "999",
		IssueNumber:        42,
		IssueIsPullRequest: true,
		Actor:              "octocat",
		Comment: Comment{
			UserType:          "User",
			AuthorAssociation: "OWNER",
			Body:              "/review",
		},
	}
	cases := []struct {
		name string
		ev   Event
		want GateDecision
	}{
		{
			name: "owner review comment",
			ev:   comment,
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerManual, PRNumber: 42},
		},
		{
			name: "owner review fix comment",
			ev: func() Event {
				ev := comment
				ev.Comment.Body = "/review --fix"
				return ev
			}(),
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerManual, PRNumber: 42},
		},
		{
			name: "member and collaborator associations",
			ev: func() Event {
				ev := comment
				ev.Comment.AuthorAssociation = "MEMBER"
				return ev
			}(),
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerManual, PRNumber: 42},
		},
		{
			name: "bot comment user",
			ev: func() Event {
				ev := comment
				ev.Comment.UserType = "Bot"
				return ev
			}(),
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "bot actor suffix",
			ev: func() Event {
				ev := comment
				ev.Actor = "dependabot[bot]"
				return ev
			}(),
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "unprivileged association",
			ev: func() Event {
				ev := comment
				ev.Comment.AuthorAssociation = "NONE"
				return ev
			}(),
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "non-command comment",
			ev: func() Event {
				ev := comment
				ev.Comment.Body = "please review"
				return ev
			}(),
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "comment on non-PR issue",
			ev: func() Event {
				ev := comment
				ev.IssueIsPullRequest = false
				return ev
			}(),
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "pr opened",
			ev:   Event{Name: EventPullRequest, Action: ActionOpened, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerPullRequest, PRNumber: 42},
		},
		{
			name: "draft pr opened",
			ev:   Event{Name: EventPullRequest, Action: ActionOpened, Draft: true, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "pr synchronize",
			ev:   Event{Name: EventPullRequest, Action: ActionSynchronize, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerSynchronize, PRNumber: 42},
		},
		{
			name: "draft pr synchronize",
			ev:   Event{Name: EventPullRequest, Action: ActionSynchronize, Draft: true, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "ready for review still runs while draft flag is set",
			ev:   Event{Name: EventPullRequest, Action: ActionReadyForReview, Draft: true, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerReadyForReview, PRNumber: 42},
		},
		{
			name: "closed pr cancels in-flight run without review",
			ev:   Event{Name: EventPullRequest, Action: ActionClosed, RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-42", PRNumber: 42, CancelInFlight: true},
		},
		{
			name: "generic ai-review label",
			ev:   Event{Name: EventPullRequest, Action: ActionLabeled, Label: "ai-review", RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerLabel, PRNumber: 42},
		},
		{
			name: "provider review label",
			ev:   Event{Name: EventPullRequest, Action: ActionLabeled, Label: "ai-review:deepseek", RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-42", Trigger: TriggerLabel, PRNumber: 42},
		},
		{
			name: "unrelated label",
			ev:   Event{Name: EventPullRequest, Action: ActionLabeled, Label: "documentation", RunID: "999", PRNumber: 42},
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999", PRNumber: 42},
		},
		{
			name: "workflow dispatch",
			ev: Event{
				Name:     EventWorkflowDispatch,
				RunID:    "999",
				Dispatch: DispatchInputs{PRNumber: 7},
			},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-7", Trigger: TriggerManual, PRNumber: 7},
		},
		{
			name: "workflow dispatch without pr stays noop",
			ev:   Event{Name: EventWorkflowDispatch, RunID: "999"},
			want: GateDecision{ShouldRun: true, ConcurrencyGroup: "pr-review-noop-999", Trigger: TriggerManual},
		},
		{
			name: "unknown event",
			ev:   Event{Name: "push", RunID: "999"},
			want: GateDecision{ShouldRun: false, ConcurrencyGroup: "pr-review-noop-999"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateGate(tc.ev)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("EvaluateGate() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestGateIsStableForReorderedAndDuplicateDeliveries(t *testing.T) {
	events := []Event{
		{Name: EventPullRequest, Action: ActionOpened, RunID: "999", PRNumber: 42},
		{Name: EventIssueComment, RunID: "999", IssueNumber: 42, IssueIsPullRequest: true, Actor: "octocat", Comment: Comment{UserType: "User", AuthorAssociation: "OWNER", Body: "/review provider=deepseek"}},
		{Name: EventPullRequest, Action: ActionSynchronize, RunID: "999", PRNumber: 42},
		{Name: EventPullRequest, Action: ActionClosed, RunID: "999", PRNumber: 42},
		{Name: EventWorkflowDispatch, RunID: "999", Dispatch: DispatchInputs{PRNumber: 42, Provider: "opencode"}},
	}
	want := make([]GateDecision, len(events))
	for i, ev := range events {
		want[i] = EvaluateGate(ev)
	}
	// Reordered plus duplicate deliveries must recompute identical decisions.
	order := []int{3, 1, 1, 4, 0, 2, 2}
	for _, idx := range order {
		if got := EvaluateGate(events[idx]); !reflect.DeepEqual(got, want[idx]) {
			t.Fatalf("reordered event %d decision = %+v, want %+v", idx, got, want[idx])
		}
	}
}

func TestParseWebhookSyntheticEvents(t *testing.T) {
	commentPayload := []byte(`{
		"action": "created",
		"repository": {"full_name": "example/minao"},
		"sender": {"login": "octocat"},
		"issue": {"number": 42, "pull_request": {"url": "https://api.github.com/repos/example/minao/pulls/42"}},
		"comment": {
			"body": "/review --fix provider=deepseek",
			"author_association": "OWNER",
			"user": {"login": "octocat", "type": "User"}
		}
	}`)
	ev, err := ParseWebhook(EventIssueComment, commentPayload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Name != EventIssueComment || ev.Action != "created" || ev.IssueNumber != 42 || !ev.IssueIsPullRequest ||
		ev.Repository != "example/minao" || ev.Actor != "octocat" ||
		ev.Comment.Body != "/review --fix provider=deepseek" || ev.Comment.UserType != "User" ||
		ev.Comment.AuthorAssociation != "OWNER" {
		t.Fatalf("unexpected comment event: %+v", ev)
	}

	prPayload := []byte(`{
		"action": "synchronize",
		"repository": {"full_name": "example/minao"},
		"sender": {"login": "octocat"},
		"pull_request": {
			"number": 42,
			"draft": false,
			"head": {"sha": "3333333333333333333333333333333333333333", "ref": "feat/x", "repo": {"full_name": "fork/example"}},
			"base": {"sha": "1111111111111111111111111111111111111111", "ref": "main", "repo": {"full_name": "example/minao"}}
		}
	}`)
	ev, err = ParseWebhook(EventPullRequest, prPayload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.PRNumber != 42 || ev.Draft || ev.HeadSHA != "3333333333333333333333333333333333333333" ||
		ev.HeadRepository != "fork/example" || ev.Action != ActionSynchronize {
		t.Fatalf("unexpected PR event: %+v", ev)
	}

	dispatchPayload := []byte(`{
		"repository": {"full_name": "example/minao"},
		"sender": {"login": "operator"},
		"inputs": {
			"pr_number": "7",
			"provider": "opencode",
			"model_override": "opencode/muse-ember-1.1-free",
			"effort_override": "high",
			"auto_fix": true
		}
	}`)
	ev, err = ParseWebhook(EventWorkflowDispatch, dispatchPayload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Dispatch.PRNumber != 7 || ev.Dispatch.Provider != "opencode" ||
		ev.Dispatch.ModelOverride != "opencode/muse-ember-1.1-free" ||
		ev.Dispatch.EffortOverride != "high" || !ev.Dispatch.AutoFix {
		t.Fatalf("unexpected dispatch event: %+v", ev)
	}
	if ev.Number() != 7 {
		t.Fatalf("dispatch Number() = %d, want 7", ev.Number())
	}

	if _, err := ParseWebhook(EventPullRequest, []byte(`{bad`)); err == nil {
		t.Fatal("malformed payload must fail")
	}
	if _, err := ParseWebhook(EventWorkflowDispatch, []byte(`{"inputs":{"pr_number":"not-a-number"}}`)); err == nil {
		t.Fatal("invalid dispatch input must fail")
	}
}

func TestParseCommentLegacyCases(t *testing.T) {
	cases := []struct {
		body     string
		provider string
		explicit bool
		ignored  bool
		autoFix  bool
	}{
		{"/review", "opencode", false, false, false},
		{"/review provider=anthropic", "anthropic", true, false, false},
		{"/review --provider deepseek", "deepseek", true, false, false},
		{"/review --provider=openrouter", "openrouter", true, false, false},
		{"/review commandcode", "commandcode", true, false, false},
		{"/review opencode", "opencode", true, false, false},
		{"/review opencode-go", "opencode-go", true, false, false},
		{"/review openrouter", "openrouter", true, false, false},
		{"/review --fix provider=anthropic", "anthropic", true, false, true},
		{"/review provider=deepseek model=gpt-fake effort=high", "deepseek", true, true, false},
		{"/review --model fake deepseek --effort high", "deepseek", true, true, false},
		{"/review --effort high --fix", "opencode", false, true, true},
		{"/review provider=OPENCODE-GO", "opencode-go", true, false, false},
		{"Please take a look\n\n  /review provider=opencode  \r\nThanks", "opencode", true, false, false},
		{"prefix /review deepseek trailing words", "deepseek", true, false, false},
	}
	for _, tc := range cases {
		got, err := ParseComment(tc.body)
		if err != nil {
			t.Fatalf("ParseComment(%q) error: %v", tc.body, err)
		}
		want := CommentCommand{
			Provider:               tc.provider,
			ExplicitProvider:       tc.explicit,
			IgnoredCommentOverride: tc.ignored,
			AutoFix:                tc.autoFix,
		}
		if got != want {
			t.Fatalf("ParseComment(%q) = %+v, want %+v", tc.body, got, want)
		}
	}

	for _, bad := range []string{"unknown-llm", "claude", "antigravity"} {
		_, err := ParseComment("/review provider=" + bad)
		if !errors.Is(err, ErrUnsupportedProvider) || !strings.Contains(err.Error(), "Unsupported provider") {
			t.Fatalf("provider %q error = %v, want unsupported provider", bad, err)
		}
	}
	for _, body := range []string{"/review --bogus", "/review provider=deepseek --bogus=1"} {
		_, err := ParseComment(body)
		if !errors.Is(err, ErrUnsupportedReviewFlag) {
			t.Fatalf("ParseComment(%q) error = %v, want unsupported flag", body, err)
		}
	}
	if _, err := ParseComment("/review --provider"); !errors.Is(err, ErrUnsupportedReviewFlag) || !strings.Contains(err.Error(), "--provider requires a value") {
		t.Fatalf("missing provider value error = %v", err)
	}
	if _, err := ParseComment("please review this"); !errors.Is(err, ErrNoReviewCommand) {
		t.Fatalf("missing review command error = %v", err)
	}
	if _, err := ParseComment("/reviews are not commands"); !errors.Is(err, ErrNoReviewCommand) {
		t.Fatalf("non-command prefix error = %v", err)
	}
}

func TestParseCommentJSONContractAndProviders(t *testing.T) {
	parsed, err := ParseComment("/review provider=deepseek model=x")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"provider", "explicitProvider", "ignoredCommentOverride", "autoFix"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("CommentCommand JSON missing %q: %s", key, data)
		}
	}
	wantProviders := []string{"anthropic", "commandcode", "deepseek", "opencode", "opencode-go", "openrouter", "vercel", "vercel-token-pass"}
	if got := SupportedProviders(); !reflect.DeepEqual(got, wantProviders) {
		t.Fatalf("SupportedProviders() = %v, want %v", got, wantProviders)
	}
	for _, p := range wantProviders {
		if !IsSupportedProvider(p) {
			t.Fatalf("IsSupportedProvider(%q) = false", p)
		}
	}
	if IsSupportedProvider("claude") || IsSupportedProvider("") {
		t.Fatal("harness names must not be providers")
	}
}

func TestResolveTriggerUsesAllowedRoutingOnly(t *testing.T) {
	// Bare /review does not pin a trigger-level provider.
	res, err := ResolveTrigger(Event{
		Name: EventIssueComment, IssueNumber: 42, IssueIsPullRequest: true, Actor: "octocat",
		Comment: Comment{UserType: "User", AuthorAssociation: "OWNER", Body: "/review --fix"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "" || res.ExplicitProvider || !res.AutoFix || res.ModelOverride != "" {
		t.Fatalf("bare review resolution = %+v", res)
	}

	// Explicit comment provider is kept; comment model/effort overrides are
	// flagged ignored and never become override values.
	res, err = ResolveTrigger(Event{
		Name: EventIssueComment, IssueNumber: 42, IssueIsPullRequest: true, Actor: "octocat",
		Comment: Comment{UserType: "User", AuthorAssociation: "OWNER", Body: "/review provider=deepseek model=fake effort=high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "deepseek" || !res.ExplicitProvider || !res.IgnoredCommentOverride ||
		res.ModelOverride != "" || res.EffortOverride != "" {
		t.Fatalf("explicit review resolution = %+v", res)
	}

	// Generic label and every allowed provider label.
	res, err = ResolveTrigger(Event{Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "ai-review"})
	if err != nil || res.Provider != "" || res.ExplicitProvider {
		t.Fatalf("generic label resolution = %+v, err=%v", res, err)
	}
	labels := map[string]string{
		"ai-review:anthropic":   "anthropic",
		"ai-review:deepseek":    "deepseek",
		"ai-review:commandcode": "commandcode",
		"ai-review:opencode":    "opencode",
		"ai-review:opencode-go": "opencode-go",
		"ai-review:openrouter":  "openrouter",
	}
	for label, provider := range labels {
		got, err := ResolveTrigger(Event{Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: label})
		if err != nil || got.Provider != provider || !got.ExplicitProvider {
			t.Fatalf("label %q resolution = %+v, err=%v", label, got, err)
		}
	}
	if _, err := ResolveTrigger(Event{Name: EventPullRequest, Action: ActionLabeled, PRNumber: 42, Label: "ai-review:unknown"}); !errors.Is(err, ErrLabelNotMapped) {
		t.Fatalf("unmapped label error = %v", err)
	}
	if provider, ok := ProviderForReviewLabel("ai-review"); provider != "" || !ok {
		t.Fatalf("generic label = %q, %v", provider, ok)
	}
	if _, ok := ProviderForReviewLabel("ai-review:nope"); ok {
		t.Fatal("unknown label must not map")
	}

	// workflow_dispatch inputs are the only operator-only overrides.
	res, err = ResolveTrigger(Event{
		Name: EventWorkflowDispatch,
		Dispatch: DispatchInputs{
			PRNumber:       7,
			Provider:       "OpenCode-Go",
			ModelOverride:  "opencode-go/deepseek-v4.1-flash",
			EffortOverride: "high",
			AutoFix:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PRNumber != 7 || res.Provider != "opencode-go" || !res.ExplicitProvider ||
		res.ModelOverride != "opencode-go/deepseek-v4.1-flash" || res.EffortOverride != "high" || !res.AutoFix {
		t.Fatalf("dispatch resolution = %+v", res)
	}
	if _, err := ResolveTrigger(Event{
		Name:     EventWorkflowDispatch,
		Dispatch: DispatchInputs{PRNumber: 7, Provider: "claude"},
	}); !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("invalid dispatch provider error = %v", err)
	}
}
