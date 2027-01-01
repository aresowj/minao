package local

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
)

func writeLocalPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
	img.SetRGBA(1, 1, color.RGBA{G: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	writeLocalFile(t, path, buf.Bytes())
}

func writeLocalFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func materialTarget(inputs, attachments []string, stdin string) app.TargetSpec {
	target := &app.MaterialTarget{
		Inputs:      append([]string(nil), inputs...),
		Attachments: append([]string(nil), attachments...),
	}
	if stdin != "" {
		target.Stdin = strings.NewReader(stdin)
	}
	return app.TargetSpec{Kind: app.TargetKindMaterial, Material: target}
}

func TestPrepareMaterialWorksOutsideRepositoryWithoutGitOrGh(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", "")
	writeLocalFile(t, filepath.Join(root, "docs", "note.txt"), []byte("material body\n"))
	writeLocalPNG(t, filepath.Join(root, "pixel.png"))

	preparer := NewPreparer(Options{RepoDir: filepath.Join(root, "does-not-exist")})
	target := materialTarget([]string{"docs/note.txt", "-"}, []string{"pixel.png"}, "stdin body\n")
	prepared, err := preparer.Prepare(context.Background(), target, app.PrepareOptions{RequestID: "req-material-1"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() {
		if err := prepared.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if prepared.Publisher != nil || prepared.Skip != nil || prepared.Snapshot != nil || prepared.FixGrant != (policy.FixGrant{}) || prepared.FixEnabled() {
		t.Fatalf("material prepared unexpected resources: %+v", prepared)
	}
	req := prepared.Request
	if req.ID != "req-material-1" || req.Subject != "supplied review material" || req.Repository != "" ||
		req.Instructions != materialInstructions || req.Metadata["input_mode"] != "material" {
		t.Fatalf("material request = %+v", req)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("request invalid: %v", err)
	}
	collected, err := prepared.Source.Collect(context.Background(), req)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("collected invalid: %v", err)
	}
	if collected.Git != nil || collected.Workspace != "" {
		t.Fatalf("material context leaked Git/workspace: %+v", collected)
	}
	if len(collected.Attachments) != 1 || collected.Attachments[0].MediaType != "image/png" {
		t.Fatalf("attachments = %+v", collected.Attachments)
	}
	texts := make(map[string]string, len(collected.Text))
	for _, block := range collected.Text {
		texts[block.Label] = block.Text
	}
	if texts["docs/note.txt"] != "material body\n" || texts["stdin"] != "stdin body\n" {
		t.Fatalf("material text = %+v", texts)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestPrepareMaterialCopiesSelectionsAndHonorsLimits(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeLocalFile(t, filepath.Join(root, "big.txt"), []byte(strings.Repeat("a", 64)))
	writeLocalPNG(t, filepath.Join(root, "one.png"))
	writeLocalPNG(t, filepath.Join(root, "two.png"))

	inputs := []string{"big.txt"}
	attachments := []string{"one.png"}
	preparer := NewPreparer(Options{
		RepoDir: filepath.Join(root, "missing"),
		Limits:  material.Limits{MaxTextBytes: 16, MaxAttachments: 1},
	})
	prepared, err := preparer.Prepare(context.Background(), materialTarget(inputs, attachments, ""), app.PrepareOptions{
		RequestID: "req-limits", Instructions: "custom trusted intent",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	inputs[0] = "mutated.txt"
	attachments[0] = "mutated.png"
	if prepared.Request.Instructions != "custom trusted intent" {
		t.Fatalf("custom instructions = %q", prepared.Request.Instructions)
	}
	if _, err := prepared.Source.Collect(context.Background(), prepared.Request); !errors.Is(err, review.ErrInvalidRequest) ||
		!strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized material error = %v, want limit invalid request", err)
	}

	tooMany, err := preparer.Prepare(context.Background(), materialTarget(nil, []string{"one.png", "two.png"}, ""), app.PrepareOptions{RequestID: "req-attachments"})
	if err != nil {
		t.Fatalf("Prepare(attachments): %v", err)
	}
	defer tooMany.Close()
	if _, err := tooMany.Source.Collect(context.Background(), tooMany.Request); !errors.Is(err, review.ErrInvalidRequest) ||
		!strings.Contains(err.Error(), "too many attachments") {
		t.Fatalf("too many attachments error = %v", err)
	}

	defaultLimits := NewPreparer(Options{RepoDir: filepath.Join(root, "missing")})
	oversized := filepath.Join(root, "oversized.txt")
	writeLocalFile(t, oversized, []byte(strings.Repeat("b", int(material.DefaultMaxTextBytes)+1)))
	large, err := defaultLimits.Prepare(context.Background(), materialTarget([]string{oversized}, nil, ""), app.PrepareOptions{RequestID: "req-default-limit"})
	if err != nil {
		t.Fatalf("Prepare(default limits): %v", err)
	}
	defer large.Close()
	if _, err := large.Source.Collect(context.Background(), large.Request); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("default source limit error = %v", err)
	}
}

func TestPrepareLocalTargetsRejectWritesAndUnsupportedKinds(t *testing.T) {
	preparer := NewPreparer(Options{RepoDir: t.TempDir()})
	target := materialTarget([]string{"a.txt"}, nil, "")
	cases := []struct {
		name string
		opts app.PrepareOptions
		want review.ErrorClass
	}{
		{"publish", app.PrepareOptions{RequestID: "req", Publish: true}, review.ClassUnsupported},
		{"fix", app.PrepareOptions{RequestID: "req", Fix: true}, review.ClassUnsupported},
		{"reviewer", app.PrepareOptions{RequestID: "req", Reviewers: []string{"@alice"}}, review.ClassUnsupported},
		{"missing request id", app.PrepareOptions{}, review.ClassInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := preparer.Prepare(context.Background(), target, tc.opts)
			if prepared != nil || err == nil {
				t.Fatalf("Prepare = %v, %v; want nil, error", prepared, err)
			}
			if review.ErrorClassOf(err) != tc.want {
				t.Fatalf("error class = %s, want %s (%v)", review.ErrorClassOf(err), tc.want, err)
			}
		})
	}
	changeTarget := app.TargetSpec{Kind: app.TargetKindChange, Change: &app.ChangeTarget{
		IntegrationID: "github", Host: "github.com", Project: "owner/repo", ChangeID: "42",
	}}
	if _, err := preparer.Prepare(context.Background(), changeTarget, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("change target error = %v, class %s", err, review.ErrorClassOf(err))
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := preparer.Prepare(canceled, target, app.PrepareOptions{RequestID: "req"}); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled error = %v, class %s", err, review.ErrorClassOf(err))
	}
}

type localGitRepo struct {
	t   *testing.T
	dir string
}

func requireLocalGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func newLocalGitRepo(t *testing.T) *localGitRepo {
	t.Helper()
	requireLocalGit(t)
	repo := &localGitRepo{t: t, dir: t.TempDir()}
	repo.run("init", "-q", "-b", "main")
	repo.run("config", "user.email", "test@example.com")
	repo.run("config", "user.name", "test")
	repo.run("config", "commit.gpgsign", "false")
	repo.run("config", "core.autocrlf", "false")
	return repo
}

func (r *localGitRepo) run(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *localGitRepo) writeFile(rel, content string) {
	r.t.Helper()
	writeLocalFile(r.t, filepath.Join(r.dir, filepath.FromSlash(rel)), []byte(content))
}

func (r *localGitRepo) commit(files map[string]string, message string) string {
	r.t.Helper()
	for rel, content := range files {
		r.writeFile(rel, content)
	}
	r.run("add", "-A")
	r.run("commit", "-q", "-m", message)
	return r.run("rev-parse", "HEAD")
}

func gitTarget(mode app.GitMode, base string, attachments ...string) app.TargetSpec {
	return app.TargetSpec{Kind: app.TargetKindGit, Git: &app.GitTarget{
		Mode: mode, Base: base, Attachments: attachments,
	}}
}

func TestPrepareGitChangesAndStagedSources(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/app.go": "base\n"}, "base")
	repo.writeFile("src/app.go", "dirty\n")
	repo.writeFile("src/new.go", "new\n")
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: t.TempDir()})

	changes, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeChanges, ""), app.PrepareOptions{RequestID: "req-changes"})
	if err != nil {
		t.Fatalf("Prepare(changes): %v", err)
	}
	defer changes.Close()
	if changes.Skip != nil || changes.Snapshot != nil || changes.FixGrant != (policy.FixGrant{}) || changes.Publisher != nil {
		t.Fatalf("changes resources = %+v", changes)
	}
	if changes.Request.Metadata["input_mode"] != "changes" || changes.Request.Subject != "local working tree changes" ||
		!strings.Contains(changes.Request.Instructions, "local working tree changes") {
		t.Fatalf("changes request = %+v", changes.Request)
	}
	collected, err := changes.Source.Collect(context.Background(), changes.Request)
	if err != nil {
		t.Fatalf("Collect(changes): %v", err)
	}
	if collected.Git != nil || collected.Workspace != "" {
		t.Fatalf("changes context leaked Git/workspace: %+v", collected)
	}
	assertContextContains(t, collected, "git:diff", "+dirty", "+new")

	repo.run("add", "src/app.go")
	staged, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeStaged, ""), app.PrepareOptions{RequestID: "req-staged"})
	if err != nil {
		t.Fatalf("Prepare(staged): %v", err)
	}
	defer staged.Close()
	if staged.Request.Metadata["input_mode"] != "staged" || staged.Request.Subject != "staged Git changes" {
		t.Fatalf("staged request = %+v", staged.Request)
	}
	collected, err = staged.Source.Collect(context.Background(), staged.Request)
	if err != nil {
		t.Fatalf("Collect(staged): %v", err)
	}
	if collected.Git != nil || collected.Workspace != "" {
		t.Fatalf("staged context leaked Git/workspace: %+v", collected)
	}
	assertContextContains(t, collected, "git:diff", "+dirty")
	if strings.Contains(contextText(collected, "git:diff"), "+new") {
		t.Fatalf("staged diff included unstaged content: %s", contextText(collected, "git:diff"))
	}
}

