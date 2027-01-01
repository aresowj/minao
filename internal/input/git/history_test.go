package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

type testRepo struct {
	t   *testing.T
	dir string
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	repo := &testRepo{t: t, dir: t.TempDir()}
	repo.run("init", "-q", "-b", "main")
	repo.run("config", "user.email", "test@example.com")
	repo.run("config", "user.name", "test")
	repo.run("config", "commit.gpgsign", "false")
	repo.run("config", "core.autocrlf", "false")
	return repo
}

func (r *testRepo) run(args ...string) string {
	r.t.Helper()
	out, err := r.runErr(args...)
	if err != nil {
		r.t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func (r *testRepo) runErr(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *testRepo) writeFile(rel, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) removeFile(rel string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.dir, filepath.FromSlash(rel))); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit(files map[string]string, message string) string {
	r.t.Helper()
	for rel, content := range files {
		r.writeFile(rel, content)
	}
	r.run("add", "-A")
	r.run("commit", "-q", "-m", message)
	return r.run("rev-parse", "HEAD")
}

func sortedCopy(values []string) []string {
	copied := append([]string(nil), values...)
	sort.Strings(copied)
	return copied
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestResolveCommitValidatesRevisions(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"a.txt": "one\n"}, "one")

	oid, err := ResolveCommit(ctx, repo.dir, "main")
	if err != nil {
		t.Fatalf("ResolveCommit(main): %v", err)
	}
	if oid != c1 {
		t.Fatalf("ResolveCommit(main) = %q, want %q", oid, c1)
	}
	oid, err = ResolveCommit(ctx, repo.dir, c1)
	if err != nil || oid != c1 {
		t.Fatalf("ResolveCommit(oid) = %q, %v", oid, err)
	}

	for _, rev := range []string{"", "   ", "--help", "-x", "HEAD\x00", "HEAD\nmain"} {
		if _, err := ResolveCommit(ctx, repo.dir, rev); err == nil {
			t.Fatalf("ResolveCommit(%q) unexpectedly succeeded", rev)
		} else if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("ResolveCommit(%q) class = %q, want invalid_request", rev, review.ErrorClassOf(err))
		}
	}

	if _, err := ResolveCommit(ctx, repo.dir, "does-not-exist"); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("ResolveCommit(missing) error = %v, want ErrRevisionNotFound", err)
	}

	unborn := newTestRepo(t)
	if _, err := ResolveCommit(ctx, unborn.dir, "HEAD"); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("ResolveCommit(unborn HEAD) error = %v, want ErrRevisionNotFound", err)
	}

	missingDir := filepath.Join(t.TempDir(), "missing")
	if _, err := ResolveCommit(ctx, missingDir, "HEAD"); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("ResolveCommit(non-repo) error = %v, want ErrNotRepository", err)
	}
}

