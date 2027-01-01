package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/cli"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

type parityDiscovery struct {
	env     map[string]bool
	exists  map[string]bool
	profile map[string]bool
	probe   provider.ProbeResult
}

func (d *parityDiscovery) HasEnv(name string) bool { return d.env[name] }
func (d *parityDiscovery) HomeDir() (string, error) {
	return "/home/parity-test", nil
}
func (d *parityDiscovery) Exists(path string) bool { return d.exists[path] }
func (d *parityDiscovery) ProfileHasAuth(path, key string) bool {
	return d.profile[path+"|"+key]
}
func (d *parityDiscovery) Probe(context.Context, provider.ProbeRequest) provider.ProbeResult {
	return d.probe
}

func parityTriggerEvent(tp TriggerPayload) intake.Event {
	ev := intake.Event{
		Name:   tp.EventName,
		Action: tp.Action,
		RunID:  tp.RunID,
		Draft:  tp.Draft,
		Label:  tp.Label,
	}
	switch tp.EventName {
	case intake.EventIssueComment:
		ev.IssueNumber = tp.PRNumber
		ev.IssueIsPullRequest = tp.IsPR
		ev.Actor = tp.Actor
		ev.Comment = intake.Comment{
			UserType:          tp.CommentUserType,
			AuthorAssociation: tp.CommentAuthorAssociation,
			Body:              tp.CommentBody,
		}
	case intake.EventPullRequest:
		ev.PRNumber = tp.PRNumber
	case intake.EventWorkflowDispatch:
		ev.Dispatch = intake.DispatchInputs{PRNumber: tp.DispatchPR}
	}
	return ev
}

func eventNameForVerdict(v review.Verdict) string {
	switch v {
	case review.VerdictPass:
		return "APPROVE"
	case review.VerdictChangesRequested:
		return "REQUEST_CHANGES"
	default:
		return "COMMENT"
	}
}

func TestTriggerRoutingCompatibilityFixtures(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, ex := range b.Expected.Triggers {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			tp := findTriggerPayload(t, b, ex.TriggerID)
			ev := parityTriggerEvent(tp)
			decision := intake.EvaluateGate(ev)
			if decision.ShouldRun != ex.ShouldRun {
				t.Fatalf("ShouldRun = %v, want %v", decision.ShouldRun, ex.ShouldRun)
			}
			if decision.Trigger != ex.Trigger {
				t.Fatalf("Trigger = %q, want %q", decision.Trigger, ex.Trigger)
			}
			if decision.ConcurrencyGroup != ex.ConcurrencyGroup {
				t.Fatalf("ConcurrencyGroup = %q, want %q", decision.ConcurrencyGroup, ex.ConcurrencyGroup)
			}
			resolution, resolveErr := intake.ResolveTrigger(ev)
			gotAutoFix := false
			if resolveErr == nil {
				gotAutoFix = resolution.AutoFix
			} else if ex.AutoFix {
				t.Fatalf("ResolveTrigger(%s) error with expected auto_fix: %v", ex.TriggerID, resolveErr)
			}
			if gotAutoFix != ex.AutoFix {
				t.Fatalf("AutoFix = %v, want %v", gotAutoFix, ex.AutoFix)
			}
		})
	}
}

