package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/eval"
)

func evalTestdataPath(t *testing.T, parts ...string) string {
	t.Helper()
	all := append([]string{"..", "eval", "testdata"}, parts...)
	path, err := filepath.Abs(filepath.Join(all...))
	if err != nil {
		t.Fatalf("resolve eval testdata path: %v", err)
	}
	return path
}

func TestEvalCasesCommand(t *testing.T) {
	opts := isolatedOptions(t)
	code, stdout, stderr := runCLIWithOptions(t, opts, "eval", "cases", "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("eval cases --json = %d stderr=%q", code, stderr)
	}
	var summary eval.CorpusSummary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("eval cases --json is not JSON: %v\n%s", err, stdout)
	}
	if summary.Name != "minao-quality-v1" || len(summary.Cases) != 7 {
		t.Fatalf("unexpected corpus summary: %+v", summary)
	}
	modes := map[string]bool{}
	sources := map[string]bool{}
	for _, item := range summary.Cases {
		modes[item.Mode] = true
		sources[item.Source] = true
	}
	if !modes[eval.ModeLocal] || !modes[eval.ModePR] || !sources[eval.SourceRepositoryHistory] || !sources[eval.SourceSynthetic] {
		t.Fatalf("corpus modes/sources incomplete: modes=%v sources=%v", modes, sources)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "cases", "--format", "markdown")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("eval cases markdown = %d stderr=%q", code, stderr)
	}
	for _, want := range []string{"# Minao Eval Corpus", "history-incremental-prior-review", "synthetic-local-clean", "synthetic-pr-clean"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("eval cases markdown missing %q:\n%s", want, stdout)
		}
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "cases", "--corpus", evalTestdataPath(t, "corpus"), "--json")
	if code != ExitSuccess || stderr != "" || !strings.Contains(stdout, `"minao-quality-v1"`) {
		t.Fatalf("eval cases custom corpus = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	code, stdout, _ = runCLIWithOptions(t, opts, "eval", "--help")
	if code != ExitSuccess || !strings.Contains(stdout, "minao eval score") || !strings.Contains(stdout, "--thresholds") {
		t.Fatalf("eval --help = %d stdout=%q", code, stdout)
	}
	code, stdout, _ = runCLIWithOptions(t, opts, "help", "eval")
	if code != ExitSuccess || !strings.Contains(stdout, "Usage:") || !strings.Contains(stdout, "offline") && !strings.Contains(stdout, "Offline") {
		t.Fatalf("help eval = %d stdout=%q", code, stdout)
	}
}

func TestEvalScoreBaselineRegressionAndThresholds(t *testing.T) {
	opts := isolatedOptions(t)
	baseline := evalTestdataPath(t, "reports", "baseline")
	regression := evalTestdataPath(t, "reports", "regression")
	thresholds := evalTestdataPath(t, "thresholds.json")

	code, stdout, stderr := runCLIWithOptions(t, opts, "eval", "score", "--reports", baseline, "--thresholds", thresholds, "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("eval score baseline = %d stderr=%q", code, stderr)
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

	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "score", "--reports", baseline)
	if code != ExitSuccess || stderr != "" || !strings.Contains(stdout, "# Minao Eval Report") || !strings.Contains(stdout, "1500 ms") {
		t.Fatalf("eval score baseline markdown = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// Without thresholds, a low-quality report set is scored successfully.
	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "score", "--reports", regression, "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("eval score regression (no thresholds) = %d stderr=%q", code, stderr)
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
	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "score", "--reports", regression, "--thresholds", thresholds, "--json")
	if code != ExitBlocking || stderr != "" {
		t.Fatalf("eval score regression thresholds = %d stderr=%q", code, stderr)
	}
	var failedResult eval.Result
	if err := json.Unmarshal([]byte(stdout), &failedResult); err != nil {
		t.Fatalf("threshold JSON: %v\n%s", err, stdout)
	}
	if failedResult.Thresholds == nil || failedResult.Thresholds.Passed {
		t.Fatalf("regression thresholds should fail: %+v", failedResult.Thresholds)
	}

	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "score", "--reports", regression, "--format", "markdown")
	if code != ExitSuccess || stderr != "" || !strings.Contains(stdout, "n/a") || !strings.Contains(stdout, "### mode") {
		t.Fatalf("eval score regression markdown = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// Raw minao report file plus shorthand score flags.
	raw := evalTestdataPath(t, "reports", "raw", "synthetic-pr-command-injection.json")
	code, stdout, stderr = runCLIWithOptions(t, opts, "eval", "--reports", raw, "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("eval score raw = %d stderr=%q", code, stderr)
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
	opts := isolatedOptions(t)
	baseline := evalTestdataPath(t, "reports", "baseline")
	missing := filepath.Join(t.TempDir(), "missing")
	badCases := [][]string{
		{"eval"},
		{"eval", "bogus"},
		{"eval", "score"},
		{"eval", "score", "--reports"},
		{"eval", "score", "--reports", missing},
		{"eval", "score", "--reports", baseline, "--thresholds", missing},
		{"eval", "score", "--reports", baseline, "--line-tolerance", "-1"},
		{"eval", "score", "--reports", baseline, "--bogus"},
		{"eval", "cases", "--reports", baseline},
		{"eval", "cases", "--thresholds", missing},
		{"eval", "cases", "--corpus", missing},
	}
	for _, args := range badCases {
		code, _, stderr := runCLIWithOptions(t, opts, args...)
		if code != ExitInvalid || strings.TrimSpace(stderr) == "" {
			t.Fatalf("%v = %d stderr=%q, want invalid", args, code, stderr)
		}
	}
	// Global root help lists the eval command.
	code, stdout, stderr := runCLIWithOptions(t, opts, "--help")
	if code != ExitSuccess || stderr != "" || !strings.Contains(stdout, "eval") {
		t.Fatalf("root --help = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
}
