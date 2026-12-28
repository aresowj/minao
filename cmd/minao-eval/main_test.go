package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/eval"
)

func testdataPath(t *testing.T, parts ...string) string {
	t.Helper()
	all := append([]string{"..", "..", "internal", "eval", "testdata"}, parts...)
	path, err := filepath.Abs(filepath.Join(all...))
	if err != nil {
		t.Fatalf("resolve eval testdata path: %v", err)
	}
	return path
}

func runEval(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestEvalCasesCommand(t *testing.T) {
	code, stdout, stderr := runEval(t, "cases", "--json")
	if code != exitSuccess || stderr != "" {
		t.Fatalf("cases --json = %d stderr=%q", code, stderr)
	}
	var summary eval.CorpusSummary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("cases --json is not JSON: %v\n%s", err, stdout)
	}
	if summary.Name != "minao-quality-v1" || len(summary.Cases) != 7 {
		t.Fatalf("unexpected corpus summary: %+v", summary)
	}
	modes := map[string]bool{}
	sources := map[string]bool{}
	for _, item := range summary.Cases {
		modes[string(item.Mode)] = true
		sources[item.Source] = true
	}
	if !modes[eval.ModeLocal] || !modes[eval.ModePR] || !sources[eval.SourceRepositoryHistory] || !sources[eval.SourceSynthetic] {
		t.Fatalf("corpus modes/sources incomplete: modes=%v sources=%v", modes, sources)
	}

	code, stdout, stderr = runEval(t, "cases", "--format", "markdown")
	if code != exitSuccess || stderr != "" {
		t.Fatalf("cases markdown = %d stderr=%q", code, stderr)
	}
	for _, want := range []string{"# Minao Eval Corpus", "history-incremental-prior-review", "synthetic-local-clean", "synthetic-pr-clean"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("cases markdown missing %q:\n%s", want, stdout)
		}
	}

	code, stdout, stderr = runEval(t, "cases", "--corpus", testdataPath(t, "corpus"), "--json")
	if code != exitSuccess || stderr != "" || !strings.Contains(stdout, `"minao-quality-v1"`) {
		t.Fatalf("cases custom corpus = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	code, stdout, _ = runEval(t, "--help")
	if code != exitSuccess || !strings.Contains(stdout, "minao-eval score") || !strings.Contains(stdout, "--thresholds") || !strings.Contains(stdout, "go run ./cmd/minao-eval") {
		t.Fatalf("--help = %d stdout=%q", code, stdout)
	}
}

func TestEvalScoreBaselineRegressionAndThresholds(t *testing.T) {
	baseline := testdataPath(t, "reports", "baseline")
	regression := testdataPath(t, "reports", "regression")
	thresholds := testdataPath(t, "thresholds.json")

	code, stdout, stderr := runEval(t, "score", "--reports", baseline, "--thresholds", thresholds, "--json")
	if code != exitSuccess || stderr != "" {
		t.Fatalf("score baseline = %d stderr=%q", code, stderr)
	}
	var baselineResult eval.Result
	if err := json.Unmarshal([]byte(stdout), &baselineResult); err != nil {
		t.Fatalf("baseline JSON: %v\n%s", err, stdout)
	}
	if baselineResult.Summary.Cases != 7 || *baselineResult.Summary.Precision != 1 || *baselineResult.Summary.Recall != 1 {
		t.Fatalf("unexpected baseline summary: %+v", baselineResult.Summary)
	}
	if baselineResult.Thresholds == nil || !baselineResult.Thresholds.Passed {
		t.Fatalf("baseline thresholds failed: %+v", baselineResult.Thresholds)
	}

	code, stdout, stderr = runEval(t, "score", "--reports", baseline)
	if code != exitSuccess || stderr != "" || !strings.Contains(stdout, "# Minao Eval Report") || !strings.Contains(stdout, "1500 ms") {
		t.Fatalf("score baseline markdown = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// Without thresholds, a low-quality report set is scored successfully.
	code, stdout, stderr = runEval(t, "score", "--reports", regression, "--json")
	if code != exitSuccess || stderr != "" {
		t.Fatalf("score regression (no thresholds) = %d stderr=%q", code, stderr)
	}
	var regressionResult eval.Result
	if err := json.Unmarshal([]byte(stdout), &regressionResult); err != nil {
		t.Fatalf("regression JSON: %v\n%s", err, stdout)
	}
	if regressionResult.Summary.FalseApprovals != 1 || regressionResult.Summary.DuplicateFindings != 1 || regressionResult.Summary.FixSuccessRate != nil {
		t.Fatalf("unexpected regression summary: %+v", regressionResult.Summary)
	}
	if regressionResult.Thresholds != nil {
		t.Fatalf("thresholds should be absent without --thresholds: %+v", regressionResult.Thresholds)
	}

	// Threshold failures are blocking exit code 1 and still emit machine output.
	code, stdout, stderr = runEval(t, "score", "--reports", regression, "--thresholds", thresholds, "--json")
	if code != exitBlocking || stderr != "" {
		t.Fatalf("score regression thresholds = %d stderr=%q", code, stderr)
	}
	var failedResult eval.Result
	if err := json.Unmarshal([]byte(stdout), &failedResult); err != nil {
		t.Fatalf("threshold JSON: %v\n%s", err, stdout)
	}
	if failedResult.Thresholds == nil || failedResult.Thresholds.Passed {
		t.Fatalf("regression thresholds should fail: %+v", failedResult.Thresholds)
	}

	code, stdout, stderr = runEval(t, "score", "--reports", regression, "--format", "markdown")
	if code != exitSuccess || stderr != "" || !strings.Contains(stdout, "n/a") || !strings.Contains(stdout, "### mode") {
		t.Fatalf("score regression markdown = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// Raw minao report file plus shorthand score flags.
	raw := testdataPath(t, "reports", "raw", "synthetic-pr-command-injection.json")
	code, stdout, stderr = runEval(t, "--reports", raw, "--json")
	if code != exitSuccess || stderr != "" {
		t.Fatalf("score raw = %d stderr=%q", code, stderr)
	}
	var rawResult eval.Result
	if err := json.Unmarshal([]byte(stdout), &rawResult); err != nil {
		t.Fatalf("raw JSON: %v\n%s", err, stdout)
	}
	if rawResult.Cases[0].CaseID != "synthetic-pr-command-injection" || rawResult.Summary.Tokens.Available {
		t.Fatalf("unexpected raw result: %+v", rawResult)
	}
	if rawResult.Summary.MissingData[eval.MissingTokens] != 1 || rawResult.Summary.MissingData[eval.MissingPromptVersion] != 1 {
		t.Fatalf("raw missing data not honest: %+v", rawResult.Summary.MissingData)
	}
}

func TestEvalScoreErrors(t *testing.T) {
	baseline := testdataPath(t, "reports", "baseline")
	missing := filepath.Join(t.TempDir(), "missing")
	badCases := [][]string{
		{},
		{"bogus"},
		{"score"},
		{"score", "--reports"},
		{"score", "--reports", missing},
		{"score", "--reports", baseline, "--thresholds", missing},
		{"score", "--reports", baseline, "--line-tolerance", "-1"},
		{"score", "--reports", baseline, "--bogus"},
		{"cases", "--reports", baseline},
		{"cases", "--thresholds", missing},
		{"cases", "--corpus", missing},
	}
	for _, args := range badCases {
		code, _, stderr := runEval(t, args...)
		if code != exitInvalid || strings.TrimSpace(stderr) == "" {
			t.Fatalf("%v = %d stderr=%q, want invalid", args, code, stderr)
		}
	}
}

func TestEvalOutputWriteFailure(t *testing.T) {
	baseline := testdataPath(t, "reports", "baseline")
	var stdout failingWriter
	code := run([]string{"score", "--reports", baseline}, &stdout, &bytes.Buffer{})
	if code != exitExecution {
		t.Fatalf("write failure = %d, want execution failure", code)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, &writeError{}
}

type writeError struct{}

func (*writeError) Error() string { return "write failed" }