func TestRoutingCompatibility(t *testing.T) {
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	wantFallback := []provider.FallbackEntry{
		{Provider: "opencode", Model: "opencode/deepseek-v4.1-flash"},
		{Provider: "commandcode", Model: "commandcode/deepseek/deepseek-v4.1-flash"},
		{Provider: "opencode-go", Model: "opencode-go/deepseek-v4.1-flash"},
		{Provider: "openrouter", Model: "openrouter/deepseek/deepseek-v4.1-flash"},
		{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
		{Provider: "vercel", Model: "vercel/deepseek/deepseek-v4.1-flash"},
		{Provider: "vercel-token-pass", Model: "vercel-token-pass/deepseek/deepseek-v4.1-flash"},
	}
	if reg.DefaultProvider != "opencode" || reg.AllowCommentModelOverride {
		t.Fatalf("unexpected registry defaults: default=%q override=%v", reg.DefaultProvider, reg.AllowCommentModelOverride)
	}
	if len(reg.FallbackList) != len(wantFallback) {
		t.Fatalf("fallbackList len = %d, want %d", len(reg.FallbackList), len(wantFallback))
	}
	for i, want := range wantFallback {
		if reg.FallbackList[i] != want {
			t.Fatalf("fallbackList[%d] = %+v, want %+v", i, reg.FallbackList[i], want)
		}
		if want.Provider == "anthropic" || want.Provider == "claude" {
			t.Fatalf("manual-only Anthropic leaked into automatic fallback: %+v", want)
		}
	}
	if !reg.Providers["anthropic"].ManualOnly || reg.Providers["anthropic"].Harness != "claude" {
		t.Fatalf("anthropic must be manual-only on claude: %+v", reg.Providers["anthropic"])
	}
	if _, ok := reg.ReviewLabels["ai-review"]; ok {
		t.Fatal("generic ai-review label must not be hardcoded to a provider")
	}
	if reg.ReviewLabels["ai-review:deepseek"] != "deepseek" {
		t.Fatalf("ai-review:deepseek = %q", reg.ReviewLabels["ai-review:deepseek"])
	}

	commentCases := []struct {
		body, provider string
		explicit       bool
		ignored        bool
		autoFix        bool
	}{
		{"/review", "opencode", false, false, false},
		{"/review --fix", "opencode", false, false, true},
		{"/review provider=anthropic", "anthropic", true, false, false},
		{"/review --provider deepseek", "deepseek", true, false, false},
		{"/review --provider=openrouter", "openrouter", true, false, false},
		{"/review opencode", "opencode", true, false, false},
		{"/review opencode-go", "opencode-go", true, false, false},
		{"/review provider=deepseek model=fake effort=high", "deepseek", true, true, false},
		{"/review --model fake deepseek --effort high", "deepseek", true, true, false},
		{"/review --effort high --fix", "opencode", false, true, true},
	}
	for _, tc := range commentCases {
		got, err := intake.ParseComment(tc.body)
		if err != nil {
			t.Fatalf("ParseComment(%q): %v", tc.body, err)
		}
		want := intake.CommentCommand{
			Provider: tc.provider, ExplicitProvider: tc.explicit,
			IgnoredCommentOverride: tc.ignored, AutoFix: tc.autoFix,
		}
		if got != want {
			t.Fatalf("ParseComment(%q) = %+v, want %+v", tc.body, got, want)
		}
	}
	for _, body := range []string{"/review provider=unknown-llm", "/review provider=claude", "/review provider=antigravity"} {
		if _, err := intake.ParseComment(body); !errors.Is(err, intake.ErrUnsupportedProvider) {
			t.Fatalf("ParseComment(%q) error = %v, want unsupported provider", body, err)
		}
	}
	if _, err := intake.ParseComment("/review --bogus"); !errors.Is(err, intake.ErrUnsupportedReviewFlag) {
		t.Fatalf("unknown flag error = %v", err)
	}

	// Label and dispatch routing.
	labelEvent := parityTriggerEvent(TriggerPayload{
		EventName: intake.EventPullRequest, Action: intake.ActionLabeled,
		Label: "ai-review:deepseek", PRNumber: 42, RunID: "999",
	})
	labelRes, err := intake.ResolveTrigger(labelEvent)
	if err != nil || labelRes.Provider != "deepseek" || !labelRes.ExplicitProvider {
		t.Fatalf("label routing = %+v, %v", labelRes, err)
	}
	genericLabel := labelEvent
	genericLabel.Label = "ai-review"
	genericRes, err := intake.ResolveTrigger(genericLabel)
	if err != nil || genericRes.Provider != "" || genericRes.ExplicitProvider {
		t.Fatalf("generic label routing = %+v, %v", genericRes, err)
	}
	otherLabel := labelEvent
	otherLabel.Label = "documentation"
	if _, err := intake.ResolveTrigger(otherLabel); !errors.Is(err, intake.ErrLabelNotMapped) {
		t.Fatalf("unmapped label error = %v", err)
	}
	dispatch := parityTriggerEvent(TriggerPayload{
		EventName: intake.EventWorkflowDispatch, DispatchPR: 7, RunID: "999",
	})
	dispatch.Dispatch = intake.DispatchInputs{PRNumber: 7, Provider: "opencode", ModelOverride: "m", EffortOverride: "high", AutoFix: true}
	dispatchRes, err := intake.ResolveTrigger(dispatch)
	if err != nil || dispatchRes.Provider != "opencode" || !dispatchRes.ExplicitProvider ||
		dispatchRes.ModelOverride != "m" || dispatchRes.EffortOverride != "high" || !dispatchRes.AutoFix {
		t.Fatalf("dispatch routing = %+v, %v", dispatchRes, err)
	}

	// Provider resolution precedence, fallback, and manual-only Anthropic exclusion.
	ctx := context.Background()
	disc := &parityDiscovery{
		env:   map[string]bool{"COMMANDCODE_API_KEY": true},
		probe: provider.ProbeResult{OK: true, Reason: "synthetic"},
	}
	explicit, err := provider.ResolveProvider(ctx, reg, provider.ResolveInput{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash",
	}, disc)
	if err != nil || explicit.Provider != "deepseek" || explicit.Harness != "opencode" || explicit.Source != "explicit" || explicit.FallbackUsed {
		t.Fatalf("explicit selection = %+v, %v", explicit, err)
	}
	repoRes, err := provider.ResolveProvider(ctx, reg, provider.ResolveInput{
		RepoModel: "deepseek/deepseek-flash",
	}, disc)
	if err != nil || repoRes.Provider != "deepseek" || repoRes.Source != "repo_var" || repoRes.FallbackUsed {
		t.Fatalf("repo selection = %+v, %v", repoRes, err)
	}
	fallback, err := provider.ResolveProvider(ctx, reg, provider.ResolveInput{}, disc)
	if err != nil || fallback.Provider != "commandcode" || fallback.Source != "fallback" || !fallback.FallbackUsed {
		t.Fatalf("fallback selection = %+v, %v", fallback, err)
	}
	next, err := provider.NextProvider(ctx, reg, []string{"commandcode:commandcode/deepseek/deepseek-v4.1-flash"}, disc, provider.CheckOptions{})
	if err == nil {
		t.Fatalf("NextProvider unexpectedly selected %+v without credentials", next)
	}
	if strings.Contains(strings.ToLower(fmt.Sprint(next)), "anthropic") {
		t.Fatalf("NextProvider offered manual-only anthropic: %+v", next)
	}
	next, err = provider.NextProvider(ctx, reg, []string{"commandcode:commandcode/deepseek/deepseek-v4.1-flash"}, &parityDiscovery{
		env:   map[string]bool{"OPENROUTER_API_KEY": true},
		probe: provider.ProbeResult{OK: true, Reason: "synthetic"},
	}, provider.CheckOptions{})
	if err != nil || next.Provider != "openrouter" {
		t.Fatalf("NextProvider with openrouter key = %+v, %v", next, err)
	}
}

func TestReviewEventCompatibilityFixtures(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	const warningStem = "missing or invalid; submitting as comment"
	for _, ex := range b.Expected.Parser {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			fx := lookupProcessExit(t, b, ex.FixtureID)
			vp := output.ParseVerdict(fx.InputText)
			gotVerdict := eventNameForVerdict(vp.Verdict)
			if gotVerdict != ex.Verdict {
				t.Fatalf("normalized review event = %q, want %q", gotVerdict, ex.Verdict)
			}
			if (vp.Warning != "") != ex.Warning {
				t.Fatalf("warning = %q, want warning=%v", vp.Warning, ex.Warning)
			}
			if ex.Warning && !strings.Contains(strings.ToLower(vp.Warning), warningStem) {
				t.Fatalf("warning %q lacks legacy stem %q", vp.Warning, warningStem)
			}
			normalized, err := publish.NormalizeReviewEvent(ex.Verdict)
			if err != nil {
				t.Fatalf("NormalizeReviewEvent(%q): %v", ex.Verdict, err)
			}
			if publish.EventForVerdict(vp.Verdict, publish.ApprovalPolicyApprove) != normalized {
				t.Fatalf("EventForVerdict(%q) = %q, want %q", vp.Verdict, publish.EventForVerdict(vp.Verdict, publish.ApprovalPolicyApprove), normalized)
			}

			var diagnostics bytes.Buffer
			parsed, err := output.ParseResponse(fx.InputText, output.ParseOptions{Diagnostics: &diagnostics})
			if err != nil {
				t.Fatalf("ParseResponse: %v", err)
			}
			if vp.Verdict == review.VerdictPass {
				// Legacy Markdown prose retains ParseVerdict compatibility but
				// ParseResponse requires a validated structured result to approve.
				if ex.Warning {
					t.Fatal("unexpected warning fixture for approval")
				}
				if parsed.Verdict != review.VerdictComment {
					t.Fatalf("legacy prose approval parsed as %q, want comment", parsed.Verdict)
				}
				if diagnostics.Len() == 0 {
					t.Fatal("expected a legacy approval warning diagnostic")
				}
				return
			}
			if parsed.Verdict != vp.Verdict {
				t.Fatalf("ParseResponse verdict = %q, want %q", parsed.Verdict, vp.Verdict)
			}
			if parsed.Verdict == review.VerdictPass {
				t.Fatal("legacy prose must never approve")
			}
			if len(parsed.Limitations) == 0 {
				t.Fatal("legacy prose must carry a non-structured warning limitation")
			}
			if ex.Warning {
				if !strings.Contains(strings.ToLower(diagnostics.String()), warningStem) {
					t.Fatalf("diagnostics = %q, want %q", diagnostics.String(), warningStem)
				}
			} else if diagnostics.Len() == 0 {
				t.Fatal("legacy prose must emit a warning diagnostic")
			}
		})
	}

	usage := lookupProcessExit(t, b, "exit-review-event-usage")
	if usage.ExitCode != 2 || strings.TrimSpace(usage.Stdout) != "" {
		t.Fatalf("usage fixture = exit %d stdout %q", usage.ExitCode, usage.Stdout)
	}
	if !strings.Contains(usage.Stderr, "usage: review-event --file") {
		t.Fatalf("usage fixture stderr = %q", usage.Stderr)
	}
	if _, err := publish.NormalizeReviewEvent("DISMISS"); err == nil || !errors.Is(err, publish.ErrInvalidRequest) {
		t.Fatalf("invalid review event error = %v", err)
	}
	if _, err := output.ParseResponse(`{"verdict":"APPROVE","findings":[{"severity":"high","description":"missing location"}]}`, output.ParseOptions{}); !errors.Is(err, output.ErrMalformedResponse) {
		t.Fatalf("malformed structured response error = %v", err)
	}
}

