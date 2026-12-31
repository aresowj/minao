package ci

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/backend/claude"
	"github.com/aresowj/minao/internal/engine"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
)

func newCIPathRulesRepo(t *testing.T) *ciRepoFixture {
	t.Helper()
	requireCIGit(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	ciGit(t, root, "clone", "-q", origin, dir)
	ciGit(t, dir, "config", "core.autocrlf", "false")
	// A workspace-authored rule must never be loaded by the CI policy layer.
	writeCIFile(t, filepath.Join(dir, ".minao", "config.json"), `{
	  "version": 2,
	  "pathRules": [
	    {"id": "workspace-leak", "paths": ["**/*"], "instructions": "WORKSPACE RULE LEAK"}
	  ]
	}`)
	writeCIFile(t, filepath.Join(dir, "services", "payments", "charge.go"), "package payments\n\nconst Base = true\n")
	writeCIFile(t, filepath.Join(dir, "internal", "auth", "session.go"), "package auth\n\nconst Base = true\n")
	writeCIFile(t, filepath.Join(dir, "db", "migrations", "001_init.sql"), "-- init\n")
	writeCIFile(t, filepath.Join(dir, "f.txt"), "base\n")
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "base")
	ciGit(t, dir, "branch", "-M", "main")
	ciGit(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := ciGit(t, dir, "rev-parse", "HEAD")
	ciGit(t, dir, "checkout", "-qb", "feat/pr")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	ciGit(t, dir, "mv", "internal/auth/session.go", "pkg/session.go")
	if err := os.Remove(filepath.Join(dir, "db", "migrations", "001_init.sql")); err != nil {
		t.Fatal(err)
	}
	writeCIFile(t, filepath.Join(dir, "services", "payments", "charge.go"), "package payments\n\nconst Head = true\n")
	writeCIFile(t, filepath.Join(dir, "f.txt"), "head change\n")
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "head change")
	ciGit(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := ciGit(t, dir, "rev-parse", "HEAD")
	return &ciRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

const ciPolicyPathRulesConfig = `{
  "version": 2,
  "profile": "security",
  "pathRules": [
    {"id": "module", "paths": ["services/payments/**"], "instructions": "CI MODULE RULE"},
    {"id": "migrations", "paths": ["db/migrations/**"], "instructions": "CI MIGRATION RULE"},
    {"id": "tests", "paths": ["**/*_test.go"], "instructions": "CI TEST RULE"},
    {"id": "sensitive", "paths": ["internal/auth/**"], "instructions": "CI SENSITIVE RULE"}
  ],
  "profiles": {
    "security": {
      "provider": "deepseek",
      "model": "deepseek/deepseek-flash",
      "fallbackList": []
    }
  }
}`

func TestCIPRPathRulesLocalExecuteRenameDeletionAndTrustedPolicy(t *testing.T) {
	repo := newCIPathRulesRepo(t)
	h := newCIHarnessWithRepo(t, repo)
	configPath := filepath.Join(h.policyRoot, ".minao", "config.json")
	writeCIFile(t, configPath, ciPolicyPathRulesConfig)

	prepared, err := h.prepare("pull_request", h.prEvent("opened", false))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.AuthMode != AuthModeLocal || prepared.Provider != "deepseek" {
		t.Fatalf("prepare result = %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if state.ProfileSnapshot == nil || state.ProfileSnapshot.Name != "security" {
		t.Fatalf("profile snapshot missing: %+v", state.ProfileSnapshot)
	}
	scanDirFor(t, h.stateDir, "ghp_ci_secret_canary_123456")

	var captured review.ExecutionRequest
	h.backend.execute = func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
		captured = request
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "CI path-matched review.",
			Findings: []review.Finding{{
				Severity:    review.SeverityLow,
				Location:    review.Location{Path: "services/payments/charge.go", StartLine: 3, EndLine: 3},
				Description: "Matched-path review note.",
			}},
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictComment) {
		t.Fatalf("execute result = %+v", result)
	}
	instructions := captured.Instructions
	for _, want := range []string{
		"## Scope-Specific Review Rules",
		"### Rule `module`", "CI MODULE RULE",
		"### Rule `migrations`", "CI MIGRATION RULE",
		"### Rule `sensitive`", "CI SENSITIVE RULE",
		"## Output Contract", "minao-review",
	} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("CI instructions missing %q: %s", want, instructions)
		}
	}
	for _, unwanted := range []string{
		"CI TEST RULE", "WORKSPACE RULE LEAK",
		"services/payments/charge.go", "internal/auth/session.go",
	} {
		if strings.Contains(instructions, unwanted) {
			t.Fatalf("CI instructions unexpectedly included %q", unwanted)
		}
	}
	if strings.Index(instructions, "## Scope-Specific Review Rules") > strings.Index(instructions, "## Output Contract") {
		t.Fatal("CI canonical output contract must follow scope-specific review rules")
	}
	foundRename, foundDelete := false, false
	for _, change := range captured.Context.Changes {
		if change.Path == "pkg/session.go" && change.OldPath == "internal/auth/session.go" {
			foundRename = true
		}
		if change.Path == "db/migrations/001_init.sql" {
			foundDelete = true
		}
	}
	if !foundRename || !foundDelete {
		t.Fatalf("CI review context changes missing rename/deletion: %+v", captured.Context.Changes)
	}
}

