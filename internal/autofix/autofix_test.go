package autofix

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

func writeAutofixFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSelectChecksIsRelevantAndRunnerOwned(t *testing.T) {
	t.Run("go module", func(t *testing.T) {
		dir := t.TempDir()
		writeAutofixFile(t, filepath.Join(dir, "go.mod"), "module example.test/fixture\n")
		checks, err := SelectChecks(dir, []string{"internal/app/main.go"})
		if err != nil {
			t.Fatalf("SelectChecks: %v", err)
		}
		if len(checks) != 1 || checks[0].Name != "go-test" || strings.Join(checks[0].Argv, " ") != "go test -count=1 ./..." {
			t.Fatalf("go checks = %+v", checks)
		}
		for _, file := range []string{"README.md", "internal/app/main.ts"} {
			unrelated, err := SelectChecks(dir, []string{file})
			if err != nil || len(unrelated) != 0 {
				t.Fatalf("unrelated %q checks = %+v err=%v", file, unrelated, err)
			}
		}
	})
	t.Run("node package", func(t *testing.T) {
		dir := t.TempDir()
		writeAutofixFile(t, filepath.Join(dir, "package.json"), `{"scripts":{"test":"node --test"}}`+"\n")
		checks, err := SelectChecks(dir, []string{"src/index.ts"})
		if err != nil {
			t.Fatalf("SelectChecks: %v", err)
		}
		if len(checks) != 1 || checks[0].Name != "npm-test" || strings.Join(checks[0].Argv, " ") != "npm test --if-present" {
			t.Fatalf("node checks = %+v", checks)
		}
	})
	t.Run("manifest required", func(t *testing.T) {
		checks, err := SelectChecks(t.TempDir(), []string{"main.go", "index.ts"})
		if err != nil || len(checks) != 0 {
			t.Fatalf("checks without manifests = %+v err=%v", checks, err)
		}
	})
}

func TestPatchContextAndReReviewRequest(t *testing.T) {
	patch := workspace.FixPatch{
		BaseSHA: "1111111111111111111111111111111111111111",
		HeadSHA: "2222222222222222222222222222222222222222",
		Files:   []string{"a.go", "b.go"},
		Stat:    " a.go | 1 +\n",
		Diff:    "+fixed\n",
	}
	ctx := PatchContext("/tmp/work", patch)
	if err := ctx.Validate(); err != nil {
		t.Fatalf("PatchContext invalid: %v", err)
	}
	if ctx.Workspace != "/tmp/work" || ctx.Git == nil || ctx.Git.BaseSHA != patch.BaseSHA || ctx.Git.HeadSHA != patch.HeadSHA {
		t.Fatalf("PatchContext = %+v", ctx)
	}
	if len(ctx.Text) != 3 || ctx.Text[0].Label != "git:changed-files" || !strings.Contains(ctx.Text[2].Text, "+fixed") {
		t.Fatalf("PatchContext text = %+v", ctx.Text)
	}
	base := review.ReviewRequest{
		ID:           "review-1",
		Repository:   "example/repo",
		Subject:      "pull request #42",
		Title:        "Title",
		Instructions: "Original trusted intent.",
		Metadata:     map[string]string{"input_mode": "pr"},
	}
	request := ReReviewRequest(base, patch)
	if err := request.Validate(); err != nil {
		t.Fatalf("ReReviewRequest invalid: %v", err)
	}
	if request.ID != "review-1-fix-rereview" || request.Metadata["input_mode"] != "auto-fix-re-review" {
		t.Fatalf("ReReviewRequest metadata = %+v", request)
	}
	for _, want := range []string{"Re-review the guarded auto-fix patch", patch.BaseSHA, patch.HeadSHA, "read-only verification review"} {
		if !strings.Contains(request.Instructions, want) {
			t.Fatalf("ReReviewRequest instructions missing %q", want)
		}
	}
}

func TestDeliverSurfacesChangesErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
		full = append(full, args...)
		cmd := exec.Command(realGit, full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "init", "--bare", "-q")
	repo := filepath.Join(root, "repo")
	runGit(root, "clone", "-q", origin, repo)
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "base\n")
	runGit(repo, "add", "f.txt")
	runGit(repo, "commit", "-qm", "base")
	runGit(repo, "branch", "-M", "main")
	runGit(repo, "push", "-q", "-u", "origin", "main")
	runGit(repo, "checkout", "-qb", "feat/fix")
	writeAutofixFile(t, filepath.Join(repo, "f.txt"), "head\n")
	runGit(repo, "commit", "-qam", "head")
	runGit(repo, "push", "-q", "-u", "origin", "feat/fix")
	head := runGit(repo, "rev-parse", "HEAD")

	marker := filepath.Join(t.TempDir(), "fail-status")
	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"status\" ] && [ -f \"" + marker + "\" ]; then\n    echo \"status failed\" >&2\n    exit 2\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot, err := workspace.NewSnapshot(context.Background(), workspace.SnapshotOptions{
		SourceDir:  repo,
		HeadOID:    head,
		OriginURL:  origin,
		TempParent: t.TempDir(),
		GitPath:    wrapper,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	grant := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: head}
	if got, err := snapshot.EnableFix(context.Background(), workspace.FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "opencode",
		Grant:      grant,
		SkipSetup:  true,
	}); err != nil || !got.AllowFix {
		t.Fatalf("EnableFix = %+v, %v", got, err)
	}
	if err := os.WriteFile(marker, []byte("fail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reReviewCalled := false
	result := Deliver(context.Background(), Options{
		Snapshot: snapshot,
		Grant:    grant,
		ReReview: func(context.Context, workspace.FixPatch) (review.ReviewResult, error) {
			reReviewCalled = true
			return review.ReviewResult{}, nil
		},
	})
	if result.Err == nil {
		t.Fatal("Deliver did not surface Changes error")
	}
	if result.Outcome.Status != review.FixStatusFailedVerification ||
		result.Outcome.ReasonCode != ReasonChangesFailed ||
		!strings.Contains(result.Outcome.Reason, "change inspection failed") {
		t.Fatalf("outcome = %+v", result.Outcome)
	}
	if reReviewCalled {
		t.Fatal("re-review ran after Changes error")
	}
}
