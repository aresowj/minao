package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

func newPathRulesCLIRepo(t *testing.T) string {
	t.Helper()
	requireGitCLI(t)
	dir := t.TempDir()
	gitCLI(t, dir, "init", "-q", "-b", "main")
	gitCLI(t, dir, "config", "core.autocrlf", "false")
	writeCLIFile(t, filepath.Join(dir, ".minao", "config.json"), `{
	  "version": 2,
	  "pathRules": [
	    {"id": "module", "paths": ["services/payments/**"], "instructions": "BASE MODULE INSTRUCTIONS"},
	    {"id": "migrations", "paths": ["db/migrations/**"], "instructions": "MIGRATION INSTRUCTIONS"},
	    {"id": "tests", "paths": ["**/*_test.go"], "instructions": "TEST INSTRUCTIONS"}
	  ],
	  "profiles": {
	    "security": {
	      "pathRules": [
	        {"id": "module", "paths": ["services/payments/**"], "instructions": "PROFILE MODULE INSTRUCTIONS"},
	        {"id": "sensitive", "paths": ["internal/auth/**"], "instructions": "SENSITIVE INSTRUCTIONS"}
	      ]
	    }
	  }
	}`)
	writeCLIFile(t, filepath.Join(dir, "services", "payments", "charge.go"), "package payments\n")
	writeCLIFile(t, filepath.Join(dir, "internal", "auth", "session.go"), "package auth\n")
	writeCLIFile(t, filepath.Join(dir, "db", "migrations", "001_init.sql"), "-- init\n")
	writeCLIFile(t, filepath.Join(dir, "README.md"), "base\n")
	gitCLI(t, dir, "add", "-A")
	gitCLI(t, dir, "commit", "-qm", "base")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, dir, "mv", "internal/auth/session.go", "pkg/session.go")
	if err := os.Remove(filepath.Join(dir, "db", "migrations", "001_init.sql")); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(dir, "services", "payments", "charge.go"), "package payments\n\nconst Changed = true\n")
	writeCLIFile(t, filepath.Join(dir, "README.md"), "changed without rule\n")
	return dir
}