func TestDiffCommitsFiltersRenamesSpacesAndEmpty(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{
		"src/main.go":                "v1\n",
		"old name.txt":               "rename me\n",
		"keep gone.txt":              "gone\n",
		"package-lock.json":          "{}\n",
		"assets/pic.png":             "png1",
		"src/generated.generated.go": "gen1\n",
		"docs/__snapshots__/s.json":  "snap1\n",
	}, "base")
	repo.run("mv", "old name.txt", "new name.txt")
	repo.removeFile("keep gone.txt")
	repo.writeFile("src/main.go", "v2\n")
	repo.writeFile("dir with space/new file.txt", "spaces\n")
	repo.writeFile("package-lock.json", "{\"v\": 2}\n")
	repo.writeFile("assets/pic.png", "png2")
	repo.writeFile("src/generated.generated.go", "gen2\n")
	repo.writeFile("docs/__snapshots__/s.json", "snap2\n")
	repo.writeFile("dist/out.js", "dist\n")
	c2 := repo.commit(nil, "changes")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Base != c1 || changes.Head != c2 {
		t.Fatalf("range = %q..%q, want %q..%q", changes.Base, changes.Head, c1, c2)
	}
	wantFiles := []string{"dir with space/new file.txt", "keep gone.txt", "new name.txt", "src/main.go"}
	if got := sortedCopy(changes.Files); !equalStrings(got, wantFiles) {
		t.Fatalf("Files = %v, want %v", got, wantFiles)
	}
	if changes.Empty() {
		t.Fatal("ChangeSet.Empty() = true for a non-empty diff")
	}
	foundRename, foundDelete := false, false
	for _, change := range changes.Changes {
		switch change.Path {
		case "new name.txt":
			if !strings.HasPrefix(change.Status, "R") || change.OldPath != "old name.txt" {
				t.Fatalf("rename change = %+v", change)
			}
			foundRename = true
		case "keep gone.txt":
			if change.Status != "D" {
				t.Fatalf("delete change = %+v", change)
			}
			foundDelete = true
		}
	}
	if !foundRename || !foundDelete {
		t.Fatalf("rename=%v delete=%v in %+v", foundRename, foundDelete, changes.Changes)
	}
	if !strings.Contains(changes.Diff, "new name.txt") || !strings.Contains(changes.Diff, "+spaces") {
		t.Fatalf("Diff missing expected content:\n%s", changes.Diff)
	}
	if !strings.Contains(changes.Stat, "new name.txt") || !strings.Contains(changes.Stat, "files changed") {
		t.Fatalf("Stat missing expected content:\n%s", changes.Stat)
	}
	for _, excluded := range []string{"package-lock.json", "pic.png", "generated.generated.go", "__snapshots__", "dist/out.js"} {
		for _, file := range changes.Files {
			if strings.Contains(file, excluded) {
				t.Fatalf("excluded path %q leaked into Files: %v", excluded, changes.Files)
			}
		}
		if strings.Contains(changes.Diff, excluded) || strings.Contains(changes.Stat, excluded) {
			t.Fatalf("excluded path %q leaked into diff material", excluded)
		}
	}

	noDefaults, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{NoDefaultExclusions: true})
	if err != nil {
		t.Fatalf("DiffCommits(no defaults): %v", err)
	}
	if !containsPath(noDefaults.Files, "package-lock.json") || !containsPath(noDefaults.Files, "assets/pic.png") {
		t.Fatalf("NoDefaultExclusions did not include excluded files: %v", noDefaults.Files)
	}

	custom, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{Exclusions: []string{":!src/**"}})
	if err != nil {
		t.Fatalf("DiffCommits(custom): %v", err)
	}
	if containsPath(custom.Files, "src/main.go") {
		t.Fatalf("custom exclusion did not remove src/main.go: %v", custom.Files)
	}

	empty, err := DiffCommits(ctx, repo.dir, c2, c2, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits(same): %v", err)
	}
	if !empty.Empty() || empty.Diff != "" || empty.Stat != "" || len(empty.Changes) != 0 {
		t.Fatalf("same-commit diff = %+v, want empty", empty)
	}

	if _, err := DiffCommits(ctx, repo.dir, c1, strings.Repeat("f", 40), DiffOptions{}); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("DiffCommits(missing head) error = %v, want ErrRevisionNotFound", err)
	}
	if _, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{Exclusions: []string{"bad\x00"}}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("DiffCommits(NUL exclusion) error class = %q", review.ErrorClassOf(err))
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := DiffCommits(canceled, repo.dir, c1, c2, DiffOptions{}); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("DiffCommits(canceled) error = %v, class %q", err, review.ErrorClassOf(err))
	}
}

func containsPath(paths []string, want string) bool {
	for _, path := range paths {
		if path == want {
			return true
		}
	}
	return false
}

type baseMergeFixture struct {
	repo     *testRepo
	base     string // original fork commit c2
	reviewed string
	own      string
	preMerge string
	mainTip  string
	head     string
}

