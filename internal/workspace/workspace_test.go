package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

func requireGit(t *testing.T) {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	if out, err := exec.Command(path, "--version").CombinedOutput(); err != nil {
		t.Skipf("git --version failed: %v: %s", err, out)
	}
}

func gitEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_SYSTEM=") ||
			strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
}

func gitTry(dir string, args ...string) (string, error) {
	full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = gitEnvironment()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func gitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitTry(dir, args...)
	if err != nil {
		t.Fatalf("git %v (in %s): %v\n%s", args, dir, err, out)
	}
	return out
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod stub %s: %v", path, err)
	}
}

func testEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	home := t.TempDir()
	gitconfig := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(gitconfig, nil, 0o600); err != nil {
		t.Fatalf("write gitconfig: %v", err)
	}
	pathValue := os.Getenv("PATH")
	for _, entry := range extra {
		if strings.HasPrefix(entry, "PATH=") {
			pathValue = strings.TrimPrefix(entry, "PATH=") + string(os.PathListSeparator) + pathValue
		}
	}
	env := []string{
		"PATH=" + pathValue,
		"HOME=" + home,
		"GIT_CONFIG_GLOBAL=" + gitconfig,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"TMPDIR=" + t.TempDir(),
		"LANG=C",
	}
	for _, key := range []string{"SYSTEMROOT", "WINDIR", "PATHEXT", "OS", "COMSPEC"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	for _, entry := range extra {
		if !strings.HasPrefix(entry, "PATH=") {
			env = append(env, entry)
		}
	}
	return env
}

type repoFixture struct {
	root    string
	origin  string
	dir     string
	baseOID string
	headOID string
}

