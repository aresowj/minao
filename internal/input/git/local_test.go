package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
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

func TestLocalSourcePrivacyFiltersSecretsDeletedLinesAndRenames(t *testing.T) {
	ctx := context.Background()
	const baseSecret = "synthetic-base-secret-111"
	const currentSecret = "synthetic-current-secret-222"
	const stagedSecret = "synthetic-staged-secret-333"
	const untrackedSecret = "synthetic-untracked-secret-444"
	const stagedFileSecret = "synthetic-staged-file-secret-666"

	repo := newTestRepo(t)
	repo.commit(map[string]string{
		"src/app.go":             "API_KEY=" + baseSecret + "\nsafe\n",
		".env.local":             "DEEPSEEK_API_KEY=" + baseSecret + "\n",
		".env.old":               "OLD_SECRET=" + baseSecret + "\n",
		"private/secret-plan.md": "plan\n",
		"src/unchanged.go":       "package unchanged\n",
		"config/moved-safe.txt":  "move me\n",
	}, "base")

	// Unstaged change: one deleted secret line and one added secret line.
	repo.writeFile("src/app.go", "API_KEY="+currentSecret+"\nsafe\n")
	// Staged change to a secret file that changes in both cases.
	repo.writeFile(".env.local", "DEEPSEEK_API_KEY="+stagedSecret+"\n")
	repo.run("add", ".env.local")
	// Rename a sensitive path to a safe path (staged) and a safe path to a
	// sensitive path (staged). Both must be dropped as a whole.
	repo.run("mv", ".env.old", "renamed-from-secret.txt")
	repo.run("mv", "config/moved-safe.txt", ".env.renamed")
	// Trusted exclusion narrows a normal tracked path.
	repo.writeFile("private/secret-plan.md", "changed plan\n")
	repo.run("add", "private/secret-plan.md")
	// Staged content filtering also redacts sensitive lines in normal files.
	repo.writeFile("src/staged.go", "API_KEY="+stagedFileSecret+"\n")
	repo.run("add", "src/staged.go")
	// Untracked sensitive file must also be filtered.
	repo.writeFile(".env.untracked", "TOKEN="+untrackedSecret+"\n")
	repo.writeFile("src/untracked.go", "package untracked\n")

	secrets := []string{baseSecret, currentSecret, stagedSecret, untrackedSecret, stagedFileSecret}
	for _, mode := range []LocalMode{LocalStaged, LocalChanges} {
		t.Run(string(mode), func(t *testing.T) {
			source, err := NewLocalSource(LocalOptions{
				RepoDir: repo.dir,
				Mode:    mode,
				DiffOptions: DiffOptions{
					TrustedExclusions: []string{"private/**"},
				},
			})
			if err != nil {
				t.Fatalf("NewLocalSource: %v", err)
			}
			changes, err := source.Changes(ctx)
			if err != nil {
				t.Fatalf("Changes: %v", err)
			}
			for _, path := range []string{".env.local", ".env.old", ".env.renamed", ".env.untracked", "renamed-from-secret.txt", "private/secret-plan.md"} {
				if containsPath(changes.Files, path) {
					t.Fatalf("%s Files leaked %q: %v", mode, path, changes.Files)
				}
				if strings.Contains(changes.Diff, path) || strings.Contains(changes.Stat, path) {
					t.Fatalf("%s diff/stat leaked %q", mode, path)
				}
			}
			if mode == LocalChanges && !containsPath(changes.Files, "src/untracked.go") {
				t.Fatalf("changes Files missing safe untracked file: %v", changes.Files)
			}
			for _, secret := range secrets {
				for _, value := range []string{strings.Join(changes.Files, "\n"), changes.Diff, changes.Stat, strings.Join(changes.Limitations, "\n")} {
					if strings.Contains(value, secret) {
						t.Fatalf("%s leaked secret value %q into material or limitations", mode, secret)
					}
				}
			}
			joined := strings.Join(changes.Limitations, "\n")
			for _, want := range []string{
				`skipped secret file Git path ".env.local"`,
				`skipped excluded path Git path "private/secret-plan.md"`,
				`redacted sensitive content in Git diff`,
			} {
				if !strings.Contains(joined, want) {
					t.Fatalf("%s limitations missing %q:\n%s", mode, want, joined)
				}
			}
			collected, err := source.Collect(ctx, review.ReviewRequest{})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if strings.Contains(strings.Join(collected.Limitations, "\n"), baseSecret) || strings.Contains(strings.Join(collected.Limitations, "\n"), stagedSecret) {
				t.Fatalf("Collect limitations leaked secret: %v", collected.Limitations)
			}
			if len(collected.Limitations) == 0 {
				t.Fatal("Collect missing privacy limitations")
			}
		})
	}
}