func makeBaseMergeRepo(t *testing.T, conflict bool) baseMergeFixture {
	t.Helper()
	repo := newTestRepo(t)
	repo.commit(map[string]string{"src/a.ts": "a1\n", "package-lock.json": "{}\n"}, "base")
	base := repo.commit(map[string]string{"src/a.ts": "a2\n"}, "change a")
	repo.run("checkout", "-q", "-b", "feat", base)
	reviewed := repo.commit(map[string]string{"src/feat.ts": "f1\n"}, "feat: first")
	own := repo.commit(map[string]string{"src/feat.ts": "f2\n"}, "feat: after review")
	repo.run("checkout", "-q", "-b", "main-next", base)
	mainFiles := map[string]string{"src/main.ts": "m1\n"}
	if conflict {
		mainFiles["src/a.ts"] = "from main\n"
	}
	mainTip := repo.commit(mainFiles, "main: other PR")
	repo.run("checkout", "-q", "feat")
	if conflict {
		repo.commit(map[string]string{"src/a.ts": "from feat\n"}, "feat: edit a")
	}
	out, err := repo.runErr("merge", "-q", "--no-edit", "main-next")
	if conflict {
		if err == nil {
			t.Fatalf("expected merge conflict, got success:\n%s", out)
		}
		repo.writeFile("src/a.ts", "resolved\n")
		repo.run("add", "-A")
		repo.run("commit", "-q", "--no-edit")
	} else if err != nil {
		t.Fatalf("merge main-next failed: %v\n%s", err, out)
	}
	head := repo.run("rev-parse", "HEAD")
	preMerge := repo.run("rev-parse", "HEAD^1")
	return baseMergeFixture{
		repo:     repo,
		base:     base,
		reviewed: reviewed,
		own:      own,
		preMerge: preMerge,
		mainTip:  mainTip,
		head:     head,
	}
}

func TestIncrementalBaseCleanAndPureMerges(t *testing.T) {
	ctx := context.Background()
	fixture := makeBaseMergeRepo(t, false)

	// Base has not advanced past the stamp: return the stamp unchanged.
	linear := newTestRepo(t)
	c1 := linear.commit(map[string]string{"a.txt": "one\n"}, "one")
	c2 := linear.commit(map[string]string{"a.txt": "two\n"}, "two")
	unchanged, err := IncrementalBase(ctx, linear.dir, c1, c2, c1)
	if err != nil {
		t.Fatalf("IncrementalBase(no merge): %v", err)
	}
	if unchanged != c2 {
		t.Fatalf("IncrementalBase(no merge) = %q, want %q", unchanged, c2)
	}

	// A clean base merge gets a deterministic synthetic commit whose tree
	// merges the reviewed stamp with the current merge-base.
	synthetic, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, fixture.reviewed, fixture.mainTip)
	if err != nil {
		t.Fatalf("IncrementalBase(clean merge): %v", err)
	}
	if synthetic == fixture.reviewed {
		t.Fatal("IncrementalBase returned the raw stamp despite a merged base branch")
	}
	again, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, fixture.reviewed, fixture.mainTip)
	if err != nil {
		t.Fatalf("IncrementalBase(second): %v", err)
	}
	if again != synthetic {
		t.Fatalf("synthetic base is not deterministic: %q != %q", synthetic, again)
	}
	parents := strings.Fields(fixture.repo.run("rev-list", "--parents", "-n", "1", synthetic))
	if len(parents) != 3 || parents[1] != fixture.reviewed || parents[2] != fixture.mainTip {
		t.Fatalf("synthetic parents = %v, want [%s %s %s]", parents, synthetic, fixture.reviewed, fixture.mainTip)
	}
	identity := fixture.repo.run("show", "-s", "--format=%an <%ae>|%cn <%ce>|%s", synthetic)
	if !strings.Contains(identity, "pr-review <pr-review@localhost>|pr-review <pr-review@localhost>|pr-review: ") {
		t.Fatalf("synthetic identity/message = %q", identity)
	}

	scoped, err := DiffCommits(ctx, fixture.repo.dir, synthetic, fixture.head, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits(synthetic..head): %v", err)
	}
	if got := sortedCopy(scoped.Files); !equalStrings(got, []string{"src/feat.ts"}) {
		t.Fatalf("synthetic range files = %v, want [src/feat.ts]", got)
	}
	raw, err := DiffCommits(ctx, fixture.repo.dir, fixture.reviewed, fixture.head, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits(stamp..head): %v", err)
	}
	if !containsPath(raw.Files, "src/main.ts") {
		t.Fatalf("raw stamp range should include merged base file, got %v", raw.Files)
	}

	// A pure base merge with no PR change since the stamp yields an empty
	// range when diffed from its synthetic base.
	pureSynthetic, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, fixture.own, fixture.mainTip)
	if err != nil {
		t.Fatalf("IncrementalBase(pure merge): %v", err)
	}
	pure, err := DiffCommits(ctx, fixture.repo.dir, pureSynthetic, fixture.head, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits(pure synthetic): %v", err)
	}
	if !pure.Empty() {
		t.Fatalf("pure base merge range = %v, want empty", pure.Files)
	}
}