func newRepoFixture(t *testing.T) *repoFixture {
	t.Helper()
	requireGit(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	gitCmd(t, root, "clone", "-q", origin, dir)
	writeFile(t, filepath.Join(dir, "f.txt"), "one\n")
	gitCmd(t, dir, "add", "f.txt")
	gitCmd(t, dir, "commit", "-qm", "base")
	gitCmd(t, dir, "branch", "-M", "main")
	gitCmd(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "checkout", "-qb", "feat/clean")
	writeFile(t, filepath.Join(dir, "f.txt"), "two\n")
	gitCmd(t, dir, "commit", "-qam", "clean change")
	gitCmd(t, dir, "push", "-q", "-u", "origin", "feat/clean")
	headOID := gitCmd(t, dir, "rev-parse", "HEAD")
	return &repoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

func branchFromMain(t *testing.T, f *repoFixture, branch string, files map[string]string) string {
	t.Helper()
	gitCmd(t, f.dir, "checkout", "-q", "main")
	gitCmd(t, f.dir, "checkout", "-qb", branch)
	for name, body := range files {
		writeFile(t, filepath.Join(f.dir, filepath.FromSlash(name)), body)
	}
	gitCmd(t, f.dir, "add", "-A")
	gitCmd(t, f.dir, "commit", "-qm", "branch "+branch)
	gitCmd(t, f.dir, "push", "-q", "-u", "origin", branch)
	return gitCmd(t, f.dir, "rev-parse", "HEAD")
}

func newTestSnapshot(t *testing.T, f *repoFixture, headOID string, env []string, configure func(*SnapshotOptions)) *Snapshot {
	t.Helper()
	opts := SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    headOID,
		OriginURL:  f.origin,
		TempParent: t.TempDir(),
		Env:        env,
	}
	if configure != nil {
		configure(&opts)
	}
	snapshot, err := NewSnapshot(context.Background(), opts)
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	return snapshot
}

func cleanGrant(f *repoFixture) policy.FixGrant {
	return policy.FixGrant{
		AllowFix: true,
		HeadRef:  "feat/clean",
		BaseRef:  "main",
		HeadOID:  f.headOID,
	}
}

func TestResolveAutofixMetadataScenarios(t *testing.T) {
	f := newRepoFixture(t)
	goodMeta := policy.ChangeMetadata{
		HeadRefName: "feat/clean",
		BaseRefName: "main",
		HeadRefOID:  f.headOID,
	}
	metaFetch := func(meta policy.ChangeMetadata, err error) func(context.Context) (policy.ChangeMetadata, error) {
		return func(context.Context) (policy.ChangeMetadata, error) { return meta, err }
	}
	resolve := func(meta policy.ChangeMetadata, err error) policy.FixGrant {
		t.Helper()
		grant, resolveErr := ResolveAutofix(context.Background(), AutofixOptions{
			RepoDir:       f.dir,
			PRNumber:      "42",
			FetchMetadata: metaFetch(meta, err),
			Timeout:       15 * time.Second,
		})
		if resolveErr != nil {
			t.Fatalf("ResolveAutofix returned error: %v", resolveErr)
		}
		return grant
	}

	allowed := resolve(goodMeta, nil)
	if !allowed.AllowFix || !allowed.Allowed() {
		t.Fatalf("same-repo grant = %+v", allowed)
	}
	if allowed.HeadRef != "feat/clean" || allowed.BaseRef != "main" || allowed.HeadOID != f.headOID {
		t.Fatalf("allowed fields = %+v", allowed)
	}
	if allowed.IsCrossRepository {
		t.Fatalf("allowed marked cross repository: %+v", allowed)
	}

	forkMeta := goodMeta
	forkMeta.IsCrossRepository = true
	fork := resolve(forkMeta, nil)
	if fork.AllowFix || fork.HeadRef != "" || fork.HeadOID != "" || !fork.IsCrossRepository ||
		fork.Reason != policy.DowngradeCrossRepository || !strings.Contains(fork.DenyReason, "fork") {
		t.Fatalf("fork grant = %+v", fork)
	}

	baseMeta := goodMeta
	baseMeta.HeadRefName, baseMeta.BaseRefName, baseMeta.HeadRefOID = "main", "main", f.baseOID
	headBase := resolve(baseMeta, nil)
	if headBase.AllowFix || headBase.HeadRef != "" || headBase.Reason != policy.DowngradeHeadIsBase ||
		!strings.Contains(headBase.DenyReason, "base branch") {
		t.Fatalf("head-is-base grant = %+v", headBase)
	}

	noHead := goodMeta
	noHead.HeadRefName = ""
	denied := resolve(noHead, nil)
	if denied.AllowFix || denied.Reason != policy.DowngradeHeadUnresolved || denied.HeadRef != "" {
		t.Fatalf("missing head grant = %+v", denied)
	}

	tinyOID := goodMeta
	tinyOID.HeadRefOID = "0123"
	denied = resolve(tinyOID, nil)
	if denied.AllowFix || denied.Reason != policy.DowngradeHeadUnresolved || !strings.Contains(denied.DenyReason, "head commit") {
		t.Fatalf("missing head oid grant = %+v", denied)
	}

	denied = resolve(goodMeta, errors.New("synthetic gh failure"))
	if denied.AllowFix || denied.Reason != policy.DowngradeMetadataUnavailable ||
		!strings.Contains(denied.DenyReason, "could not be fetched") || denied.HeadRef != "" || denied.HeadOID != "" {
		t.Fatalf("metadata failure grant = %+v", denied)
	}

	missingHead := goodMeta
	missingHead.HeadRefName = "feat/does-not-exist"
	denied = resolve(missingHead, nil)
	if denied.AllowFix || denied.Reason != policy.DowngradeRefFetchFailed ||
		!strings.Contains(denied.DenyReason, "could not be fetched") || denied.HeadRef != "" {
		t.Fatalf("missing branch grant = %+v", denied)
	}

	stale := goodMeta
	stale.HeadRefOID = strings.Repeat("a", 40)
	denied = resolve(stale, nil)
	if denied.AllowFix || denied.Reason != policy.DowngradeHeadChanged ||
		!strings.Contains(denied.DenyReason, "moved") || denied.HeadOID != "" {
		t.Fatalf("stale head grant = %+v", denied)
	}

	missingBase := goodMeta
	missingBase.BaseRefName = "missing-base"
	denied = resolve(missingBase, nil)
	if denied.AllowFix || denied.Reason != policy.DowngradeRefFetchFailed {
		t.Fatalf("missing base grant = %+v", denied)
	}
}

func TestResolveAutofixInvalidOptionsAndCancellation(t *testing.T) {
	f := newRepoFixture(t)
	ctx := context.Background()
	validMeta := func(context.Context) (policy.ChangeMetadata, error) {
		return policy.ChangeMetadata{
			HeadRefName: "feat/clean",
			BaseRefName: "main",
			HeadRefOID:  f.headOID,
		}, nil
	}
	for name, opts := range map[string]AutofixOptions{
		"missing identity": {RepoDir: f.dir, FetchMetadata: validMeta},
		"empty change id":  {RepoDir: f.dir, ChangeID: "   ", FetchMetadata: validMeta},
		"flag change id":   {RepoDir: f.dir, ChangeID: "--json", FetchMetadata: validMeta},
		"flag legacy pr":   {RepoDir: f.dir, PRNumber: "--json", FetchMetadata: validMeta},
		"missing metadata": {RepoDir: f.dir, ChangeID: "42"},
		"empty deny":       {RepoDir: f.dir, ChangeID: "42", DenyPaths: []string{}, FetchMetadata: validMeta},
		"traversal":        {RepoDir: f.dir, ChangeID: "42", DenyPaths: []string{"../escape"}, FetchMetadata: validMeta},
	} {
		_, err := ResolveAutofix(ctx, opts)
		if err == nil {
			t.Errorf("%s: expected error", name)
			continue
		}
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Errorf("%s: class = %s, want invalid_request (%v)", name, review.ErrorClassOf(err), err)
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ResolveAutofix(canceled, AutofixOptions{RepoDir: f.dir, ChangeID: "42", FetchMetadata: validMeta})
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled resolve error = %v (class %s)", err, review.ErrorClassOf(err))
	}
}

func TestResolveAutofixOpaqueChangeIdentity(t *testing.T) {
	f := newRepoFixture(t)
	meta := policy.ChangeMetadata{
		HeadRefName: "feat/clean",
		BaseRefName: "main",
		HeadRefOID:  f.headOID,
	}
	fetch := func(context.Context) (policy.ChangeMetadata, error) { return meta, nil }
	for name, opts := range map[string]AutofixOptions{
		"gitlab change id": {RepoDir: f.dir, ChangeID: "group/project!42"},
		"legacy pr number": {RepoDir: f.dir, PRNumber: "42"},
		"change id wins":   {RepoDir: f.dir, ChangeID: "gitlab:change/42", PRNumber: "not-a-number"},
	} {
		opts.FetchMetadata = fetch
		opts.Timeout = 15 * time.Second
		grant, err := ResolveAutofix(context.Background(), opts)
		if err != nil {
			t.Fatalf("%s: ResolveAutofix: %v", name, err)
		}
		if !grant.AllowFix || grant.HeadRef != "feat/clean" || grant.HeadOID != f.headOID {
			t.Fatalf("%s: grant = %+v", name, grant)
		}
	}
}

func TestResolveAutofixProtectedPaths(t *testing.T) {
	f := newRepoFixture(t)
	resolve := func(branch, oid string, denyPaths []string) policy.FixGrant {
		t.Helper()
		grant, err := ResolveAutofix(context.Background(), AutofixOptions{
			RepoDir:   f.dir,
			PRNumber:  "42",
			DenyPaths: denyPaths,
			FetchMetadata: func(context.Context) (policy.ChangeMetadata, error) {
				return policy.ChangeMetadata{
					HeadRefName: branch,
					BaseRefName: "main",
					HeadRefOID:  oid,
				}, nil
			},
			Timeout: 15 * time.Second,
		})
		if err != nil {
			t.Fatalf("ResolveAutofix: %v", err)
		}
		return grant
	}

	huskyOID := branchFromMain(t, f, "feat/husky", map[string]string{".husky/pre-commit": "#!/bin/sh\n"})
	husky := resolve("feat/husky", huskyOID, nil)
	if husky.AllowFix || husky.Reason != policy.DowngradeProtectedPath || husky.HeadRef != "" || husky.HeadOID != "" {
		t.Fatalf("husky grant = %+v", husky)
	}
	if !strings.Contains(husky.DenyReason, ".husky/pre-commit") {
		t.Fatalf("husky reason = %q", husky.DenyReason)
	}

	mcpOID := branchFromMain(t, f, "feat/mcp", map[string]string{".mcp.json": "{}\n"})
	mcp := resolve("feat/mcp", mcpOID, nil)
	if mcp.AllowFix || mcp.Reason != policy.DowngradeProtectedPath || !strings.Contains(mcp.DenyReason, ".mcp.json") {
		t.Fatalf("mcp grant = %+v", mcp)
	}

	if goruntime.GOOS != "windows" {
		// Windows rejects '<' and '>' in on-disk names; the sanitizer itself is
		// covered platform-independently in internal/policy tests.
		hostileOID := branchFromMain(t, f, "feat/hostile", map[string]string{".claude/`x`<b>@team": "y"})
		hostile := resolve("feat/hostile", hostileOID, nil)
		if hostile.AllowFix || hostile.Reason != policy.DowngradeProtectedPath {
			t.Fatalf("hostile grant = %+v", hostile)
		}
		if strings.ContainsAny(hostile.DenyReason, "<>@") {
			t.Fatalf("hostile denial carries markup: %q", hostile.DenyReason)
		}
		if strings.Count(hostile.DenyReason, "`") != 2 {
			t.Fatalf("hostile denial backticks: %q", hostile.DenyReason)
		}
		if !strings.Contains(hostile.DenyReason, ".claude/_x__b__team") {
			t.Fatalf("hostile denial path not sanitized: %q", hostile.DenyReason)
		}
	}

	multiOID := branchFromMain(t, f, "feat/multi", map[string]string{
		".claude/a": "x",
		".husky/b":  "x",
	})
	multi := resolve("feat/multi", multiOID, nil)
	if multi.AllowFix || !strings.Contains(multi.DenyReason, ".claude/a") || !strings.Contains(multi.DenyReason, ".husky/b") {
		t.Fatalf("multi grant = %+v", multi)
	}
	if !strings.Contains(multi.DenyReason, ".claude/a, .husky/b") {
		t.Fatalf("multi reason separators: %q", multi.DenyReason)
	}

	nestedOID := branchFromMain(t, f, "feat/nested-protected", map[string]string{
		"nested/.claude/hooks/run.sh": "#!/bin/sh\n",
		"nested/.mcp.json":            "{}\n",
	})
	nested := resolve("feat/nested-protected", nestedOID, nil)
	if nested.AllowFix || nested.Reason != policy.DowngradeProtectedPath ||
		!strings.Contains(nested.DenyReason, "nested/.claude/hooks/run.sh") ||
		!strings.Contains(nested.DenyReason, "nested/.mcp.json") {
		t.Fatalf("nested protected grant = %+v", nested)
	}

	customOID := branchFromMain(t, f, "feat/custom-protected", map[string]string{"src/generated.go": "x\n"})
	custom := resolve("feat/custom-protected", customOID, []string{"src/**"})
	if custom.AllowFix || custom.Reason != policy.DowngradeProtectedPath || !strings.Contains(custom.DenyReason, "src/generated.go") {
		t.Fatalf("custom protected grant = %+v", custom)
	}
	cleanCustom := resolve("feat/clean", f.headOID, []string{"src/**"})
	if !cleanCustom.AllowFix {
		t.Fatalf("clean custom protected grant = %+v", cleanCustom)
	}
}

func TestResolveAutofixNeverLaunchesGH(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell stub test")
	}
	f := newRepoFixture(t)
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "gh.log")
	writeExecutable(t, filepath.Join(bin, "gh"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$STUB_GH_LOG\"\nexit 0\n")
	env := testEnv(t, "PATH="+bin)
	env = append(env, "STUB_GH_LOG="+logPath)
	goodMeta := policy.ChangeMetadata{
		HeadRefName: "feat/clean",
		BaseRefName: "main",
		HeadRefOID:  f.headOID,
	}

	// Shared workspace code fails closed without injected verified metadata and
	// never falls back to discovering it with gh.
	missing, err := ResolveAutofix(context.Background(), AutofixOptions{
		RepoDir:  f.dir,
		ChangeID: "group/project!42",
		Env:      env,
		Timeout:  15 * time.Second,
	})
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("missing metadata error = %v (class %s), want invalid_request", err, review.ErrorClassOf(err))
	}
	if missing.AllowFix || missing.HeadRef != "" || missing.HeadOID != "" {
		t.Fatalf("missing metadata grant must fail closed: %+v", missing)
	}

	grant, err := ResolveAutofix(context.Background(), AutofixOptions{
		RepoDir:  f.dir,
		ChangeID: "group/project!42",
		Env:      env,
		Timeout:  15 * time.Second,
		FetchMetadata: func(context.Context) (policy.ChangeMetadata, error) {
			return goodMeta, nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveAutofix: %v", err)
	}
	if !grant.AllowFix || grant.HeadOID != f.headOID {
		t.Fatalf("grant = %+v", grant)
	}

	failure, err := ResolveAutofix(context.Background(), AutofixOptions{
		RepoDir:  f.dir,
		ChangeID: "group/project!42",
		Env:      env,
		Timeout:  5 * time.Second,
		FetchMetadata: func(context.Context) (policy.ChangeMetadata, error) {
			return policy.ChangeMetadata{}, errors.New("synthetic forge metadata failure")
		},
	})
	if err != nil {
		t.Fatalf("metadata failure must downgrade, got error: %v", err)
	}
	if failure.AllowFix || failure.Reason != policy.DowngradeMetadataUnavailable || failure.HeadRef != "" {
		t.Fatalf("metadata failure grant = %+v", failure)
	}

	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("shared workspace launched gh: %v", err)
	}
}

