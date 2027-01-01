package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func requireGitCLI(t *testing.T) {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	if out, err := exec.Command(path, "--version").CombinedOutput(); err != nil {
		t.Skipf("git --version failed: %v: %s", err, out)
	}
}

func gitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := []string{"-c", "user.name=Minao Test", "-c", "user.email=test@example.com"}
	full = append(full, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeCLIFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

type cliRepoFixture struct {
	root    string
	origin  string
	dir     string
	baseOID string
	headOID string
}

func newCLIRepoFixture(t *testing.T) *cliRepoFixture {
	t.Helper()
	requireGitCLI(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, origin, "init", "--bare", "-q")
	dir := filepath.Join(root, "repo")
	gitCLI(t, root, "clone", "-q", origin, dir)
	writeCLIFile(t, filepath.Join(dir, "f.txt"), "base\n")
	gitCLI(t, dir, "add", "f.txt")
	gitCLI(t, dir, "commit", "-qm", "base")
	gitCLI(t, dir, "branch", "-M", "main")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "main")
	baseOID := gitCLI(t, dir, "rev-parse", "HEAD")
	gitCLI(t, dir, "checkout", "-qb", "feat/pr")
	writeCLIFile(t, filepath.Join(dir, "f.txt"), "head change\n")
	gitCLI(t, dir, "commit", "-qam", "head change")
	gitCLI(t, dir, "push", "-q", "-u", "origin", "feat/pr")
	headOID := gitCLI(t, dir, "rev-parse", "HEAD")
	return &cliRepoFixture{root: root, origin: origin, dir: dir, baseOID: baseOID, headOID: headOID}
}

func writeTestPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	img.Set(1, 1, color.RGBA{G: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func parseReviewJSON(t *testing.T, stdout string) review.ReviewResult {
	t.Helper()
	var result review.ReviewResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout is not a ReviewResult JSON: %v\n%s", err, stdout)
	}
	return result
}

func TestReviewFileStdinAttachAndFlagsAfterPositional(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n\nfunc Value() int { return 1 }\n")

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath,
		"--instructions", "Check this file",
		"--focus", "security",
		"--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash",
		"--effort", "high",
		"--format", "json",
	)
	if code != ExitSuccess {
		t.Fatalf("review file = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
		t.Fatalf("result = %+v", result)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(captured))
	}
	req := captured[0]
	if !strings.Contains(req.Instructions, "Check this file") || !strings.Contains(req.Instructions, "Focus") {
		t.Fatalf("instructions = %q", req.Instructions)
	}
	if req.Context.Git != nil || req.Context.Workspace != "" {
		t.Fatalf("material context leaked git/workspace: %+v", req.Context)
	}
	if len(req.Context.Text) != 1 || req.Context.Text[0].Label != filepath.ToSlash(inputPath) || !strings.Contains(req.Context.Text[0].Text, "func Value") {
		t.Fatalf("material text = %+v", req.Context.Text)
	}
	if req.Model.Effort != "high" {
		t.Fatalf("model effort = %q, want high", req.Model.Effort)
	}
	if !strings.Contains(stderr, "compose") {
		t.Fatalf("expected progress diagnostics on stderr, got %q", stderr)
	}

	// stdin positional "-"
	stdinOpts := opts
	stdinOpts.Stdin = strings.NewReader("stdin review body\n")
	code, stdout, stderr = runCLIWithOptions(t, stdinOpts,
		"review", "-", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review stdin = %d stderr=%q", code, stderr)
	}
	captured = backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	last := captured[1]
	if len(last.Context.Text) != 1 || last.Context.Text[0].Label != "stdin" || last.Context.Text[0].Text != "stdin review body\n" {
		t.Fatalf("stdin context = %+v", last.Context.Text)
	}

	// Image attachment outside Git.
	imagePath := filepath.Join(t.TempDir(), "pixel.png")
	writeTestPNG(t, imagePath)
	attachOpts := opts
	attachOpts.Stdin = strings.NewReader("")
	code, stdout, stderr = runCLIWithOptions(t, attachOpts,
		"review", inputPath, "--attach", imagePath,
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review attach = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	last = captured[len(captured)-1]
	if len(last.Context.Attachments) != 1 {
		t.Fatalf("attachments = %+v", last.Context.Attachments)
	}
	if last.Context.Attachments[0].MediaType != "image/png" || last.Context.Attachments[0].Path != imagePath || last.Context.Attachments[0].SizeBytes == 0 {
		t.Fatalf("attachment = %+v", last.Context.Attachments[0])
	}

	// Markdown output remains human-readable.
	mdOpts := opts
	mdOpts.Stdin = strings.NewReader("")
	code, stdout, stderr = runCLIWithOptions(t, mdOpts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash")
	if code != ExitSuccess || !strings.Contains(stdout, "# Minao Review") || !strings.Contains(stdout, "## Limitations") {
		t.Fatalf("markdown review = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestReviewInvalidCombinationsRejectedBeforeIO(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	inputPath := filepath.Join(opts.WorkDir, "file.txt")
	writeCLIFile(t, inputPath, "content\n")

	cases := [][]string{
		{"review"},
		{"review", inputPath, "--changes"},
		{"review", "--publish"},
		{"review", "--pr", "42", "--publish", "--reviewer", "@alice", "--dry-run"},
		{"review", "--pr", "42", "--fix", "--dry-run"},
		{"review", "--pr", "42", "--reviewer", "@alice"},
		{"review", "--pr", "0"},
		{"review", "--fix", inputPath},
		{"review", inputPath, "--format", "xml"},
		{"review", inputPath, "--unknown"},
		{"review", "--pr", "42", "--publish", "--reviewer", "not-a-handle"},
		{"review", "--pr", "42", "--approval-policy", "approve"},
		{"review", "--pr", "42", "--publish", "--approval-policy", "always"},
		{"review", "--base", "   "},
		{"review", "--attach"},
		{"review", inputPath, "--preview-files"},
		{"review", inputPath, "--exclude", "{a,b}"},
	}
	for _, args := range cases {
		code, stdout, stderr := runCLIWithOptions(t, opts, args...)
		if code != ExitInvalid {
			t.Errorf("%v exit = %d, want %d (stdout=%q stderr=%q)", args, code, ExitInvalid, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("%v wrote invalid stdout %q", args, stdout)
		}
		if stderr == "" {
			t.Errorf("%v wrote no diagnostic on stderr", args)
		}
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend called %d times for invalid combinations", backend.callCount())
	}
}

func TestReviewExitCodesDryRunAndDefaultReadOnly(t *testing.T) {
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	inputPath := filepath.Join(opts.WorkDir, "file.txt")
	writeCLIFile(t, inputPath, "content\n")
	opts.Stdin = strings.NewReader("")

	blocking := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictChangesRequested,
			Markdown: "## Review\n\nBlocking issue.\n\nReview verdict: REQUEST_CHANGES\n",
		}, nil
	}}
	opts.Backends = map[string]review.Backend{"commandcode": blocking}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitBlocking {
		t.Fatalf("blocking review exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("verdict = %q", result.Verdict)
	}

	failing := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "fake", fmt.Errorf("malformed response"))
	}}
	opts.Backends = map[string]review.Backend{"commandcode": failing}
	code, _, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitExecution || stderr == "" {
		t.Fatalf("execution failure = %d stderr=%q", code, stderr)
	}

	unavailable := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": unavailable}
	code, _, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--backend", "claude", "--format", "json")
	if code != ExitUnavailable || stderr == "" {
		t.Fatalf("unavailable backend = %d stderr=%q", code, stderr)
	}
	if unavailable.callCount() != 0 {
		t.Fatalf("unavailable backend was executed %d times", unavailable.callCount())
	}

	dry := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": dry}
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--dry-run", "--format", "json")
	if code != ExitSuccess || dry.callCount() != 0 {
		t.Fatalf("dry-run = %d calls=%d stderr=%q stdout=%q", code, dry.callCount(), stderr, stdout)
	}
	var preview struct {
		Provider     string `json:"provider"`
		Backend      string `json:"backend"`
		Model        string `json:"model"`
		PromptSHA256 string `json:"prompt_sha256"`
		DryRun       bool   `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
		t.Fatalf("dry-run stdout is not JSON: %v\n%s", err, stdout)
	}
	if !preview.DryRun || preview.Provider != "commandcode" || preview.Backend != "opencode" || preview.PromptSHA256 == "" {
		t.Fatalf("preview = %+v", preview)
	}
	if strings.Contains(stdout, "func Value") || strings.Contains(stdout, "content") {
		t.Fatalf("dry-run preview leaked material: %s", stdout)
	}
}

func TestReviewDryRunPreviewFilesIsRedactedAndOptIn(t *testing.T) {
	const secret = "synthetic-cli-preview-secret-864"
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	opts.Stdin = strings.NewReader("")
	inputPath := filepath.Join(opts.WorkDir, "notes.txt")
	writeCLIFile(t, inputPath, "before\nAPI_KEY="+secret+"\n")
	opts.Backends = map[string]review.Backend{"commandcode": &testBackend{id: "opencode"}}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--dry-run", "--preview-files", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("dry-run preview-files = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, secret) {
		t.Fatalf("preview leaked secret: %s", stdout)
	}
	if !strings.Contains(stdout, "API_KEY=[REDACTED]") || !strings.Contains(stdout, `"preview"`) {
		t.Fatalf("preview missing redacted content: %s", stdout)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath, "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--dry-run", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("dry-run without preview-files = %d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "API_KEY") || strings.Contains(stdout, secret) {
		t.Fatalf("dry-run previewed content without opt-in: %s", stdout)
	}
}

func TestReviewPrivacyLimitationsWithholdStructuredApproval(t *testing.T) {
	repo := newCLIRepoFixture(t)
	opts := isolatedOptions(t)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	const secret = "synthetic-cli-privacy-approval-secret-753"
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "before\nAPI_KEY="+secret+"\nafter\n")
	writeCLIFile(t, filepath.Join(repo.dir, ".env.local"), "TOKEN="+secret+"\n")
	backend := &testBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Looks clean.",
			}, nil
		},
	}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --changes = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
		t.Fatalf("privacy secret leaked in output: stdout=%q stderr=%q", stdout, stderr)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment || result.Approved() {
		t.Fatalf("privacy limitations must withhold approval: %+v", result)
	}
	limitations := strings.Join(result.Limitations, "\n")
	for _, want := range []string{
		`skipped secret file Git path ".env.local"`,
		"redacted sensitive content in Git diff",
		"approval withheld because findings or limitations were reported",
	} {
		if !strings.Contains(limitations, want) {
			t.Fatalf("limitations missing %q: %q", want, limitations)
		}
	}
	wantMarkdown := output.CanonicalReviewMarkdown(result.Verdict, result.Summary, result.Findings, result.PreviousFindings, result.Limitations)
	if result.Markdown != wantMarkdown ||
		strings.Count(result.Markdown, "Review verdict:") != 1 ||
		!strings.Contains(result.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("markdown is not canonical: %q", result.Markdown)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(captured))
	}
	for _, block := range captured[0].Context.Text {
		if strings.Contains(block.Text, secret) || strings.Contains(block.Text, ".env.local") {
			t.Fatalf("backend block %q leaked privacy data: %q", block.Label, block.Text)
		}
	}
	if strings.Contains(strings.Join(captured[0].Context.Limitations, "\n"), secret) {
		t.Fatalf("backend limitations leaked secret: %v", captured[0].Context.Limitations)
	}
}

func TestReviewAttachmentPrivacyAndTrustedExclusions(t *testing.T) {
	const secret = "synthetic-cli-attachment-secret-864"
	opts := isolatedOptions(t)
	opts.Discovery = allAuthDiscovery(t)
	opts.Stdin = strings.NewReader("")
	t.Chdir(opts.WorkDir)
	inputPath := filepath.Join(opts.WorkDir, "notes.txt")
	writeCLIFile(t, inputPath, "safe text\n")
	safeImage := filepath.Join(opts.WorkDir, "safe.png")
	writeTestPNG(t, safeImage)
	secretDirImage := filepath.Join(opts.WorkDir, "secrets", "shot.png")
	if err := os.MkdirAll(filepath.Dir(secretDirImage), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestPNG(t, secretDirImage)
	excludedImage := filepath.Join(opts.WorkDir, "private", "shot.png")
	if err := os.MkdirAll(filepath.Dir(excludedImage), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestPNG(t, excludedImage)
	sensitiveNameImage := filepath.Join(opts.WorkDir, "API_KEY="+secret+".png")
	writeTestPNG(t, sensitiveNameImage)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath,
		"--attach", safeImage,
		"--attach", secretDirImage,
		"--attach", excludedImage,
		"--attach", sensitiveNameImage,
		"--exclude", "private/**",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review attachments = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
		t.Fatalf("attachment secret leaked: stdout=%q stderr=%q", stdout, stderr)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("backend calls = %d, want 1", len(captured))
	}
	attachments := captured[0].Context.Attachments
	if len(attachments) != 1 || attachments[0].Name != "safe.png" {
		t.Fatalf("attachments = %+v, want only safe.png", attachments)
	}
	limitations := strings.Join(captured[0].Context.Limitations, "\n")
	if strings.Contains(limitations, secret) {
		t.Fatalf("limitations leaked secret: %q", limitations)
	}
	for _, want := range []string{
		`skipped secret directory attachment`,
		`skipped excluded path attachment`,
		`skipped sensitive-content attachment path`,
	} {
		if !strings.Contains(limitations, want) {
			t.Fatalf("limitations missing %q: %q", want, limitations)
		}
	}

	// An all-filtered attachment list must not abort a valid base review.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", inputPath,
		"--attach", secretDirImage,
		"--attach", excludedImage,
		"--attach", sensitiveNameImage,
		"--exclude", "private/**",
		"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review all-filtered attachments = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	if len(captured) != 2 {
		t.Fatalf("backend calls = %d, want 2", len(captured))
	}
	if len(captured[1].Context.Attachments) != 0 {
		t.Fatalf("filtered attachments reached context: %+v", captured[1].Context.Attachments)
	}
	limitations = strings.Join(captured[1].Context.Limitations, "\n")
	if strings.Contains(limitations, secret) ||
		!strings.Contains(limitations, "skipped secret directory attachment") ||
		!strings.Contains(limitations, "skipped excluded path attachment") ||
		!strings.Contains(limitations, "skipped sensitive-content attachment path") {
		t.Fatalf("all-filtered attachment limitations = %q", limitations)
	}
}

func TestReviewLocalGitChangesStagedAndBase(t *testing.T) {
	repo := newCLIRepoFixture(t)
	opts := isolatedOptions(t)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	const secret = "synthetic-cli-git-secret-135"
	writeCLIFile(t, filepath.Join(repo.dir, "f.txt"), "dirty change\n")
	writeCLIFile(t, filepath.Join(repo.dir, "untracked.txt"), "new file\n")
	writeCLIFile(t, filepath.Join(repo.dir, ".env.local"), "DEEPSEEK_API_KEY="+secret+"\n")
	writeCLIFile(t, filepath.Join(repo.dir, ".env.untracked"), "TOKEN="+secret+"\n")
	gitCLI(t, repo.dir, "add", ".env.local")
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--changes", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --changes = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("changes result = %+v", result)
	}
	captured := backend.captured()
	if len(captured) != 1 {
		t.Fatalf("changes backend calls = %d", len(captured))
	}
	req := captured[0]
	if req.Context.Git != nil || req.Context.Workspace != "" {
		t.Fatalf("--changes leaked git/workspace: %+v", req.Context)
	}
	if !strings.Contains(joinText(req.Context.Text, "git:diff"), "+dirty change") {
		t.Fatalf("--changes diff = %+v", req.Context.Text)
	}
	if !strings.Contains(joinText(req.Context.Text, "git:changed-files"), "untracked.txt") {
		t.Fatalf("--changes files = %+v", req.Context.Text)
	}
	for _, leaked := range []string{secret, ".env.local", ".env.untracked"} {
		for _, block := range req.Context.Text {
			if strings.Contains(block.Text, leaked) {
				t.Fatalf("--changes material leaked %q: %+v", leaked, req.Context.Text)
			}
		}
	}
	if joined := strings.Join(req.Context.Limitations, "\n"); strings.Contains(joined, secret) || !strings.Contains(joined, "skipped secret file Git path") {
		t.Fatalf("--changes limitations = %q", joined)
	}

	// Stage a change for --staged.
	gitCLI(t, repo.dir, "add", "f.txt")
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--staged", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --staged = %d stderr=%q", code, stderr)
	}
	captured = backend.captured()
	last := captured[len(captured)-1]
	if last.Context.Git != nil || last.Context.Workspace != "" {
		t.Fatalf("--staged leaked git/workspace: %+v", last.Context)
	}
	if !strings.Contains(joinText(last.Context.Text, "git:diff"), "+dirty change") {
		t.Fatalf("--staged diff = %+v", last.Context.Text)
	}
	for _, block := range last.Context.Text {
		if strings.Contains(block.Text, secret) || strings.Contains(block.Text, ".env.local") {
			t.Fatalf("--staged material leaked secret path/value: %+v", last.Context.Text)
		}
	}

	// Use a clean checkout for --base review.
	gitCLI(t, repo.dir, "reset", "--hard", "-q")
	gitCLI(t, repo.dir, "clean", "-fdq")
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--base", "main", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --base = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	captured = backend.captured()
	last = captured[len(captured)-1]
	if last.Context.Git == nil {
		t.Fatalf("--base missing Git scope: %+v", last.Context)
	}
	if last.Context.Git.BaseSHA != repo.baseOID || last.Context.Git.HeadSHA != repo.headOID {
		t.Fatalf("--base Git scope = %+v, want base=%s head=%s", last.Context.Git, repo.baseOID, repo.headOID)
	}
	if last.Context.Workspace == "" {
		t.Fatal("--base did not provide an isolated workspace")
	}
	if _, err := os.Stat(last.Context.Workspace); !os.IsNotExist(err) {
		t.Fatalf("--base temporary workspace was not cleaned up: %v", err)
	}
	if !strings.Contains(joinText(last.Context.Text, "git:diff"), "+head change") {
		t.Fatalf("--base diff = %+v", last.Context.Text)
	}
}

func joinText(blocks []review.LabeledText, label string) string {
	for _, block := range blocks {
		if block.Label == label {
			return block.Text
		}
	}
	return ""
}

type prTransportRecord struct {
	Method string
	Path   string
	Body   string
}

type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

func TestReviewPRTransportPublishAndNonPublishingDefault(t *testing.T) {
	repo := newCLIRepoFixture(t)
	var mu sync.Mutex
	var records []prTransportRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		records = append(records, prTransportRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42":
			pr := map[string]any{
				"number":   42,
				"title":    "Synthetic PR",
				"user":     map[string]any{"login": "octocat"},
				"html_url": "https://github.com/example/review/pull/42",
				"draft":    false,
				"head": map[string]any{
					"sha": headOIDForTest(t, repo.dir), "ref": "feat/pr",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"base": map[string]any{
					"sha": repo.baseOID, "ref": "main",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"isCrossRepository": false,
			}
			_ = json.NewEncoder(w).Encode(pr)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			_, _ = w.Write([]byte(`{"id":2001,"user":{"login":"github-actions[bot]"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()

	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GITHUB_TOKEN=test-token-value",
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	// Default: read-only, nonpublishing, single selected backend.
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("PR result = %+v", result)
	}
	if backend.callCount() != 1 {
		t.Fatalf("backend calls = %d, want 1", backend.callCount())
	}
	req := backend.captured()[0]
	if req.Context.Git == nil || req.Context.Git.HeadSHA != repo.headOID || req.Context.Git.BaseSHA != repo.baseOID {
		t.Fatalf("PR Git scope = %+v", req.Context.Git)
	}
	if req.Context.Workspace == "" {
		t.Fatal("PR review did not use an isolated workspace")
	}
	if _, err := os.Stat(req.Context.Workspace); !os.IsNotExist(err) {
		t.Fatalf("PR workspace leaked after review: %v", err)
	}
	mu.Lock()
	before := append([]prTransportRecord(nil), records...)
	mu.Unlock()
	postsAfterDefault := 0
	for _, record := range before {
		if record.Method != http.MethodGet {
			postsAfterDefault++
		}
	}
	if postsAfterDefault != 0 {
		t.Fatalf("default PR review published writes: %+v", before)
	}
	if strings.Contains(stdout+stderr, "test-token-value") {
		t.Fatalf("GitHub token leaked in output: stdout=%q stderr=%q", stdout, stderr)
	}

	// Explicit publication submits a review and a status comment.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--publish", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr --publish = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("PR publish result = %+v", result)
	}
	mu.Lock()
	allRecords := append([]prTransportRecord(nil), records...)
	mu.Unlock()
	sawReviewPost := false
	sawStatusPost := false
	for _, record := range allRecords {
		if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/pulls/42/reviews") {
			sawReviewPost = true
			if !strings.Contains(record.Body, "## Summary") || !strings.Contains(record.Body, "Review verdict:") {
				t.Fatalf("review POST body missing canonical review markdown: %s", record.Body)
			}
		}
		if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/issues/42/comments") {
			sawStatusPost = true
			if !strings.Contains(record.Body, "AI PR Review Completed") {
				t.Fatalf("status POST body = %s", record.Body)
			}
		}
	}
	if !sawReviewPost || !sawStatusPost {
		t.Fatalf("expected review and status POSTs, records = %+v", allRecords)
	}
}

