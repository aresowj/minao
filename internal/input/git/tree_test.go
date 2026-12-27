package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/input/repoctx"
)

func TestIndexTreeReadsStagedContentNeverWorkingTree(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{
		"src/app.go": "base\n",
		"README.md":  "readme\n",
	}, "base")
	repo.writeFile("src/app.go", "staged version\n")
	repo.run("add", "src/app.go")
	// Dirty the working tree after staging; the index tree must ignore this.
	repo.writeFile("src/app.go", "dirty working tree canary\n")
	repo.writeFile("src/new.go", "untracked canary\n")

	tree, err := NewIndexTree(ctx, repo.dir)
	if err != nil {
		t.Fatalf("NewIndexTree: %v", err)
	}
	if !strings.Contains(tree.Label(), "not the working tree") {
		t.Fatalf("index label = %q", tree.Label())
	}
	paths, truncated, err := tree.List(ctx, 100)
	if err != nil || truncated {
		t.Fatalf("IndexTree.List = %v, %v, %v", paths, truncated, err)
	}
	if !equalStrings(sortedCopy(paths), []string{"README.md", "src/app.go"}) {
		t.Fatalf("index paths = %v", paths)
	}
	data, tooLarge, err := tree.Read(ctx, "src/app.go", 1024)
	if err != nil || tooLarge {
		t.Fatalf("IndexTree.Read: %v tooLarge=%v", err, tooLarge)
	}
	if string(data) != "staged version\n" {
		t.Fatalf("index content = %q, want staged version only", data)
	}
	if strings.Contains(string(data), "canary") {
		t.Fatalf("index read leaked working tree content: %q", data)
	}
	if _, _, err := tree.Read(ctx, "src/new.go", 1024); !errors.Is(err, repoctx.ErrNotFound) {
		t.Fatalf("untracked index read error = %v, want ErrNotFound", err)
	}
	if _, tooLarge, err := tree.Read(ctx, "src/app.go", 4); err != nil || !tooLarge {
		t.Fatalf("bounded index read = tooLarge:%v err:%v", tooLarge, err)
	}
}

func TestCommitTreePinsImmutableCommitAndBranchCommits(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	baseOID := repo.commit(map[string]string{"src/app.go": "base\n"}, "base commit")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/app.go": "feat one\n"}, "feat commit one")
	headOID := repo.commit(map[string]string{"src/app.go": "feat two\n"}, "feat commit two")
	// Move the branch and dirty the checkout after resolving the pinned head.
	repo.commit(map[string]string{"src/app.go": "feat three\n"}, "feat commit three")
	repo.writeFile("src/app.go", "dirty branch checkout\n")

	tree, err := NewCommitTree(ctx, repo.dir, headOID)
	if err != nil {
		t.Fatalf("NewCommitTree: %v", err)
	}
	if !strings.Contains(tree.Label(), headOID) {
		t.Fatalf("commit tree label = %q, want pinned OID", tree.Label())
	}
	data, tooLarge, err := tree.Read(ctx, "src/app.go", 1024)
	if err != nil || tooLarge {
		t.Fatalf("CommitTree.Read: %v tooLarge=%v", err, tooLarge)
	}
	if string(data) != "feat two\n" {
		t.Fatalf("pinned commit content = %q, want feat two", data)
	}
	paths, _, err := tree.List(ctx, 100)
	if err != nil || !equalStrings(sortedCopy(paths), []string{"src/app.go"}) {
		t.Fatalf("CommitTree.List = %v, %v", paths, err)
	}

	commits, truncated, err := BranchCommits(ctx, repo.dir, baseOID, headOID, 20)
	if err != nil || truncated {
		t.Fatalf("BranchCommits: %v truncated=%v", commits, truncated)
	}
	if len(commits) != 2 || commits[0].Subject != "feat commit two" || commits[1].Subject != "feat commit one" {
		t.Fatalf("branch commits = %+v", commits)
	}
	if commits[0].SHA != repo.run("rev-parse", headOID) && !strings.HasPrefix(commits[0].SHA, headOID[:12]) {
		t.Fatalf("branch commit SHA not pinned to head: %+v", commits[0])
	}
	limited, truncated, err := BranchCommits(ctx, repo.dir, baseOID, headOID, 1)
	if err != nil || !truncated || len(limited) != 1 {
		t.Fatalf("limited BranchCommits = %+v truncated=%v err=%v", limited, truncated, err)
	}
}

func TestWorktreeTreeIncludesDirtyAndUntrackedButNotIgnored(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{
		".gitignore": "ignored.log\n",
		"src/app.go": "base\n",
	}, "base")
	repo.writeFile("src/app.go", "dirty\n")
	repo.writeFile("src/untracked.go", "new\n")
	repo.writeFile("ignored.log", "ignored\n")

	tree, err := NewWorktreeTree(ctx, repo.dir)
	if err != nil {
		t.Fatalf("NewWorktreeTree: %v", err)
	}
	paths, _, err := tree.List(ctx, 100)
	if err != nil {
		t.Fatalf("WorktreeTree.List: %v", err)
	}
	if !equalStrings(sortedCopy(paths), []string{".gitignore", "src/app.go", "src/untracked.go"}) {
		t.Fatalf("worktree paths = %v", paths)
	}
	data, _, err := tree.Read(ctx, "src/app.go", 1024)
	if err != nil || string(data) != "dirty\n" {
		t.Fatalf("worktree content = %q, %v", data, err)
	}
	untracked, _, err := tree.Read(ctx, "src/untracked.go", 1024)
	if err != nil || string(untracked) != "new\n" {
		t.Fatalf("worktree untracked content = %q, %v", untracked, err)
	}
	// Symlinks are rejected so context cannot escape the repository root.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.dir, "src", "link.go")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := tree.Read(ctx, "src/link.go", 1024); !errors.Is(err, repoctx.ErrNotFound) {
		t.Fatalf("symlink read error = %v, want ErrNotFound", err)
	}
}

func TestWorktreeTreeRejectsSymlinkedParentDirectoryEscape(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{"src/caller.go": "package src\nfunc Caller() {}\n"}, "base")
	outsideDir := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canary := "OUTSIDE_PARENT_SYMLINK_CANARY\n"
	if err := os.WriteFile(filepath.Join(outsideDir, "caller.go"), []byte(canary), 0o600); err != nil {
		t.Fatal(err)
	}
	// Replace the tracked parent directory with a symlink pointing outside the
	// repository. git ls-files still reports src/caller.go from the index.
	if err := os.RemoveAll(filepath.Join(repo.dir, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repo.dir, "src")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	tree, err := NewWorktreeTree(ctx, repo.dir)
	if err != nil {
		t.Fatalf("NewWorktreeTree: %v", err)
	}
	paths, _, err := tree.List(ctx, 100)
	if err != nil {
		t.Fatalf("WorktreeTree.List: %v", err)
	}
	found := false
	for _, p := range paths {
		if p == "src/caller.go" {
			found = true
		}
	}
	if !found {
		t.Fatalf("tracked path under replaced directory not listed: %v", paths)
	}
	data, tooLarge, err := tree.Read(ctx, "src/caller.go", 1024)
	if !errors.Is(err, repoctx.ErrNotFound) {
		t.Fatalf("Read through symlinked parent = data:%q tooLarge:%v err:%v, want ErrNotFound", data, tooLarge, err)
	}
	if strings.Contains(string(data), "OUTSIDE_PARENT_SYMLINK_CANARY") {
		t.Fatalf("Read leaked outside file through symlinked parent: %q", data)
	}
}
