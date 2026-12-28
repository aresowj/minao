package evidence

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func writeEvidenceFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func findEvidenceBlock(result Result, prefix string) (review.LabeledText, bool) {
	for _, block := range result.Blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return block, true
		}
	}
	return review.LabeledText{}, false
}

func TestCollectSARIFEvidenceFiltersToChangedFilesAndBoundsResults(t *testing.T) {
	dir := t.TempDir()
	sarif := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "synthetic-linter"}},
    "results": [
      {"ruleId":"R1","level":"error","message":{"text":"bad change in app.go"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/app.go"},"region":{"startLine":12}}}]},
      {"ruleId":"R2","level":"warning","message":{"text":"unrelated file"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/other.go"},"region":{"startLine":1}}}]}
    ]
  }]
}`
	path := writeEvidenceFile(t, dir, "lint.sarif", sarif)
	result, err := Collect(context.Background(), Options{
		Paths:        []string{path},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	block, ok := findEvidenceBlock(result, "evidence:sarif:")
	if !ok {
		t.Fatalf("missing SARIF block: %+v", result)
	}
	if !strings.Contains(block.Text, "synthetic-linter") || !strings.Contains(block.Text, "src/app.go:12") || !strings.Contains(block.Text, "bad change in app.go") {
		t.Fatalf("SARIF block missing relevant result: %s", block.Text)
	}
	if strings.Contains(block.Text, "unrelated file") {
		t.Fatalf("SARIF block leaked filtered result: %s", block.Text)
	}
	if !strings.Contains(block.Text, "2 total, 1 relevant, 1 shown, 1 filtered") {
		t.Fatalf("SARIF summary = %s", block.Text)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %+v", result.Limitations)
	}

	// A low result limit reports an explicit limitation and truncation note.
	result, err = Collect(context.Background(), Options{
		Paths:        []string{path},
		ChangedFiles: []string{"src/app.go", "src/other.go"},
		Limits:       Limits{MaxResults: 1},
	})
	if err != nil {
		t.Fatalf("Collect bounded: %v", err)
	}
	block, ok = findEvidenceBlock(result, "evidence:sarif:")
	if !ok || !strings.Contains(block.Text, "truncated") {
		t.Fatalf("bounded SARIF block = %+v", block)
	}
	if len(result.Limitations) == 0 || !strings.Contains(strings.Join(result.Limitations, " "), "1-result limit") {
		t.Fatalf("expected SARIF result limit limitation, got %+v", result.Limitations)
	}
}

func TestCollectSARIFMalformedAndMissingEvidenceReportLimitations(t *testing.T) {
	dir := t.TempDir()
	bad := writeEvidenceFile(t, dir, "broken.sarif", `{"version":"2.1.0","runs": [`)
	result, err := Collect(context.Background(), Options{
		Paths:        []string{bad, filepath.Join(dir, "missing.json")},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(result.Blocks) != 1 || !strings.HasPrefix(result.Blocks[0].Label, "evidence:file:") {
		t.Fatalf("malformed SARIF should degrade to text evidence, got %+v", result.Blocks)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "not valid SARIF") || !strings.Contains(joined, "could not be inspected") {
		t.Fatalf("limitations = %s", joined)
	}
}

func TestCollectTextEvidenceFiltersChangedFilesAndSanitizes(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"src/unrelated.go: clean",
		"src/app.go:12: ERROR unused variable",
		"FAIL synthetic/test failure",
		"another unrelated line",
	}, "\n") + "\n"
	path := writeEvidenceFile(t, dir, "lint-report.txt", content)
	result, err := Collect(context.Background(), Options{
		Paths:        []string{path},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	block, ok := findEvidenceBlock(result, "evidence:lint:")
	if !ok {
		t.Fatalf("missing lint block: %+v", result)
	}
	if !strings.Contains(block.Text, "src/app.go:12: ERROR unused variable") || !strings.Contains(block.Text, "FAIL synthetic/test failure") {
		t.Fatalf("lint block missing relevant lines: %s", block.Text)
	}
	if strings.Contains(block.Text, "unrelated line") || strings.Contains(block.Text, "src/unrelated.go: clean") {
		t.Fatalf("lint block included unrelated lines: %s", block.Text)
	}

	// Test evidence uses a different label and respects the total byte limit.
	testPath := writeEvidenceFile(t, dir, "test-results.txt", strings.Repeat("src/app.go: FAIL error line\n", 200))
	result, err = Collect(context.Background(), Options{
		Paths:        []string{testPath},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxTotalBytes: 512, MaxLines: 200},
	})
	if err != nil {
		t.Fatalf("Collect test: %v", err)
	}
	block, ok = findEvidenceBlock(result, "evidence:test:")
	if !ok {
		t.Fatalf("missing test block: %+v", result)
	}
	if len(block.Text) > 600 {
		t.Fatalf("test evidence block not bounded: %d bytes", len(block.Text))
	}
	if len(result.Limitations) == 0 {
		t.Fatal("expected truncation limitation")
	}
}

func TestCollectSkipsSecretAndBinaryEvidence(t *testing.T) {
	dir := t.TempDir()
	envPath := writeEvidenceFile(t, dir, ".env", "TOKEN=evidence-secret-canary\n")
	binaryPath := writeEvidenceFile(t, dir, "report.bin", "abc\x00def")
	gitConfigPath := writeEvidenceFile(t, filepath.Join(dir, ".git"), "config", "[remote \"origin\"]\nurl=https://user:git-secret-canary@example.test/repo.git\n")
	sshPath := writeEvidenceFile(t, filepath.Join(dir, ".ssh"), "config", "Host *\nIdentityFile ~/.ssh/id_rsa\n")
	secretsPath := writeEvidenceFile(t, filepath.Join(dir, "secrets"), "report.txt", "evidence-secret-canary\n")
	kubePath := writeEvidenceFile(t, filepath.Join(dir, ".kube"), "config", "kube-secret-canary\n")
	dockerPath := writeEvidenceFile(t, filepath.Join(dir, ".docker"), "config.json", "docker-secret-canary\n")
	gcloudPath := writeEvidenceFile(t, filepath.Join(dir, ".config", "gcloud"), "application_default_credentials.json", "gcloud-secret-canary\n")
	ghPath := writeEvidenceFile(t, filepath.Join(dir, ".config", "gh"), "hosts.yml", "gh-hosts-canary\n")
	credsYAMLPath := writeEvidenceFile(t, dir, "credentials.yaml", "credentials-yaml-canary\n")
	tokenPath := writeEvidenceFile(t, dir, "token.json", "token-json-canary\n")
	result, err := Collect(context.Background(), Options{
		Paths:        []string{envPath, binaryPath, gitConfigPath, sshPath, secretsPath, kubePath, dockerPath, gcloudPath, ghPath, credsYAMLPath, tokenPath},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(result.Blocks) != 0 {
		t.Fatalf("secret/binary evidence produced blocks: %+v", result.Blocks)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "skipped") {
		t.Fatalf("limitations = %s", joined)
	}
	for _, path := range []string{".git/config", ".ssh/config", "secrets/report.txt", ".kube/config", ".docker/config.json", ".config/gcloud/application_default_credentials.json", ".config/gh/hosts.yml", "credentials.yaml", "token.json"} {
		if !strings.Contains(joined, filepath.Base(path)) && !strings.Contains(joined, "secret") && !strings.Contains(joined, "credentials") && !strings.Contains(joined, "config") && !strings.Contains(joined, "token") {
			t.Fatalf("sensitive path %q was not reported: %s", path, joined)
		}
	}
	for _, canary := range []string{"git-secret-canary", "evidence-secret-canary", "kube-secret-canary", "docker-secret-canary", "gcloud-secret-canary", "gh-hosts-canary", "credentials-yaml-canary", "token-json-canary"} {
		if strings.Contains(joined, canary) {
			t.Fatalf("sensitive content %q leaked into limitations: %s", canary, joined)
		}
	}
}

func TestCollectSARIFSanitizesRuleLevelAndLocation(t *testing.T) {
	dir := t.TempDir()
	sarif := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "synthetic-linter"}},
    "results": [
      {"ruleId":"R1\nINJECT","level":"error\r\nINJECT","message":{"text":"problem"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/app.go\nINJECT"},"region":{"startLine":3}}}]}
    ]
  }]
}`
	path := writeEvidenceFile(t, dir, "lint.sarif", sarif)
	result, err := Collect(context.Background(), Options{Paths: []string{path}})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	block, ok := findEvidenceBlock(result, "evidence:sarif:")
	if !ok {
		t.Fatalf("missing SARIF block: %+v", result)
	}
	for _, line := range strings.Split(block.Text, "\n") {
		if line == "INJECT" {
			t.Fatalf("SARIF field broke the result line format: %q", block.Text)
		}
	}
	if !strings.Contains(block.Text, "- [error INJECT] R1 INJECT at src/app.go INJECT:3: problem") {
		t.Fatalf("SARIF fields were not sanitized onto one line: %q", block.Text)
	}
}

func TestCollectTextEvidenceTruncationReportsLimitations(t *testing.T) {
	dir := t.TempDir()
	var many strings.Builder
	for i := 0; i < 12; i++ {
		many.WriteString("src/app.go: ERROR line ")
		many.WriteString(strings.Repeat("x", 40))
		many.WriteString("\n")
	}
	manyPath := writeEvidenceFile(t, dir, "lint-many.txt", many.String())
	result, err := Collect(context.Background(), Options{
		Paths:        []string{manyPath},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxLines: 3, MaxTotalBytes: 1 << 20},
	})
	if err != nil {
		t.Fatalf("Collect many lines: %v", err)
	}
	if len(result.Blocks) != 1 || !strings.Contains(result.Blocks[0].Text, "more evidence line(s) omitted") {
		t.Fatalf("many-line block = %+v", result.Blocks)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "3-line limit") || !strings.Contains(joined, "omitted") {
		t.Fatalf("line limit not reported in limitations: %s", joined)
	}

	longLine := "src/app.go: ERROR " + strings.Repeat("y", 200) + "\n"
	longPath := writeEvidenceFile(t, dir, "lint-long.txt", longLine)
	result, err = Collect(context.Background(), Options{
		Paths:        []string{longPath},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxLineBytes: 32, MaxLines: 10, MaxTotalBytes: 1 << 20},
	})
	if err != nil {
		t.Fatalf("Collect long line: %v", err)
	}
	if len(result.Blocks) != 1 || strings.Contains(result.Blocks[0].Text, strings.Repeat("y", 100)) {
		t.Fatalf("long-line block not truncated: %+v", result.Blocks)
	}
	joined = strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "truncated at the 32-byte line limit") {
		t.Fatalf("long-line truncation not reported: %s", joined)
	}
}