func TestStatusMarkupCompatibility(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	meta := publish.RunMetadata{
		Provider: "deepseek", Harness: "opencode", Model: "deepseek/deepseek-flash", Effort: "default",
		WorkflowRunURL: "https://github.com/example/minao/actions/runs/1",
	}
	cases := []struct {
		name     string
		report   publish.StatusReport
		headings []string
	}{
		{"in_progress", publish.StatusReport{Kind: publish.StatusInProgress, Metadata: meta}, []string{"🤖 **AI PR Review in progress...**", "_This comment tracks run status; completed findings will be submitted as a PR review._"}},
		{"completed", publish.StatusReport{Kind: publish.StatusCompleted, Metadata: meta, Verdict: "REQUEST_CHANGES", SubmittedEvent: "COMMENT", Dismissed: 2}, []string{"✅ **AI PR Review Completed**", "- **Review verdict:** REQUEST_CHANGES", "- **Submitted review event:** COMMENT (GitHub did not accept REQUEST_CHANGES).", "- **Previous AI verdict:** Cleared 2 stale changes-requested review(s)."}},
		{"submit_failed", publish.StatusReport{Kind: publish.StatusSubmitFailed, Verdict: "REQUEST_CHANGES", SubmittedEvent: "COMMENT", Reason: "PR head moved"}, []string{"❌ **AI PR Review Failed to Submit**", "- **Review verdict:** REQUEST_CHANGES", "- **Submitted review event:** COMMENT (submission failed)"}},
		{"failed", publish.StatusReport{Kind: publish.StatusFailed, ExitCode: 23, Reason: "provider error"}, []string{"❌ **AI PR Review Failed** (exit code `23`)", "- **Reason:** provider error"}},
		{"timed_out", publish.StatusReport{Kind: publish.StatusTimedOut, Metadata: meta}, []string{"❌ **AI PR Review Failed or Timed Out**"}},
		{"interrupted", publish.StatusReport{Kind: publish.StatusInterrupted, ExitCode: 130}, []string{"❌ **AI PR Review Interrupted** (exit code `130`)"}},
		{"cancelled", publish.StatusReport{Kind: publish.StatusCancelled}, []string{"🚫 **AI PR Review Cancelled**"}},
		{"handed_off", publish.StatusReport{Kind: publish.StatusHandedOff}, []string{"↪️ **AI PR Review handed off**", "- The review was completed by the next provider; see its status comment."}},
		{"skipped", publish.StatusReport{Kind: publish.StatusSkipped, Reason: "only lockfile changed"}, []string{"⚪ **AI PR Review skipped**", "- only lockfile changed"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := publish.RenderStatus(tc.report)
			if err != nil {
				t.Fatalf("RenderStatus: %v", err)
			}
			for _, want := range tc.headings {
				if !strings.Contains(body, want) {
					t.Fatalf("status markup missing %q:\n%s", want, body)
				}
			}
		})
	}
	if _, err := publish.RenderStatus(publish.StatusReport{Kind: "unknown"}); !errors.Is(err, publish.ErrInvalidRequest) {
		t.Fatalf("unknown status kind error = %v", err)
	}

	// Bot stamps are byte-compatible with the fixture markers and stay trusted.
	for _, stamp := range b.Events.PriorReviewStamps {
		if stamp.Author != intake.ReviewBotLogin {
			continue
		}
		marker := intake.FormatReviewStamp(stamp.SHA)
		if !strings.Contains(stamp.Body, marker) {
			t.Fatalf("stamp fixture %s lacks marker %q", stamp.ID, marker)
		}
		appended := intake.AppendReviewStamp("status", stamp.SHA)
		if !strings.HasSuffix(appended, marker+"\n") {
			t.Fatalf("AppendReviewStamp = %q, want trailing marker %q", appended, marker)
		}
	}
	secret := "ghp_0123456789abcdefghij"
	redacted, err := publish.RenderStatus(publish.StatusReport{Kind: publish.StatusFailed, Reason: "token " + secret})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(redacted, secret) || !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("status markup did not redact credential: %q", redacted)
	}
	long, err := publish.RenderStatus(publish.StatusReport{Kind: publish.StatusCompleted, Verdict: "COMMENT", Notes: []string{strings.Repeat("x", publish.MaxStatusBytes+100)}})
	if err != nil {
		t.Fatal(err)
	}
	cut, truncated := publish.TruncateStatusBody(long)
	if !truncated || !strings.HasSuffix(cut, publish.TruncatedStatusNotice) {
		t.Fatal("status markup truncation contract changed")
	}
	stamped := intake.AppendReviewStamp(cut, b.Events.PriorReviewStamps[0].SHA)
	if !strings.HasSuffix(stamped, intake.FormatReviewStamp(b.Events.PriorReviewStamps[0].SHA)+"\n") {
		t.Fatal("stamp must be appended after truncation")
	}
}