func TestReviewPRApprovalPolicyConfigReachAndCLIOverride(t *testing.T) {
	repo := newCLIRepoFixture(t)
	headOID := headOIDForTest(t, repo.dir)

	type postedReview struct {
		ID       int64
		Body     string
		Event    string
		CommitID string
	}
	var mu sync.Mutex
	var posts []postedReview
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR",
				"user":     map[string]any{"login": "octocat"},
				"html_url": "https://github.com/example/review/pull/42",
				"draft":    false,
				"head": map[string]any{
					"sha": headOID, "ref": "feat/pr",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"base": map[string]any{
					"sha": repo.baseOID, "ref": "main",
					"repo": map[string]any{"full_name": "example/review"},
				},
				"isCrossRepository": false,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
			mu.Lock()
			snapshot := append([]postedReview(nil), posts...)
			mu.Unlock()
			out := make([]map[string]any, 0, len(snapshot))
			for _, post := range snapshot {
				state := "COMMENTED"
				if post.Event == "APPROVE" {
					state = "APPROVED"
				}
				out = append(out, map[string]any{
					"id": post.ID, "user": map[string]any{"login": "github-actions[bot]"},
					"state": state, "commit_id": post.CommitID, "body": post.Body,
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Body     string `json:"body"`
				Event    string `json:"event"`
				CommitID string `json:"commit_id"`
			}
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			id := int64(2001 + len(posts))
			posts = append(posts, postedReview{ID: id, Body: payload.Body, Event: payload.Event, CommitID: payload.CommitID})
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "user": map[string]any{"login": "github-actions[bot]"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()

	configDir := t.TempDir()
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{"version":2,"publication":{"approval":"approve"}}`)
	opts := isolatedOptions(t,
		"MINAO_GITHUB_API_URL="+server.URL,
		"GITHUB_REPOSITORY=example/review",
		"GITHUB_TOKEN=test-token-value",
		"MINAO_CONFIG_DIR="+configDir,
	)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks good.",
		}, nil
	}}
	opts.Backends = map[string]review.Backend{"commandcode": backend}

	// Trusted publication.approval config reaches the publisher and submits APPROVE.
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--publish", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --publish with config approve = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass {
		t.Fatalf("config approve result = %+v", result)
	}
	mu.Lock()
	if len(posts) != 1 {
		mu.Unlock()
		t.Fatalf("review posts = %+v, want 1", posts)
	}
	approved := posts[0]
	mu.Unlock()
	if approved.Event != "APPROVE" || approved.CommitID != headOID ||
		!strings.HasSuffix(approved.Body, "Review verdict: APPROVE") ||
		!strings.Contains(approved.Body, "## Summary") || !strings.Contains(approved.Body, "Looks good.") {
		t.Fatalf("config approve review post = %+v", approved)
	}

	// Explicit CLI advisory overrides the trusted config approve policy.
	code, stdout, stderr = runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--publish", "--approval-policy", "advisory", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --publish --approval-policy advisory = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	mu.Lock()
	if len(posts) != 2 {
		mu.Unlock()
		t.Fatalf("review posts = %+v, want 2", posts)
	}
	advisory := posts[1]
	mu.Unlock()
	if advisory.Event != "COMMENT" || advisory.CommitID != headOID ||
		!strings.HasSuffix(advisory.Body, "Review verdict: COMMENT") ||
		strings.Contains(advisory.Body, "Review verdict: APPROVE") ||
		!strings.Contains(advisory.Body, "Publication is advisory by default; approval requires an explicit trusted approval policy.") {
		t.Fatalf("CLI advisory override review post = %+v", advisory)
	}
}

func TestReviewPRExplicitlyEmptyEnvironmentIgnoresHostGitHubEnv(t *testing.T) {
	repo := newCLIRepoFixture(t)
	gitCLI(t, repo.dir, "remote", "set-url", "origin", "https://github.com/example/review.git")
	t.Setenv("GITHUB_REPOSITORY", "host/repo")
	t.Setenv("GITHUB_TOKEN", "host-secret")

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Empty environment", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"unexpected request"}`))
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	opts := Options{
		Environ:    []string{},
		WorkDir:    repo.dir,
		TempParent: t.TempDir(),
		Config: &provider.Config{
			Registry: reg,
			Settings: provider.Settings{
				Provider: "commandcode",
				Model:    "commandcode/deepseek/deepseek-v4.1-flash",
			},
		},
		Discovery:  allAuthDiscovery(t),
		Backends:   map[string]review.Backend{"commandcode": &testBackend{id: "opencode"}},
		HTTPClient: &http.Client{Transport: &rewriteTransport{base: http.DefaultTransport, target: target}},
	}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode",
		"--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr empty env = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("empty env PR result = %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 || requests[0] != "GET /repos/example/review/pulls/42" {
		t.Fatalf("empty env PR requests = %v, want only GET /repos/example/review/pulls/42", requests)
	}
}

func headOIDForTest(t *testing.T, dir string) string {
	t.Helper()
	return gitCLI(t, dir, "rev-parse", "HEAD")
}

func TestReviewPRSkipOnExcludedOnlyChange(t *testing.T) {
	repo := newCLIRepoFixture(t)
	gitCLI(t, repo.dir, "checkout", "-q", "main")
	gitCLI(t, repo.dir, "checkout", "-qb", "feat/lock")
	writeCLIFile(t, filepath.Join(repo.dir, "package-lock.json"), "{\"lockfileVersion\":3}\n")
	gitCLI(t, repo.dir, "add", "package-lock.json")
	gitCLI(t, repo.dir, "commit", "-qm", "lockfile only")
	gitCLI(t, repo.dir, "push", "-q", "-u", "origin", "feat/lock")
	head := gitCLI(t, repo.dir, "rev-parse", "HEAD")

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/43" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 43, "title": "Lockfile only", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": head, "ref": "feat/lock", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	opts := isolatedOptions(t, "MINAO_GITHUB_API_URL="+server.URL, "GITHUB_REPOSITORY=example/review")
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "43", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("skipped PR exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	result := parseReviewJSON(t, stdout)
	if result.Status != review.StatusSkipped || strings.TrimSpace(result.Summary) == "" {
		t.Fatalf("skipped result = %+v", result)
	}
	if backend.callCount() != 0 {
		t.Fatalf("skipped review executed backend %d times", backend.callCount())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 || requests[0] != "GET /repos/example/review/pulls/43" {
		t.Fatalf("skipped PR made unexpected requests: %v", requests)
	}
}

func TestReviewPRGuardedFixUsesSnapshotAndCleansUp(t *testing.T) {
	repo := newCLIRepoFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Synthetic PR", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	opts := isolatedOptions(t, "MINAO_GITHUB_API_URL="+server.URL, "GITHUB_REPOSITORY=example/review")
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--fix", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("guarded fix exit = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("guarded fix result = %+v", result)
	}
	if backend.callCount() != 1 {
		t.Fatalf("guarded fix backend calls = %d", backend.callCount())
	}
	request := backend.captured()[0]
	if request.Context.Workspace == "" {
		t.Fatal("guarded fix did not receive workspace")
	}
	if _, err := os.Stat(request.Context.Workspace); !os.IsNotExist(err) {
		t.Fatalf("guarded fix workspace was not cleaned up: %v", err)
	}
}

func TestReviewPRResolvesRepositoryFromGitHubOriginRemote(t *testing.T) {
	repo := newCLIRepoFixture(t)
	gitCLI(t, repo.dir, "remote", "set-url", "origin", "https://github.com/example/review.git")
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/repos/example/review/pulls/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Remote resolved", "user": map[string]any{"login": "octocat"},
				"head":              map[string]any{"sha": repo.headOID, "ref": "feat/pr", "repo": map[string]any{"full_name": "example/review"}},
				"base":              map[string]any{"sha": repo.baseOID, "ref": "main", "repo": map[string]any{"full_name": "example/review"}},
				"isCrossRepository": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	opts := isolatedOptions(t, "MINAO_GITHUB_API_URL="+server.URL)
	opts.WorkDir = repo.dir
	opts.Discovery = allAuthDiscovery(t)
	backend := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{"commandcode": backend}
	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", "--pr", "42", "--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review --pr remote = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("remote PR result = %+v", result)
	}
	request := backend.captured()[0]
	if request.Context.Git == nil || request.Context.Workspace == "" {
		t.Fatalf("remote PR context = %+v", request.Context)
	}
	if _, err := os.Stat(request.Context.Workspace); !os.IsNotExist(err) {
		t.Fatalf("remote PR workspace leaked: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Fatalf("remote PR made %d requests, want 1", requests)
	}
}

func TestReviewHTTPBackendUsesEffectiveModel(t *testing.T) {
	t.Setenv("LOCAL_HTTP_KEY", "test-key")
	cases := []struct {
		name       string
		configJSON string
		env        []string
	}{
		{
			name:       "config-selected model",
			configJSON: `{"version":1,"provider":"local-http","model":"local-http/override-model"}`,
		},
		{
			name:       "env-selected model",
			configJSON: `{}`,
			env:        []string{"MINAO_MODEL=local-http/override-model"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := 0
			requestedModel := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(body, &payload)
				mu.Lock()
				requests++
				requestedModel = payload.Model
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n"},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()

			configDir := filepath.Join(t.TempDir(), "config")
			writeCLIFile(t, filepath.Join(configDir, "providers.json"), `{"version":2,"providers":{"local-http":{"harness":"http","model":"local-http/default-model","baseURL":"`+server.URL+`/v1","authEnvVars":["LOCAL_HTTP_KEY"],"candidateEnvVars":["LOCAL_HTTP_KEY"]}}}`)
			writeCLIFile(t, filepath.Join(configDir, "config.json"), tc.configJSON)

			env := append([]string{"MINAO_CONFIG_DIR=" + configDir}, tc.env...)
			opts := isolatedOptions(t, env...)
			opts.Discovery = newTestDiscovery(t, "LOCAL_HTTP_KEY")
			inputPath := filepath.Join(opts.WorkDir, "sample.go")
			writeCLIFile(t, inputPath, "package sample\n")

			code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
			if code != ExitSuccess {
				t.Fatalf("review = %d stderr=%q stdout=%q", code, stderr, stdout)
			}
			if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
				t.Fatalf("result = %+v", result)
			}
			mu.Lock()
			defer mu.Unlock()
			if requests != 1 || requestedModel != "local-http/override-model" {
				t.Fatalf("requests=%d model=%q, want 1 request for override model", requests, requestedModel)
			}
		})
	}
}

func TestReviewFixRejectsNonFixCapableExplicitBackendBeforeSetup(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()

	for _, backendID := range []string{"codex", "http"} {
		t.Run(backendID, func(t *testing.T) {
			opts := isolatedOptions(t, "MINAO_GITHUB_API_URL="+server.URL, "GITHUB_REPOSITORY=example/review")
			opts.Discovery = allAuthDiscovery(t)
			code, stdout, stderr := runCLIWithOptions(t, opts,
				"review", "--pr", "42", "--fix", "--backend", backendID,
				"--provider", "commandcode", "--model", "commandcode/deepseek/deepseek-v4.1-flash", "--format", "json")
			if code != ExitUnavailable {
				t.Fatalf("review --fix --backend %s = %d stderr=%q stdout=%q", backendID, code, stderr, stdout)
			}
			if !strings.Contains(stderr, "does not support auto-fix") {
				t.Fatalf("stderr = %q, want unsupported backend diagnostic", stderr)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Fatalf("unsupported --backend triggered %d GitHub requests", requests)
	}
}

func TestReviewAppliesProfileFallbackLimitsAndPrompt(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	writeCLIFile(t, filepath.Join(configDir, "config.json"), `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "effort": "high",
	      "fallbackList": [
	        { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	      ],
	      "focus": "profile security focus",
	      "criteria": ["criterion alpha", "criterion beta"],
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 30
	    }
	  }
	}`)
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	opts.Discovery = allAuthDiscovery(t)
	commandcode := &testBackend{id: "opencode"}
	openrouter := &testBackend{id: "opencode", execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{}, review.WrapError(review.ClassUnavailable, "test.quota", errors.New("provider quota exhausted"))
	}}
	deepseek := &testBackend{id: "opencode"}
	opts.Backends = map[string]review.Backend{
		"commandcode": commandcode,
		"openrouter":  openrouter,
		"deepseek":    deepseek,
	}
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
	if code != ExitSuccess {
		t.Fatalf("review = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	if commandcode.callCount() != 0 || openrouter.callCount() != 1 || deepseek.callCount() != 1 {
		t.Fatalf("profile route calls commandcode=%d openrouter=%d deepseek=%d",
			commandcode.callCount(), openrouter.callCount(), deepseek.callCount())
	}
	req := deepseek.captured()[0]
	if req.Model.Provider != "deepseek" || req.Model.Effort != "high" || req.TimeoutSeconds != 30 {
		t.Fatalf("profile route request = %+v timeout=%d", req.Model, req.TimeoutSeconds)
	}
	for _, want := range []string{
		"## Focus", "profile security focus",
		"## Additional Review Criteria", "criterion alpha\ncriterion beta",
	} {
		if !strings.Contains(req.Instructions, want) {
			t.Fatalf("profile instructions missing %q: %q", want, req.Instructions)
		}
	}
}

func TestReviewProfileHTTPFallbackBuildsBackendWithRouteModel(t *testing.T) {
	cases := []struct {
		name       string
		providers  string
		profile    string
		wantModels []string
	}{
		{
			name:       "same provider fallback model",
			providers:  `{"version":2,"providers":{"local-http":{"harness":"http","model":"local-http/default-model","baseURL":"__URL__/v1","authEnvVars":["LOCAL_HTTP_KEY"],"candidateEnvVars":["LOCAL_HTTP_KEY"]}}}`,
			profile:    `{"version":2,"profile":"security","profiles":{"security":{"provider":"local-http","model":"local-http/primary-model","fallbackList":[{"provider":"local-http","model":"local-http/fallback-model"}]}}}`,
			wantModels: []string{"local-http/primary-model", "local-http/fallback-model"},
		},
		{
			name:       "different provider fallback model",
			providers:  `{"version":2,"providers":{"local-a":{"harness":"http","model":"local-a/default-model","baseURL":"__URL__/v1","authEnvVars":["LOCAL_HTTP_KEY"],"candidateEnvVars":["LOCAL_HTTP_KEY"]},"local-b":{"harness":"http","model":"local-b/default-model","baseURL":"__URL__/v1","authEnvVars":["LOCAL_HTTP_KEY"],"candidateEnvVars":["LOCAL_HTTP_KEY"]}}}`,
			profile:    `{"version":2,"profile":"security","profiles":{"security":{"provider":"local-a","model":"local-a/primary-model","fallbackList":[{"provider":"local-b","model":"local-b/fallback-model"}]}}}`,
			wantModels: []string{"local-a/primary-model", "local-b/fallback-model"},
		},
	}
	t.Setenv("LOCAL_HTTP_KEY", "test-key")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var models []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(body, &payload)
				mu.Lock()
				models = append(models, payload.Model)
				mu.Unlock()
				if strings.Contains(payload.Model, "primary-model") {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"message":"quota exhausted","type":"insufficient_quota","code":"insufficient_quota"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n"},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()

			configDir := filepath.Join(t.TempDir(), "config")
			writeCLIFile(t, filepath.Join(configDir, "providers.json"), strings.ReplaceAll(tc.providers, "__URL__", server.URL))
			writeCLIFile(t, filepath.Join(configDir, "config.json"), tc.profile)
			opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir, "LOCAL_HTTP_KEY=test-key")
			opts.Discovery = newTestDiscovery(t, "LOCAL_HTTP_KEY")
			inputPath := filepath.Join(opts.WorkDir, "sample.go")
			writeCLIFile(t, inputPath, "package sample\n")

			code, stdout, stderr := runCLIWithOptions(t, opts, "review", inputPath, "--format", "json")
			if code != ExitSuccess {
				t.Fatalf("review = %d stderr=%q stdout=%q", code, stderr, stdout)
			}
			if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
				t.Fatalf("result = %+v", result)
			}
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(models, ",") != strings.Join(tc.wantModels, ",") {
				t.Fatalf("requested models = %v, want %v", models, tc.wantModels)
			}
		})
	}
}

func TestReviewShellFlagParsingLocal(t *testing.T) {
	opts, err := parseReviewArgs([]string{
		"file.txt",
		"--shell-mode", "allowlist",
		"--allow-shell", " go test * ",
		"--allow-shell=npm run lint",
	})
	if err != nil {
		t.Fatalf("parseReviewArgs: %v", err)
	}
	if opts.ShellMode != "allowlist" {
		t.Fatalf("shell mode = %q, want allowlist", opts.ShellMode)
	}
	if len(opts.AllowShell) != 2 || opts.AllowShell[0] != "go test *" || opts.AllowShell[1] != "npm run lint" {
		t.Fatalf("allow shell = %v", opts.AllowShell)
	}
	perms, err := opts.reviewPermissions()
	if err != nil || perms.Shell != "allowlist" || len(perms.AllowedCommands) != 2 {
		t.Fatalf("reviewPermissions = %+v, %v", perms, err)
	}

	opts, err = parseReviewArgs([]string{"file.txt", "--allow-shell", "go test *"})
	if err != nil {
		t.Fatalf("parseReviewArgs allow-shell only: %v", err)
	}
	if opts.ShellMode != "allowlist" {
		t.Fatalf("allow-shell without --shell-mode = %q, want allowlist", opts.ShellMode)
	}
	perms, err = opts.reviewPermissions()
	if err != nil || perms.Shell != "allowlist" || len(perms.AllowedCommands) != 1 || perms.AllowedCommands[0] != "go test *" {
		t.Fatalf("inferred allowlist permissions = %+v, %v", perms, err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown mode", []string{"file.txt", "--shell-mode", "sandbox"}},
		{"read-only with allow-shell", []string{"file.txt", "--shell-mode", "read-only", "--allow-shell", "go test *"}},
		{"full with allow-shell", []string{"file.txt", "--shell-mode", "full", "--allow-shell", "go test *"}},
		{"allowlist missing commands", []string{"file.txt", "--shell-mode", "allowlist"}},
		{"bare star", []string{"file.txt", "--shell-mode", "allowlist", "--allow-shell", "*"}},
		{"empty pattern", []string{"file.txt", "--shell-mode", "allowlist", "--allow-shell", "   "}},
		{"missing allow-shell value", []string{"file.txt", "--allow-shell"}},
		{"missing shell-mode value", []string{"file.txt", "--shell-mode"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseReviewArgs(tc.args); err == nil {
				t.Fatalf("parseReviewArgs(%v) accepted invalid shell flags", tc.args)
			}
		})
	}

	opts, err = parseReviewArgs([]string{"file.txt", "--shell-mode", "read-only"})
	if err != nil || opts.ShellMode != "read-only" {
		t.Fatalf("read-only parse = %+v, %v", opts, err)
	}
	opts, err = parseReviewArgs([]string{"file.txt", "--shell-mode", "full"})
	if err != nil || opts.ShellMode != "full" {
		t.Fatalf("full parse = %+v, %v", opts, err)
	}

	usage := reviewUsage()
	for _, want := range []string{"--shell-mode", "--allow-shell", "--repo-context"} {
		if !strings.Contains(usage, want) {
			t.Errorf("review usage missing %q", want)
		}
	}
}