func TestCollectEvidenceTotalByteBudgetBoundaryNeverExceedsLimit(t *testing.T) {
	dir := t.TempDir()
	firstPath := writeEvidenceFile(t, dir, "first.txt", "src/app.go: ERROR first\n")
	secondPath := writeEvidenceFile(t, dir, "second.txt", "src/app.go: ERROR second\n")
	baseline, err := Collect(context.Background(), Options{
		Paths:        []string{firstPath, secondPath},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxTotalBytes: 1 << 20},
	})
	if err != nil || len(baseline.Blocks) != 2 {
		t.Fatalf("baseline = %+v err=%v", baseline, err)
	}
	firstCost := int64(len(baseline.Blocks[0].Label) + len(baseline.Blocks[0].Text))
	secondLabelLen := int64(len(baseline.Blocks[1].Label))
	// Leave ten text bytes for the second block: less than the truncation
	// notice, so the block must be skipped rather than exceeding the budget.
	limit := firstCost + secondLabelLen + 10
	result, err := Collect(context.Background(), Options{
		Paths:        []string{firstPath, secondPath},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxTotalBytes: limit},
	})
	if err != nil {
		t.Fatalf("Collect boundary: %v", err)
	}
	total := int64(0)
	for _, block := range result.Blocks {
		total += int64(len(block.Label) + len(block.Text))
	}
	if total > limit {
		t.Fatalf("evidence total %d exceeded limit %d: %+v", total, limit, result.Blocks)
	}
	if len(result.Blocks) != 1 {
		t.Fatalf("boundary blocks = %+v, want first block only", result.Blocks)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "omitted") || !strings.Contains(joined, "total limit") {
		t.Fatalf("boundary omission not reported: %s", joined)
	}
}