// fixtureStampHash parses the synthetic stamp comment fixtures through the real
// intake trust check so forged human stamps never reach scope resolution.
func fixtureTrustedStamp(t *testing.T, b *Baseline, stampID string) string {
	t.Helper()
	if stampID == "" {
		return ""
	}
	stamp := findStamp(b, stampID)
	if stamp == nil {
		t.Fatalf("stamp fixture %q not found", stampID)
	}
	payload, err := json.Marshal([]map[string]any{{
		"id":   stamp.CommentID,
		"user": map[string]any{"login": stamp.Author},
		"body": stamp.Body,
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+b.Events.SyntheticRepository+"/issues/42/comments" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)
	client, err := intake.NewClient(intake.ClientOptions{
		BaseURL: server.URL, Token: "synthetic-token", MaxAttempts: 1, RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	sha, err := intake.LastReviewedSHA(context.Background(), client, b.Events.SyntheticRepository, 42)
	if err != nil {
		t.Fatalf("LastReviewedSHA: %v", err)
	}
	if stamp.Author == intake.ReviewBotLogin && sha != stamp.SHA {
		t.Fatalf("trusted stamp = %q, want %q", sha, stamp.SHA)
	}
	if stamp.Author != intake.ReviewBotLogin && sha != "" {
		t.Fatalf("untrusted stamp %s was accepted as %q", stamp.ID, sha)
	}
	return sha
}

func requireParityGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if out, err := exec.Command("git", "--version").CombinedOutput(); err != nil {
		t.Skipf("git --version failed: %v: %s", err, out)
	}
}

func parityGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(entry, "GIT_CONFIG_SYSTEM=") || strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
}

func parityGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := []string{"-c", "user.name=Minao Parity", "-c", "user.email=parity@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = parityGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newParityGitRepo(t *testing.T) string {
	t.Helper()
	requireParityGit(t)
	dir := t.TempDir()
	parityGit(t, dir, "init", "-q", "-b", "main")
	return dir
}

func parityWrite(t *testing.T, dir, rel, body string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func parityCommit(t *testing.T, dir string, files map[string]string, message string) string {
	t.Helper()
	for rel, body := range files {
		parityWrite(t, dir, rel, body)
	}
	parityGit(t, dir, "add", "-A")
	parityGit(t, dir, "commit", "-q", "-m", message)
	return parityGit(t, dir, "rev-parse", "HEAD")
}

type scopeFixtureRepo struct {
	dir   string
	base  string
	head  string
	roles map[string]string
}

func buildScopeFixtureRepo(t *testing.T, b *Baseline, in ScopeInput) scopeFixtureRepo {
	t.Helper()
	dir := newParityGitRepo(t)
	roles := map[string]string{}
	base := parityCommit(t, dir, map[string]string{"src/a.ts": "a1\n", "package-lock.json": "{}\n"}, "base")
	roles[in.MergeBaseSHA] = base

	switch in.ID {
	case "scope-in-input-ancestor", "scope-in-first-review", "scope-in-manual", "scope-in-forged":
		stamp := parityCommit(t, dir, map[string]string{"src/reviewed.ts": "r1\n"}, "reviewed")
		if stampID := in.StampID; stampID != "" {
			for _, st := range b.Events.PriorReviewStamps {
				if st.ID == stampID {
					roles[st.SHA] = stamp
				}
			}
		}
		files := map[string]string{}
		for _, f := range in.ChangedFiles {
			files[f] = "changed\n"
		}
		if len(files) == 0 {
			files["src/a.ts"] = "a2\n"
		}
		head := parityCommit(t, dir, files, "head change")
		roles[in.HeadSHA] = head
		return scopeFixtureRepo{dir: dir, base: base, head: head, roles: roles}
	case "scope-in-force-push":
		stamp := parityCommit(t, dir, map[string]string{"src/a.ts": "a2\n"}, "old reviewed")
		roles[stampSHAByID(b, in.StampID)] = stamp
		parityGit(t, dir, "checkout", "-q", "-b", "rewritten", base)
		head := parityCommit(t, dir, map[string]string{"src/rewritten.go": "rewritten\n"}, "rewritten head")
		roles[in.HeadSHA] = head
		return scopeFixtureRepo{dir: dir, base: base, head: head, roles: roles}
	case "scope-in-lockfile-only":
		stamp := parityCommit(t, dir, map[string]string{"src/a.ts": "a2\n"}, "reviewed")
		roles[stampSHAByID(b, in.StampID)] = stamp
		head := parityCommit(t, dir, map[string]string{"package-lock.json": "{\"v\":2}\n"}, "lockfile only")
		roles[in.HeadSHA] = head
		return scopeFixtureRepo{dir: dir, base: base, head: head, roles: roles}
	case "scope-in-merged-filtered":
		return buildBaseMergeScopeRepo(t, in, false, false)
	case "scope-in-merged-only":
		return buildBaseMergeScopeRepo(t, in, false, true)
	case "scope-in-merge-conflict":
		return buildBaseMergeScopeRepo(t, in, true, false)
	default:
		t.Fatalf("unsupported scope fixture %s", in.ID)
		return scopeFixtureRepo{}
	}
}

func stampSHAByID(b *Baseline, id string) string {
	if st := findStamp(b, id); st != nil {
		return st.SHA
	}
	return ""
}

func buildBaseMergeScopeRepo(t *testing.T, in ScopeInput, conflict, mergeOnly bool) scopeFixtureRepo {
	t.Helper()
	dir := newParityGitRepo(t)
	base := parityCommit(t, dir, map[string]string{"src/a.ts": "a1\n", "package-lock.json": "{}\n"}, "base")
	change := parityCommit(t, dir, map[string]string{"src/a.ts": "a2\n"}, "change a")
	parityGit(t, dir, "checkout", "-q", "-b", "feat", change)
	reviewed := parityCommit(t, dir, map[string]string{"src/feat.ts": "f1\n"}, "feat: first")
	if !mergeOnly && !conflict {
		_ = parityCommit(t, dir, map[string]string{"src/feat.ts": "f2\n"}, "feat: after review")
	}
	parityGit(t, dir, "checkout", "-q", "-b", "main-next", change)
	mainFiles := map[string]string{"src/main.ts": "m1\n"}
	if conflict {
		mainFiles["src/a.ts"] = "from main\n"
	}
	mainTip := parityCommit(t, dir, mainFiles, "main: other PR")
	parityGit(t, dir, "checkout", "-q", "feat")
	stamp := reviewed
	if conflict {
		stamp = parityCommit(t, dir, map[string]string{"src/a.ts": "from feat\n"}, "feat: edit a")
	}
	merge := exec.Command("git", "-c", "user.name=Minao Parity", "-c", "user.email=parity@example.invalid", "merge", "-q", "--no-edit", "main-next")
	merge.Dir = dir
	merge.Env = parityGitEnv()
	out, mergeErr := merge.CombinedOutput()
	if conflict {
		if mergeErr == nil {
			t.Fatalf("expected a merge conflict:\n%s", out)
		}
		parityWrite(t, dir, "src/a.ts", "resolved\n")
		parityGit(t, dir, "add", "-A")
		parityGit(t, dir, "commit", "-q", "--no-edit")
	} else if mergeErr != nil {
		t.Fatalf("clean base merge failed: %v\n%s", mergeErr, out)
	}
	head := parityGit(t, dir, "rev-parse", "HEAD")
	roles := map[string]string{
		in.MergeBaseSHA: mainTip,
		in.HeadSHA:      head,
		"stamp":         stamp,
	}
	_ = base
	return scopeFixtureRepo{dir: dir, base: mainTip, head: head, roles: roles}
}

func normalizedScopeReason(result gitinput.ScopeResult) string {
	if result.Mode == gitinput.ScopeFull {
		switch {
		case strings.Contains(result.Reason, "manual trigger"):
			return "manual-trigger"
		case strings.Contains(result.Reason, "no previous AI review stamp"):
			return "no-stamp"
		case strings.Contains(result.Reason, "not an ancestor"):
			return "not-ancestor"
		case strings.Contains(result.Reason, "merged in since"):
			return "merge-conflict-fallback"
		default:
			return result.Reason
		}
	}
	if result.Skip {
		return "only-excluded-files"
	}
	if result.BaseMerged {
		return "excluding-merged-base"
	}
	return "ancestor-stamp"
}

func TestScopeCompatibilityFixtures(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	inputs := map[string]ScopeInput{}
	for _, in := range b.Events.ScopeInputs {
		inputs[in.ID] = in
	}
	for _, ex := range b.Expected.Scope {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			in := inputs[ex.InputID]
			trigger := findTriggerPayload(t, b, in.TriggerID)
			stamp := findStamp(b, in.StampID)
			last := fixtureTrustedStamp(t, b, in.StampID)
			repo := buildScopeFixtureRepo(t, b, in)
			if stamp != nil && repo.roles["stamp"] != "" {
				repo.roles[stamp.SHA] = repo.roles["stamp"]
			}
			if last != "" {
				mapped := repo.roles[last]
				if mapped == "" {
					t.Fatalf("trusted stamp %q has no repository role", last)
				}
				last = mapped
			}
			ctx := context.Background()
			resolver, err := gitinput.NewScopeResolver(repo.dir, gitinput.DiffOptions{})
			if err != nil {
				t.Fatalf("NewScopeResolver: %v", err)
			}
			event := gitinput.EventManual
			if trigger.Trigger == "synchronize" {
				event = gitinput.EventSynchronize
			}
			req := gitinput.ScopeRequest{
				HeadSHA: repo.head, BaseSHA: repo.base, BaseName: "main",
				Event: event, LastReviewedSHA: last,
			}
			result, err := resolver.Resolve(ctx, req)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", in.ID, err)
			}
			if string(result.Mode) != ex.Mode {
				t.Fatalf("mode = %s, want %s (reason %q)", result.Mode, ex.Mode, result.Reason)
			}
			if result.Skip != ex.Skip {
				t.Fatalf("skip = %v, want %v (reason %q)", result.Skip, ex.Skip, result.Reason)
			}
			wantReason := ex.ReasonCode
			if wantReason == "untrusted-stamp" {
				// Intentional diagnostic difference: trusted stamp filtering happens
				// in intake, so scope sees the absence of a stamp.
				if last != "" {
					t.Fatalf("untrusted stamp survived intake filtering: %q", last)
				}
				wantReason = "no-stamp"
			}
			if got := normalizedScopeReason(result); got != wantReason {
				t.Fatalf("reason code = %q, want %q (actual %q)", got, wantReason, result.Reason)
			}
			if ex.Mode == "incremental" {
				if result.LastReviewedSHA != repo.roles[ex.LastReviewedSHA] {
					t.Fatalf("last_reviewed_sha = %q, want mapped %q", result.LastReviewedSHA, repo.roles[ex.LastReviewedSHA])
				}
			}
			merged := in.MergedBase && !in.MergeConflict
			if merged {
				if result.BaseSHA == result.LastReviewedSHA || result.BaseSHA == repo.head {
					t.Fatalf("synthetic base %q must be deterministic and distinct from stamp/head", result.BaseSHA)
				}
				again, err := resolver.Resolve(ctx, req)
				if err != nil || again.BaseSHA != result.BaseSHA {
					t.Fatalf("synthetic base not deterministic: %q vs %q (%v)", result.BaseSHA, again.BaseSHA, err)
				}
			} else if want := repo.roles[ex.Base]; result.BaseSHA != want {
				t.Fatalf("base = %q, want mapped %q", result.BaseSHA, want)
			}
			if ex.Skip && !result.Changes.Empty() {
				t.Fatalf("skipped scope has changes: %+v", result.Changes)
			}
			if !ex.Skip {
				for _, file := range in.ChangedFiles {
					found := false
					for _, got := range result.Changes.Files {
						if got == file {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("scope changes %v missing fixture file %q", result.Changes.Files, file)
					}
				}
			}
			for _, mergedFile := range in.MergedBaseFiles {
				for _, got := range result.Changes.Files {
					if got == mergedFile {
						t.Fatalf("merged base file %q leaked into scope changes %v", mergedFile, result.Changes.Files)
					}
				}
			}
		})
	}
}

func fixtureChangeMetadata(t *testing.T, fx FakeGHResponse) policy.ChangeMetadata {
	t.Helper()
	raw := fx.Stdout
	if raw == "" && fx.Body != nil {
		data, err := json.Marshal(fx.Body)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(data)
	}
	var meta policy.ChangeMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("decode synthetic metadata fixture %s: %v", fx.ID, err)
	}
	return meta
}

