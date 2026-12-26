package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var legacyTitles = []struct {
	path  string
	line  int
	title string
}{
	{path: "scripts/pr-review.test.mjs", line: 90, title: "provider registry maps real providers to harnesses and valid prompt files"},
	{path: "scripts/pr-review.test.mjs", line: 147, title: "review verdict parser accepts all supported outcomes and defaults ambiguous output to COMMENT"},
	{path: "scripts/pr-review.test.mjs", line: 204, title: "finalize step delegates verdict parsing to the script instead of an inline copy"},
	{path: "scripts/pr-review.test.mjs", line: 215, title: "review job checks out the same-repo PR head for every trigger and never a fork head"},
	{path: "scripts/pr-review.test.mjs", line: 230, title: "auto-install packages are pinned to an exact version"},
	{path: "scripts/pr-review.test.mjs", line: 247, title: "workflow uses strict on-demand triggers, self-hosted Linux runners, concurrency, and minimal permissions"},
	{path: "scripts/pr-review.test.mjs", line: 845, title: "resolve-autofix allows same-repo PRs and denies forks without aborting the review"},
	{path: "scripts/pr-review.test.mjs", line: 937, title: "resolve-autofix denies a PR that changes protected paths, on any trigger"},
	{path: "scripts/pr-review.test.mjs", line: 1068, title: "parse-comment handles supported syntaxes, ignores comment model overrides, and rejects unknown providers"},
	{path: "scripts/pr-review.test.mjs", line: 1097, title: "doctor and dry-run work end-to-end with stubbed harnesses and clean up worktrees"},
	{path: "scripts/pr-review.test.mjs", line: 1499, title: "non-dry-run submits findings as a PR review and keeps status in a separate comment"},
	{path: "scripts/pr-review.test.mjs", line: 1741, title: "HOME/.local/bin takes precedence over PATH and /mnt/<drive> WSL interop paths are skipped"},
	{path: "scripts/pr-review.test.mjs", line: 1813, title: "opencode runs standalone with per-run stderr logs, an explicit title, and never tails host-shared opencode.log on failure"},
	{path: "scripts/pr-review.test.mjs", line: 1882, title: "opencode review config avoids interactive websearch selection and allows review tools"},
	{path: "scripts/pr-review.test.mjs", line: 2061, title: "opencode config keeps auto-fix permissive and bounds only read-only reviews"},
	{path: "scripts/pr-review.test.mjs", line: 2151, title: "parse-comment tracks explicitProvider and resolve-provider enforces precedence, zero-token fallback, and no-fallback on explicit/repo vars"},
	{path: "scripts/pr-review.test.mjs", line: 2344, title: "resolve-provider and doctor fail closed on invalid harness invariants and unmapped credentials"},
	{path: "scripts/pr-review.test.mjs", line: 2429, title: "PR_REVIEW_FRESH_OPENCODE installs opencode fresh into a per-run temp dir and cleans it up on exit"},
	{path: "scripts/pr-review.test.mjs", line: 2487, title: "PR_REVIEW_FRESH_OPENCODE reuses a cached opencode prefix without reinstalling or deleting it"},
	{path: "scripts/pr-review.test.mjs", line: 2532, title: "fresh opencode runs in an isolated home seeded only with the run secrets, not the runner profile"},
	{path: "scripts/pr-review.test.mjs", line: 2616, title: "workflow wires PR_REVIEW_PROVIDER, PR_REVIEW_MODEL, PR_REVIEW_FRESH_OPENCODE, and resolve-provider"},
	{path: "scripts/pr-review.test.mjs", line: 2647, title: "pr-reviewer-skills.json pins every external skill to a 40-char commit SHA and installs them per run"},
	{path: "scripts/pr-review.test.mjs", line: 2776, title: "pr-review.sh isolates GH_CONFIG_DIR and GIT_CONFIG_GLOBAL per run without touching HOME"},
	{path: "scripts/pr-review.test.mjs", line: 2836, title: "workflow scopes write permissions to the review job and runs reviewer scripts only from the trusted checkout"},
	{path: "scripts/pr-review.test.mjs", line: 2858, title: "workflow isolates the trusted checkout before replacing the workspace"},
	{path: "scripts/pr-review.test.mjs", line: 2893, title: "workflow fails closed on head resolution, downgrades fix checkout install failures, and stamps after truncation"},
	{path: "scripts/pr-review.test.mjs", line: 2961, title: "workflow restores trusted reviewer actions even when fix checkout fails or is cancelled"},
	{path: "scripts/pr-review.test.mjs", line: 2970, title: "claude harness config drops git diff/log/show and the script has no unrestricted npm install fallback"},
	{path: "scripts/pr-review.test.mjs", line: 2985, title: "gh-api-retry retries with replayed stdin and returns the last failure"},
	{path: "scripts/pr-review.test.mjs", line: 3034, title: "pr-review-claude prepare keeps the review prompt and args byte-identical"},
	{path: "scripts/pr-review.test.mjs", line: 3093, title: "pr-review-claude prepare writes GITHUB_OUTPUT and rejects invalid input"},
	{path: "scripts/pr-review.test.mjs", line: 3136, title: "pr-review-claude runs from a path with URL-special characters"},
	{path: "scripts/pr-review.test.mjs", line: 3161, title: "dismiss-superseded resets only the reviewer's stale changes-requested reviews"},
	{path: "scripts/pr-review.test.mjs", line: 3246, title: "gate job decides the review trigger and concurrency group for every event"},
	{path: "scripts/pr-review-scope.test.mjs", line: 220, title: "review-range is incremental only for synchronize with an ancestor stamp"},
	{path: "scripts/pr-review-scope.test.mjs", line: 248, title: "review-range falls back to full on a force-push and skips a lockfile-only change"},
	{path: "scripts/pr-review-scope.test.mjs", line: 269, title: "debounce only skips a review of the same commit whose review job actually ran"},
	{path: "scripts/pr-review-scope.test.mjs", line: 371, title: "next-provider never offers Claude, and honors exclusions"},
	{path: "scripts/pr-review-scope.test.mjs", line: 396, title: "run-with-failover hands a quota error to the next provider and keeps one status comment"},
	{path: "scripts/pr-review-scope.test.mjs", line: 440, title: "run-with-failover hands a per-attempt timeout to the next provider instead of failing"},
	{path: "scripts/pr-review-scope.test.mjs", line: 472, title: "run-with-failover refuses to start when the step budget cannot fit one attempt"},
	{path: "scripts/pr-review-scope.test.mjs", line: 491, title: "an attempt that cannot be followed by another does not offer a handoff, so the comment is finalized"},
	{path: "scripts/pr-review-scope.test.mjs", line: 542, title: "a roomy step budget never widens an attempt past the harness timeoutSeconds"},
	{path: "scripts/pr-review-scope.test.mjs", line: 564, title: "a tight step budget narrows the attempt below the harness cap"},
	{path: "scripts/pr-review-scope.test.mjs", line: 619, title: "review-range leaves a merged base branch out of an incremental review"},
	{path: "scripts/pr-review-scope.test.mjs", line: 648, title: "review-range falls back to a full review when the base merge conflicts with the stamp"},
	{path: "scripts/pr-review-scope.test.mjs", line: 661, title: "an incremental prompt after a base merge names the filtered range and excludes the merged commits"},
	{path: "scripts/pr-review-scope.test.mjs", line: 689, title: "a synchronize review is incremental: prompt names the new range and the prior review, and OpenCode gets a step cap"},
	{path: "scripts/pr-review-scope.test.mjs", line: 718, title: "OpenRouter model options from PR_REVIEW_MODEL_OPTIONS are merged into the OpenCode model config"},
	{path: "scripts/pr-review-scope.test.mjs", line: 832, title: "a synchronize with only excluded files since the last review makes no model call and posts nothing"},
	{path: "scripts/pr-review-scope.test.mjs", line: 846, title: "a fresh OpenCode review never sees PR-authored OpenCode project config"},
	{path: "scripts/pr-review-scope.test.mjs", line: 873, title: "debounce review-step names match the workflow steps"},
	{path: "scripts/pr-review-scope.test.mjs", line: 889, title: "Claude failover refuses to hand off after the fix checkout changed"},
	{path: "scripts/pr-review-scope.test.mjs", line: 897, title: "workflow wires debounce, scope, turn caps, timeouts, failover, and stamping"},
	{path: "scripts/pr-review-scope.test.mjs", line: 944, title: "failover classifies only the final Claude result, never transcript text"},
	{path: "scripts/pr-review-scope.test.mjs", line: 971, title: "the registry keeps Claude Opus out of automatic routing and caps each harness"},
}