func TestPrepareGitBasePinsImmutableScopeAndCleansWorkspace(t *testing.T) {
	repo := newLocalGitRepo(t)
	baseOID := repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	headOID := repo.commit(map[string]string{"src/feat.go": "feat\n"}, "feat")
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: tempParent})
	prepared, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeBase, "main"), app.PrepareOptions{RequestID: "req-base"})
	if err != nil {
		t.Fatalf("Prepare(base): %v", err)
	}
	if prepared.Skip != nil || prepared.Snapshot == nil || prepared.Publisher != nil ||
		prepared.FixGrant != (policy.FixGrant{}) || prepared.FixEnabled() {
		t.Fatalf("base resources = %+v", prepared)
	}
	if prepared.Request.Metadata["input_mode"] != "base" || prepared.Request.Metadata["base"] != "main" ||
		prepared.Request.Subject != "local Git changes from main" {
		t.Fatalf("base request = %+v", prepared.Request)
	}
	workspaceDir := prepared.Snapshot.Dir()
	if info, err := os.Stat(workspaceDir); err != nil || !info.IsDir() {
		t.Fatalf("snapshot workspace %q unavailable: %v", workspaceDir, err)
	}

	// Move the base branch after preparation. The pinned scope must still use
	// the commit IDs resolved during preparation.
	repo.run("checkout", "-q", "main")
	repo.commit(map[string]string{"src/main.go": "main advance\n"}, "main advance")
	repo.run("checkout", "-q", "feature")

	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect(base): %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("collected base invalid: %v", err)
	}
	if collected.Git == nil || collected.Git.BaseSHA != baseOID || collected.Git.HeadSHA != headOID {
		t.Fatalf("base Git scope = %+v, want base=%s head=%s", collected.Git, baseOID, headOID)
	}
	if !review.ValidPinnedCommit(collected.Git.BaseSHA) || !review.ValidPinnedCommit(collected.Git.HeadSHA) {
		t.Fatalf("Git scope is not pinned to full commit IDs: %+v", collected.Git)
	}
	if collected.Workspace != workspaceDir {
		t.Fatalf("workspace = %q, want %q", collected.Workspace, workspaceDir)
	}
	assertContextContains(t, collected, "git:diff", "+feat")
	if strings.Contains(contextText(collected, "git:diff"), "+main advance") {
		t.Fatalf("base diff included base advance: %s", contextText(collected, "git:diff"))
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(workspaceDir); !os.IsNotExist(err) {
		t.Fatalf("workspace was not cleaned up: %v", err)
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("temp parent entries = %v, %v", entries, err)
	}
}