func TestSyntheticGHProcessFixtures(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fixtures := map[string]FakeGHResponse{}
	for _, fx := range b.Events.FakeGHResponses {
		fixtures[fx.ID] = fx
	}
	ctx := context.Background()
	injected := func(meta policy.ChangeMetadata) func(context.Context) (policy.ChangeMetadata, error) {
		return func(context.Context) (policy.ChangeMetadata, error) { return meta, nil }
	}

	// Shared workspace validation consumes injected verified metadata and never
	// launches gh or any other forge process itself.
	sameMeta := fixtureChangeMetadata(t, fixtures["gh-pr-view-same-repo"])
	grant, err := workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
		RepoDir: t.TempDir(), ChangeID: "group/project!42",
		FetchMetadata: injected(sameMeta), Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ResolveAutofix same-repo: %v", err)
	}
	if grant.AllowFix || grant.Reason != policy.DowngradeRefFetchFailed {
		t.Fatalf("synthetic PR metadata points at missing commit; grant must downgrade: %+v", grant)
	}

	forkMeta := fixtureChangeMetadata(t, fixtures["gh-pr-view-fork"])
	forkGrant, err := workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
		RepoDir: t.TempDir(), ChangeID: "group/project!42",
		FetchMetadata: injected(forkMeta), Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ResolveAutofix fork must not abort: %v", err)
	}
	if forkGrant.AllowFix || forkGrant.Reason != policy.DowngradeCrossRepository || forkGrant.DenyReason != policy.ReasonCrossRepository {
		t.Fatalf("fork grant = %+v", forkGrant)
	}

	failureFixture := fixtures["gh-api-failure"]
	if failureFixture.ExitCode == 0 {
		t.Fatalf("gh-api-failure fixture must model a failed lookup: %+v", failureFixture)
	}
	failGrant, err := workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
		RepoDir: t.TempDir(), ChangeID: "group/project!42",
		FetchMetadata: func(context.Context) (policy.ChangeMetadata, error) {
			return policy.ChangeMetadata{}, fmt.Errorf("synthetic gh failure: %s", strings.TrimSpace(failureFixture.Stderr))
		},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ResolveAutofix metadata failure must downgrade, not abort: %v", err)
	}
	if failGrant.AllowFix || failGrant.Reason != policy.DowngradeMetadataUnavailable || failGrant.DenyReason != policy.ReasonMetadataUnavailable {
		t.Fatalf("metadata failure grant = %+v", failGrant)
	}
}

func TestNoRepositoryReviewNeverEntersFixSetup(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(input, []byte("review material\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{"material", []string{"review", "--fix", input}},
		{"local changes", []string{"review", "--fix", "--changes"}},
		{"staged changes", []string{"review", "--fix", "--staged"}},
		{"base range", []string{"review", "--fix", "--base", "HEAD~1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Execute(context.Background(), tc.args, cli.Options{
				Stdin:   strings.NewReader(""),
				Stdout:  &stdout,
				Stderr:  &stderr,
				WorkDir: dir,
				Environ: []string{"PATH=" + t.TempDir()},
			}, nil)
			if code != cli.ExitInvalid {
				t.Fatalf("exit code = %d, want %d; stderr=%q", code, cli.ExitInvalid, stderr.String())
			}
			if !strings.Contains(stderr.String(), "--fix requires --pr") {
				t.Fatalf("stderr = %q, want --fix requires --pr", stderr.String())
			}
		})
	}
}
