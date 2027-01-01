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

func hasContextLabelPrefix(blocks []review.LabeledText, prefix string) bool {
	for _, block := range blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return true
		}
	}
	return false
}

func TestCIRepoContextUsesPinnedCommitTreeWhenOptedIn(t *testing.T) {
	repo := newCIRepoWidget(t)
	h := newCIHarnessWithRepo(t, repo)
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
	if !state.RepositoryContext {
		t.Fatalf("state did not record repository context opt-in: %+v", state)
	}
	// Dirty the checkout after prepare; execute must read from the pinned head.
	writeCIFile(t, filepath.Join(repo.dir, "internal/widget/widget_test.go"), "package widget\n// DIRTY_AFTER_PREPARE_CANARY\n")

	result, err := h.runner.Execute(context.Background(), h.runRequest())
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
		for _, forbidden := range []string{"pr:description", "pr:linked-requirement", "git:commits", "evidence:"} {
			if strings.HasPrefix(block.Label, forbidden) {
				t.Fatalf("removed context block present: %s", block.Label)
			}
		}
	}
	if strings.Contains(all, "DIRTY_AFTER_PREPARE_CANARY") {
		t.Fatalf("context leaked mutable checkout content: %s", all)
	}
	if !hasContextLabelPrefix(collected.Text, "repo:test:internal/widget/widget_test.go") ||
		!hasContextLabelPrefix(collected.Text, "repo:coverage") {
		t.Fatalf("missing repository context blocks: %+v", collected.Text)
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
