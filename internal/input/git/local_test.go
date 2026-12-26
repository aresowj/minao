package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

func labelText(context review.ReviewContext, label string) (string, bool) {
	for _, block := range context.Text {
		if block.Label == label {
			return block.Text, true
		}
	}
	return "", false
}

func TestLocalStagedOnlyAndCollect(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{
		"src/app.go":        "one\n",
		"src/other.go":      "other1\n",
		"package-lock.json": "{}\n",
	}, "base")
	repo.writeFile("src/app.go", "staged\n")
	repo.writeFile("src/added.go", "added\n")
	repo.run("add", "src/app.go", "src/added.go")
	repo.writeFile("src/other.go", "other2\n")
	repo.writeFile("src/untracked.go", "untracked\n")
	repo.writeFile("package-lock.json", "{\"v\": 2}\n")
	repo.run("add", "package-lock.json")

	statusBefore := repo.run("status", "--porcelain")
	indexBefore, err := os.ReadFile(filepath.Join(repo.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalStaged})
	if err != nil {
		t.Fatalf("NewLocalSource: %v", err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	if got, want := sortedCopy(changes.Files), []string{"src/added.go", "src/app.go"}; !equalStrings(got, want) {
		t.Fatalf("staged Files = %v, want %v", got, want)
	}
	if changes.Base != c1 || changes.Head != "" {
		t.Fatalf("staged base/head = %q/%q, want %q/empty", changes.Base, changes.Head, c1)
	}
	if !strings.Contains(changes.Diff, "+staged") || !strings.Contains(changes.Diff, "+added") {
		t.Fatalf("staged diff missing staged content:\n%s", changes.Diff)
	}
	if strings.Contains(changes.Diff, "other2") || strings.Contains(changes.Diff, "untracked") || strings.Contains(changes.Diff, "package-lock.json") {
		t.Fatalf("staged diff included unstaged/untracked/excluded content:\n%s", changes.Diff)
	}
	if changes.Stat == "" {
		t.Fatal("staged stat is empty")
	}

	indexAfter, err := os.ReadFile(filepath.Join(repo.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if string(indexBefore) != string(indexAfter) {
		t.Fatal("staged collection modified the repository index")
	}
	if statusAfter := repo.run("status", "--porcelain"); statusAfter != statusBefore {
		t.Fatalf("staged collection changed status:\nbefore:\n%s\nafter:\n%s", statusBefore, statusAfter)
	}

	collected, err := source.Collect(ctx, review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("Collect returned invalid ReviewContext: %v", err)
	}
	if collected.Git != nil {
		t.Fatalf("staged Collect Git = %+v, want nil", collected.Git)
	}
	changedText, ok := labelText(collected, "git:changed-files")
	if !ok || !strings.Contains(changedText, "src/app.go") || !strings.Contains(changedText, "src/added.go") {
		t.Fatalf("git:changed-files = %q, %v", changedText, ok)
	}
	if _, ok := labelText(collected, "git:diff"); !ok {
		t.Fatal("Collect missing git:diff block")
	}
	if _, ok := labelText(collected, "git:stat"); !ok {
		t.Fatal("Collect missing git:stat block")
	}
}

func TestLocalChangesIncludesUnstagedUntrackedAndPreservesIndex(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{
		".gitignore":        "ignored.log\n",
		"src/unstaged.go":   "u1\n",
		"old name.txt":      "rename me\n",
		"package-lock.json": "{}\n",
	}, "base")

	repo.writeFile("src/staged.go", "staged\n")
	repo.run("add", "src/staged.go")
	repo.writeFile("src/unstaged.go", "u2\n")
	repo.run("mv", "old name.txt", "renamed name.txt")
	repo.writeFile("src/untracked.go", "new\n")
	repo.writeFile("dir with space/new file.txt", "space\n")
	repo.writeFile("ignored.log", "ignore me\n")
	repo.writeFile("dist/out.js", "dist\n")
	repo.writeFile("img.png", "png\n")
	repo.writeFile("package-lock.json", "{\"v\": 2}\n")
	repo.run("add", "package-lock.json")

	indexBefore, err := os.ReadFile(filepath.Join(repo.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir}) // zero mode defaults to LocalChanges
	if err != nil {
		t.Fatalf("NewLocalSource: %v", err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	wantFiles := []string{
		"dir with space/new file.txt",
		"renamed name.txt",
		"src/staged.go",
		"src/unstaged.go",
		"src/untracked.go",
	}
	if got := sortedCopy(changes.Files); !equalStrings(got, wantFiles) {
		t.Fatalf("Files = %v, want %v", got, wantFiles)
	}
	for _, change := range changes.Changes {
		if change.Path == "renamed name.txt" {
			if !strings.HasPrefix(change.Status, "R") || change.OldPath != "old name.txt" {
				t.Fatalf("rename change = %+v", change)
			}
		}
	}
	for _, want := range []string{"+staged", "+u2", "+new", "+space"} {
		if !strings.Contains(changes.Diff, want) {
			t.Fatalf("Diff missing %q:\n%s", want, changes.Diff)
		}
	}
	for _, unwanted := range []string{"ignore me", "dist", "png", "package-lock.json"} {
		if strings.Contains(changes.Diff, unwanted) || strings.Contains(changes.Stat, unwanted) {
			t.Fatalf("excluded/ignored content %q leaked into changes", unwanted)
		}
	}
	if changes.Stat == "" {
		t.Fatal("stat is empty")
	}

	indexAfter, err := os.ReadFile(filepath.Join(repo.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if string(indexBefore) != string(indexAfter) {
		t.Fatal("untracked/changes collection modified the repository index")
	}
}

func TestLocalEmptyAndUnbornRepository(t *testing.T) {
	ctx := context.Background()

	clean := newTestRepo(t)
	clean.commit(map[string]string{"a.txt": "one\n"}, "one")
	cleanSource, err := NewLocalSource(LocalOptions{RepoDir: clean.dir, Mode: LocalChanges})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := cleanSource.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes(clean): %v", err)
	}
	if !empty.Empty() || empty.Diff != "" || empty.Stat != "" {
		t.Fatalf("clean changes = %+v, want empty", empty)
	}
	collected, err := cleanSource.Collect(ctx, review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect(clean): %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("empty Collect context invalid: %v", err)
	}
	if text, ok := labelText(collected, "git:changed-files"); !ok || text != "(no reviewable changes)" {
		t.Fatalf("empty changed-files = %q, %v", text, ok)
	}
	if _, ok := labelText(collected, "git:diff"); ok {
		t.Fatal("empty changes should not include git:diff")
	}

	unborn := newTestRepo(t)
	unborn.writeFile("src/init.go", "package init\n")
	unborn.run("add", "src/init.go")
	stagedSource, err := NewLocalSource(LocalOptions{RepoDir: unborn.dir, Mode: LocalStaged})
	if err != nil {
		t.Fatal(err)
	}
	staged, err := stagedSource.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes(unborn staged): %v", err)
	}
	if got, want := staged.Files, []string{"src/init.go"}; !equalStrings(got, want) {
		t.Fatalf("unborn staged Files = %v, want %v", got, want)
	}

	unborn2 := newTestRepo(t)
	unborn2.writeFile("src/new.go", "package new\n")
	changesSource, err := NewLocalSource(LocalOptions{RepoDir: unborn2.dir, Mode: LocalChanges})
	if err != nil {
		t.Fatal(err)
	}
	changes, err := changesSource.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes(unborn untracked): %v", err)
	}
	if got, want := changes.Files, []string{"src/new.go"}; !equalStrings(got, want) {
		t.Fatalf("unborn untracked Files = %v, want %v", got, want)
	}
}

func TestLocalBranchUsesMergeBaseAndSetsGitScope(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/feat.go": "feat1\n", "package-lock.json": "{}\n"}, "feat1")
	repo.run("checkout", "-q", "main")
	mainTip := repo.commit(map[string]string{"src/main.go": "main\n"}, "main")
	repo.run("checkout", "-q", "feature")
	featHead := repo.commit(map[string]string{"src/feat.go": "feat2\n"}, "feat2")
	repo.writeFile("src/untracked.go", "not in branch compare\n")

	source, err := NewLocalSource(LocalOptions{
		RepoDir: repo.dir,
		Mode:    LocalBranch,
		Base:    "main",
	})
	if err != nil {
		t.Fatalf("NewLocalSource(branch): %v", err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes(branch): %v", err)
	}
	if got, want := changes.Files, []string{"src/feat.go"}; !equalStrings(got, want) {
		t.Fatalf("branch Files = %v, want %v", got, want)
	}
	if changes.Base != c1 || changes.Head != featHead {
		t.Fatalf("branch Base/Head = %q/%q, want %q/%q", changes.Base, changes.Head, c1, featHead)
	}
	if !strings.Contains(changes.Diff, "+feat2") || strings.Contains(changes.Diff, "src/main.go") {
		t.Fatalf("branch diff content unexpected:\n%s", changes.Diff)
	}

	collected, err := source.Collect(ctx, review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect(branch): %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("branch Collect invalid: %v", err)
	}
	if collected.Git == nil {
		t.Fatal("branch Collect Git scope is nil")
	}
	wantScope := review.GitScope{BaseSHA: mainTip, HeadSHA: featHead, MergeBase: c1}
	if *collected.Git != wantScope {
		t.Fatalf("Git scope = %+v, want %+v", *collected.Git, wantScope)
	}

	missing, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalBranch, Base: "no-such-branch"})
	if err != nil {
		t.Fatalf("NewLocalSource(missing base): %v", err)
	}
	if _, err := missing.Changes(ctx); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("missing base error = %v, want ErrRevisionNotFound", err)
	}

	optionLike, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalBranch, Base: "--help"})
	if err != nil {
		t.Fatalf("NewLocalSource(option-like base): %v", err)
	}
	if _, err := optionLike.Changes(ctx); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("option-like base error = %v, class %q", err, review.ErrorClassOf(err))
	}

	for _, opts := range []LocalOptions{
		{RepoDir: repo.dir, Mode: LocalMode("bogus")},
		{RepoDir: repo.dir, Mode: LocalBranch},
		{RepoDir: repo.dir, Mode: LocalChanges, DiffOptions: DiffOptions{Exclusions: []string{"bad\x00"}}},
	} {
		if _, err := NewLocalSource(opts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("NewLocalSource(%+v) error = %v, want invalid_request", opts, err)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := source.Changes(canceled); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("Changes(canceled) error = %v, class %q", err, review.ErrorClassOf(err))
	}
}

func TestLocalSourceNonRepositoryError(t *testing.T) {
	source, err := NewLocalSource(LocalOptions{RepoDir: filepath.Join(t.TempDir(), "missing")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Changes(context.Background()); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Changes(non-repo) error = %v, want ErrNotRepository", err)
	}
}