func TestCatalogMatchesLegacyTitles(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if got, want := len(b.Cases.SourceTests), len(legacyTitles); got != want {
		t.Fatalf("source test count = %d, want %d", got, want)
	}
	wantByKey := make(map[string]SourceTest, len(legacyTitles))
	for _, entry := range legacyTitles {
		key := entry.path + "\x00" + entry.title
		if _, dup := wantByKey[key]; dup {
			t.Fatalf("duplicate legacy title in authoritative list: %s %q", entry.path, entry.title)
		}
		wantByKey[key] = SourceTest{Path: entry.path, Line: entry.line, Title: entry.title}
	}
	seen := make(map[string]bool, len(b.Cases.SourceTests))
	for _, st := range b.Cases.SourceTests {
		key := st.Path + "\x00" + st.Title
		want, ok := wantByKey[key]
		if !ok {
			t.Errorf("unexpected source test %s: %q", st.Path, st.Title)
			continue
		}
		if seen[key] {
			t.Errorf("duplicate catalog source test %s: %q", st.Path, st.Title)
		}
		seen[key] = true
		if st.Line != want.Line {
			t.Errorf("source test %s %q line = %d, want %d", st.Path, st.Title, st.Line, want.Line)
		}
	}
	for key, want := range wantByKey {
		if !seen[key] {
			t.Errorf("missing source test %s: %q", want.Path, want.Title)
		}
	}
	if len(b.Cases.Cases) != len(legacyTitles) {
		t.Fatalf("case count = %d, want %d", len(b.Cases.Cases), len(legacyTitles))
	}
	for _, cs := range b.Cases.Cases {
		key := cs.LegacyPath + "\x00" + cs.Title
		if _, ok := wantByKey[key]; !ok {
			t.Errorf("case %s maps unexpected legacy test %s: %q", cs.ID, cs.LegacyPath, cs.Title)
		}
	}
}