func TestPrepareGitEmptyChangesSkipAndAttachments(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/app.go": "base\n"}, "base")
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: tempParent})

	for _, target := range []app.TargetSpec{
		gitTarget(app.GitModeChanges, ""),
		gitTarget(app.GitModeStaged, ""),
		gitTarget(app.GitModeBase, "main"),
	} {
		prepared, err := preparer.Prepare(context.Background(), target, app.PrepareOptions{RequestID: "req-empty"})
		if err != nil {
			t.Fatalf("Prepare(%+v): %v", target.Git, err)
		}
		if prepared.Skip == nil || prepared.Skip.Status != review.StatusSkipped || prepared.Skip.Summary != "no reviewable files changed" {
			t.Fatalf("empty %s skip = %+v", target.Git.Mode, prepared.Skip)
		}
		if prepared.Snapshot != nil || prepared.Publisher != nil || prepared.FixGrant != (policy.FixGrant{}) {
			t.Fatalf("empty %s resources = %+v", target.Git.Mode, prepared)
		}
		if err := prepared.Request.Validate(); err != nil {
			t.Fatalf("skip request invalid: %v", err)
		}
		if err := prepared.Close(); err != nil {
			t.Fatalf("skip Close: %v", err)
		}
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("empty base created workspace entries = %v, %v", entries, err)
	}

	imagePath := filepath.Join(t.TempDir(), "pixel.png")
	writeLocalPNG(t, imagePath)
	withAttachment, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeChanges, "", imagePath), app.PrepareOptions{RequestID: "req-attach"})
	if err != nil {
		t.Fatalf("Prepare(changes+attachment): %v", err)
	}
	if withAttachment.Skip != nil {
		t.Fatal("attachment-only review was skipped")
	}
	collected, err := withAttachment.Source.Collect(context.Background(), withAttachment.Request)
	if err != nil {
		t.Fatalf("Collect(changes+attachment): %v", err)
	}
	if collected.Git != nil || collected.Workspace != "" || len(collected.Attachments) != 1 {
		t.Fatalf("changes+attachment context = %+v", collected)
	}
	if err := withAttachment.Close(); err != nil {
		t.Fatalf("Close(changes+attachment): %v", err)
	}

	baseAttach, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeBase, "main", imagePath), app.PrepareOptions{RequestID: "req-base-attach"})
	if err != nil {
		t.Fatalf("Prepare(base+attachment): %v", err)
	}
	if baseAttach.Skip != nil || baseAttach.Snapshot == nil {
		t.Fatalf("base+attachment skip=%+v snapshot=%v", baseAttach.Skip, baseAttach.Snapshot)
	}
	collected, err = baseAttach.Source.Collect(context.Background(), baseAttach.Request)
	if err != nil {
		t.Fatalf("Collect(base+attachment): %v", err)
	}
	if collected.Git == nil || collected.Workspace != baseAttach.Snapshot.Dir() || len(collected.Attachments) != 1 {
		t.Fatalf("base+attachment context = %+v", collected)
	}
	if err := baseAttach.Close(); err != nil {
		t.Fatalf("Close(base+attachment): %v", err)
	}
}