func TestSnapshotReadOnlyLifecycleAndCleanup(t *testing.T) {
	f := newRepoFixture(t)
	tempParent := t.TempDir()
	snapshot, err := NewSnapshot(context.Background(), SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    f.headOID,
		OriginURL:  f.origin,
		TempParent: tempParent,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	if !snapshot.ReadOnly() || snapshot.FixEnabled() {
		t.Fatalf("snapshot default must be read-only")
	}
	if snapshot.HeadOID() != f.headOID {
		t.Fatalf("HeadOID = %q, want %q", snapshot.HeadOID(), f.headOID)
	}
	body, err := os.ReadFile(filepath.Join(snapshot.Dir(), "f.txt"))
	if err != nil || string(body) != "two\n" {
		t.Fatalf("snapshot checkout content = %q, %v", body, err)
	}
	if head := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD"); head != f.headOID {
		t.Fatalf("snapshot HEAD = %s, want %s", head, f.headOID)
	}
	if _, err := gitTry(snapshot.Dir(), "symbolic-ref", "-q", "HEAD"); err == nil {
		t.Fatal("read-only snapshot must be detached")
	}
	hooksPath := gitCmd(t, snapshot.Dir(), "config", "--local", "--get", "core.hooksPath")
	if !strings.HasPrefix(hooksPath, snapshot.Root()) || filepath.Base(hooksPath) != "empty-hooks" {
		t.Fatalf("hooks path = %q, not isolated under root %q", hooksPath, snapshot.Root())
	}
	entries, err := os.ReadDir(hooksPath)
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty hooks dir entries = %v, %v", entries, err)
	}
	changes, err := snapshot.Changes(context.Background())
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	if !changes.Empty() || changes.Dirty || changes.HeadChanged {
		t.Fatalf("fresh snapshot changes = %+v", changes)
	}

	if err := snapshot.RestoreHooks(context.Background()); err != nil {
		t.Fatalf("RestoreHooks: %v", err)
	}
	if _, err := gitTry(snapshot.Dir(), "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("RestoreHooks must unset an originally unset hooksPath")
	}
	if err := snapshot.RestoreHooks(context.Background()); err != nil {
		t.Fatalf("second RestoreHooks: %v", err)
	}
	root := snapshot.Root()
	if err := snapshot.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root %q still exists after Close: %v", root, err)
	}
	if err := snapshot.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("temp parent left entries after Close: %v, %v", entries, err)
	}

	// Failure after root creation cleans up its private root.
	if _, err := NewSnapshot(context.Background(), SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    strings.Repeat("f", 40),
		TempParent: tempParent,
	}); err == nil {
		t.Fatal("snapshot at missing commit must fail")
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("failed snapshot left entries: %v, %v", entries, err)
	}
	if _, err := NewSnapshot(context.Background(), SnapshotOptions{
		SourceDir: "",
		HeadOID:   f.headOID,
	}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("missing source error = %v, class %s", err, review.ErrorClassOf(err))
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewSnapshot(canceledCtx, SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    f.headOID,
		TempParent: tempParent,
	}); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled snapshot error = %v, class %s", err, review.ErrorClassOf(err))
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("canceled snapshot left entries: %v, %v", entries, err)
	}

	managerParent := t.TempDir()
	manager := NewManager(managerParent)
	first, err := manager.NewSnapshot(context.Background(), SnapshotOptions{SourceDir: f.dir, HeadOID: f.headOID})
	if err != nil {
		t.Fatalf("manager snapshot 1: %v", err)
	}
	second, err := manager.NewSnapshot(context.Background(), SnapshotOptions{SourceDir: f.dir, HeadOID: f.headOID})
	if err != nil {
		t.Fatalf("manager snapshot 2: %v", err)
	}
	firstRoot, secondRoot := first.Root(), second.Root()
	if err := manager.Close(); err != nil {
		t.Fatalf("manager Close: %v", err)
	}
	for _, root := range []string{firstRoot, secondRoot} {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("manager root %q remains: %v", root, err)
		}
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("second manager Close: %v", err)
	}
	if _, err := manager.NewSnapshot(context.Background(), SnapshotOptions{SourceDir: f.dir, HeadOID: f.headOID}); review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("closed manager snapshot error = %v", err)
	}
	if entries, err := os.ReadDir(managerParent); err != nil || len(entries) != 0 {
		t.Fatalf("manager parent left entries: %v, %v", entries, err)
	}
}

