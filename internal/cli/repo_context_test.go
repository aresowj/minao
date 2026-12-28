package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func contextBlocksText(blocks []review.LabeledText) string {
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString("### ")
		b.WriteString(block.Label)
		b.WriteString("\n")
		b.WriteString(block.Text)
		b.WriteString("\n")
	}
	return b.String()
}

func contextLabels(blocks []review.LabeledText) string {
	var b strings.Builder
	for _, block := range blocks {
		b.WriteString(block.Label)
		b.WriteString("\n")
	}
	return b.String()
}

func TestParseCICIRepoContextAndEvidenceFlags(t *testing.T) {
	parsed, err := parseCIArgs([]string{"--repo-context", "--evidence", "lint.sarif", "--evidence=test.txt"}, commonCISpec())
	if err != nil {
		t.Fatalf("parseCIArgs: %v", err)
	}
	if value, ok := parsed.bools["repo-context"]; !ok || !value {
		t.Fatalf("repo-context = %v, ok=%v", value, ok)
	}
	if got := parsed.lists["evidence"]; len(got) != 2 || got[0] != "lint.sarif" || got[1] != "test.txt" {
		t.Fatalf("evidence list = %v", got)
	}
}

func TestReviewStagedRepositoryContextUsesIndexNotDirtyCheckout(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return "base"
}
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/caller.go"), `package widget

func Use(w *Widget) string {
	return w.Render()
}
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget_test.go"), `package widget

// BASE_TEST_MARKER
import "testing"

func TestWidgetRender(t *testing.T) {
	if (&Widget{Name: "x"}).Render() != "x" {
		t.Fatal("unexpected render")
	}
}
`)
	writeCLIFile(t, filepath.Join(repo.dir, "schemas/widget.schema.json"), `{
  "title": "BASE_CONFIG_MARKER",
  "properties": {
    "Render": {"type": "string"},
    "Name": {"type": "string"}
  }
}
`)
	gitCLI(t, repo.dir, "add", "internal/widget", "schemas/widget.schema.json")
	gitCLI(t, repo.dir, "commit", "-qm", "widget base")

	// Stage only the changed file, then dirty the working tree with canaries
	// (including nearby tests/config) that must never enter staged context.
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return w.Name
}
`)
	gitCLI(t, repo.dir, "add", "internal/widget/widget.go")
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget.go"), `package widget

func (w *Widget) Render() string {
	return "DIRTY_WORKTREE_CANARY"
}
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget_test.go"), `package widget

// DIRTY_TEST_CANARY
`)
	writeCLIFile(t, filepath.Join(repo.dir, "schemas/widget.schema.json"), `{"DIRTY_CONFIG_CANARY": true}`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/caller.go"), `package widget

func Use(w *Widget) string {
	return "DIRTY_CALLER_CANARY"
}
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/untracked.go"), `package widget