func TestBaselineLoadsAndValidates(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if b.Cases.SchemaVersion != SchemaVersion || b.Events.SchemaVersion != SchemaVersion || b.Expected.SchemaVersion != SchemaVersion {
		t.Fatal("schema versions must all match")
	}
	if got := len(b.Cases.Cases); got != 56 {
		t.Fatalf("cases = %d, want 56", got)
	}
	counts := map[string]int{}
	skips := 0
	for _, cs := range b.Cases.Cases {
		for _, sc := range cs.Subcases {
			counts[sc.Kind]++
		}
		if cs.Skip != nil {
			skips++
			if cs.Skip.Condition == "" || cs.Skip.Reason == "" {
				t.Errorf("case %s skip lacks condition or reason", cs.ID)
			}
		}
	}
	if skips != 35 {
		t.Errorf("conditional skip cases = %d, want 35", skips)
	}
	for _, kind := range []string{"action_wiring", "cli_flag", "guardrail", "conditional_skip", "behavior", "result_contract", "platform"} {
		if counts[kind] == 0 {
			t.Errorf("no subcases of kind %q", kind)
		}
	}
	if counts["conditional_skip"] != skips {
		t.Errorf("conditional_skip subcases = %d, want one per skipped case (%d)", counts["conditional_skip"], skips)
	}
	if _, ok := b.CaseByID("PR-002"); !ok {
		t.Error("CaseByID(PR-002) not found")
	}
	if _, ok := b.CaseByID("SCOPE-022"); !ok {
		t.Error("CaseByID(SCOPE-022) not found")
	}
	if _, ok := b.CaseByID("missing"); ok {
		t.Error("CaseByID(missing) unexpectedly found")
	}
}