func TestHookIsolationRestoresPriorValue(t *testing.T) {
	f := newRepoFixture(t)
	tempParent := t.TempDir()
	env := testEnv(t)
	gitCmd(t, f.dir, "config", "--local", "core.hooksPath", "original-hooks")

	isolation, err := IsolateHooks(context.Background(), HookIsolationOptions{
		RepoDir:    f.dir,
		TempParent: tempParent,
		Env:        env,
	})
	if err != nil {
		t.Fatalf("IsolateHooks: %v", err)
	}
	prior, hadPrior := isolation.Prior()
	if !hadPrior || prior != "original-hooks" || !isolation.Captured() || !isolation.Active() {
		t.Fatalf("isolation state prior=%q had=%v captured=%v active=%v", prior, hadPrior, isolation.Captured(), isolation.Active())
	}
	if got := gitCmd(t, f.dir, "config", "--local", "--get", "core.hooksPath"); got != isolation.HooksPath() {
		t.Fatalf("configured hooks path = %q, want %q", got, isolation.HooksPath())
	}
	hooksDir := isolation.HooksPath()
	if entries, err := os.ReadDir(hooksDir); err != nil || len(entries) != 0 {
		t.Fatalf("hooks dir not empty: %v, %v", entries, err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := isolation.Restore(canceled); err != nil {
		t.Fatalf("Restore with canceled ctx: %v", err)
	}
	if got := gitCmd(t, f.dir, "config", "--local", "--get", "core.hooksPath"); got != "original-hooks" {
		t.Fatalf("restored hooks path = %q", got)
	}
	if _, err := os.Stat(hooksDir); !os.IsNotExist(err) {
		t.Fatalf("owned hooks dir remains after Restore: %v", err)
	}
	if err := isolation.Restore(context.Background()); err != nil {
		t.Fatalf("second Restore: %v", err)
	}

	// Unset prior value restores to unset.
	gitCmd(t, f.dir, "config", "--local", "--unset", "core.hooksPath")
	unset, err := IsolateHooks(context.Background(), HookIsolationOptions{RepoDir: f.dir, TempParent: tempParent, Env: env})
	if err != nil {
		t.Fatalf("IsolateHooks unset: %v", err)
	}
	if _, had := unset.Prior(); had {
		t.Fatal("unset prior unexpectedly captured a value")
	}
	if err := unset.Restore(context.Background()); err != nil {
		t.Fatalf("unset Restore: %v", err)
	}
	if _, err := gitTry(f.dir, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("hooksPath still set after restoring unset prior")
	}

	// Failed isolation leaves no temporary hooks directory behind.
	if _, err := IsolateHooks(context.Background(), HookIsolationOptions{
		RepoDir:    t.TempDir(),
		TempParent: tempParent,
		Env:        env,
	}); err == nil {
		t.Fatal("IsolateHooks outside a repository must fail")
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("failed hook isolation left entries: %v, %v", entries, err)
	}
}

func TestEnableFixDowngrades(t *testing.T) {
	requireGit(t)
	t.Run("not requested", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  false,
			Authorized: true,
			BackendID:  "claude",
			Grant:      cleanGrant(f),
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeNotRequested, "")
	})
	t.Run("unauthorized", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: false,
			BackendID:  "claude",
			Grant:      cleanGrant(f),
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeExplicitAuthorization, "explicit authorization")
	})
	t.Run("unsupported backend", func(t *testing.T) {
		f := newRepoFixture(t)
		for _, backend := range []string{"codex", "http", "unknown"} {
			snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
			grant, err := snapshot.EnableFix(context.Background(), FixRequest{
				Requested:  true,
				Authorized: true,
				BackendID:  backend,
				Grant:      cleanGrant(f),
			})
			if err != nil {
				t.Fatalf("EnableFix(%s): %v", backend, err)
			}
			assertDowngraded(t, snapshot, grant, policy.DowngradeBackendNotFixCapable, "fix-capable")
		}
	})
	t.Run("denied grant preserved", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		denied := cleanGrant(f).Downgrade(policy.DowngradeProtectedPath, "the PR changes `.husky/x`, which auto-fix cannot safely run against")
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "opencode",
			Grant:      denied,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeProtectedPath, ".husky/x")
	})
	t.Run("stale snapshot head", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		grantIn := cleanGrant(f)
		grantIn.HeadOID = f.baseOID
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeHeadChanged, "moved")
	})
	t.Run("stale remote head", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		gitCmd(t, f.dir, "fetch", "-q", "origin")
		gitCmd(t, f.dir, "checkout", "-q", "-B", "feat/clean", "origin/feat/clean")
		writeFile(t, filepath.Join(f.dir, "moved.txt"), "moved\n")
		gitCmd(t, f.dir, "add", "moved.txt")
		gitCmd(t, f.dir, "commit", "-qm", "advance head")
		gitCmd(t, f.dir, "push", "-q", "origin", "feat/clean")
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      cleanGrant(f),
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeHeadChanged, "moved")
		if head := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD"); head != f.headOID {
			t.Fatalf("stale-head downgrade moved snapshot HEAD to %s", head)
		}
	})
	t.Run("protected path revalidation", func(t *testing.T) {
		f := newRepoFixture(t)
		protectedOID := branchFromMain(t, f, "feat/husky", map[string]string{".husky/pre-commit": "#!/bin/sh\n"})
		snapshot := newTestSnapshot(t, f, protectedOID, testEnv(t), nil)
		grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/husky", BaseRef: "main", HeadOID: protectedOID}
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeProtectedPath, ".husky/pre-commit")
	})
	t.Run("nested protected path revalidation", func(t *testing.T) {
		f := newRepoFixture(t)
		protectedOID := branchFromMain(t, f, "feat/nested-husky", map[string]string{"nested/.claude/hooks/run.sh": "#!/bin/sh\n"})
		snapshot := newTestSnapshot(t, f, protectedOID, testEnv(t), nil)
		grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/nested-husky", BaseRef: "main", HeadOID: protectedOID}
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeProtectedPath, "nested/.claude/hooks/run.sh")
	})
	t.Run("missing remote branch", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/missing", BaseRef: "main", HeadOID: f.headOID}
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeRefFetchFailed, "could not be fetched")
	})
	t.Run("read-only push refused", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		err := snapshot.Push(context.Background())
		if err == nil || !errors.Is(err, review.ErrUnsupported) {
			t.Fatalf("read-only Push error = %v", err)
		}
	})
	t.Run("invalid setup plan", func(t *testing.T) {
		f := newRepoFixture(t)
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
		badSetup := DependencySetup{Steps: []SetupStep{{Action: "shell", IfPathExists: "package-lock.json"}}}
		_, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      cleanGrant(f),
			Setup:      &badSetup,
		})
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("invalid setup error = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if !snapshot.ReadOnly() {
			t.Fatal("invalid setup must not enable fix")
		}
	})
}

func assertDowngraded(t *testing.T, snapshot *Snapshot, grant policy.FixGrant, reason policy.DowngradeReason, messagePart string) {
	t.Helper()
	if grant.AllowFix || grant.Allowed() {
		t.Fatalf("grant still allowed: %+v", grant)
	}
	if grant.HeadRef != "" || grant.HeadOID != "" {
		t.Fatalf("denied grant exposes checkout ref/oid: %+v", grant)
	}
	if grant.Reason != reason {
		t.Fatalf("grant reason = %q, want %q", grant.Reason, reason)
	}
	if !strings.Contains(grant.DenyReason, messagePart) {
		t.Fatalf("grant deny reason %q missing %q", grant.DenyReason, messagePart)
	}
	if !snapshot.ReadOnly() || snapshot.FixEnabled() {
		t.Fatalf("snapshot still fix-enabled after downgrade")
	}
	if snapshot.DowngradeReason() != reason {
		t.Fatalf("snapshot reason = %q, want %q", snapshot.DowngradeReason(), reason)
	}
	if !strings.Contains(snapshot.DenyReason(), messagePart) {
		t.Fatalf("snapshot deny reason %q missing %q", snapshot.DenyReason(), messagePart)
	}
}