func TestLocalSourceUntrackedInclusionCanBeDisabled(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{"tracked.txt": "one\n"}, "base")
	repo.writeFile("tracked.txt", "two\n")
	repo.writeFile("untracked.txt", "new\n")

	include := false
	source, err := NewLocalSource(LocalOptions{
		RepoDir: repo.dir,
		Mode:    LocalChanges,
		DiffOptions: DiffOptions{
			IncludeUntracked: &include,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(changes.Files, "untracked.txt") {
		t.Fatalf("untracked file included when disabled: %v", changes.Files)
	}
	if strings.Contains(changes.Diff, "untracked") || strings.Contains(changes.Diff, "+new") {
		t.Fatalf("untracked diff content included when disabled:\n%s", changes.Diff)
	}
	if !containsPath(changes.Files, "tracked.txt") {
		t.Fatalf("tracked change missing: %v", changes.Files)
	}
}

func TestDiffCommitsPrivacyFiltersCommitRange(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	const secret = "synthetic-range-secret-555"
	c1 := repo.commit(map[string]string{
		"src/app.go":      "API_KEY=" + secret + "\n",
		".env.production": "SECRET=" + secret + "\n",
	}, "base")
	c2 := repo.commit(map[string]string{
		"src/app.go":      "API_KEY=safe-current\n",
		".env.production": "SECRET=rotated\n",
		"src/new.go":      "package new\n",
	}, "change")
	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if containsPath(changes.Files, ".env.production") || strings.Contains(changes.Diff, secret) || strings.Contains(changes.Stat, ".env.production") {
		t.Fatalf("range diff leaked secret path/value: %+v", changes)
	}
	if !containsPath(changes.Files, "src/app.go") || !containsPath(changes.Files, "src/new.go") {
		t.Fatalf("safe changes missing: %v", changes.Files)
	}
	if !strings.Contains(strings.Join(changes.Limitations, "\n"), "redacted sensitive content in Git diff") {
		t.Fatalf("missing redaction limitation: %v", changes.Limitations)
	}
}

func TestLocalSourcePrivacyFiltersSecretDirectoriesAndSecretPathNames(t *testing.T) {
	ctx := context.Background()
	const secret = "synthetic-path-secret-333"
	const token = "ghp_abcdefghijklmnopqrstuvwxyz"
	repo := newTestRepo(t)
	repo.commit(map[string]string{"src/base.go": "package base\n"}, "base")
	for _, entry := range []string{
		"secrets/prod.txt",
		"credentials/config.yaml",
		"secret/data.txt",
		"nested/.env/config",
	} {
		repo.writeFile(entry, "API_KEY="+secret+"\n")
		repo.run("add", entry)
	}
	repo.writeFile("API_KEY="+secret+".txt", "safe content\n")
	repo.run("add", "API_KEY="+secret+".txt")
	repo.writeFile(token+".txt", "safe content\n")
	repo.run("add", token+".txt")
	repo.writeFile("src/keep.go", "package keep\n")
	repo.run("add", "src/keep.go")

	for _, mode := range []LocalMode{LocalStaged, LocalChanges} {
		source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: mode})
		if err != nil {
			t.Fatalf("%s NewLocalSource: %v", mode, err)
		}
		changes, err := source.Changes(ctx)
		if err != nil {
			t.Fatalf("%s Changes: %v", mode, err)
		}
		if got, want := changes.Files, []string{"src/keep.go"}; !equalStrings(got, want) {
			t.Fatalf("%s Files = %v, want %v", mode, got, want)
		}
		joinedLimitations := strings.Join(changes.Limitations, "\n")
		for _, want := range []string{
			`skipped secret directory Git path "secrets/prod.txt"`,
			`skipped secret directory Git path "credentials/config.yaml"`,
			`skipped secret directory Git path "secret/data.txt"`,
			`skipped sensitive-content Git path "API_KEY=[REDACTED]"`,
			`skipped sensitive-content Git path "[REDACTED].txt"`,
		} {
			if !strings.Contains(joinedLimitations, want) {
				t.Fatalf("%s limitations missing %q:\n%s", mode, want, joinedLimitations)
			}
		}
		for _, secretValue := range []string{secret, token} {
			for _, text := range []string{strings.Join(changes.Files, "\n"), changes.Stat, changes.Diff, joinedLimitations} {
				if strings.Contains(text, secretValue) {
					t.Fatalf("%s leaked %q in Git material", mode, secretValue)
				}
			}
		}
		if !strings.Contains(changes.Diff, "+package keep") || !strings.Contains(changes.Stat, "src/keep.go") {
			t.Fatalf("%s safe change missing: diff=%q stat=%q", mode, changes.Diff, changes.Stat)
		}
		collected, err := source.Collect(ctx, review.ReviewRequest{})
		if err != nil {
			t.Fatalf("%s Collect: %v", mode, err)
		}
		for _, block := range collected.Text {
			if strings.Contains(block.Text, secret) || strings.Contains(block.Text, token) {
				t.Fatalf("%s Collect block %q leaked secret path: %q", mode, block.Label, block.Text)
			}
		}
	}
}