func TestPrepareGitSecretOnlyChangesPreserveLimitations(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/app.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	const secret = "synthetic-local-secret-only-987"
	repo.commit(map[string]string{".env.production": "API_KEY=" + secret + "\n"}, "secret commit")
	repo.writeFile(".env.local", "TOKEN="+secret+"\n")
	repo.run("add", ".env.local")

	tempParent := t.TempDir()
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: tempParent})

	for _, tc := range []struct {
		name   string
		target app.TargetSpec
	}{
		{"changes", gitTarget(app.GitModeChanges, "")},
		{"staged", gitTarget(app.GitModeStaged, "")},
		{"base", gitTarget(app.GitModeBase, "main")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := preparer.Prepare(context.Background(), tc.target, app.PrepareOptions{
				RequestID:         "req-secret-only-" + tc.name,
				RepositoryContext: true,
			})
			if err != nil {
				t.Fatalf("Prepare(%s): %v", tc.name, err)
			}
			defer func() {
				if err := prepared.Close(); err != nil {
					t.Fatalf("Close(%s): %v", tc.name, err)
				}
			}()
			if prepared.Skip != nil {
				t.Fatalf("%s unexpectedly skipped secret-only change: %+v", tc.name, prepared.Skip)
			}
			collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
			if err != nil {
				t.Fatalf("Collect(%s): %v", tc.name, err)
			}
			if err := collected.Validate(); err != nil {
				t.Fatalf("Validate(%s): %v", tc.name, err)
			}
			for _, block := range collected.Text {
				if strings.Contains(block.Text, secret) || strings.HasPrefix(block.Label, "repo:") {
					t.Fatalf("%s leaked secret or unexpected repo context: %+v", tc.name, block)
				}
			}
			limitations := strings.Join(collected.Limitations, "\n")
			if strings.Contains(limitations, secret) || !strings.Contains(limitations, "skipped secret file Git path") {
				t.Fatalf("%s limitations = %q", tc.name, limitations)
			}
		})
	}
}

func TestPrepareGitCleansUpOnError(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/feat.go": "feat\n"}, "feat")
	tempParent := t.TempDir()
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: tempParent})

	prepared, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeBase, "main"), app.PrepareOptions{})
	if prepared != nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("Prepare(base without request ID) = %v, %v; want invalid request", prepared, err)
	}
	if entries, err := os.ReadDir(tempParent); err != nil || len(entries) != 0 {
		t.Fatalf("failed base preparation leaked workspace entries = %v, %v", entries, err)
	}
}