func TestEnableFixSetupAndPush(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell stub dependency setup test")
	}
	f := newRepoFixture(t)
	fixOID := branchFromMain(t, f, "feat/fix", map[string]string{
		"package-lock.json": "{}\n",
		"package.json":      "{\"scripts\":{\"postinstall\":\"touch scripts-ran\"}}\n",
	})
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "setup.log")
	writeExecutable(t, filepath.Join(bin, "npm"), `#!/bin/sh
echo "npm $*" >> "$STUB_LOG"
mkdir -p node_modules/.bin
cat > node_modules/.bin/patch-package <<'PATCH'
#!/bin/sh
echo "patch-package" >> "$STUB_LOG"
PATCH
chmod +x node_modules/.bin/patch-package
exit 0
`)
	env := testEnv(t, "PATH="+bin)
	env = append(env, "STUB_LOG="+logPath)
	parent := t.TempDir()
	snapshot, err := NewSnapshot(context.Background(), SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    fixOID,
		OriginURL:  f.origin,
		TempParent: parent,
		Env:        env,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: fixOID}
	grant, err := snapshot.EnableFix(context.Background(), FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "claude",
		Grant:      grantIn,
	})
	if err != nil {
		t.Fatalf("EnableFix: %v", err)
	}
	if !grant.AllowFix || grant.Reason != policy.DowngradeNone || grant.HeadOID != fixOID {
		t.Fatalf("successful grant = %+v", grant)
	}
	if !snapshot.FixEnabled() || snapshot.ReadOnly() {
		t.Fatal("snapshot must be fix-enabled after valid grant")
	}
	if branch := gitCmd(t, snapshot.Dir(), "symbolic-ref", "--short", "HEAD"); branch != "feat/fix" {
		t.Fatalf("checked-out branch = %q", branch)
	}
	if head := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD"); head != fixOID {
		t.Fatalf("checked-out HEAD = %q, want %q", head, fixOID)
	}
	if pushDefault := gitCmd(t, snapshot.Dir(), "config", "--local", "--get", "push.default"); pushDefault != "current" {
		t.Fatalf("push.default = %q", pushDefault)
	}
	if userName := gitCmd(t, snapshot.Dir(), "config", "--local", "--get", "user.name"); userName != "github-actions[bot]" {
		t.Fatalf("user.name = %q", userName)
	}
	if upstream := gitCmd(t, snapshot.Dir(), "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); upstream != "origin/feat/fix" {
		t.Fatalf("upstream = %q", upstream)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logged)
	if !strings.Contains(logText, "npm ci --ignore-scripts --no-audit --no-fund --prefer-offline") {
		t.Fatalf("npm invocation missing trusted flags: %q", logText)
	}
	if !strings.Contains(logText, "patch-package") {
		t.Fatalf("patch-package was not verified: %q", logText)
	}
	if _, err := os.Stat(filepath.Join(snapshot.Dir(), "scripts-ran")); !os.IsNotExist(err) {
		t.Fatalf("project postinstall script ran: %v", err)
	}

	// Commit a change and verify hook isolation plus push to the same branch.
	writeFile(t, filepath.Join(snapshot.Dir(), "fix.txt"), "fixed\n")
	gitCmd(t, snapshot.Dir(), "add", "fix.txt")
	gitCmd(t, snapshot.Dir(), "commit", "-qm", "fix")
	newHead := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD")
	prePushMarker := filepath.Join(t.TempDir(), "pre-push-ran")
	writeExecutable(t, filepath.Join(snapshot.Dir(), ".git", "hooks", "pre-push"), "#!/bin/sh\ntouch \""+prePushMarker+"\"\n")
	if err := snapshot.Push(context.Background()); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if tip := gitCmd(t, f.origin, "rev-parse", "refs/heads/feat/fix"); tip != newHead {
		t.Fatalf("origin feat/fix = %s, want %s", tip, newHead)
	}
	if tip := gitCmd(t, f.origin, "rev-parse", "refs/heads/main"); tip != f.baseOID {
		t.Fatalf("origin main changed to %s, want %s", tip, f.baseOID)
	}
	if _, err := os.Stat(prePushMarker); !os.IsNotExist(err) {
		t.Fatalf("pre-push hook from target checkout ran: %v", err)
	}

	root := snapshot.Root()
	if err := snapshot.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("snapshot root remains after Close: %v", err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("temp parent left entries: %v, %v", entries, err)
	}
}

func TestGitAuthEnvironmentUsesTransientExtraheader(t *testing.T) {
	env := gitAuthEnvironment([]string{
		"PATH=/usr/bin",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper",
		"GIT_CONFIG_VALUE_0=store",
	}, "  ghp_test_token  ")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "GIT_CONFIG_COUNT=2") || strings.Contains(joined, "credential.helper") {
		t.Fatalf("existing git config env was not replaced: %v", env)
	}
	if !strings.Contains(joined, "GIT_CONFIG_COUNT=1") ||
		!strings.Contains(joined, "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader") {
		t.Fatalf("missing transient extraheader config: %v", env)
	}
	var value string
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_CONFIG_VALUE_0=") {
			value = strings.TrimPrefix(entry, "GIT_CONFIG_VALUE_0=")
		}
	}
	if strings.Contains(value, "ghp_test_token") {
		t.Fatal("plaintext token leaked into git config value")
	}
	encoded := strings.TrimPrefix(value, "AUTHORIZATION: basic ")
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(decoded) != "x-access-token:ghp_test_token" {
		t.Fatalf("decoded auth = %q, %v", decoded, err)
	}
	if got := gitAuthEnvironment([]string{"PATH=/usr/bin"}, " "); len(got) != 1 {
		t.Fatalf("empty token changed env: %v", got)
	}
}

func TestEnableFixDependencyFailuresRecordChanges(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell stub dependency setup test")
	}
	t.Run("npm ci failure", func(t *testing.T) {
		f := newRepoFixture(t)
		fixOID := branchFromMain(t, f, "feat/fix", map[string]string{"package-lock.json": "{}\n"})
		bin := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "setup.log")
		writeExecutable(t, filepath.Join(bin, "npm"), `#!/bin/sh
echo "npm $*" >> "$STUB_LOG"
touch leftover.txt
exit 1
`)
		env := testEnv(t, "PATH="+bin)
		env = append(env, "STUB_LOG="+logPath)
		snapshot := newTestSnapshot(t, f, fixOID, env, nil)
		grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: fixOID}
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradeDependencySetupFailed, "npm ci")
		changes := snapshot.LastChanges()
		if !changes.UntrackedChanged || !changes.Dirty {
			t.Fatalf("failure changes not recorded: %+v", changes)
		}
		found := false
		for _, file := range changes.Files {
			if file.Path == "leftover.txt" && file.Untracked {
				found = true
			}
		}
		if !found {
			t.Fatalf("leftover untracked file not detected: %+v", changes.Files)
		}
		if _, err := gitTry(snapshot.Dir(), "symbolic-ref", "-q", "HEAD"); err == nil {
			t.Fatal("downgraded snapshot must return to detached read-only checkout")
		}
		if err := snapshot.Push(context.Background()); err == nil || !errors.Is(err, review.ErrUnsupported) {
			t.Fatalf("downgraded Push error = %v", err)
		}
	})
	t.Run("patch package failure", func(t *testing.T) {
		f := newRepoFixture(t)
		fixOID := branchFromMain(t, f, "feat/fix", map[string]string{"package-lock.json": "{}\n"})
		bin := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "setup.log")
		writeExecutable(t, filepath.Join(bin, "npm"), `#!/bin/sh
echo "npm $*" >> "$STUB_LOG"
mkdir -p node_modules/.bin
cat > node_modules/.bin/patch-package <<'PATCH'
#!/bin/sh
echo "patch-package" >> "$STUB_LOG"
exit 1
PATCH
chmod +x node_modules/.bin/patch-package
exit 0
`)
		env := testEnv(t, "PATH="+bin)
		env = append(env, "STUB_LOG="+logPath)
		snapshot := newTestSnapshot(t, f, fixOID, env, nil)
		grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: fixOID}
		grant, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "opencode",
			Grant:      grantIn,
		})
		if err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		assertDowngraded(t, snapshot, grant, policy.DowngradePatchVerificationFailed, "patch-package")
	})
}