func TestCIPathRulesPrepareAndResumeUseBoundedChangeMetadata(t *testing.T) {
	changes := make([]gitinput.Change, 0, review.MaxReviewChanges+3)
	changes = append(changes,
		// Matches "legacy" if raw metadata were used, but is dropped as oversized.
		gitinput.Change{Status: "A", Path: "legacy/" + strings.Repeat("x", review.MaxChangedPathBytes)},
		gitinput.Change{Status: "M", Path: "services/payments/kept.go"},
	)
	for i := 0; i < review.MaxReviewChanges-1; i++ {
		changes = append(changes, gitinput.Change{Status: "M", Path: fmt.Sprintf("filler/%05d.txt", i)})
	}
	// Matches "legacy" but falls beyond the metadata cap.
	changes = append(changes, gitinput.Change{Status: "A", Path: "legacy/after-limit.go"})
	changeSet := gitinput.ChangeSet{Changes: changes}
	cfg := provider.Config{PathRules: []rules.Rule{
		{ID: "legacy", Paths: []string{"legacy/**"}, Instructions: "LEGACY RULE"},
		{ID: "payments", Paths: []string{"services/payments/**"}, Instructions: "PAYMENT RULE"},
	}}

	reviewChanges, limitations := changeSet.ReviewChanges()
	if len(reviewChanges) != review.MaxReviewChanges {
		t.Fatalf("bounded changes = %d, want %d", len(reviewChanges), review.MaxReviewChanges)
	}
	if len(limitations) != 2 ||
		!strings.Contains(limitations[0], "invalid or oversized") ||
		!strings.Contains(limitations[1], "truncated") {
		t.Fatalf("change limitations = %v", limitations)
	}
	prepareMatched := rules.Match(cfg.PathRules, reviewChanges)
	if len(prepareMatched) != 1 || prepareMatched[0].ID != "payments" {
		t.Fatalf("prepare matched rules = %+v, want only payments", prepareMatched)
	}

	// Resume/execute uses the same bounded conversion for its review context.
	source := &ciScopeSource{scope: gitinput.ScopeResult{
		Mode:    gitinput.ScopeFull,
		BaseSHA: strings.Repeat("1", 40),
		HeadSHA: strings.Repeat("2", 40),
		Changes: changeSet,
	}}
	collected, err := source.Collect(context.Background(), review.ReviewRequest{})
	if err != nil {
		t.Fatalf("resume source collect: %v", err)
	}
	if len(collected.Changes) != len(reviewChanges) {
		t.Fatalf("resume changes = %d, want %d", len(collected.Changes), len(reviewChanges))
	}
	for i := range reviewChanges {
		if collected.Changes[i] != reviewChanges[i] {
			t.Fatalf("resume change[%d] = %+v, want %+v", i, collected.Changes[i], reviewChanges[i])
		}
	}
	if len(collected.Limitations) != len(limitations) {
		t.Fatalf("resume limitations = %v, want %v", collected.Limitations, limitations)
	}
	for i := range limitations {
		if collected.Limitations[i] != limitations[i] {
			t.Fatalf("resume limitation[%d] = %q, want %q", i, collected.Limitations[i], limitations[i])
		}
	}
	resumeMatched := rules.Match(cfg.PathRules, collected.Changes)
	if len(resumeMatched) != 1 || resumeMatched[0].ID != prepareMatched[0].ID {
		t.Fatalf("prepare matched %+v, resume matched %+v", prepareMatched, resumeMatched)
	}
}

func TestCIPreparePathRuleEvaluationSurfacesIncompleteLimitations(t *testing.T) {
	paths := make([]string, rules.MaxPatternsPerRule)
	for i := range paths {
		paths[i] = fmt.Sprintf("**/nope%02d", i)
	}
	list := make([]rules.Rule, rules.MaxEffectiveRules)
	for i := range list {
		list[i] = rules.Rule{
			ID:           fmt.Sprintf("adversarial-%02d", i),
			Paths:        append([]string(nil), paths...),
			Instructions: "Check adversarial paths.",
		}
	}
	changes := []review.ChangedFile{{Status: "M", Path: strings.Repeat("a/", 2047) + "a"}}
	matched, limitations := evaluatePreparePathRules(list, changes, []string{"base metadata limitation"})
	if len(matched) != 0 {
		t.Fatalf("matched = %+v, want none", matched)
	}
	if len(limitations) != 2 ||
		limitations[0] != "base metadata limitation" ||
		!strings.Contains(limitations[1], "bounded work limit") ||
		!strings.Contains(limitations[1], "incomplete") {
		t.Fatalf("limitations = %v, want metadata plus incomplete matching limitation", limitations)
	}
}

