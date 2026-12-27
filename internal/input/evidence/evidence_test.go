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
	if len(result.Blocks) != 0 {
		t.Fatalf("malformed/missing evidence produced blocks: %+v", result.Blocks)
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
	result, err := Collect(context.Background(), Options{
		Paths:        []string{envPath, binaryPath},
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

func TestCollectInvalidEvidencePath(t *testing.T) {
	if _, err := Collect(context.Background(), Options{Paths: []string{"\x00bad"}}); err == nil {
		t.Fatal("expected invalid request error")
	}
}