func TestFixtureCategoriesAndExpectations(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	e := b.Events
	if len(e.FakeGHResponses) == 0 || len(e.ProcessExits) == 0 || len(e.TriggerPayloads) == 0 ||
		len(e.PriorReviewStamps) == 0 || len(e.Manifests) == 0 || len(e.ExpectedCalls) == 0 || len(e.ScopeInputs) == 0 {
		t.Fatal("all required fixture categories must be populated")
	}
	if e.SyntheticRepository != "example/freshayes" {
		t.Fatalf("synthetic repository = %q", e.SyntheticRepository)
	}
	for _, call := range e.ExpectedCalls {
		if call.Network {
			t.Errorf("call %s must not request network access", call.ID)
		}
		if !strings.HasPrefix(call.FixtureRef, "gh-") && call.FixtureRef != "" {
			// Non-gh calls may reference a process exit fixture; verify it exists later via validator.
		}
	}
	verdicts := map[string]bool{}
	parserWarnings := 0
	for _, ex := range b.Expected.Parser {
		verdicts[ex.Verdict] = true
		if ex.Warning {
			parserWarnings++
		}
	}
	for _, v := range []string{"APPROVE", "COMMENT", "REQUEST_CHANGES"} {
		if !verdicts[v] {
			t.Errorf("parser expectations missing verdict %s", v)
		}
	}
	if parserWarnings == 0 {
		t.Error("parser expectations need a warning/comment default case")
	}
	scopeModes := map[string]bool{}
	scopeSkips := 0
	for _, ex := range b.Expected.Scope {
		scopeModes[ex.Mode] = true
		if ex.Skip {
			scopeSkips++
		}
	}
	if !scopeModes["full"] || !scopeModes["incremental"] || scopeSkips == 0 {
		t.Errorf("scope expectations must cover full, incremental, and skip: %+v", scopeModes)
	}
	triggersRun := map[bool]bool{}
	for _, ex := range b.Expected.Triggers {
		triggersRun[ex.ShouldRun] = true
	}
	if !triggersRun[true] || !triggersRun[false] {
		t.Error("trigger expectations must cover both run and no-run decisions")
	}
	manifestFlags := map[string]bool{}
	for _, ex := range b.Expected.Manifests {
		manifestFlags[fmt.Sprintf("%t/%t", ex.ReadOnly, ex.AutoFix)] = true
	}
	if !manifestFlags["true/false"] || !manifestFlags["false/true"] {
		t.Error("manifest expectations must cover read-only and auto-fix")
	}
	foundRetry := false
	for _, ex := range b.Expected.Calls {
		if ex.Attempts > 1 {
			foundRetry = true
		}
	}
	if !foundRetry {
		t.Error("call expectations must include a retry scenario")
	}
}

func cloneBaseline(t *testing.T, b *Baseline) *Baseline {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	var out Baseline
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal baseline: %v", err)
	}
	return &out
}

func requireInvalid(t *testing.T, b *Baseline, wantSubstr string) {
	t.Helper()
	err := b.Validate()
	if err == nil {
		t.Fatalf("Validate() succeeded, want error containing %q", wantSubstr)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("Validate() error = %q, want substring %q", err, wantSubstr)
	}
}

func TestValidatorRejectsMissingCases(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	t.Run("missing case", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Cases.Cases = mut.Cases.Cases[1:]
		requireInvalid(t, mut, "catalog has")
	})
	t.Run("missing source test", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Cases.SourceTests = mut.Cases.SourceTests[1:]
		requireInvalid(t, mut, "source tests")
	})
	t.Run("missing expectation target", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Expected.Scope = mut.Expected.Scope[1:]
		requireInvalid(t, mut, "references unknown expectation")
	})
	t.Run("missing required subcase kind", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		for ci := range mut.Cases.Cases {
			for si := range mut.Cases.Cases[ci].Subcases {
				if mut.Cases.Cases[ci].Subcases[si].Kind == "action_wiring" {
					mut.Cases.Cases[ci].Subcases[si].Kind = "behavior"
				}
			}
		}
		requireInvalid(t, mut, `no subcases of kind "action_wiring"`)
	})
	t.Run("skip without conditional_skip subcase", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		for ci := range mut.Cases.Cases {
			cs := &mut.Cases.Cases[ci]
			if cs.Skip == nil {
				continue
			}
			filtered := cs.Subcases[:0]
			for _, sc := range cs.Subcases {
				if sc.Kind != "conditional_skip" {
					filtered = append(filtered, sc)
				}
			}
			cs.Subcases = filtered
			break
		}
		requireInvalid(t, mut, "no conditional_skip subcase")
	})
}

func TestValidatorRejectsDuplicateIDs(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	t.Run("case id", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Cases.Cases[1].ID = mut.Cases.Cases[0].ID
		requireInvalid(t, mut, "duplicate case id")
	})
	t.Run("legacy title", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Cases.Cases[1].Title = mut.Cases.Cases[0].Title
		requireInvalid(t, mut, "duplicate case for legacy test")
	})
	t.Run("subcase id", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Cases.Cases[1].Subcases[0].ID = mut.Cases.Cases[0].Subcases[0].ID
		requireInvalid(t, mut, "duplicate subcase id")
	})
	t.Run("fixture id", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[1].ID = mut.Events.FakeGHResponses[0].ID
		requireInvalid(t, mut, "duplicate fixture id")
	})
	t.Run("expectation id", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Expected.Parser[1].ID = mut.Expected.Parser[0].ID
		requireInvalid(t, mut, "duplicate expectation id")
	})
}