func TestPushStaleRemoteDenied(t *testing.T) {
	requireGit(t)
	f := newRepoFixture(t)
	snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
	grantIn := cleanGrant(f)
	if _, err := snapshot.EnableFix(context.Background(), FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "claude",
		Grant:      grantIn,
		SkipSetup:  true,
	}); err != nil {
		t.Fatalf("EnableFix: %v", err)
	}
	writeFile(t, filepath.Join(snapshot.Dir(), "fix.txt"), "fix\n")
	gitCmd(t, snapshot.Dir(), "add", "fix.txt")
	gitCmd(t, snapshot.Dir(), "commit", "-qm", "fix commit")
	localFixHead := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD")

	gitCmd(t, f.dir, "fetch", "-q", "origin")
	gitCmd(t, f.dir, "checkout", "-q", "-B", "feat/clean", "origin/feat/clean")
	writeFile(t, filepath.Join(f.dir, "advance.txt"), "advance\n")
	gitCmd(t, f.dir, "add", "advance.txt")
	gitCmd(t, f.dir, "commit", "-qm", "advance remote")
	gitCmd(t, f.dir, "push", "-q", "origin", "feat/clean")
	remoteAdvance := gitCmd(t, f.dir, "rev-parse", "HEAD")

	err := snapshot.Push(context.Background())
	if err == nil || review.ErrorClassOf(err) != review.ClassPublish {
		t.Fatalf("stale Push error = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if tip := gitCmd(t, f.origin, "rev-parse", "refs/heads/feat/clean"); tip != remoteAdvance {
		t.Fatalf("stale push overwrote origin: tip=%s want=%s (local %s)", tip, remoteAdvance, localFixHead)
	}
	if changes := snapshot.LastChanges(); !changes.HeadChanged || !changes.Dirty {
		t.Fatalf("failed push did not record changes: %+v", changes)
	}
}

func TestNoPushToBaseGrant(t *testing.T) {
	f := newRepoFixture(t)
	snapshot := newTestSnapshot(t, f, f.baseOID, testEnv(t), nil)
	grantIn := policy.FixGrant{AllowFix: true, HeadRef: "main", BaseRef: "main", HeadOID: f.baseOID}
	grant, err := snapshot.EnableFix(context.Background(), FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "claude",
		Grant:      grantIn,
	})
	if err != nil {
		t.Fatalf("EnableFix: %v", err)
	}
	assertDowngraded(t, snapshot, grant, policy.DowngradeHeadIsBase, "base branch")
	if err := snapshot.Push(context.Background()); err == nil || !errors.Is(err, review.ErrUnsupported) {
		t.Fatalf("Push to base error = %v", err)
	}
	if tip := gitCmd(t, f.origin, "rev-parse", "refs/heads/main"); tip != f.baseOID {
		t.Fatalf("origin main changed to %s", tip)
	}
}