func TestPrepareGitBaseFromRepositorySubdirectory(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/feat.go": "feat\n"}, "feat")
	subdir := filepath.Join(repo.dir, "nested", "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	preparer := NewPreparer(Options{RepoDir: subdir, TempParent: t.TempDir()})
	prepared, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeBase, "main"), app.PrepareOptions{RequestID: "req-subdir-base"})
	if err != nil {
		t.Fatalf("Prepare(base from subdir): %v", err)
	}
	if prepared.Snapshot == nil || prepared.Skip != nil {
		t.Fatalf("base from subdir resources = %+v", prepared)
	}
	collected, err := prepared.Source.Collect(context.Background(), prepared.Request)
	if err != nil {
		t.Fatalf("Collect(base from subdir): %v", err)
	}
	assertContextContains(t, collected, "git:diff", "+feat")
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPrepareGitBaseInstructionsIgnoreTargetBaseText(t *testing.T) {
	repo := newLocalGitRepo(t)
	baseOID := repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/feat.go": "feat\n"}, "feat")
	repo.run("branch", "trunk", baseOID)
	repo.run("branch", "release", baseOID)
	preparer := NewPreparer(Options{RepoDir: repo.dir, TempParent: t.TempDir()})

	var instructions []string
	for _, base := range []string{"trunk", "release"} {
		prepared, err := preparer.Prepare(context.Background(), gitTarget(app.GitModeBase, base), app.PrepareOptions{RequestID: "req-" + base})
		if err != nil {
			t.Fatalf("Prepare(base %s): %v", base, err)
		}
		if prepared.Request.Metadata["base"] != base {
			t.Fatalf("metadata base = %q, want %q", prepared.Request.Metadata["base"], base)
		}
		if strings.Contains(prepared.Request.Instructions, base) {
			t.Fatalf("instructions contain target-supplied base %q: %s", base, prepared.Request.Instructions)
		}
		instructions = append(instructions, prepared.Request.Instructions)
		if err := prepared.Close(); err != nil {
			t.Fatalf("Close(base %s): %v", base, err)
		}
	}
	if instructions[0] != instructions[1] {
		t.Fatalf("instructions varied with target base: %q vs %q", instructions[0], instructions[1])
	}
}

func TestPrepareGitAttachmentsHonorConfiguredLimits(t *testing.T) {
	repo := newLocalGitRepo(t)
	repo.commit(map[string]string{"src/base.go": "base\n"}, "base")
	repo.run("checkout", "-q", "-b", "feature")
	repo.commit(map[string]string{"src/feat.go": "feat\n"}, "feat")
	imageDir := t.TempDir()
	first := filepath.Join(imageDir, "one.png")
	second := filepath.Join(imageDir, "two.png")
	writeLocalPNG(t, first)
	writeLocalPNG(t, second)
	preparer := NewPreparer(Options{
		RepoDir:    repo.dir,
		TempParent: t.TempDir(),
		Limits:     material.Limits{MaxAttachments: 1},
	})
	for _, target := range []app.TargetSpec{
		gitTarget(app.GitModeChanges, "", first, second),
		gitTarget(app.GitModeBase, "main", first, second),
	} {
		prepared, err := preparer.Prepare(context.Background(), target, app.PrepareOptions{RequestID: "req-git-limits"})
		if err != nil {
			t.Fatalf("Prepare(%s): %v", target.Git.Mode, err)
		}
		if _, err := prepared.Source.Collect(context.Background(), prepared.Request); !errors.Is(err, review.ErrInvalidRequest) ||
			!strings.Contains(err.Error(), "too many attachments") {
			if closeErr := prepared.Close(); closeErr != nil {
				t.Fatalf("Close(%s): %v", target.Git.Mode, closeErr)
			}
			t.Fatalf("%s attachment limit error = %v", target.Git.Mode, err)
		}
		if err := prepared.Close(); err != nil {
			t.Fatalf("Close(%s): %v", target.Git.Mode, err)
		}
	}
}

func contextText(ctx review.ReviewContext, label string) string {
	for _, block := range ctx.Text {
		if block.Label == label {
			return block.Text
		}
	}
	return ""
}

func assertContextContains(t *testing.T, ctx review.ReviewContext, label string, wants ...string) {
	t.Helper()
	text := contextText(ctx, label)
	if text == "" {
		t.Fatalf("missing %s context block", label)
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s block missing %q:\n%s", label, want, text)
		}
	}
}