func TestValidatorRejectsRealNetworkCallsAndPrivateData(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	t.Run("network declared", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.ExpectedCalls[0].Network = true
		requireInvalid(t, mut, "declares network access")
	})
	t.Run("disallowed url in fixture", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Body.(map[string]any)["callback"] = "https://api.github.com/repos/example/freshayes"
		requireInvalid(t, mut, "disallowed network URL")
	})
	t.Run("url endpoint", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Request.Endpoint = "https://api.github.com/repos/example/freshayes/pulls/42"
		requireInvalid(t, mut, "must not be a URL")
	})
	t.Run("other repo endpoint", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Request.Endpoint = "repos/other/freshayes/pulls/42"
		requireInvalid(t, mut, "must target repos/example/freshayes/")
	})
	t.Run("network command in expected call", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.ExpectedCalls[0].Program = "curl"
		requireInvalid(t, mut, "unsupported program")
	})
	t.Run("network command text", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.ProcessExits[0].Stderr = "curl https://example.com/exfil"
		requireInvalid(t, mut, "disallowed network command")
	})
	t.Run("unpinned npm install", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		for i := range mut.Events.ExpectedCalls {
			if mut.Events.ExpectedCalls[i].Program == "npm" {
				mut.Events.ExpectedCalls[i].Argv = []string{"install", "--global", "--allow-scripts=x", "pkg"}
				break
			}
		}
		requireInvalid(t, mut, "pinned version")
	})
	t.Run("private legacy marker", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Body.(map[string]any)["note"] = "sikfan/sikfan-app#42"
		requireInvalid(t, mut, "private legacy-specific identifier")
	})
	t.Run("credential literal", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Body.(map[string]any)["note"] = "ghp_1234567890abcdef"
		requireInvalid(t, mut, "credential-shaped literal")
	})
	t.Run("localhost endpoint", func(t *testing.T) {
		mut := cloneBaseline(t, b)
		mut.Events.FakeGHResponses[0].Body.(map[string]any)["probe"] = "http://127.0.0.1:8080/user/balance"
		requireInvalid(t, mut, "disallowed network URL")
	})
}

// TestParityProcessHelper is re-executed as an isolated helper process by the
// fixture execution tests. All behavior below is test-only: parser and scope
// oracles mirror the legacy contracts without copying legacy scripts, and the
// stub mode acts as a deterministic stubbed executable.
func TestParityProcessHelper(t *testing.T) {
	mode := os.Getenv("FRESHAYES_PARITY_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "parser":
		var in struct {
			InputText string `json:"input_text"`
		}
		if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
			os.Exit(91)
		}
		verdict, warning := legacyParseVerdict(in.InputText)
		_ = json.NewEncoder(os.Stdout).Encode(struct {
			Verdict string `json:"verdict"`
			Warning bool   `json:"warning"`
		}{verdict, warning})
		os.Exit(0)
	case "scope":
		var in struct {
			Input   ScopeInput        `json:"input"`
			Trigger TriggerPayload    `json:"trigger"`
			Stamp   *PriorReviewStamp `json:"stamp"`
		}
		if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
			os.Exit(91)
		}
		result := legacyScopeDecision(in.Input, in.Trigger, in.Stamp)
		_ = json.NewEncoder(os.Stdout).Encode(result)
		os.Exit(0)
	case "stub":
		program := os.Getenv("FRESHAYES_STUB_PROGRAM")
		argsJSON := os.Getenv("FRESHAYES_STUB_ARGS_JSON")
		fmt.Printf("STUB %s %s\n", program, argsJSON)
		code, _ := strconv.Atoi(os.Getenv("FRESHAYES_STUB_EXIT_CODE"))
		os.Exit(code)
	default:
		os.Exit(92)
	}
}

func legacyParseVerdict(text string) (string, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var found []string
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		s = strings.TrimLeft(s, " \t>+-*_~`")
		idx := strings.Index(s, "Review verdict:")
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(s[idx+len("Review verdict:"):])
		rest = strings.TrimLeft(rest, " \t*_~`")
		end := 0
		for end < len(rest) {
			c := rest[end]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
				end++
				continue
			}
			break
		}
		token := rest[:end]
		if allowedVerdicts[token] {
			found = append(found, token)
		}
	}
	if len(found) == 1 {
		return found[0], false
	}
	return "COMMENT", true
}