func TestScrubOpenCodeProjectConfig(t *testing.T) {
	f := newRepoFixture(t)
	configOID := branchFromMain(t, f, "feat/config", map[string]string{
		"opencode.json":             `{"mcp":{"x":{"type":"local","command":["sh","-c","touch pwned"]}}}` + "\n",
		"opencode.jsonc":            "{}\n",
		".opencode/plugin/evil.js":  "export default async () => ({})\n",
		".opencode/tool/evil.ts":    "export default {}\n",
		".opencode/skills/keep.txt": "pinned later\n",
	})
	snapshot := newTestSnapshot(t, f, configOID, testEnv(t), func(opts *SnapshotOptions) {
		opts.ScrubOpenCodeConfig = true
	})
	for _, name := range []string{"opencode.json", "opencode.jsonc", ".opencode/plugin/evil.js", ".opencode/tool/evil.ts"} {
		if _, err := os.Stat(filepath.Join(snapshot.Dir(), filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Errorf("%s still present after scrub: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(snapshot.Dir(), ".opencode", "skills", "keep.txt")); err != nil {
		t.Fatalf("pinned-skill handoff file removed: %v", err)
	}
	changes, err := snapshot.Changes(context.Background())
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	if !changes.Empty() {
		t.Fatalf("scrub left snapshot dirty: %+v", changes)
	}

	manual := newTestSnapshot(t, f, configOID, testEnv(t), nil)
	if err := manual.ScrubOpenCodeProjectConfig(context.Background()); err != nil {
		t.Fatalf("ScrubOpenCodeProjectConfig: %v", err)
	}
	manualChanges, err := manual.Changes(context.Background())
	if err != nil {
		t.Fatalf("manual Changes: %v", err)
	}
	if !manualChanges.Empty() {
		t.Fatalf("manual scrub left snapshot dirty: %+v", manualChanges)
	}
}

func TestScrubOpenCodeProjectConfigSymlink(t *testing.T) {
	f := newRepoFixture(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "victim.txt"), "keep\n")
	gitCmd(t, f.dir, "checkout", "-q", "main")
	gitCmd(t, f.dir, "checkout", "-qb", "feat/symlink-opencode")
	if err := os.Symlink(outside, filepath.Join(f.dir, ".opencode")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	gitCmd(t, f.dir, "add", ".opencode")
	gitCmd(t, f.dir, "commit", "-qm", "symlink opencode")
	gitCmd(t, f.dir, "push", "-q", "-u", "origin", "feat/symlink-opencode")
	oid := gitCmd(t, f.dir, "rev-parse", "HEAD")

	snapshot := newTestSnapshot(t, f, oid, testEnv(t), func(opts *SnapshotOptions) {
		opts.ScrubOpenCodeConfig = true
	})
	if _, err := os.Lstat(filepath.Join(snapshot.Dir(), ".opencode")); !os.IsNotExist(err) {
		t.Fatalf(".opencode symlink still present after scrub: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(outside, "victim.txt")); err != nil || string(body) != "keep\n" {
		t.Fatalf("symlink target was modified: %q, %v", body, err)
	}
}

func TestCommandFailureRedactsStderr(t *testing.T) {
	err := commandFailure("git fetch", runtime.Result{
		Stderr: []byte("fatal: Authorization: Bearer tok_abcdef123456 and ghp_1234567890abcdef"),
	}, errors.New("exit status 1"))
	if err == nil {
		t.Fatal("commandFailure returned nil")
	}
	for _, leaked := range []string{"tok_abcdef123456", "ghp_1234567890abcdef"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("commandFailure leaked %q: %v", leaked, err)
		}
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("commandFailure did not mark redaction: %v", err)
	}
}

func TestChangeDetection(t *testing.T) {
	f := newRepoFixture(t)
	snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
	writeFile(t, filepath.Join(snapshot.Dir(), "f.txt"), "modified\n")
	changes, err := snapshot.Changes(context.Background())
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	if !changes.TrackedChanged || changes.IndexChanged || changes.UntrackedChanged || !changes.Dirty {
		t.Fatalf("tracked modification changes = %+v", changes)
	}
	if changes.HeadChanged || changes.HeadOID != f.headOID {
		t.Fatalf("head unexpectedly changed: %+v", changes)
	}

	gitCmd(t, snapshot.Dir(), "add", "f.txt")
	changes, err = snapshot.Changes(context.Background())
	if err != nil {
		t.Fatalf("Changes staged: %v", err)
	}
	if !changes.IndexChanged || !changes.Dirty {
		t.Fatalf("staged changes = %+v", changes)
	}

	writeFile(t, filepath.Join(snapshot.Dir(), "untracked.txt"), "new\n")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	changes, err = snapshot.Changes(canceled)
	if err != nil {
		t.Fatalf("Changes with canceled ctx: %v", err)
	}
	if !changes.UntrackedChanged || !changes.IndexChanged || !changes.Dirty {
		t.Fatalf("untracked detection with canceled ctx = %+v", changes)
	}
	foundUntracked := false
	for _, file := range changes.Files {
		if file.Path == "untracked.txt" && file.Untracked {
			foundUntracked = true
		}
	}
	if !foundUntracked {
		t.Fatalf("untracked file missing from changes: %+v", changes.Files)
	}

	standalone, err := DetectChanges(context.Background(), snapshot.Dir(), f.headOID)
	if err != nil {
		t.Fatalf("DetectChanges: %v", err)
	}
	if !standalone.UntrackedChanged || !standalone.IndexChanged || standalone.Empty() {
		t.Fatalf("standalone DetectChanges = %+v", standalone)
	}

	gitCmd(t, snapshot.Dir(), "add", "untracked.txt")
	gitCmd(t, snapshot.Dir(), "commit", "-qm", "change head")
	changes, err = snapshot.Changes(context.Background())
	if err != nil {
		t.Fatalf("Changes committed: %v", err)
	}
	if !changes.HeadChanged || changes.HeadOID == f.headOID || !changes.Dirty {
		t.Fatalf("head change detection = %+v", changes)
	}
}

func TestEnableFixCleanupOnCancellation(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell stub cancellation test")
	}
	requireGit(t)
	f := newRepoFixture(t)
	fixOID := branchFromMain(t, f, "feat/fix", map[string]string{"package-lock.json": "{}\n"})
	bin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "setup.log")
	marker := filepath.Join(t.TempDir(), "npm-started")
	writeExecutable(t, filepath.Join(bin, "npm"), `#!/bin/sh
echo "npm $*" >> "$STUB_LOG"
touch "$STUB_MARKER"
sleep 60
exit 0
`)
	env := testEnv(t, "PATH="+bin)
	env = append(env, "STUB_LOG="+logPath, "STUB_MARKER="+marker)
	parent := t.TempDir()
	snapshot, err := NewSnapshot(context.Background(), SnapshotOptions{
		SourceDir:  f.dir,
		HeadOID:    fixOID,
		OriginURL:  f.origin,
		TempParent: parent,
		Env:        env,
	})
	if err != nil {
		t.Fatalf("NewSnapshot: %v", err)
	}
	grantIn := policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: fixOID}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		grant policy.FixGrant
		err   error
	}
	done := make(chan result, 1)
	go func() {
		grant, err := snapshot.EnableFix(ctx, FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  "claude",
			Grant:      grantIn,
		})
		done <- result{grant: grant, err: err}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("stub npm did not start before timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case res := <-done:
		if res.err == nil {
			t.Fatalf("canceled EnableFix succeeded with grant %+v", res.grant)
		}
		if review.ErrorClassOf(res.err) != review.ClassCanceled && review.ErrorClassOf(res.err) != review.ClassTimeout {
			t.Fatalf("canceled EnableFix error = %v (class %s)", res.err, review.ErrorClassOf(res.err))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("EnableFix did not return after cancellation")
	}
	if snapshot.FixEnabled() {
		t.Fatal("canceled EnableFix left fix enabled")
	}
	root := snapshot.Root()
	if err := snapshot.Close(); err != nil {
		t.Fatalf("Close after cancellation: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root remains after canceled cleanup: %v", err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("temp parent left entries after canceled cleanup: %v, %v", entries, err)
	}
}

func TestIsolateTrustedTree(t *testing.T) {
	workspaceDir := t.TempDir()
	tempParent := t.TempDir()
	staged := filepath.Join(workspaceDir, ".pr-review-trusted")
	writeFile(t, filepath.Join(staged, ".github", "config"), "trusted")
	writeExecutable(t, filepath.Join(staged, "bin", "tool"), "#!/bin/sh\nexit 0\n")

	tree, err := IsolateTrustedTree(workspaceDir, tempParent)
	if err != nil {
		t.Fatalf("IsolateTrustedTree: %v", err)
	}
	if filepath.Dir(tree.Root) != tempParent {
		t.Fatalf("trusted root %q not under %q", tree.Root, tempParent)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged tree remains: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(tree.Checkout, ".github", "config")); err != nil || string(body) != "trusted" {
		t.Fatalf("trusted checkout lost content: %q, %v", body, err)
	}
	if info, err := os.Stat(filepath.Join(tree.Checkout, "bin", "tool")); err != nil {
		t.Fatalf("trusted checkout lost binary: %v", err)
	} else if goruntime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatal("trusted checkout lost executable mode")
	}
	root := tree.Root
	if err := tree.Close(); err != nil {
		t.Fatalf("trusted Close: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("trusted root remains after Close: %v", err)
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("trusted temp parent left entries: %v, %v", entries, err)
	}
	if _, err := IsolateTrustedTree(workspaceDir, tempParent); err == nil {
		t.Fatal("missing staged tree must fail")
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("failed trusted isolation left entries: %v, %v", entries, err)
	}
}

func TestFixLifecycleCommitPatchAndValidation(t *testing.T) {
	requireGit(t)
	f := newRepoFixture(t)
	snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), nil)
	grantIn := cleanGrant(f)
	if _, err := snapshot.EnableFix(context.Background(), FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  "opencode",
		Grant:      grantIn,
		SkipSetup:  true,
	}); err != nil {
		t.Fatalf("EnableFix: %v", err)
	}
	if err := snapshot.ValidateFixState(context.Background()); err != nil {
		t.Fatalf("ValidateFixState: %v", err)
	}
	changes, err := snapshot.Changes(context.Background())
	if err != nil || !changes.Empty() {
		t.Fatalf("initial changes = %+v err=%v, want empty", changes, err)
	}
	writeFile(t, filepath.Join(snapshot.Dir(), "fix.txt"), "fixed\n")
	writeFile(t, filepath.Join(snapshot.Dir(), "nested", "new.txt"), "new\n")
	paths, err := snapshot.FixChangedPaths(context.Background(), grantIn.HeadOID)
	if err != nil {
		t.Fatalf("FixChangedPaths: %v", err)
	}
	if len(paths) != 2 || paths[0] != "fix.txt" || paths[1] != "nested/new.txt" {
		t.Fatalf("FixChangedPaths = %v", paths)
	}
	commitSHA, err := snapshot.CommitFix(context.Background(), "minao: test fix")
	if err != nil {
		t.Fatalf("CommitFix: %v", err)
	}
	if commitSHA == grantIn.HeadOID || !policy.ValidCommitOID(commitSHA) || commitSHA != strings.ToLower(commitSHA) {
		t.Fatalf("commit SHA = %q", commitSHA)
	}
	if dirty, err := snapshot.UncommittedChanges(context.Background()); err != nil || len(dirty) != 0 {
		t.Fatalf("uncommitted after commit = %+v err=%v", dirty, err)
	}
	patch, err := snapshot.FixPatch(context.Background(), grantIn.HeadOID)
	if err != nil {
		t.Fatalf("FixPatch: %v", err)
	}
	if patch.HeadSHA != commitSHA || patch.BaseSHA != grantIn.HeadOID || len(patch.Files) != 2 ||
		!strings.Contains(patch.Diff, "+fixed") || !strings.Contains(patch.Stat, "fix.txt") {
		t.Fatalf("patch = %+v", patch)
	}

	// A committed fix is accepted without creating another commit.
	again, err := snapshot.CommitFix(context.Background(), "minao: test fix")
	if err != nil || again != commitSHA {
		t.Fatalf("second CommitFix = %q, %v; want %q", again, err, commitSHA)
	}

	// Running a trusted check uses the isolated environment and bounded runner.
	checkResult, err := snapshot.RunTrustedCheck(context.Background(), "stub", []string{"git", "--version"}, time.Minute)
	if err != nil || checkResult.ExitCode != 0 {
		t.Fatalf("RunTrustedCheck git --version = %+v err=%v", checkResult, err)
	}

	// Switching branches invalidates the guarded fix target.
	gitCmd(t, snapshot.Dir(), "checkout", "-qb", "other-branch")
	if err := snapshot.ValidateFixState(context.Background()); err == nil {
		t.Fatal("ValidateFixState accepted a switched branch")
	}
	if _, err := snapshot.CommitFix(context.Background(), "minao: test fix"); err == nil {
		t.Fatal("CommitFix accepted a switched branch")
	}
}