func TestCIPRPathRulesClaudeActionPrompt(t *testing.T) {
	repo := newCIPathRulesRepo(t)
	h := newCIHarnessWithRepo(t, repo)
	actionConfig := strings.Replace(ciPolicyPathRulesConfig,
		"\"provider\": \"deepseek\",\n      \"model\": \"deepseek/deepseek-flash\",",
		"\"provider\": \"anthropic\",\n      \"model\": \"opus\",", 1)
	if actionConfig == ciPolicyPathRulesConfig {
		t.Fatal("failed to build action config fixture")
	}
	writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), actionConfig)

	var plannerInput ActionPlanInput
	h.runner.opts.ActionPlanner = func(in ActionPlanInput) (ActionPlan, error) {
		plannerInput = in
		built, err := claude.BuildClaudePromptAndArgs(claude.PrepareInput{
			ProjectInstructions: in.ProjectInstructions,
			PathRules:           in.PathRules,
			Focus:               in.Focus,
			Criteria:            in.Criteria,
			PRNumber:            in.PRNumber,
			Model:               in.Model,
			Effort:              in.Effort,
			GitHubRepository:    in.GitHubRepository,
		})
		return ActionPlan{Prompt: built.ClaudePrompt, Args: built.ClaudeArgs}, err
	}
	var prepareReq, resumeReq review.ExecutionRequest
	h.runner.opts.ActionFor = func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
		return &engine.ActionBridge{
			Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
				prepareReq = request
				return fakeActionPrepared{}, nil
			},
			Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
				resumeReq = request
				return review.ExecutionResult{
					Status:         review.StatusCompleted,
					ResponseFormat: review.ResponseFormatStructured,
					Verdict:        review.VerdictComment,
					Summary:        "CI action path-matched review.",
				}, nil
			},
		}, nil
	}

	prepared, err := h.prepare("pull_request", h.prEvent("opened", false))
	if err != nil {
		t.Fatalf("Prepare action: %v", err)
	}
	if prepared.AuthMode != AuthModeOAuth && prepared.AuthMode != AuthModeWIF {
		t.Fatalf("prepare auth mode = %q, want action mode", prepared.AuthMode)
	}
	for _, want := range []string{
		"### Rule `module`", "CI MODULE RULE",
		"### Rule `migrations`", "CI MIGRATION RULE",
		"### Rule `sensitive`", "CI SENSITIVE RULE",
	} {
		if !strings.Contains(plannerInput.PathRules, want) {
			t.Fatalf("ActionPlanInput.PathRules missing %q: %s", want, plannerInput.PathRules)
		}
	}
	for _, want := range []string{
		"## Scope-Specific Review Rules",
		"### Rule `module`", "CI MODULE RULE",
		"### Rule `migrations`", "CI MIGRATION RULE",
		"### Rule `sensitive`", "CI SENSITIVE RULE",
		"## Output Contract", "minao-review",
	} {
		if !strings.Contains(prepared.ClaudePrompt, want) {
			t.Fatalf("Claude action prompt missing %q: %s", want, prepared.ClaudePrompt)
		}
	}
	for _, unwanted := range []string{"CI TEST RULE", "WORKSPACE RULE LEAK"} {
		if strings.Contains(plannerInput.PathRules, unwanted) || strings.Contains(prepared.ClaudePrompt, unwanted) {
			t.Fatalf("action prompt included unexpected rule %q", unwanted)
		}
	}
	if strings.Index(prepared.ClaudePrompt, "## Scope-Specific Review Rules") > strings.Index(prepared.ClaudePrompt, "## Output Contract") {
		t.Fatal("Claude action output contract must follow path rules")
	}
	if strings.Contains(prepared.ClaudePrompt, "End with exactly one standalone line") {
		t.Fatal("Claude action prompt retained legacy verdict-line contract")
	}
	if prepared.PromptSHA256 != sha256Hex(prepared.ClaudePrompt) || prepared.PromptBytes != len(prepared.ClaudePrompt) {
		t.Fatal("action prompt metadata does not include path rules")
	}

	execFile := filepath.Join(t.TempDir(), "execution.json")
	writeCIFile(t, execFile, "action output")
	req := h.runRequest()
	req.ExecutionFile = execFile
	req.ActionOutcome = "success"
	result, err := h.runner.Resume(context.Background(), req)
	if err != nil {
		t.Fatalf("Resume action: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("resume result = %+v", result)
	}
	for _, instructions := range []string{prepareReq.Instructions, resumeReq.Instructions} {
		for _, want := range []string{"### Rule `module`", "CI MODULE RULE", "### Rule `migrations`", "CI MIGRATION RULE", "### Rule `sensitive`", "CI SENSITIVE RULE"} {
			if !strings.Contains(instructions, want) {
				t.Fatalf("resumed engine instructions missing %q: %s", want, instructions)
			}
		}
		for _, unwanted := range []string{"CI TEST RULE", "WORKSPACE RULE LEAK"} {
			if strings.Contains(instructions, unwanted) {
				t.Fatalf("resumed engine instructions included %q", unwanted)
			}
		}
	}
}