func TestLocalSourceOnlySecretChangesKeepsLimitationsWithoutApproval(t *testing.T) {
	ctx := context.Background()
	const secret = "synthetic-only-secret-change-987"
	repo := newTestRepo(t)
	repo.commit(map[string]string{
		".env.local": "TOKEN=base\n",
		"safe.txt":   "base\n",
	}, "base")
	repo.writeFile(".env.local", "TOKEN="+secret+"\n")

	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalChanges})
	if err != nil {
		t.Fatalf("NewLocalSource: %v", err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	if len(changes.Files) != 0 || changes.Diff != "" || changes.Stat != "" {
		t.Fatalf("secret-only change was not filtered: %+v", changes)
	}
	limitations := strings.Join(changes.Limitations, "\n")
	if !strings.Contains(limitations, `skipped secret file Git path ".env.local"`) || strings.Contains(limitations, secret) {
		t.Fatalf("limitations = %q", limitations)
	}

	collected, err := source.Collect(ctx, review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(collected.Text) != 1 || collected.Text[0].Label != "git:changed-files" ||
		collected.Text[0].Text != "(no reviewable changes)" {
		t.Fatalf("collected text = %+v", collected.Text)
	}
	if !strings.Contains(strings.Join(collected.Limitations, "\n"), `skipped secret file Git path ".env.local"`) ||
		strings.Contains(strings.Join(collected.Limitations, "\n"), secret) {
		t.Fatalf("collected limitations = %q", collected.Limitations)
	}
}

func TestLocalSourcePathPolicyHandlesBackslashTraversalAndDirectoryNamedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslash is a path separator on Windows")
	}
	ctx := context.Background()
	const secret = "synthetic-backslash-git-secret-654"
	repo := newTestRepo(t)
	repo.commit(map[string]string{"safe.txt": "base\n"}, "base")
	repo.writeFile(`secrets/..\..\notes.txt`, "API_KEY="+secret+"\n")
	for _, name := range []string{"build", "target", "coverage", ".ssh"} {
		repo.writeFile(name, "changed "+name+"\n")
	}
	repo.writeFile("safe.txt", "changed\n")
	repo.run("add", "-A")

	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalStaged})
	if err != nil {
		t.Fatalf("NewLocalSource: %v", err)
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	wantFiles := []string{".ssh", "build", "coverage", "safe.txt", "target"}
	if got := sortedCopy(changes.Files); !equalStrings(got, wantFiles) {
		t.Fatalf("Files = %v, want %v", changes.Files, wantFiles)
	}
	limitations := strings.Join(changes.Limitations, "\n")
	if strings.Contains(limitations, secret) ||
		!strings.Contains(limitations, `skipped secret directory Git path "secrets/..`) ||
		!strings.Contains(limitations, `notes.txt"`) {
		t.Fatalf("limitations = %q", limitations)
	}
	for _, value := range []string{strings.Join(changes.Files, "\n"), changes.Diff, changes.Stat, limitations} {
		if strings.Contains(value, secret) {
			t.Fatalf("Git material leaked secret: %q", value)
		}
	}
}

func TestLocalSourceDetectsRacilyCleanSameSizeChange(t *testing.T) {
	ctx := context.Background()
	for _, includeUntracked := range []bool{false, true} {
		name := "without_untracked"
		if includeUntracked {
			name = "with_untracked"
		}
		t.Run(name, func(t *testing.T) {
			repo := newTestRepo(t)
			trackedPath := filepath.Join(repo.dir, "tracked.txt")
			past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
			repo.writeFile("tracked.txt", "one\n")
			if err := os.Chtimes(trackedPath, past, past); err != nil {
				t.Fatalf("chtimes initial tracked file: %v", err)
			}
			repo.commit(nil, "base")

			// Simulate an edit in the same timestamp bucket as the index entry
			// with unchanged byte length ("one\n" -> "two\n") while real .git/index
			// also carries that timestamp (racily clean in realIndex).
			repo.writeFile("tracked.txt", "two\n")
			if err := os.Chtimes(trackedPath, past, past); err != nil {
				t.Fatalf("chtimes edited tracked file: %v", err)
			}
			indexPath := filepath.Join(repo.dir, ".git", "index")
			if err := os.Chtimes(indexPath, past, past); err != nil {
				t.Fatalf("chtimes index: %v", err)
			}
			if includeUntracked {
				repo.writeFile("untracked.txt", "new\n")
			}

			include := includeUntracked
			source, err := NewLocalSource(LocalOptions{
				RepoDir: repo.dir,
				Mode:    LocalChanges,
				DiffOptions: DiffOptions{
					IncludeUntracked: &include,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			changes, err := source.Changes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !containsPath(changes.Files, "tracked.txt") {
				t.Fatalf("racily clean tracked change missing: files=%v", changes.Files)
			}
			if !strings.Contains(changes.Diff, "+two") {
				t.Fatalf("expected +two in diff, got:\n%s", changes.Diff)
			}
		})
	}
}