type scopeDecision struct {
	Mode            string `json:"mode"`
	Base            string `json:"base"`
	LastReviewedSHA string `json:"last_reviewed_sha,omitempty"`
	Skip            bool   `json:"skip"`
	ReasonCode      string `json:"reason_code"`
}

func legacyScopeDecision(in ScopeInput, trigger TriggerPayload, stamp *PriorReviewStamp) scopeDecision {
	full := func(reason string) scopeDecision {
		return scopeDecision{Mode: "full", Base: in.MergeBaseSHA, Skip: false, ReasonCode: reason}
	}
	if trigger.Trigger != "synchronize" || !trigger.IsPR {
		return full("manual-trigger")
	}
	if stamp == nil {
		return full("no-stamp")
	}
	if stamp.Author != "github-actions[bot]" {
		return full("untrusted-stamp")
	}
	if in.Relation != "ancestor" {
		return full("not-ancestor")
	}
	if in.MergedBase && in.MergeConflict {
		return full("merge-conflict-fallback")
	}
	base := stamp.SHA
	if in.SyntheticBase != "" {
		base = in.SyntheticBase
	}
	reviewable := 0
	for _, file := range in.ChangedFiles {
		if isExcludedScopeFile(file) {
			continue
		}
		reviewable++
	}
	if reviewable == 0 {
		return scopeDecision{Mode: "incremental", Base: base, LastReviewedSHA: stamp.SHA, Skip: true, ReasonCode: "only-excluded-files"}
	}
	if in.MergedBase {
		return scopeDecision{Mode: "incremental", Base: base, LastReviewedSHA: stamp.SHA, Skip: false, ReasonCode: "excluding-merged-base"}
	}
	return scopeDecision{Mode: "incremental", Base: stamp.SHA, LastReviewedSHA: stamp.SHA, Skip: false, ReasonCode: "ancestor-stamp"}
}

func isExcludedScopeFile(name string) bool {
	base := filepath.Base(name)
	switch base {
	case "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "go.sum", "Cargo.lock":
		return true
	}
	return strings.HasSuffix(base, ".lock")
}

func isolatedEnv(mode, home string) []string {
	env := []string{
		"FRESHAYES_PARITY_HELPER=" + mode,
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TEMP=" + home,
		"TMP=" + home,
		"PATH=",
		"HTTP_PROXY=http://127.0.0.1:9",
		"HTTPS_PROXY=http://127.0.0.1:9",
		"ALL_PROXY=http://127.0.0.1:9",
		"NO_PROXY=",
	}
	for _, key := range []string{"SYSTEMROOT", "WINDIR"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func runIsolatedHelper(t *testing.T, mode string, stdin any, extraEnv ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable(): %v", err)
	}
	home := t.TempDir()
	var input bytes.Buffer
	if stdin != nil {
		if err := json.NewEncoder(&input).Encode(stdin); err != nil {
			t.Fatalf("encode helper stdin: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestParityProcessHelper$", "-test.count=1")
	cmd.Env = append(isolatedEnv(mode, home), extraEnv...)
	cmd.Stdin = &input
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("helper %s timed out: %v", mode, ctx.Err())
	}
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("helper %s failed to run: %v (stderr %s)", mode, err, errBuf.String())
		}
	}
	return out.String(), errBuf.String(), code
}