type fakeBaseSource struct {
	collected review.ReviewContext
}

func (s fakeBaseSource) Collect(context.Context, review.ReviewRequest) (review.ReviewContext, error) {
	return s.collected, nil
}

func TestWrapAppendsEvidenceToReviewContext(t *testing.T) {
	dir := t.TempDir()
	path := writeEvidenceFile(t, dir, "lint.txt", "src/app.go:1: error bad\n")
	base := fakeBaseSource{collected: review.ReviewContext{
		Text: []review.LabeledText{{Label: "git:diff", Text: "+bad"}},
	}}
	wrapped := Wrap(base, Options{Paths: []string{path}, ChangedFiles: []string{"src/app.go"}})
	collected, err := wrapped.Collect(context.Background(), review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("invalid context: %v", err)
	}
	if len(collected.Text) != 2 || !strings.HasPrefix(collected.Text[1].Label, "evidence:lint:") {
		t.Fatalf("collected text = %+v", collected.Text)
	}
}

func TestCollectEvidenceAllowsOutputDirectoriesAndSafeSymlinks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	buildRel := "build/reports/lint.txt"
	writeEvidenceFile(t, dir, buildRel, "src/app.go: ERROR build report\n")
	targetAbs := writeEvidenceFile(t, dir, "target/surefire-reports/test.txt", "src/app.go: ERROR target report\n")

	result, err := Collect(context.Background(), Options{
		Paths:        []string{buildRel, targetAbs},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect output reports: %v", err)
	}
	if len(result.Blocks) != 2 {
		t.Fatalf("output directory evidence blocks = %+v limitations=%+v", result.Blocks, result.Limitations)
	}
	joined := ""
	for _, block := range result.Blocks {
		joined += block.Label + "\n" + block.Text + "\n"
	}
	if !strings.Contains(joined, "build report") || !strings.Contains(joined, "target report") {
		t.Fatalf("output directory evidence missing content: %s", joined)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("output directory evidence reported unexpected limitations: %+v", result.Limitations)
	}

	// Lexical secret/VCS paths are rejected for both relative and absolute inputs.
	secretRel := "secrets/report.txt"
	writeEvidenceFile(t, dir, secretRel, "secret lexical canary\n")
	sshAbs := writeEvidenceFile(t, dir, ".ssh/config", "ssh lexical canary\n")
	result, err = Collect(context.Background(), Options{
		Paths:        []string{secretRel, sshAbs},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect lexical secret paths: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) < 2 {
		t.Fatalf("lexical secrets not blocked: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	if strings.Contains(strings.Join(result.Limitations, "\n"), "canary") {
		t.Fatalf("lexical secret content leaked: %+v", result.Limitations)
	}

	// Symlinks are resolved and rechecked before opening: paths through a
	// symlinked parent to .ssh are rejected even when the lexical path has no
	// sensitive component, for relative and absolute inputs.
	secretDir := filepath.Join(t.TempDir(), ".ssh")
	secretConfig := writeEvidenceFile(t, secretDir, "config", "symlink secret canary\n")
	relLink := filepath.Join(dir, "reports")
	absLink := filepath.Join(dir, "abs-reports")
	if err := os.Symlink(secretDir, relLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(secretDir, absLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(secretConfig, filepath.Join(dir, "secret-link.txt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result, err = Collect(context.Background(), Options{
		Paths:        []string{filepath.Join("reports", "config"), filepath.Join(absLink, "config"), "secret-link.txt"},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect symlinked secrets: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) < 2 {
		t.Fatalf("symlinked secrets not blocked: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	if strings.Contains(strings.Join(result.Limitations, "\n"), "symlink secret canary") {
		t.Fatalf("symlinked secret content leaked: %+v", result.Limitations)
	}

	// Safe symlinks to non-secret reports (including under build/) remain usable.
	safeDir := filepath.Join(dir, "build", "real-reports")
	safeFile := writeEvidenceFile(t, safeDir, "safe.txt", "src/app.go: ERROR safe symlink report\n")
	safeRelLink := filepath.Join(dir, "build", "linked-reports")
	safeAbsLink := filepath.Join(dir, "abs-build-link")
	if err := os.Symlink(safeDir, safeRelLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(safeDir, safeAbsLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	safeFinalLink := filepath.Join(dir, "build", "final-link.txt")
	if err := os.Symlink(safeFile, safeFinalLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result, err = Collect(context.Background(), Options{
		Paths: []string{
			filepath.Join("build", "linked-reports", "safe.txt"),
			filepath.Join(safeAbsLink, "safe.txt"),
			filepath.Join("build", "final-link.txt"),
		},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect safe symlinks: %v", err)
	}
	if len(result.Blocks) != 3 {
		t.Fatalf("safe symlink evidence blocks = %+v limitations=%+v", result.Blocks, result.Limitations)
	}
	safeJoined := ""
	for _, block := range result.Blocks {
		safeJoined += block.Label + "\n" + block.Text + "\n"
	}
	if !strings.Contains(safeJoined, "safe symlink report") {
		t.Fatalf("safe symlink evidence missing content: %s", safeJoined)
	}
}

func TestCollectEvidenceRejectsNestedSensitiveSymlinkComponents(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dotfilesSSH := filepath.Join(root, "dotfiles", "ssh")
	writeEvidenceFile(t, dotfilesSSH, "config", "NESTED_SYMLINK_SECRET_CANARY\n")
	sshLink := filepath.Join(root, ".ssh")
	if err := os.Symlink(filepath.Join("dotfiles", "ssh"), sshLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	reportsLink := filepath.Join(root, "reports")
	if err := os.Symlink(".ssh", reportsLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result, err := Collect(context.Background(), Options{
		Paths:        []string{"reports/config", filepath.Join(root, "reports", "config")},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect nested symlinked secret: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) == 0 {
		t.Fatalf("nested sensitive symlink not blocked: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	joined := strings.Join(result.Limitations, "\n")
	if strings.Contains(joined, "NESTED_SYMLINK_SECRET_CANARY") {
		t.Fatalf("nested sensitive symlink canary leaked: %s", joined)
	}
}

func TestCollectEvidenceRejectsCaseInsensitiveSensitiveComponents(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	sep := string(filepath.Separator)
	sshRel := strings.Join([]string{".SSH", "config"}, sep)
	gitRel := strings.Join([]string{".Git", "config"}, sep)
	writeEvidenceFile(t, dir, sshRel, "CASE_INSENSITIVE_SSH_CANARY\n")
	writeEvidenceFile(t, dir, gitRel, "CASE_INSENSITIVE_GIT_CANARY\n")
	sshAbs := dir + sep + sshRel
	gitAbs := dir + sep + gitRel
	result, err := Collect(context.Background(), Options{
		Paths:        []string{sshRel, gitRel, sshAbs, gitAbs},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect case-insensitive secret paths: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) < 2 {
		t.Fatalf("case-insensitive sensitive paths not blocked: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	joined := strings.Join(result.Limitations, "\n")
	if strings.Contains(joined, "CASE_INSENSITIVE_SSH_CANARY") || strings.Contains(joined, "CASE_INSENSITIVE_GIT_CANARY") {
		t.Fatalf("case-insensitive sensitive content leaked: %s", joined)
	}
}

func TestCollectEvidenceRejectsRawTraversalAndSymlinkTargetTraversal(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	sep := string(filepath.Separator)
	actualSubdir := root + sep + strings.Join([]string{"actual", "subdir"}, sep)
	writeEvidenceFile(t, actualSubdir, "placeholder.txt", "placeholder\n")
	actualSummary := root + sep + strings.Join([]string{"actual", "summary.txt"}, sep)
	if err := os.WriteFile(actualSummary, []byte("SYMLINK_TRAVERSAL_CANARY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The old cleaning behavior would read this wrong file for reports/../summary.txt.
	if err := os.WriteFile(root+sep+"summary.txt", []byte("WRONG_COLLAPSED_TARGET_CANARY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reportsLink := root + sep + "reports"
	if err := os.Symlink(strings.Join([]string{"actual", "subdir"}, sep), reportsLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rawRel := strings.Join([]string{"reports", "..", "summary.txt"}, sep)
	rawAbs := root + sep + rawRel
	result, err := Collect(context.Background(), Options{
		Paths:        []string{rawRel, rawAbs},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect raw traversal: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) == 0 {
		t.Fatalf("raw traversal not rejected: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "traversal") {
		t.Fatalf("raw traversal limitation missing: %s", joined)
	}
	if strings.Contains(joined, "WRONG_COLLAPSED_TARGET_CANARY") || strings.Contains(joined, "SYMLINK_TRAVERSAL_CANARY") {
		t.Fatalf("traversal canary leaked: %s", joined)
	}

	// A symlink target containing .. is rejected before it can be cleaned or
	// followed, for relative and absolute link paths.
	traversalTarget := strings.Join([]string{"actual", "subdir", "..", "summary.txt"}, sep)
	traversalLink := root + sep + "travlink"
	if err := os.Symlink(traversalTarget, traversalLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result, err = Collect(context.Background(), Options{
		Paths:        []string{"travlink", traversalLink},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect symlink target traversal: %v", err)
	}
	if len(result.Blocks) != 0 || len(result.Limitations) == 0 {
		t.Fatalf("symlink target traversal not rejected: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	joined = strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "traversal") || strings.Contains(joined, "SYMLINK_TRAVERSAL_CANARY") {
		t.Fatalf("symlink target traversal result = %s", joined)
	}
}

func TestReadEvidenceFileDescriptorAnchoringSurvivesDirectorySubstitution(t *testing.T) {
	root := t.TempDir()
	reportsDir := filepath.Join(root, "reports")
	writeEvidenceFile(t, reportsDir, "safe.txt", "src/app.go: ERROR anchored safe report\n")
	secretDir := filepath.Join(root, ".ssh")
	writeEvidenceFile(t, secretDir, "safe.txt", "DIRECTORY_SUBSTITUTION_SECRET_CANARY\n")

	var setupErr error
	hookRan := false
	hook := func(dirAbs string) error {
		if filepath.Base(filepath.Clean(dirAbs)) != "reports" {
			return nil
		}
		hookRan = true
		backup := filepath.Join(root, "reports-original")
		if err := os.Rename(reportsDir, backup); err != nil {
			setupErr = err
			return err
		}
		if err := os.Symlink(secretDir, reportsDir); err != nil {
			setupErr = err
			return err
		}
		return nil
	}
	data, tooLarge, sensitiveReason, err := readEvidenceFileWithHook(context.Background(), filepath.Join(reportsDir, "safe.txt"), 1024, []string{root}, hook)
	if setupErr != nil {
		t.Skipf("directory substitution setup unsupported on this platform/environment: %v", setupErr)
	}
	if !hookRan {
		t.Fatal("descriptor walk never reached the reports directory")
	}
	if err != nil {
		t.Fatalf("walker failed after successful directory substitution: %v", err)
	}
	if tooLarge || sensitiveReason != "" {
		t.Fatalf("unexpected result tooLarge=%v reason=%q", tooLarge, sensitiveReason)
	}
	if string(data) != "src/app.go: ERROR anchored safe report\n" {
		t.Fatalf("descriptor read was redirected: %q", data)
	}
	if strings.Contains(string(data), "DIRECTORY_SUBSTITUTION_SECRET_CANARY") {
		t.Fatalf("descriptor read followed substituted directory: %q", data)
	}
}

func TestCollectRejectsSymlinkTargetsOutsideAllowedRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := writeEvidenceFile(t, outside, "host-secret.txt", "src/app.go: ERROR OUTSIDE_ROOT_SECRET_CANARY\n")
	link := filepath.Join(root, "build", "lint.txt")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	absLink := filepath.Join(root, "abs-link.txt")
	if err := os.Symlink(secret, absLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	result, err := Collect(context.Background(), Options{
		Root:         root,
		Paths:        []string{link, absLink},
		ChangedFiles: []string{"src/app.go"},
		Limits:       Limits{MaxTotalBytes: 1 << 20},
	})
	if err != nil {
		t.Fatalf("Collect escaping symlink: %v", err)
	}
	if len(result.Blocks) != 0 {
		t.Fatalf("escaping symlink produced evidence outside root: %+v", result.Blocks)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "outside allowed evidence root") {
		t.Fatalf("escaping symlink limitation missing: %s", joined)
	}
	if strings.Contains(joined, "OUTSIDE_ROOT_SECRET_CANARY") {
		t.Fatalf("outside-root content leaked: %s", joined)
	}
}

func TestCollectNonSarifJSONLinesFallBackToTextEvidence(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		`{"time":"2026-01-01T00:00:00Z","action":"output","output":"src/app.go: ERROR test failed"}`,
		`{"version":"not-sarif","runs":["not-a-sarif-run"]}`,
		`{"time":"2026-01-01T00:00:01Z","action":"fail","output":"FAIL"}`,
	}, "\n") + "\n"
	path := writeEvidenceFile(t, dir, "go-test.json", content)
	result, err := Collect(context.Background(), Options{
		Root:         dir,
		Paths:        []string{path},
		ChangedFiles: []string{"src/app.go"},
	})
	if err != nil {
		t.Fatalf("Collect JSON lines: %v", err)
	}
	block, ok := findEvidenceBlock(result, "evidence:test:")
	if !ok {
		t.Fatalf("JSON lines evidence was dropped or misclassified: blocks=%+v limitations=%+v", result.Blocks, result.Limitations)
	}
	if !strings.Contains(block.Text, "src/app.go: ERROR test failed") {
		t.Fatalf("JSON lines evidence missing relevant content: %q", block.Text)
	}
	if strings.Contains(strings.Join(result.Limitations, "\n"), "not valid SARIF") {
		t.Fatalf("JSON lines were incorrectly parsed as SARIF: %+v", result.Limitations)
	}
}

func TestCollectInvalidEvidencePath(t *testing.T) {
	if _, err := Collect(context.Background(), Options{Paths: []string{"\x00bad"}}); err == nil {
		t.Fatal("expected invalid request error")
	}
}