func TestIncrementalBaseConflictAndValidation(t *testing.T) {
	ctx := context.Background()
	fixture := makeBaseMergeRepo(t, true)
	if _, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, fixture.preMerge, fixture.mainTip); err == nil {
		t.Fatal("IncrementalBase(conflict) unexpectedly succeeded")
	}

	if _, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, "not-an-oid", fixture.mainTip); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("IncrementalBase(invalid OID) class = %q", review.ErrorClassOf(err))
	}
	if _, err := IncrementalBase(ctx, fixture.repo.dir, fixture.mainTip, strings.Repeat("1", 40), fixture.mainTip); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("IncrementalBase(missing OID) error = %v, want ErrRevisionNotFound", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := IncrementalBase(canceled, fixture.repo.dir, fixture.mainTip, fixture.preMerge, fixture.mainTip); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("IncrementalBase(canceled) error = %v, class %q", err, review.ErrorClassOf(err))
	}
}

func TestHistoryMergeBaseAndAncestorHelpers(t *testing.T) {
	ctx := context.Background()
	fixture := makeBaseMergeRepo(t, false)
	mb, err := MergeBase(ctx, fixture.repo.dir, fixture.mainTip, fixture.head)
	if err != nil {
		t.Fatalf("MergeBase: %v", err)
	}
	if mb != fixture.mainTip {
		t.Fatalf("MergeBase(mainTip, head) = %q, want %q", mb, fixture.mainTip)
	}
	ancestor, err := IsAncestor(ctx, fixture.repo.dir, fixture.mainTip, fixture.head)
	if err != nil || !ancestor {
		t.Fatalf("IsAncestor(mainTip, head) = %v, %v", ancestor, err)
	}
	ancestor, err = IsAncestor(ctx, fixture.repo.dir, fixture.head, fixture.mainTip)
	if err != nil || ancestor {
		t.Fatalf("IsAncestor(head, mainTip) = %v, %v", ancestor, err)
	}
	unborn := newTestRepo(t)
	oid1 := unborn.commit(map[string]string{"a": "1\n"}, "a")
	unborn.run("checkout", "-q", "--orphan", "other")
	unborn.run("rm", "-q", "-rf", ".")
	oid2 := unborn.commit(map[string]string{"b": "2\n"}, "b")
	noBase, err := MergeBase(ctx, unborn.dir, oid1, oid2)
	if err != nil || noBase != "" {
		t.Fatalf("MergeBase(unrelated) = %q, %v; want empty", noBase, err)
	}
}

func TestParseNameStatusLenientDiscardsUnterminatedTrailingRecord(t *testing.T) {
	data := []byte("M\x00safe.txt\x00A\x00added.txt\x00R\x00old-prefix")
	changes := parseNameStatusLenient(data)
	if len(changes) != 2 {
		t.Fatalf("changes = %+v, want only the two complete records", changes)
	}
	if changes[0].Status != "M" || changes[0].Path != "safe.txt" ||
		changes[1].Status != "A" || changes[1].Path != "added.txt" {
		t.Fatalf("changes = %+v", changes)
	}

	// A record terminated by NUL remains complete even when bytes after it are cut.
	complete := parseNameStatusLenient([]byte("M\x00safe.txt\x00"))
	if len(complete) != 1 || complete[0].Path != "safe.txt" {
		t.Fatalf("complete = %+v", complete)
	}
	if got := parseNameStatusLenient([]byte("M\x00partial")); len(got) != 0 {
		t.Fatalf("unterminated record was fabricated: %+v", got)
	}
	if got := parseNameStatusLenient([]byte("R\x00old\x00new-\x00partial")); len(got) != 1 || got[0].Path != "new-" {
		t.Fatalf("rename prefix = %+v", got)
	}
}
