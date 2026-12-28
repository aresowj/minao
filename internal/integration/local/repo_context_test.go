package local

import (
	"context"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/review"
)

func TestPrepareStagedRepositoryContextReadsIndexAndReportsOptIn(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{
		"internal/widget/widget.go": `package widget

type Widget struct{ Name string }

func (w *Widget) Render() string { return "base" }
`,
		"internal/widget/caller.go": `package widget

func Use(w *Widget) string { return w.Render() }
`,
		"internal/widget/widget_test.go": `package widget

// BASE_TEST_MARKER
import "testing"

func TestRender(t *testing.T) { _ = (&Widget{}).Render() }
`,
		"schemas/widget.schema.json": `{
  "title": "BASE_CONFIG_MARKER",
  "properties": {"Widget": {"type": "string"}}
}
`,
	}, "base")
	repo.writeFile("internal/widget/widget.go", `package widget

type Widget struct{ Name string }

func (w *Widget) Render() string { return w.Name }
`)
	repo.run("add", "internal/widget/widget.go")
	// Dirty the checkout after staging; context must come from the index.
	repo.writeFile("internal/widget/widget.go", "package widget\n// DIRTY_INDEX_CANARY\n")
	repo.writeFile("internal/widget/caller.go", "package widget\n// DIRTY_CALLER_CANARY\n")
	repo.writeFile("internal/widget/widget_test.go", "package widget\n// DIRTY_TEST_CANARY\n")
	repo.writeFile("schemas/widget.schema.json", `{"DIRTY_CONFIG_CANARY": true}`)

	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: t.TempDir()})
	prepared, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeStaged, ""), app.PrepareOptions{
		RequestID:         "req-staged-context",
		RepositoryContext: true,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	if len(prepared.ChangedFiles) != 1 || prepared.ChangedFiles[0] != "internal/widget/widget.go" {
		t.Fatalf("changed files = %v", prepared.ChangedFiles)
	}
	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("invalid context: %v", err)
	}
	all := ""
	for _, block := range collected.Text {
		all += block.Label + "\n" + block.Text + "\n"
	}
	if strings.Contains(all, "DIRTY_INDEX_CANARY") || strings.Contains(all, "DIRTY_CALLER_CANARY") ||
		strings.Contains(all, "DIRTY_TEST_CANARY") || strings.Contains(all, "DIRTY_CONFIG_CANARY") {
		t.Fatalf("staged context leaked dirty checkout:\n%s", all)
	}
	if !strings.Contains(all, "repo:test:internal/widget/widget_test.go") || !strings.Contains(all, "BASE_TEST_MARKER") ||
		!strings.Contains(all, "repo:config:schemas/widget.schema.json") || !strings.Contains(all, "BASE_CONFIG_MARKER") {
		t.Fatalf("staged nearby test/config missing: %+v", collected.Text)
	}
	if strings.Contains(all, "repo:caller:") {
		t.Fatalf("symbol-search context unexpectedly present: %+v", collected.Text)
	}
	if !strings.Contains(all, "repo:coverage") {
		t.Fatalf("staged repo coverage missing: %+v", collected.Text)
	}

	// Default preparation does not share related repository files.
	noOptIn, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeStaged, ""), app.PrepareOptions{RequestID: "req-no-context"})
	if err != nil {
		t.Fatalf("Prepare no opt-in: %v", err)
	}
	defer noOptIn.Close()
	noOptInContext, err := noOptIn.Source.Collect(context.Background(), noOptIn.Request)
	if err != nil {
		t.Fatalf("Collect no opt-in: %v", err)
	}
	for _, block := range noOptInContext.Text {
		if strings.HasPrefix(block.Label, "repo:") {
			t.Fatalf("repository context included without opt-in: %s", block.Label)
		}
	}
	if len(noOptInContext.Text) == 0 || noOptInContext.Text[0].Label != "git:changed-files" {
		t.Fatalf("default context = %+v", noOptInContext.Text)
	}

	// A clean base scope skips without creating a snapshot or invoking a backend.
	cleanPreparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: t.TempDir()})
	repo.run("reset", "--hard", "-q")
	repo.run("clean", "-fdq")
	skipPrepared, err := cleanPreparer.Prepare(context.Background(), gitTarget(app.GitModeBase, "HEAD"), app.PrepareOptions{
		RequestID:         "req-clean-base",
		RepositoryContext: true,
	})
	if err != nil {
		t.Fatalf("Prepare clean base: %v", err)
	}
	defer skipPrepared.Close()
	if skipPrepared.Skip == nil || skipPrepared.Skip.Status != review.StatusSkipped || skipPrepared.Snapshot != nil {
		t.Fatalf("clean base = skip:%+v snapshot:%v", skipPrepared.Skip, skipPrepared.Snapshot)
	}
}
