package target

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

func targetContextText(blocks []review.LabeledText, label string) string {
	for _, block := range blocks {
		if block.Label == label {
			return block.Text
		}
	}
	return ""
}

func targetContextHasLabelPrefix(blocks []review.LabeledText, prefix string) bool {
	for _, block := range blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return true
		}
	}
	return false
}

func TestPreparePinsPRIntentBranchAndRepositoryContext(t *testing.T) {
	requireGitCLI(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	gitCLI(t, root, "clone", "-q", origin, dir)
	writeTargetFile(t, filepath.Join(dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return "base"
}
`)
	writeTargetFile(t, filepath.Join(dir, "internal/widget/caller.go"), `package widget

func Use(w *Widget) string {
	return w.Render()
}
`)
	writeTargetFile(t, filepath.Join(dir, "internal/widget/widget_test.go"), `package widget

import "testing"

func TestRender(t *testing.T) {
	if (&Widget{Name: "x"}).Render() != "x" {
		t.Fatal("bad render")
	}
}
`)
	writeTargetFile(t, filepath.Join(dir, "schemas/widget.schema.json"), `{
  "properties": {
    "Widget": {"type": "string"},
    "Name": {"type": "string"}
  }
}
`)
	gitCLI(t, dir, "add", "-A")
	gitCLI(t, dir, "commit", "-qm", "widget base")
	gitCLI(t, dir, "branch", "-M", "main")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := gitCLI(t, dir, "rev-parse", "HEAD")
	gitCLI(t, dir, "checkout", "-qb", "feat/pr")
	writeTargetFile(t, filepath.Join(dir, "internal/widget/widget.go"), `package widget

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return w.Name
}
`)
	gitCLI(t, dir, "commit", "-qam", "feature: render widget name")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := gitCLI(t, dir, "rev-parse", "HEAD")

	var mu sync.Mutex
	prBody := "Implements widget rendering. Fixes #7"
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		body := prBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42,
				"title":  "Synthetic PR",
				"body":   body,
				"user":   map[string]any{"login": "octocat"},
				"head": map[string]any{
					"sha": headOID, "ref": "feat/pr",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"base": map[string]any{
					"sha": baseOID, "ref": "main",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"isCrossRepository": false,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/7"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "Widget requirement",
				"body":     "Render must return the widget name.",
				"html_url": "https://github.com/example/review/issues/7",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()
	token := "test-token-value"
	client, err := intake.NewClient(intake.ClientOptions{BaseURL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	preparer := NewPreparer(Options{
		Client:     client,
		RepoDir:    dir,
		TempParent: t.TempDir(),
		Environ:    []string{"PATH=" + os.Getenv("PATH"), "GITHUB_TOKEN=" + token},
	})
	prepared, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID:         "req-repo-context",
		RepositoryContext: true,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	if len(prepared.ChangedFiles) != 1 || prepared.ChangedFiles[0] != "internal/widget/widget.go" {
		t.Fatalf("changed files = %v", prepared.ChangedFiles)
	}

	// Mutate the API response and local checkout after preparation; collected
	// context must stay pinned to the prepared PR intent, head, and base.
	mu.Lock()
	prBody = "MUTATED PR BODY AFTER PREPARE"
	mu.Unlock()
	writeTargetFile(t, filepath.Join(dir, "internal/widget/caller.go"), "package widget\n// DIRTY_AFTER_PREPARE_CANARY\n")
	writeTargetFile(t, filepath.Join(dir, "internal/widget/widget_test.go"), "package widget\n// DIRTY_AFTER_PREPARE_CANARY\n")
	gitCLI(t, dir, "checkout", "-q", "main")
	writeTargetFile(t, filepath.Join(dir, "internal/widget/caller.go"), "package widget\n// MAIN_ADVANCE_CANARY\n")
	writeTargetFile(t, filepath.Join(dir, "internal/widget/widget_test.go"), "package widget\n// MAIN_ADVANCE_CANARY\n")
	writeTargetFile(t, filepath.Join(dir, "schemas/widget.schema.json"), "{\"MAIN_ADVANCE_CANARY\": true}")
	gitCLI(t, dir, "add", "-A")
	gitCLI(t, dir, "commit", "-qm", "main advance")

	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if collected.Git == nil || collected.Git.BaseSHA != baseOID || collected.Git.HeadSHA != headOID {
		t.Fatalf("Git scope = %+v, want base=%s head=%s", collected.Git, baseOID, headOID)
	}
	allText := ""
	for _, block := range collected.Text {
		allText += block.Label + "\n" + block.Text + "\n"
	}
	if strings.Contains(allText, "MUTATED PR BODY") {
		t.Fatal("PR description was not pinned at preparation")
	}
	if strings.Contains(allText, "DIRTY_AFTER_PREPARE_CANARY") || strings.Contains(allText, "MAIN_ADVANCE_CANARY") {
		t.Fatalf("context leaked mutable checkout content:\n%s", allText)
	}
	if got := targetContextText(collected.Text, "pr:title"); got != "Synthetic PR" {
		t.Fatalf("pr:title = %q", got)
	}
	if got := targetContextText(collected.Text, "pr:description"); !strings.Contains(got, "Implements widget rendering") || strings.Contains(got, "MUTATED") {
		t.Fatalf("pr:description = %q", got)
	}
	if got := targetContextText(collected.Text, "pr:linked-requirement:7"); !strings.Contains(got, "Render must return the widget name") || !strings.Contains(got, "https://github.com/example/review/issues/7") {
		t.Fatalf("linked requirement = %q", got)
	}
	if got := targetContextText(collected.Text, "git:commits"); !strings.Contains(got, headOID[:12]) || !strings.Contains(got, "feature: render widget name") {
		t.Fatalf("branch commits = %q", got)
	}
	if !targetContextHasLabelPrefix(collected.Text, "repo:test:internal/widget/widget_test.go") ||
		!targetContextHasLabelPrefix(collected.Text, "repo:config:schemas/widget.schema.json") {
		t.Fatalf("missing nearby test/config blocks: %+v", collected.Text)
	}
	if strings.Contains(allText, "repo:caller:") {
		t.Fatalf("symbol-search context unexpectedly present: %+v", collected.Text)
	}
	if !targetContextHasLabelPrefix(collected.Text, "repo:coverage") {
		t.Fatalf("missing repo coverage block: %+v", collected.Text)
	}
	mu.Lock()
	requestsCopy := append([]string(nil), requests...)
	mu.Unlock()
	sawIssueRequest := false
	for _, request := range requestsCopy {
		if strings.Contains(request, "/issues/7") {
			sawIssueRequest = true
		}
	}
	if !sawIssueRequest {
		t.Fatalf("linked requirement issue was not fetched: %v", requests)
	}

	// Without repository context opt-in, PR intent and branch context remain
	// pinned but related repository files are not shared.
	noContext, err := preparer.Prepare(context.Background(), changeTarget("example/review", "42"), app.PrepareOptions{
		RequestID: "req-no-repo-context",
	})
	if err != nil {
		t.Fatalf("Prepare no context: %v", err)
	}
	defer noContext.Close()
	collectedNoContext, err := noContext.Source.Collect(context.Background(), noContext.Request)
	if err != nil {
		t.Fatalf("Collect no context: %v", err)
	}
	for _, block := range collectedNoContext.Text {
		if strings.HasPrefix(block.Label, "repo:") {
			t.Fatalf("repository context shared without opt-in: %s", block.Label)
		}
	}
	if targetContextText(collectedNoContext.Text, "pr:description") == "" {
		t.Fatal("PR description missing without repository context opt-in")
	}
}
