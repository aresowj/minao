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

func targetContextHasLabelPrefix(blocks []review.LabeledText, prefix string) bool {
	for _, block := range blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return true
		}
	}
	return false
}

func TestPreparePinsRepositoryContextToHeadTree(t *testing.T) {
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
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42,
				"title":  "Synthetic PR",
				"body":   "Implements widget rendering. Fixes #7",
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
	if prepared.Request.Title != "Synthetic PR" {
		t.Fatalf("request title = %q", prepared.Request.Title)
	}

	// Mutate the API response and local checkout after preparation; collected
	// context must stay pinned to the prepared head commit.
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
		for _, forbidden := range []string{"pr:description", "pr:linked-requirement", "git:commits", "evidence:"} {
			if strings.HasPrefix(block.Label, forbidden) {
				t.Fatalf("removed context block present: %s", block.Label)
			}
		}
	}
	if strings.Contains(allText, "DIRTY_AFTER_PREPARE_CANARY") || strings.Contains(allText, "MAIN_ADVANCE_CANARY") {
		t.Fatalf("context leaked mutable checkout content:\n%s", allText)
	}
	if !targetContextHasLabelPrefix(collected.Text, "repo:test:internal/widget/widget_test.go") ||
		!targetContextHasLabelPrefix(collected.Text, "repo:config:schemas/widget.schema.json") {
		t.Fatalf("missing nearby test/config blocks: %+v", collected.Text)
	}
	if !targetContextHasLabelPrefix(collected.Text, "repo:coverage") {
		t.Fatalf("missing repo coverage block: %+v", collected.Text)
	}
	mu.Lock()
	requestsCopy := append([]string(nil), requests...)
	mu.Unlock()
	for _, request := range requestsCopy {
		if strings.Contains(request, "/issues/") {
			t.Fatalf("removed linked-requirement request was made: %v", requestsCopy)
		}
	}

	// Without repository context opt-in, related repository files are not
	// shared and no removed context features are requested.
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
}
