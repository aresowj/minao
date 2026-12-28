package ci

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func newCIRepoWidget(t *testing.T) *ciRepoFixture {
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
	writeCIFile(t, filepath.Join(dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return "base"
}
`)
	writeCIFile(t, filepath.Join(dir, "internal/widget/caller.go"), `package widget

func Use(w *Widget) string {
	return w.Render()
}
`)
	writeCIFile(t, filepath.Join(dir, "internal/widget/widget_test.go"), `package widget

import "testing"

func TestRender(t *testing.T) {
	if (&Widget{Name: "x"}).Render() != "x" {
		t.Fatal("bad render")
	}
}
`)
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "widget base")
	ciGit(t, dir, "branch", "-M", "main")
	ciGit(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := ciGit(t, dir, "rev-parse", "HEAD")
	ciGit(t, dir, "checkout", "-qb", "feat/pr")
	writeCIFile(t, filepath.Join(dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return w.Name
}
`)
	ciGit(t, dir, "add", "-A")
	ciGit(t, dir, "commit", "-qm", "feature: render widget name")
	ciGit(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := ciGit(t, dir, "rev-parse", "HEAD")
	return &ciRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

func contextLabelText(blocks []review.LabeledText, label string) string {
	for _, block := range blocks {
		if block.Label == label {
			return block.Text
		}
	}
	return ""
}

func hasContextLabelPrefix(blocks []review.LabeledText, prefix string) bool {
	for _, block := range blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return true
		}
	}
	return false
}

func TestCIRepoContextPinsPRIntentAndUsesBoundedEvidence(t *testing.T) {
	repo := newCIRepoWidget(t)
	h := newCIHarnessWithRepo(t, repo)
	h.hub.setPRIntent("Implements widget rendering. Fixes #7", "Widget requirement", "Render must return the widget name.")
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	prepared, err := h.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:          h.stateDir,
		TrustedRoot:       h.trustedRoot,
		PolicyRoot:        h.policyRoot,
		Workspace:         repo.dir,
		EventName:         "workflow_dispatch",
		EventPath:         eventPath,
		RepositoryContext: true,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Skip {
		t.Fatalf("unexpected skip: %+v", prepared)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !state.RepositoryContext || state.PRIntent == nil || state.PRIntent.Body != "Implements widget rendering. Fixes #7" {
		t.Fatalf("state did not pin PR context: %+v", state)
	}
	if len(state.PRIntent.Linked) != 1 || state.PRIntent.Linked[0].Number != 7 {
		t.Fatalf("state linked requirements = %+v", state.PRIntent.Linked)
	}

	// Change the live PR body after prepare; execute must use the pinned state.
	h.hub.setPRIntent("MUTATED BODY AFTER PREPARE", "Widget requirement", "Render must return the widget name.")
	evidencePath := filepath.Join(t.TempDir(), "test.sarif")
	writeCIFile(t, evidencePath, `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "offline-tests"}},
    "results": [
      {"ruleId":"T1","level":"error","message":{"text":"widget test failure"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"internal/widget/widget.go"},"region":{"startLine":9}}}]}
    ]
  }]
}`)
	req := h.runRequest()
	req.Evidence = []string{evidencePath}
	result, err := h.runner.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) {
		t.Fatalf("execute result = %+v", result)
	}
	if h.backend.callCount() != 1 || len(h.backend.contexts) != 1 {
		t.Fatalf("backend calls/contexts = %d/%d", h.backend.callCount(), len(h.backend.contexts))
	}
	collected := h.backend.contexts[0]
	if collected.Git == nil || collected.Git.BaseSHA != repo.baseOID || collected.Git.HeadSHA != repo.headOID {
		t.Fatalf("Git scope = %+v, want base=%s head=%s", collected.Git, repo.baseOID, repo.headOID)
	}
	all := ""
	for _, block := range collected.Text {
		all += block.Label + "\n" + block.Text + "\n"
	}
	if strings.Contains(all, "MUTATED BODY AFTER PREPARE") {
		t.Fatal("execute used mutable live PR description instead of pinned state")
	}
	if got := contextLabelText(collected.Text, "pr:title"); got != "Synthetic PR" {
		t.Fatalf("pr:title = %q", got)
	}
	if got := contextLabelText(collected.Text, "pr:description"); !strings.Contains(got, "Implements widget rendering") {
		t.Fatalf("pr:description = %q", got)
	}
	if got := contextLabelText(collected.Text, "pr:linked-requirement:7"); !strings.Contains(got, "Render must return the widget name") {
		t.Fatalf("linked requirement = %q", got)
	}
	if got := contextLabelText(collected.Text, "git:commits"); !strings.Contains(got, repo.headOID[:12]) || !strings.Contains(got, "feature: render widget name") {
		t.Fatalf("branch commit context = %q", got)
	}
	if !hasContextLabelPrefix(collected.Text, "repo:test:internal/widget/widget_test.go") ||
		!hasContextLabelPrefix(collected.Text, "repo:coverage") {
		t.Fatalf("missing repository context blocks: %+v", collected.Text)
	}
	if !hasContextLabelPrefix(collected.Text, "evidence:sarif:test.sarif") {
		t.Fatalf("missing SARIF evidence block: %+v", collected.Text)
	}
}