func Untracked(w *Widget) string { return w.Render() }
`)

	evidencePath := filepath.Join(t.TempDir(), "results.sarif")
	writeCLIFile(t, evidencePath, `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "offline-linter"}},
    "results": [
      {"ruleId":"L1","level":"error","message":{"text":"staged widget issue"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"internal/widget/widget.go"},"region":{"startLine":7}}}]},
      {"ruleId":"L2","level":"warning","message":{"text":"unrelated issue"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"internal/widget/other.go"},"region":{"startLine":1}}}]}
    ]
  }]
}`)

	opts := isolatedOptions(t)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	// Dry-run must expose which context labels would be shared without
	// revealing file content or invoking the backend.
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--staged", "--repo-context", "--evidence", evidencePath, "--dry-run",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("dry-run = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if backend.callCount() != 0 {
		t.Fatalf("dry-run invoked backend %d times", backend.callCount())
	}
	var preview struct {
		DryRun bool `json:"dry_run"`
		Input  struct {
			Text []struct {
				Label string `json:"label"`
				Bytes int    `json:"bytes"`
			} `json:"text"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("dry-run JSON: %v\n%s", err, stdout)
	}
	if !preview.DryRun {
		t.Fatal("dry-run preview missing dry_run=true")
	}
	var previewLabels []string
	for _, block := range preview.Input.Text {
		previewLabels = append(previewLabels, block.Label)
		if block.Bytes <= 0 {
			t.Fatalf("empty preview block %+v", block)
		}
	}
	joinedLabels := strings.Join(previewLabels, "\n")
	for _, want := range []string{"repo:test:internal/widget/widget_test.go", "repo:config:schemas/widget.schema.json", "repo:coverage", "evidence:sarif:"} {
		if !strings.Contains(joinedLabels, want) {
			t.Fatalf("dry-run labels missing %q:\n%s", want, joinedLabels)
		}
	}
	if strings.Contains(stdout, "DIRTY_WORKTREE_CANARY") || strings.Contains(stdout, "DIRTY_TEST_CANARY") || strings.Contains(stdout, "return w.Name") || strings.Contains(stdout, "staged widget issue") {
		t.Fatalf("dry-run preview leaked context content: %s", stdout)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--staged", "--repo-context", "--evidence", evidencePath,
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review staged repo context = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("staged result = %+v", result)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("staged backend calls = %d, want 1", len(captured))
	}
	req := captured[0]
	allText := contextBlocksText(req.Context.Text)
	labels := contextLabels(req.Context.Text)
	if strings.Contains(allText, "DIRTY_WORKTREE_CANARY") || strings.Contains(allText, "DIRTY_CALLER_CANARY") || strings.Contains(allText, "DIRTY_TEST_CANARY") || strings.Contains(allText, "DIRTY_CONFIG_CANARY") || strings.Contains(allText, "untracked.go") {
		t.Fatalf("staged context leaked dirty/untracked checkout content:\n%s", allText)
	}
	if !strings.Contains(joinText(req.Context.Text, "git:diff"), "+	return w.Name") {
		t.Fatalf("staged diff missing staged content:\n%s", allText)
	}
	for _, want := range []string{"repo:test:internal/widget/widget_test.go", "repo:config:schemas/widget.schema.json", "repo:coverage", "evidence:sarif:results.sarif"} {
		if !strings.Contains(labels, want) {
			t.Fatalf("staged context labels missing %q:\n%s", want, labels)
		}
	}
	if testText := joinText(req.Context.Text, "repo:test:internal/widget/widget_test.go"); !strings.Contains(testText, "BASE_TEST_MARKER") {
		t.Fatalf("test context did not use index version: %q", testText)
	}
	if configText := joinText(req.Context.Text, "repo:config:schemas/widget.schema.json"); !strings.Contains(configText, "BASE_CONFIG_MARKER") {
		t.Fatalf("config context did not use index version: %q", configText)
	}
	evidenceText := ""
	for _, block := range req.Context.Text {
		if strings.HasPrefix(block.Label, "evidence:sarif:") {
			evidenceText = block.Text
		}
	}
	if !strings.Contains(evidenceText, "staged widget issue") || strings.Contains(evidenceText, "unrelated issue") {
		t.Fatalf("SARIF evidence filtering = %q", evidenceText)
	}

	// Without explicit opt-in, staged review must not include repository files.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--staged", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review staged default = %d stderr=%q", code, stderr)
	}
	captured = backend.captured()
	last := captured[len(captured)-1]
	if strings.Contains(contextLabels(last.Context.Text), "repo:") {
		t.Fatalf("staged review shared repository context without opt-in: %s", contextLabels(last.Context.Text))
	}

	// Clean local scopes skip without invoking the backend or creating a snapshot.
	callsBefore := backend.callCount()
	gitCLI(t, repo.dir, "reset", "--hard", "-q")
	gitCLI(t, repo.dir, "clean", "-fdq")
	for _, args := range [][]string{
		{"review", "--changes", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"},
		{"review", "--staged", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"},
		{"review", "--base", "HEAD", "--repo-context", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json"},
	} {
		code, stdout, stderr = runCLIWithOptions(t, opts, args...)
		if code != ExitSuccess {
			t.Fatalf("%v = %d stderr=%q stdout=%q", args, code, stderr, stdout)
		}
		if result := parseReviewJSON(t, stdout); result.Status != review.StatusSkipped || result.Summary != "no reviewable files changed" {
			t.Fatalf("%v result = %+v", args, result)
		}
	}
	if backend.callCount() != callsBefore {
		t.Fatalf("clean Git scope invoked backend: before=%d after=%d", callsBefore, backend.callCount())
	}
	if entries, err := os.ReadDir(opts.TempParent); err != nil || len(entries) != 0 {
		t.Fatalf("clean base review left snapshot entries: %v, %v", entries, err)
	}
}

func TestReviewEnvRepoContextDoesNotBreakMaterialReview(t *testing.T) {
	input := filepath.Join(t.TempDir(), "notes.txt")
	writeCLIFile(t, input, "review this material\n")
	opts := isolatedOptions(t, "MINAO_REPO_CONTEXT=true")
	opts.Discovery = allAuthDiscovery(t)
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", input, "--dry-run", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("material review with MINAO_REPO_CONTEXT=true = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
}

func TestReviewChangesRepositoryContextUsesWorkingTree(t *testing.T) {
	repo := newCLIRepoFixture(t)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget.go"), `package widget

func Render() string { return "base" }
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/caller.go"), `package widget

func Use() string { return Render() }
`)
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget_test.go"), `package widget

// BASE_WORKTREE_TEST_MARKER
import "testing"

func TestRender(t *testing.T) {
	if Render() != "base" {
		t.Fatal("bad render")
	}
}
`)
	gitCLI(t, repo.dir, "add", "internal/widget")
	gitCLI(t, repo.dir, "commit", "-qm", "widget base")
	writeCLIFile(t, filepath.Join(repo.dir, "internal/widget/widget.go"), `package widget

func Render() string { return "WORKTREE_CHANGE_CANARY" }
`)

	opts := isolatedOptions(t)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--repo-context", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --changes --repo-context = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	req := backend.captured()[0]
	labels := contextLabels(req.Context.Text)
	if !strings.Contains(labels, "repo:test:internal/widget/widget_test.go") || !strings.Contains(labels, "repo:coverage") {
		t.Fatalf("working tree repo context labels = %s", labels)
	}
	if strings.Contains(labels, "repo:caller:") {
		t.Fatalf("symbol-search context unexpectedly present: %s", labels)
	}
	if !strings.Contains(joinText(req.Context.Text, "git:diff"), "WORKTREE_CHANGE_CANARY") {
		t.Fatalf("working tree diff missing change: %s", contextBlocksText(req.Context.Text))
	}
	if !strings.Contains(joinText(req.Context.Text, "repo:test:internal/widget/widget_test.go"), "BASE_WORKTREE_TEST_MARKER") {
		t.Fatalf("working tree test context missing: %s", contextBlocksText(req.Context.Text))
	}
}