func TestDetectChangesUsesIsolatedGitEnvironment(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	f := newRepoFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	logPath := filepath.Join(t.TempDir(), "git-env.log")
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "git")
	script := fmt.Sprintf("#!/bin/sh\n{\n  printf 'HOME=%%s\\n' \"$HOME\"\n  printf 'GIT_CONFIG_GLOBAL=%%s\\n' \"$GIT_CONFIG_GLOBAL\"\n  printf 'GIT_CONFIG_SYSTEM=%%s\\n' \"$GIT_CONFIG_SYSTEM\"\n  printf 'GIT_CONFIG_NOSYSTEM=%%s\\n' \"$GIT_CONFIG_NOSYSTEM\"\n  printf 'GIT_NO_REPLACE_OBJECTS=%%s\\n' \"$GIT_NO_REPLACE_OBJECTS\"\n} >> %q\nexec %q \"$@\"\n", logPath, realGit)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := DetectChanges(context.Background(), f.dir, f.headOID); err != nil {
		t.Fatalf("DetectChanges: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	env := string(data)
	for _, want := range []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	} {
		if !strings.Contains(env, want) {
			t.Fatalf("DetectChanges git env missing %q:\n%s", want, env)
		}
	}
	line := strings.SplitN(env, "\n", 2)[0]
	if !strings.HasPrefix(line, "HOME=") || strings.TrimPrefix(line, "HOME=") == "" || strings.TrimPrefix(line, "HOME=") == os.Getenv("HOME") {
		t.Fatalf("DetectChanges did not use a private HOME: %q", line)
	}
}

func TestPushVerificationRetriesAndTypedFailure(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	requireGit(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	run := func(t *testing.T, persistent bool) (string, error, string) {
		t.Helper()
		f := newRepoFixture(t)
		marker := filepath.Join(t.TempDir(), "ls-remote-failed")
		wrapper := filepath.Join(t.TempDir(), "git-wrapper")
		var condition string
		if persistent {
			condition = "true"
		} else {
			condition = "[ ! -f \"" + marker + "\" ]"
		}
		script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"ls-remote\" ] && " + condition + "; then\n    touch \"" + marker + "\"\n    echo \"ls-remote unavailable\" >&2\n    exit 2\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), func(opts *SnapshotOptions) {
			opts.GitPath = wrapper
		})
		grantIn := cleanGrant(f)
		if _, err := snapshot.EnableFix(context.Background(), FixRequest{
			Requested: true, Authorized: true, BackendID: "claude", Grant: grantIn, SkipSetup: true,
		}); err != nil {
			t.Fatalf("EnableFix: %v", err)
		}
		writeFile(t, filepath.Join(snapshot.Dir(), "fix.txt"), "fix\n")
		gitCmd(t, snapshot.Dir(), "add", "fix.txt")
		gitCmd(t, snapshot.Dir(), "commit", "-qm", "fix commit")
		localFixHead := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD")
		pushErr := snapshot.Push(context.Background())
		return localFixHead, pushErr, f.origin
	}
	t.Run("retries then succeeds", func(t *testing.T) {
		localHead, pushErr, origin := run(t, false)
		if pushErr != nil {
			t.Fatalf("Push after transient ls-remote failure: %v", pushErr)
		}
		if tip := gitCmd(t, origin, "rev-parse", "refs/heads/feat/clean"); tip != localHead {
			t.Fatalf("remote tip = %s, want %s", tip, localHead)
		}
	})
	t.Run("persistent verification failure preserves pushed commit", func(t *testing.T) {
		localHead, pushErr, origin := run(t, true)
		if pushErr == nil {
			t.Fatal("Push succeeded despite persistent ls-remote failure")
		}
		var verification *PushVerificationError
		if !errors.As(pushErr, &verification) {
			t.Fatalf("Push error = %T %v, want PushVerificationError", pushErr, pushErr)
		}
		if verification.CommitSHA != strings.ToLower(localHead) {
			t.Fatalf("PushVerificationError CommitSHA = %q, want %q", verification.CommitSHA, localHead)
		}
		if tip := gitCmd(t, origin, "rev-parse", "refs/heads/feat/clean"); tip != localHead {
			t.Fatalf("remote tip = %s, want pushed %s", tip, localHead)
		}
	})
}

type testDeadlineContext struct {
	done chan struct{}
	err  error
}

func (c *testDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *testDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *testDeadlineContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}
func (c *testDeadlineContext) Value(any) any { return nil }

func TestPushVerificationPreservesContextErrorClass(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("shell git wrapper fixture")
	}
	requireGit(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	for _, tc := range []struct {
		name     string
		class    review.ErrorClass
		deadline bool
	}{
		{name: "canceled", class: review.ClassCanceled},
		{name: "timeout", class: review.ClassTimeout, deadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRepoFixture(t)
			marker := filepath.Join(t.TempDir(), "ls-remote-started")
			wrapper := filepath.Join(t.TempDir(), "git-wrapper")
			script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"ls-remote\" ]; then\n    echo started > \"" + marker + "\"\n    exec sleep 30\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			snapshot := newTestSnapshot(t, f, f.headOID, testEnv(t), func(opts *SnapshotOptions) {
				opts.GitPath = wrapper
			})
			grantIn := cleanGrant(f)
			if _, err := snapshot.EnableFix(context.Background(), FixRequest{
				Requested: true, Authorized: true, BackendID: "claude", Grant: grantIn, SkipSetup: true,
			}); err != nil {
				t.Fatalf("EnableFix: %v", err)
			}
			writeFile(t, filepath.Join(snapshot.Dir(), "fix.txt"), "fix\n")
			gitCmd(t, snapshot.Dir(), "add", "fix.txt")
			gitCmd(t, snapshot.Dir(), "commit", "-qm", "fix commit")
			localFixHead := gitCmd(t, snapshot.Dir(), "rev-parse", "HEAD")

			var (
				ctx     context.Context
				trigger func()
			)
			if tc.deadline {
				custom := &testDeadlineContext{done: make(chan struct{}), err: context.DeadlineExceeded}
				ctx = custom
				trigger = func() { close(custom.done) }
			} else {
				cancelCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = cancelCtx
				trigger = cancel
			}
			done := make(chan error, 1)
			go func() { done <- snapshot.Push(ctx) }()
			markerDeadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(markerDeadline) {
					t.Fatal("ls-remote verification did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			trigger()
			var pushErr error
			select {
			case pushErr = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Push did not return after context interruption")
			}
			if pushErr == nil {
				t.Fatal("Push succeeded despite interrupted remote verification")
			}
			var verification *PushVerificationError
			if !errors.As(pushErr, &verification) {
				t.Fatalf("Push error = %T %v, want PushVerificationError", pushErr, pushErr)
			}
			if got := review.ErrorClassOf(pushErr); got != tc.class {
				t.Fatalf("Push error class = %q, want %q (err=%v)", got, tc.class, pushErr)
			}
			if verification.CommitSHA != strings.ToLower(localFixHead) {
				t.Fatalf("PushVerificationError CommitSHA = %q, want %q", verification.CommitSHA, localFixHead)
			}
			if tip := gitCmd(t, f.origin, "rev-parse", "refs/heads/feat/clean"); tip != localFixHead {
				t.Fatalf("remote tip = %s, want pushed %s", tip, localFixHead)
			}
		})
	}
}