func TestReviewPathRulesLocalChangesTrustProfileAndPreview(t *testing.T) {
	repo := newPathRulesCLIRepo(t)
	opts := isolatedOptions(t)
	opts.WorkDir = repo
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	common := []string{
		"review", "--changes",
		"--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
	}

	// Without trust, target-authored path rules are ignored.
	code, stdout, stderr := runCLIWithOptions(t, opts, append(append([]string{}, common...), "--dry-run", "--format", "json")...)
	if code != ExitSuccess {
		t.Fatalf("untrusted dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var untrustedPreview struct {
		PathRules []struct {
			ID           string   `json:"id"`
			MatchedPaths []string `json:"matched_paths"`
		} `json:"path_rules"`
	}
	if err := json.Unmarshal([]byte(stdout), &untrustedPreview); err != nil {
		t.Fatalf("parse untrusted preview: %v\n%s", err, stdout)
	}
	if len(untrustedPreview.PathRules) != 0 {
		t.Fatalf("untrusted project path rules were applied: %+v", untrustedPreview.PathRules)
	}

	opts.TrustProjectConfig = true
	code, stdout, stderr = runCLIWithOptions(t, opts, append(append([]string{}, common...), "--dry-run", "--format", "json")...)
	if code != ExitSuccess {
		t.Fatalf("trusted dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var preview struct {
		PathRules []struct {
			ID           string   `json:"id"`
			MatchedPaths []string `json:"matched_paths"`
		} `json:"path_rules"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("parse preview: %v\n%s", err, stdout)
	}
	wantIDs := []string{"module", "migrations"}
	if len(preview.PathRules) != len(wantIDs) {
		t.Fatalf("preview path rules = %+v\n%s", preview.PathRules, stdout)
	}
	for i, id := range wantIDs {
		if preview.PathRules[i].ID != id {
			t.Fatalf("preview rule[%d] = %q want %q", i, preview.PathRules[i].ID, id)
		}
	}
	if got := preview.PathRules[1].MatchedPaths; len(got) != 1 || got[0] != "db/migrations/001_init.sql" {
		t.Fatalf("deletion matched paths = %v", got)
	}
	for _, forbidden := range []string{"BASE MODULE INSTRUCTIONS", "MIGRATION INSTRUCTIONS", "PROFILE MODULE INSTRUCTIONS", "SENSITIVE INSTRUCTIONS"} {
		if strings.Contains(stdout, forbidden) {
			t.Fatalf("preview leaked rule instructions %q:\n%s", forbidden, stdout)
		}
	}

	// Selecting a profile inherits base rules and overrides/extends by id;
	// rename detection matches the old sensitive path too.
	code, stdout, stderr = runCLIWithOptions(t, opts, append(append([]string{}, common...), "--profile", "security", "--dry-run", "--format", "json")...)
	if code != ExitSuccess {
		t.Fatalf("profile dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("parse profile preview: %v\n%s", err, stdout)
	}
	wantProfileIDs := []string{"module", "migrations", "sensitive"}
	if len(preview.PathRules) != len(wantProfileIDs) {
		t.Fatalf("profile preview path rules = %+v", preview.PathRules)
	}
	for i, id := range wantProfileIDs {
		if preview.PathRules[i].ID != id {
			t.Fatalf("profile preview rule[%d] = %q want %q", i, preview.PathRules[i].ID, id)
		}
	}
	if got := preview.PathRules[2].MatchedPaths; len(got) != 1 || got[0] != "internal/auth/session.go -> pkg/session.go" {
		t.Fatalf("rename matched paths = %v", got)
	}

	// Markdown dry-run also identifies applicable rules.
	code, stdout, stderr = runCLIWithOptions(t, opts, append(append([]string{}, common...), "--profile", "security", "--dry-run")...)
	if code != ExitSuccess {
		t.Fatalf("markdown dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	for _, want := range []string{"## Applicable Path Rules", "`module`", "`sensitive`", "`migrations`", "internal/auth/session.go -> pkg/session.go"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("markdown preview missing %q:\n%s", want, stdout)
		}
	}

	// A real local run sends only the matching trusted rule instructions and
	// returns a canonical structured review through location validation.
	backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "Path-matched canonical review.",
			Findings: []review.Finding{{
				Severity:       review.SeverityLow,
				Location:       review.Location{Path: "services/payments/charge.go", StartLine: 3, EndLine: 3},
				Description:    "Matched path review note.",
				Recommendation: "Keep the invariant covered by tests.",
			}},
		}, nil
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, append(append([]string{}, common...), "--profile", "security", "--format", "json")...)
	if code != ExitSuccess || backend.callCount() != 1 {
		t.Fatalf("profile review = %d calls=%d stderr=%q stdout=%q", code, backend.callCount(), stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment || result.Approved() ||
		len(result.Findings) != 1 || result.Findings[0].Location.Path != "services/payments/charge.go" {
		t.Fatalf("canonical review result = %+v", result)
	}
	wantMarkdown := output.CanonicalReviewMarkdown(result.Verdict, result.Summary, result.Findings, result.PreviousFindings, result.Limitations)
	if result.Markdown != wantMarkdown || !strings.HasSuffix(result.Markdown, "Review verdict: COMMENT\n") {
		t.Fatalf("review Markdown is not canonical:\n got: %q\nwant: %q", result.Markdown, wantMarkdown)
	}
	instructions := backend.captured()[0].Instructions
	for _, want := range []string{"## Scope-Specific Review Rules", "### Rule `module`", "PROFILE MODULE INSTRUCTIONS", "MIGRATION INSTRUCTIONS", "SENSITIVE INSTRUCTIONS", "## Output Contract", "minao-review"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions missing %q: %s", want, instructions)
		}
	}
	for _, unwanted := range []string{"BASE MODULE INSTRUCTIONS", "TEST INSTRUCTIONS", "README.md", "internal/auth/session.go"} {
		if strings.Contains(instructions, unwanted) {
			t.Fatalf("trusted instructions unexpectedly included %q", unwanted)
		}
	}
	if strings.Index(instructions, "## Scope-Specific Review Rules") > strings.Index(instructions, "## Output Contract") {
		t.Fatal("canonical output contract must follow scope-specific review rules")
	}
	if req := backend.captured()[0]; len(req.Context.Changes) < 4 {
		t.Fatalf("collected changed paths not attached to review context: %+v", req.Context.Changes)
	}
}

func TestConfigShowPathRulesMetadataDoesNotLeakInstructions(t *testing.T) {
	repo := newPathRulesCLIRepo(t)
	opts := isolatedOptions(t)
	opts.WorkDir = repo
	opts.TrustProjectConfig = true
	opts.Discovery = allAuthDiscovery(t)
	code, stdout, stderr := runCLIWithOptions(t, opts, "config", "show", "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("config show = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"pathRules"`) || !strings.Contains(stdout, `"id": "module"`) {
		t.Fatalf("config show missing path rule metadata: %s", stdout)
	}
	if strings.Contains(stdout, "BASE MODULE INSTRUCTIONS") || strings.Contains(stdout, "MIGRATION INSTRUCTIONS") {
		t.Fatalf("config show leaked path rule instructions: %s", stdout)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, "config", "show", "--format", "markdown")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("config show markdown = %d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "## Path Rules") || !strings.Contains(stdout, "`module`") || strings.Contains(stdout, "BASE MODULE INSTRUCTIONS") {
		t.Fatalf("config show markdown = %s", stdout)
	}
}