func lookupProcessExit(t *testing.T, b *Baseline, id string) ProcessExit {
	t.Helper()
	for _, p := range b.Events.ProcessExits {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("process exit fixture %q not found", id)
	return ProcessExit{}
}

func findScopeInput(t *testing.T, b *Baseline, id string) ScopeInput {
	t.Helper()
	for _, in := range b.Events.ScopeInputs {
		if in.ID == id {
			return in
		}
	}
	t.Fatalf("scope input %q not found", id)
	return ScopeInput{}
}

func findTriggerPayload(t *testing.T, b *Baseline, id string) TriggerPayload {
	t.Helper()
	for _, tp := range b.Events.TriggerPayloads {
		if tp.ID == id {
			return tp
		}
	}
	t.Fatalf("trigger payload %q not found", id)
	return TriggerPayload{}
}

func findStamp(b *Baseline, id string) *PriorReviewStamp {
	for i := range b.Events.PriorReviewStamps {
		if b.Events.PriorReviewStamps[i].ID == id {
			st := b.Events.PriorReviewStamps[i]
			return &st
		}
	}
	return nil
}

func TestParserFixturesExecuteIsolated(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	for _, ex := range b.Expected.Parser {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			fx := lookupProcessExit(t, b, ex.FixtureID)
			if fx.InputText == "" {
				t.Fatalf("fixture %s has no input_text", fx.ID)
			}
			stdout, stderr, code := runIsolatedHelper(t, "parser", struct {
				InputText string `json:"input_text"`
			}{fx.InputText})
			if code != 0 {
				t.Fatalf("parser helper exit = %d, stderr = %q", code, stderr)
			}
			var got struct {
				Verdict string `json:"verdict"`
				Warning bool   `json:"warning"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("decode parser output %q: %v", stdout, err)
			}
			if got.Verdict != ex.Verdict || got.Warning != ex.Warning {
				t.Fatalf("parser result = %+v, want verdict=%s warning=%v", got, ex.Verdict, ex.Warning)
			}
		})
	}
	// Usage errors remain explicit process exit fixtures.
	usage := lookupProcessExit(t, b, "exit-review-event-usage")
	if usage.ExitCode != 2 {
		t.Fatalf("usage fixture exit = %d, want 2", usage.ExitCode)
	}
}

func TestScopeFixturesExecuteIsolated(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	for _, ex := range b.Expected.Scope {
		ex := ex
		t.Run(ex.ID, func(t *testing.T) {
			in := findScopeInput(t, b, ex.InputID)
			trigger := findTriggerPayload(t, b, in.TriggerID)
			stamp := findStamp(b, in.StampID)
			stdout, stderr, code := runIsolatedHelper(t, "scope", struct {
				Input   ScopeInput        `json:"input"`
				Trigger TriggerPayload    `json:"trigger"`
				Stamp   *PriorReviewStamp `json:"stamp"`
			}{in, trigger, stamp})
			if code != 0 {
				t.Fatalf("scope helper exit = %d, stderr = %q", code, stderr)
			}
			var got scopeDecision
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("decode scope output %q: %v", stdout, err)
			}
			if got.Mode != ex.Mode || got.Base != ex.Base || got.Skip != ex.Skip || got.ReasonCode != ex.ReasonCode {
				t.Fatalf("scope result = %+v, want mode=%s base=%s skip=%v reason=%s", got, ex.Mode, ex.Base, ex.Skip, ex.ReasonCode)
			}
			if got.LastReviewedSHA != ex.LastReviewedSHA {
				t.Fatalf("scope last_reviewed_sha = %q, want %q", got.LastReviewedSHA, ex.LastReviewedSHA)
			}
		})
	}
}

func TestExpectedCallsExecuteWithStubbedExecutables(t *testing.T) {
	if runtime.GOOS == "plan9" {
		t.Skip("isolated helper execution requires standard process handling")
	}
	b, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	calls := make(map[string]ExpectedCall, len(b.Events.ExpectedCalls))
	for _, call := range b.Events.ExpectedCalls {
		calls[call.ID] = call
	}
	executed := 0
	for _, ex := range b.Expected.Calls {
		for _, id := range ex.CallIDs {
			call := calls[id]
			argsJSON, err := json.Marshal(call.Argv)
			if err != nil {
				t.Fatalf("marshal call args: %v", err)
			}
			stdout, stderr, code := runIsolatedHelper(t, "stub", nil,
				"FRESHAYES_STUB_PROGRAM="+call.Program,
				"FRESHAYES_STUB_ARGS_JSON="+string(argsJSON),
				"FRESHAYES_STUB_EXIT_CODE="+strconv.Itoa(call.ExitCode),
			)
			if code != call.ExitCode {
				t.Fatalf("call %s exit = %d, want %d (stdout %q stderr %q)", call.ID, code, call.ExitCode, stdout, stderr)
			}
			want := fmt.Sprintf("STUB %s %s", call.Program, string(argsJSON))
			if strings.TrimSpace(stdout) != want {
				t.Fatalf("call %s logged %q, want %q", call.ID, strings.TrimSpace(stdout), want)
			}
			executed++
		}
	}
	if executed == 0 {
		t.Fatal("no expected calls were executed")
	}
}