func TestCIContextWithoutOptInOmitsRepositoryFiles(t *testing.T) {
	repo := newCIRepoWidget(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:    h.stateDir,
		TrustedRoot: h.trustedRoot,
		PolicyRoot:  h.policyRoot,
		Workspace:   repo.dir,
		EventName:   "workflow_dispatch",
		EventPath:   eventPath,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	collected := h.backend.contexts[0]
	for _, block := range collected.Text {
		if strings.HasPrefix(block.Label, "repo:") {
			t.Fatalf("repository context shared without opt-in: %s", block.Label)
		}
	}
}

func TestCIEvidenceAllowsWorkspaceSymlinksAndSymlinkedAncestor(t *testing.T) {
	repo := newCIRepoWidget(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.runner.Prepare(context.Background(), PrepareRequest{
		StateDir:    h.stateDir,
		TrustedRoot: h.trustedRoot,
		PolicyRoot:  h.policyRoot,
		Workspace:   repo.dir,
		EventName:   "workflow_dispatch",
		EventPath:   eventPath,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	writeCIFile(t, filepath.Join(repo.dir, "build", "real-lint.txt"), "internal/widget/widget.go:9: ERROR symlinked evidence report\n")
	writeCIFile(t, filepath.Join(repo.dir, "build", "ancestor-lint.txt"), "internal/widget/widget.go:9: ERROR symlinked ancestor report\n")
	linkPath := filepath.Join(repo.dir, "build", "lint-link.txt")
	if err := os.Symlink(filepath.Join(repo.dir, "build", "real-lint.txt"), linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	ancestorLink := filepath.Join(repo.root, "workspace-link")
	if err := os.Symlink(repo.dir, ancestorLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	req := h.runRequest()
	req.Evidence = []string{linkPath, filepath.Join(ancestorLink, "build", "ancestor-lint.txt")}
	if _, err := h.runner.Execute(context.Background(), req); err != nil {
		t.Fatalf("Execute with workspace evidence symlinks: %v", err)
	}
	if len(h.backend.contexts) != 1 {
		t.Fatalf("backend contexts = %d, want 1", len(h.backend.contexts))
	}
	collected := h.backend.contexts[0]
	all := ""
	for _, block := range collected.Text {
		all += block.Label + "\n" + block.Text + "\n"
	}
	if !hasContextLabelPrefix(collected.Text, "evidence:lint:") || strings.Count(all, "evidence:lint:") < 2 {
		t.Fatalf("workspace evidence blocks missing: %s", all)
	}
	if !strings.Contains(all, "symlinked evidence report") || !strings.Contains(all, "symlinked ancestor report") {
		t.Fatalf("workspace evidence content missing: %s", all)
	}
	if strings.Contains(strings.Join(collected.Limitations, "\n"), "outside allowed evidence root") {
		t.Fatalf("workspace evidence incorrectly rejected by root confinement: %+v", collected.Limitations)
	}
}
