package eval

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
)

func testdataPath(parts ...string) string {
	all := append([]string{"testdata"}, parts...)
	return filepath.Join(all...)
}

func TestEmbeddedCorpusCoversRequiredFixturesAndReplaysOffline(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	corpusRoot := os.DirFS(testdataPath("corpus"))
	summary := SummarizeCorpus(corpus)
	if summary.Name == "" || len(summary.Cases) < 7 {
		t.Fatalf("unexpected corpus summary: %+v", summary)
	}
	counts := map[string]int{}
	for _, c := range corpus.Cases {
		counts[c.Mode+"/"+c.Source+"/clean="+boolString(c.Clean)]++
		context, err := ReplayCase(c, corpusRoot)
		if err != nil {
			t.Fatalf("ReplayCase(%s): %v", c.ID, err)
		}
		if len(context.Text) != len(c.Materials) {
			t.Fatalf("case %s replayed %d blocks, want %d", c.ID, len(context.Text), len(c.Materials))
		}
		for _, block := range context.Text {
			if strings.TrimSpace(block.Label) == "" || strings.TrimSpace(block.Text) == "" {
				t.Fatalf("case %s replay block is empty: %+v", c.ID, block)
			}
		}
		if c.Source == SourceRepositoryHistory {
			if c.Provenance == nil || strings.TrimSpace(c.Provenance.Sanitization) == "" {
				t.Fatalf("case %s missing sanitization provenance", c.ID)
			}
		}
	}
	for _, want := range []string{
		"pr/repository-history/clean=false",
		"local/repository-history/clean=false",
		"local/synthetic/clean=false",
		"local/synthetic/clean=true",
		"pr/synthetic/clean=false",
		"pr/synthetic/clean=true",
	} {
		if counts[want] == 0 {
			t.Fatalf("embedded corpus missing fixture category %q; counts=%v", want, counts)
		}
	}
	// Fixtures must stay sanitized and credential-free.
	for _, c := range corpus.Cases {
		for _, material := range c.Materials {
			data, err := os.ReadFile(testdataPath("corpus", filepath.FromSlash(material.File)))
			if err != nil {
				t.Fatalf("read fixture %s: %v", material.File, err)
			}
			text := string(data)
			for _, forbidden := range []string{"BEGIN PRIVATE KEY", "sk-", "ghp_", "github_pat_", "AKIA"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("fixture %s contains credential-shaped marker %q", material.File, forbidden)
				}
			}
		}
	}
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func TestDeterministicMatchingDuplicatesLocationAndFalseApproval(t *testing.T) {
	corpus := &Corpus{
		SchemaVersion: SchemaVersion,
		Name:          "matcher-test",
		Cases: []Case{{
			ID:              "matcher-case",
			Title:           "Matcher behavior",
			Mode:            ModeLocal,
			Source:          SourceSynthetic,
			ExpectedVerdict: review.VerdictChangesRequested,
			ExpectedFindings: []ExpectedFinding{
				{ID: "sql", Severity: review.SeverityCritical, Path: "src/app.go", StartLine: 10, EndLine: 12, Keywords: []string{"sql injection"}, Description: "SQL injection"},
				{ID: "error", Severity: review.SeverityMedium, Path: "src/app.go", StartLine: 30, EndLine: 30, Keywords: []string{"missing error"}, Description: "Missing error check"},
			},
		}},
	}
	report := Report{
		SourcePath: "reports/matcher-case.json",
		CaseID:     "matcher-case",
		Metadata: RunMetadata{
			Provider: "provider-a", Model: "model-a", PromptVersion: "v1", Mode: ModeLocal, ContextStrategy: "diff",
			LatencyMS: int64Ptr(1000), Tokens: &TokenUsage{Input: 100, Output: 20, Total: 120}, CostUSD: float64Ptr(0.01),
			Fix: &FixOutcome{Attempted: true, Success: boolPtr(true)},
		},
		Result: review.ReviewResult{
			Status:  review.StatusCompleted,
			Verdict: review.VerdictPass, // false approval on a known-bad case
			Findings: []review.Finding{
				{Severity: review.SeverityCritical, Location: review.Location{Path: "repo/src/app.go", StartLine: 11}, Description: "SQL injection in query"},
				{Severity: review.SeverityCritical, Location: review.Location{Path: "src/app.go", StartLine: 11}, Description: "SQL injection duplicate"},
				{Severity: review.SeverityMedium, Location: review.Location{Path: "./src/app.go", StartLine: 33}, Description: "Missing error check is discarded"},
				{Severity: review.SeverityLow, Location: review.Location{Path: "src/other.go", StartLine: 1}, Description: "Unrelated note"},
			},
			Attempts: []review.Attempt{{Backend: "fake", Status: review.StatusCompleted, Verdict: review.VerdictPass, DurationMilliseconds: 1000}},
		},
	}
	result, err := Score(corpus, []Report{report}, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	metrics := result.Summary
	if metrics.Cases != 1 || metrics.ExpectedFindings != 2 || metrics.CriticalFindings != 1 {
		t.Fatalf("unexpected counts: %+v", metrics)
	}
	if metrics.MatchedFindings != 2 || metrics.ReportedFindings != 4 || metrics.FalsePositives != 1 || metrics.DuplicateFindings != 1 {
		t.Fatalf("unexpected matching metrics: %+v", metrics)
	}
	if metrics.Precision == nil || *metrics.Precision != 0.5 || metrics.Recall == nil || *metrics.Recall != 1 {
		t.Fatalf("unexpected precision/recall: %+v", metrics)
	}
	if metrics.CriticalRecall == nil || *metrics.CriticalRecall != 1 {
		t.Fatalf("unexpected critical recall: %+v", metrics.CriticalRecall)
	}
	if metrics.LocationAccuracy == nil || *metrics.LocationAccuracy != 0.5 {
		t.Fatalf("unexpected location accuracy: %+v", metrics.LocationAccuracy)
	}
	if metrics.FalseApprovals != 1 || !result.Cases[0].FalseApproval {
		t.Fatalf("false approval not detected: %+v", result.Cases[0])
	}
	if len(result.Cases[0].Duplicates) != 1 || result.Cases[0].Duplicates[0].Index != 1 {
		t.Fatalf("duplicate finding not identified deterministically: %+v", result.Cases[0].Duplicates)
	}
	if len(result.Cases[0].FalsePositives) != 1 || result.Cases[0].FalsePositives[0].Index != 3 {
		t.Fatalf("false positive not identified: %+v", result.Cases[0].FalsePositives)
	}

	// Tolerance widens accurate location matching without changing recall.
	tolerant, err := Score(corpus, []Report{report}, ScoreOptions{LineTolerance: 3})
	if err != nil {
		t.Fatalf("Score tolerant: %v", err)
	}
	if tolerant.Summary.LocationAccuracy == nil || *tolerant.Summary.LocationAccuracy != 1 {
		t.Fatalf("line tolerance did not apply: %+v", tolerant.Summary.LocationAccuracy)
	}

	// Repeated scoring and reversed input order must produce identical JSON.
	resultAgain, err := Score(corpus, []Report{report}, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score again: %v", err)
	}
	first, _ := json.Marshal(result)
	second, _ := json.Marshal(resultAgain)
	if string(first) != string(second) {
		t.Fatalf("scoring is not deterministic:\n%s\n%s", first, second)
	}
	multi := append([]Report{report}, report)
	resultMulti, err := Score(corpus, multi, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score multi: %v", err)
	}
	reversed, err := Score(corpus, []Report{multi[1], multi[0]}, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score reversed: %v", err)
	}
	a, _ := json.Marshal(resultMulti)
	b, _ := json.Marshal(reversed)
	if string(a) != string(b) {
		t.Fatalf("report ordering affected result")
	}
}

func TestScoreEmbeddedBaselineReportsAndThresholds(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	reports, err := LoadReports(testdataPath("reports", "baseline"), corpus)
	if err != nil {
		t.Fatalf("LoadReports baseline: %v", err)
	}
	thresholds, err := LoadThresholdsFile(testdataPath("thresholds.json"))
	if err != nil {
		t.Fatalf("LoadThresholdsFile: %v", err)
	}
	result, err := Score(corpus, reports, ScoreOptions{Thresholds: thresholds})
	if err != nil {
		t.Fatalf("Score baseline: %v", err)
	}
	if len(result.Cases) != 7 || result.Corpus.Cases != 7 {
		t.Fatalf("cases = %d/%d, want 7", len(result.Cases), result.Corpus.Cases)
	}
	metrics := result.Summary
	if metrics.ExpectedFindings != 8 || metrics.CriticalFindings != 2 || metrics.ReportedFindings != 8 || metrics.MatchedFindings != 8 || metrics.CriticalMatched != 2 {
		t.Fatalf("unexpected baseline counts: %+v", metrics)
	}
	if metrics.FalsePositives != 0 || metrics.DuplicateFindings != 0 || metrics.FalseApprovals != 0 {
		t.Fatalf("baseline has quality regressions: %+v", metrics)
	}
	if *metrics.Precision != 1 || *metrics.Recall != 1 || *metrics.CriticalRecall != 1 || *metrics.LocationAccuracy != 1 {
		t.Fatalf("baseline rates are not perfect: %+v", metrics)
	}
	if metrics.FixAttempts != 2 || metrics.FixSuccesses != 2 || metrics.FixSuccessRate == nil || *metrics.FixSuccessRate != 1 {
		t.Fatalf("unexpected fix metrics: %+v", metrics)
	}
	if metrics.LatencySamples != 7 || metrics.LatencyP95MS == nil || *metrics.LatencyP95MS != 1500 {
		t.Fatalf("unexpected latency metrics: samples=%d p95=%v", metrics.LatencySamples, metrics.LatencyP95MS)
	}
	if !metrics.Tokens.Available || metrics.Tokens.RunsWithData != 7 || metrics.Tokens.TotalTokens != 8400 || metrics.Tokens.PerValidFinding == nil || *metrics.Tokens.PerValidFinding != 1050 {
		t.Fatalf("unexpected token metrics: %+v", metrics.Tokens)
	}
	if !metrics.Cost.Available || metrics.Cost.RunsWithData != 7 || math.Abs(metrics.Cost.TotalUSD-0.07) > 1e-9 || metrics.Cost.PerValidFinding == nil || math.Abs(*metrics.Cost.PerValidFinding-0.00875) > 1e-9 {
		t.Fatalf("unexpected cost metrics: %+v", metrics.Cost)
	}
	if len(metrics.MissingData) != 0 {
		t.Fatalf("baseline should not have missing data: %v", metrics.MissingData)
	}
	if result.Thresholds == nil || !result.Thresholds.Passed || len(result.Thresholds.Checks) != 11 {
		t.Fatalf("baseline thresholds failed: %+v", result.Thresholds)
	}
	// Comparisons cover all requested axes and modes.
	for _, dimension := range []string{DimensionProvider, DimensionModel, DimensionPromptVersion, DimensionMode, DimensionContextStrategy} {
		if len(result.Comparisons[dimension]) == 0 {
			t.Fatalf("missing comparison dimension %s", dimension)
		}
	}
	if result.Comparisons[DimensionMode][ModeLocal].Cases != 3 || result.Comparisons[DimensionMode][ModePR].Cases != 4 {
		t.Fatalf("unexpected mode comparison: %+v", result.Comparisons[DimensionMode])
	}
	if result.Comparisons[DimensionProvider]["opencode"].Cases != 7 || result.Comparisons[DimensionPromptVersion]["prompt-v1"].Cases != 7 || result.Comparisons[DimensionContextStrategy]["diff+workspace"].Cases != 7 {
		t.Fatalf("unexpected dimension comparisons: %+v", result.Comparisons)
	}
	markdown := RenderMarkdown(result)
	for _, want := range []string{"# Minao Eval Report", "## Regression Thresholds", "Status: **PASS**", "### provider", "### prompt_version", "### mode", "### context_strategy", "100.0%", "1500 ms"} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("markdown missing %q:\n%s", want, markdown)
		}
	}
}

func TestScoreRegressionReportsAndHonestMissingData(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	reports, err := LoadReports(testdataPath("reports", "regression"), corpus)
	if err != nil {
		t.Fatalf("LoadReports regression: %v", err)
	}
	thresholds, err := LoadThresholdsFile(testdataPath("thresholds.json"))
	if err != nil {
		t.Fatalf("LoadThresholdsFile: %v", err)
	}
	result, err := Score(corpus, reports, ScoreOptions{Thresholds: thresholds})
	if err != nil {
		t.Fatalf("Score regression: %v", err)
	}
	metrics := result.Summary
	if metrics.Cases != 4 || metrics.ExpectedFindings != 4 || metrics.ReportedFindings != 4 || metrics.MatchedFindings != 2 {
		t.Fatalf("unexpected regression counts: %+v", metrics)
	}
	if metrics.FalsePositives != 1 || metrics.DuplicateFindings != 1 || metrics.FalseApprovals != 1 {
		t.Fatalf("regression detection counts wrong: %+v", metrics)
	}
	if *metrics.Precision != 0.5 || *metrics.Recall != 0.5 || *metrics.CriticalRecall != 1 || *metrics.LocationAccuracy != 0.5 {
		t.Fatalf("regression rates wrong: %+v", metrics)
	}
	if metrics.FixAttempts != 0 || metrics.FixSuccessRate != nil {
		t.Fatalf("fix success must be unavailable without known attempts: %+v", metrics)
	}
	if metrics.LatencySamples != 3 || metrics.LatencyP95MS == nil || *metrics.LatencyP95MS != 2500 {
		t.Fatalf("unexpected latency: samples=%d p95=%v", metrics.LatencySamples, metrics.LatencyP95MS)
	}
	if !metrics.Tokens.Available || metrics.Tokens.RunsWithData != 3 || metrics.Tokens.TotalTokens != 4400 || metrics.Tokens.PerValidFinding == nil || *metrics.Tokens.PerValidFinding != 4400 {
		t.Fatalf("unexpected tokens: %+v", metrics.Tokens)
	}
	if !metrics.Cost.Available || metrics.Cost.RunsWithData != 3 || math.Abs(metrics.Cost.TotalUSD-0.035) > 1e-9 || metrics.Cost.PerValidFinding == nil || math.Abs(*metrics.Cost.PerValidFinding-0.035) > 1e-9 {
		t.Fatalf("unexpected cost: %+v", metrics.Cost)
	}
	wantMissing := map[string]int{MissingLatencyMS: 1, MissingTokens: 1, MissingCostUSD: 1, MissingFixOutcome: 1}
	if !reflect.DeepEqual(metrics.MissingData, wantMissing) {
		t.Fatalf("missing data = %v, want %v", metrics.MissingData, wantMissing)
	}
	if result.Thresholds == nil || result.Thresholds.Passed {
		t.Fatalf("regression thresholds should fail: %+v", result.Thresholds)
	}
	failed := map[string]ThresholdCheck{}
	for _, check := range result.Thresholds.Checks {
		failed[check.Name] = check
	}
	for _, name := range []string{"min_precision", "min_recall", "min_location_accuracy", "min_fix_success_rate", "max_false_approvals", "max_duplicates"} {
		check, ok := failed[name]
		if !ok || check.Passed || check.Reason == "" {
			t.Fatalf("threshold %s should fail with reason: %+v", name, check)
		}
	}
	if failed["min_fix_success_rate"].Passed || !strings.Contains(failed["min_fix_success_rate"].Reason, "unavailable") {
		t.Fatalf("fix threshold failure should explain missing attempts: %+v", failed["min_fix_success_rate"])
	}
	for _, name := range []string{"incomplete_runs", "min_critical_recall", "max_p95_latency_ms", "max_tokens_per_valid_finding", "max_cost_per_valid_finding"} {
		if check := failed[name]; !check.Passed {
			t.Fatalf("threshold %s unexpectedly failed: %+v", name, check)
		}
	}
	var falseApprovalCase, inaccurateCase *CaseResult
	for i := range result.Cases {
		switch result.Cases[i].CaseID {
		case "history-stacked-pr-retarget":
			falseApprovalCase = &result.Cases[i]
		case "synthetic-local-path-traversal":
			inaccurateCase = &result.Cases[i]
		}
	}
	if falseApprovalCase == nil || !falseApprovalCase.FalseApproval || falseApprovalCase.Metrics.MatchedFindings != 0 {
		t.Fatalf("stacked PR false approval not recorded: %+v", falseApprovalCase)
	}
	if inaccurateCase == nil || inaccurateCase.Metrics.LocationAccuracy == nil || *inaccurateCase.Metrics.LocationAccuracy != 0 {
		t.Fatalf("wrong line should reduce location accuracy: %+v", inaccurateCase)
	}
	wantCaseMissing := []string{MissingLatencyMS, MissingTokens, MissingCostUSD, MissingFixOutcome}
	if !reflect.DeepEqual(inaccurateCase.MissingData, wantCaseMissing) {
		t.Fatalf("case missing data = %v, want %v", inaccurateCase.MissingData, wantCaseMissing)
	}
	markdown := RenderMarkdown(result)
	for _, want := range []string{"Status: **FAIL**", "FALSE APPROVAL", "n/a", "missing=[latency_ms, tokens, cost_usd, fix_outcome]", "false-positives=1", "duplicates=1"} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("regression markdown missing %q:\n%s", want, markdown)
		}
	}
}

func TestNonCompletedReportsFailClosedOnCleanAndKnownBadCases(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	dir := t.TempDir()
	writeRawReport(t, dir, "synthetic-local-clean__skipped.json", review.ReviewResult{
		Status: review.StatusSkipped,
		Attempts: []review.Attempt{{
			Backend: "opencode", Model: review.Model{Provider: "opencode", ID: "opencode/deepseek-v4.1-flash"},
			Status: review.StatusSkipped, Reason: "nothing to review",
		}},
	})
	writeRawReport(t, dir, "synthetic-local-clean__failed.json", review.ReviewResult{
		Status: review.StatusFailed,
		Attempts: []review.Attempt{{
			Backend: "opencode", Model: review.Model{Provider: "opencode", ID: "opencode/deepseek-v4.1-flash"},
			Status: review.StatusFailed, Reason: "provider timeout",
		}},
	})
	matchingFindings := []review.Finding{
		{Severity: review.SeverityCritical, Location: review.Location{Path: "internal/ci/runner.go", StartLine: 2}, Description: "Command injection: ref is interpolated into sh -c."},
		{Severity: review.SeverityMedium, Location: review.Location{Path: "internal/ci/runner.go", StartLine: 11}, Description: "cleanup discards the os.RemoveAll error."},
	}
	for _, status := range []review.Status{review.StatusFailed, review.StatusSkipped} {
		writeRawReport(t, dir, "synthetic-pr-command-injection__"+string(status)+".json", review.ReviewResult{
			Status:   status,
			Findings: matchingFindings,
			Attempts: []review.Attempt{{
				Backend: "opencode", Model: review.Model{Provider: "opencode", ID: "opencode/deepseek-v4.1-flash"},
				Status: status, Reason: "provider timeout",
			}},
		})
	}
	reports, err := LoadReports(dir, corpus)
	if err != nil {
		t.Fatalf("LoadReports non-completed: %v", err)
	}
	thresholds := &Thresholds{
		SchemaVersion:     SchemaVersion,
		MinPrecision:      float64Ptr(0.5),
		MinRecall:         float64Ptr(0.5),
		MaxFalseApprovals: intPtr(0),
	}
	result, err := Score(corpus, reports, ScoreOptions{Thresholds: thresholds})
	if err != nil {
		t.Fatalf("Score non-completed: %v", err)
	}
	metrics := result.Summary
	if metrics.Cases != 4 || metrics.IncompleteRuns != 4 || metrics.FalseApprovals != 4 {
		t.Fatalf("non-completed runs not classified: %+v", metrics)
	}
	if metrics.MatchedFindings != 0 || metrics.CriticalMatched != 0 || metrics.ExpectedFindings != 4 || metrics.ReportedFindings != 4 || metrics.FalsePositives != 4 {
		t.Fatalf("non-completed reports earned matching credit: %+v", metrics)
	}
	if metrics.Precision == nil || *metrics.Precision != 0 || metrics.Recall == nil || *metrics.Recall != 0 {
		t.Fatalf("non-completed precision/recall must be zero: precision=%v recall=%v", metrics.Precision, metrics.Recall)
	}
	if metrics.CriticalRecall == nil || *metrics.CriticalRecall != 0 || metrics.LocationAccuracy != nil {
		t.Fatalf("non-completed critical recall/location wrong: %+v", metrics)
	}
	if result.Thresholds == nil || result.Thresholds.Passed {
		t.Fatalf("non-completed reports must fail regression gates: %+v", result.Thresholds)
	}
	failedIncomplete := false
	for _, check := range result.Thresholds.Checks {
		if check.Name == "incomplete_runs" {
			failedIncomplete = !check.Passed && check.Actual != nil && *check.Actual == 4 && strings.Contains(check.Reason, "did not complete")
		}
	}
	if !failedIncomplete {
		t.Fatalf("incomplete_runs threshold check missing or wrong: %+v", result.Thresholds.Checks)
	}

	for _, item := range result.Cases {
		if item.Status != review.StatusSkipped && item.Status != review.StatusFailed {
			t.Fatalf("unexpected non-completed status: %+v", item)
		}
		if !item.FalseApproval || item.Metrics.IncompleteRuns != 1 {
			t.Fatalf("non-completed case not fail-closed: %+v", item)
		}
		if item.Metrics.Precision == nil || *item.Metrics.Precision != 0 || item.Metrics.Recall == nil || *item.Metrics.Recall != 0 || item.Metrics.LocationAccuracy != nil {
			t.Fatalf("non-completed case scored non-zero/has location accuracy: %+v", item.Metrics)
		}
		if item.Metrics.MatchedFindings != 0 || item.Metrics.CriticalMatched != 0 || len(item.Matches) != 0 {
			t.Fatalf("non-completed case earned matches: %+v", item)
		}
		if item.CaseID == "synthetic-pr-command-injection" {
			if len(item.UnmatchedExpected) != 2 || len(item.FalsePositives) != 2 || len(item.Duplicates) != 0 {
				t.Fatalf("non-completed known-bad findings not classified as unmatched false positives: %+v", item)
			}
			if item.Metrics.CriticalRecall == nil || *item.Metrics.CriticalRecall != 0 {
				t.Fatalf("non-completed known-bad critical recall not zero: %+v", item.Metrics)
			}
		} else if len(item.UnmatchedExpected) != 0 || len(item.FalsePositives) != 0 {
			t.Fatalf("non-completed clean case had findings: %+v", item)
		}
	}
	markdown := RenderMarkdown(result)
	for _, want := range []string{
		"Incomplete runs (failed/skipped)",
		"| synthetic-local-clean | local | skipped |",
		"| synthetic-local-clean | local | failed |",
		"| synthetic-pr-command-injection | pr | failed |",
		"| synthetic-pr-command-injection | pr | skipped |",
		"FALSE APPROVAL",
	} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("non-completed markdown missing %q:\n%s", want, markdown)
		}
	}
}

func writeRawReport(t *testing.T, dir, name string, result review.ReviewResult) {
	t.Helper()
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		t.Fatalf("marshal raw report %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatalf("write raw report %s: %v", name, err)
	}
}

func TestMarkdownDescriptionTruncationIsUTF8Safe(t *testing.T) {
	descriptions := []string{
		strings.Repeat("é", 60) + " tail",
		strings.Repeat("😀", 30) + " tail",
	}
	for _, description := range descriptions {
		truncated := truncateUTF8(description, 80)
		if !utf8.ValidString(truncated) || len(truncated) > 80 || !strings.HasSuffix(truncated, "...") {
			t.Fatalf("truncateUTF8 produced invalid or oversized output: %q (%d bytes)", truncated, len(truncated))
		}
		ref := FindingRef{Index: 0, Path: "src/utf8.go", StartLine: 1, EndLine: 1, Description: description}
		if label := findingRefLabel(ref); !utf8.ValidString(label) || !strings.HasSuffix(label, "...") {
			t.Fatalf("findingRefLabel invalid UTF-8: %q", label)
		}
		precision := 0.0
		recall := 1.0
		result := &Result{
			SchemaVersion: SchemaVersion,
			Corpus:        CorpusInfo{Name: "utf8", Cases: 1},
			Summary:       Metrics{Cases: 1, ReportedFindings: 1, FalsePositives: 1, Precision: &precision, Recall: &recall},
			Comparisons:   map[string]map[string]Metrics{},
			Cases: []CaseResult{{
				CaseID: "utf8-case", Mode: ModeLocal, Source: SourceSynthetic, Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested,
				Dimensions:     Dimensions{Provider: "p", Model: "m", PromptVersion: "v", ContextStrategy: "c", Mode: ModeLocal},
				Metrics:        Metrics{Cases: 1, ReportedFindings: 1, FalsePositives: 1, Precision: &precision, Recall: &recall},
				FalsePositives: []FindingRef{ref},
			}},
		}
		markdown := RenderMarkdown(result)
		if !utf8.ValidString(markdown) {
			t.Fatalf("RenderMarkdown emitted invalid UTF-8:\n%s", markdown)
		}
		if !strings.Contains(markdown, "...") {
			t.Fatalf("RenderMarkdown did not truncate long description:\n%s", markdown)
		}
	}
}

func TestLoadRawReportAndSidecarMetadata(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	rawPath := testdataPath("reports", "raw", "synthetic-pr-command-injection.json")
	reports, err := LoadReports(rawPath, corpus)
	if err != nil {
		t.Fatalf("LoadReports raw: %v", err)
	}
	if len(reports) != 1 || reports[0].CaseID != "synthetic-pr-command-injection" {
		t.Fatalf("raw report not mapped to case: %+v", reports)
	}
	metadata := reports[0].Metadata
	if metadata.Provider != "opencode" || metadata.Model != "opencode/deepseek-v4.1-flash" || metadata.Mode != ModePR {
		t.Fatalf("raw metadata inference wrong: %+v", metadata)
	}
	if metadata.LatencyMS == nil || *metadata.LatencyMS != 1750 {
		t.Fatalf("raw latency inference wrong: %v", metadata.LatencyMS)
	}
	if metadata.PromptVersion != "" || metadata.ContextStrategy != "" || metadata.Tokens != nil || metadata.CostUSD != nil || metadata.Fix != nil {
		t.Fatalf("raw report fabricated metadata: %+v", metadata)
	}
	result, err := Score(corpus, reports, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score raw: %v", err)
	}
	metrics := result.Summary
	if *metrics.Precision != 1 || *metrics.Recall != 1 || *metrics.CriticalRecall != 1 || *metrics.LocationAccuracy != 1 {
		t.Fatalf("raw report scoring wrong: %+v", metrics)
	}
	if metrics.FalseApprovals != 0 || metrics.FixSuccessRate != nil || metrics.LatencyP95MS == nil || *metrics.LatencyP95MS != 1750 {
		t.Fatalf("raw report metrics wrong: %+v", metrics)
	}
	if metrics.Tokens.Available || metrics.Tokens.PerValidFinding != nil || metrics.Tokens.Note == "" {
		t.Fatalf("missing token data must be honest: %+v", metrics.Tokens)
	}
	if metrics.Cost.Available || metrics.Cost.PerValidFinding != nil || metrics.Cost.Note == "" {
		t.Fatalf("missing cost data must be honest: %+v", metrics.Cost)
	}
	wantMissing := map[string]int{
		MissingPromptVersion: 1, MissingContextStrategy: 1, MissingTokens: 1, MissingCostUSD: 1, MissingFixOutcome: 1,
	}
	if !reflect.DeepEqual(metrics.MissingData, wantMissing) {
		t.Fatalf("raw missing data = %v, want %v", metrics.MissingData, wantMissing)
	}
	if result.Cases[0].Dimensions.PromptVersion != unknownDimension || result.Cases[0].Dimensions.ContextStrategy != unknownDimension {
		t.Fatalf("missing dimensions must be unknown: %+v", result.Cases[0].Dimensions)
	}
	if result.Comparisons[DimensionPromptVersion][unknownDimension].Cases != 1 {
		t.Fatalf("unknown prompt comparison missing: %+v", result.Comparisons[DimensionPromptVersion])
	}
	// Missing token usage must fail closed when a token threshold is configured.
	thresholds := &Thresholds{SchemaVersion: SchemaVersion, MaxTokensPerValidFinding: float64Ptr(10)}
	thresholdResult, err := Score(corpus, reports, ScoreOptions{Thresholds: thresholds})
	if err != nil {
		t.Fatalf("Score raw thresholds: %v", err)
	}
	if thresholdResult.Thresholds == nil || thresholdResult.Thresholds.Passed {
		t.Fatalf("missing token threshold should fail closed: %+v", thresholdResult.Thresholds)
	}
	tokenCheckFound := false
	for _, check := range thresholdResult.Thresholds.Checks {
		if check.Name == "max_tokens_per_valid_finding" {
			tokenCheckFound = check.Actual == nil && !check.Passed && strings.Contains(check.Reason, "unavailable")
		}
	}
	if !tokenCheckFound {
		t.Fatalf("missing token threshold check wrong: %+v", thresholdResult.Thresholds.Checks)
	}

	// Sidecar metadata overrides raw report metadata and supplies case_id.
	dir := t.TempDir()
	rawBytes, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	reportName := "custom-name.json"
	if err := os.WriteFile(filepath.Join(dir, reportName), rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := `{
		"case_id": "synthetic-pr-command-injection",
		"provider": "custom-provider",
		"model": "custom-model",
		"prompt_version": "p2",
		"context_strategy": "workspace",
		"latency_ms": 2222,
		"tokens": {"input": 500, "output": 50, "total": 550},
		"cost_usd": 0.004,
		"fix": {"attempted": true, "success": false}
	}`
	if err := os.WriteFile(filepath.Join(dir, "custom-name.meta.json"), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecarReports, err := LoadReports(dir, corpus)
	if err != nil {
		t.Fatalf("LoadReports sidecar: %v", err)
	}
	sidecarScore, err := Score(corpus, sidecarReports, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score sidecar: %v", err)
	}
	caseResult := sidecarScore.Cases[0]
	if caseResult.CaseID != "synthetic-pr-command-injection" || caseResult.Run.Provider != "custom-provider" || caseResult.Run.PromptVersion != "p2" || caseResult.Dimensions.ContextStrategy != "workspace" {
		t.Fatalf("sidecar metadata not applied: %+v", caseResult.Run)
	}
	if caseResult.Run.LatencyMS == nil || *caseResult.Run.LatencyMS != 2222 {
		t.Fatalf("sidecar latency = %v", caseResult.Run.LatencyMS)
	}
	if sidecarScore.Summary.Tokens.PerValidFinding == nil || *sidecarScore.Summary.Tokens.PerValidFinding != 275 {
		t.Fatalf("sidecar tokens per finding = %+v", sidecarScore.Summary.Tokens)
	}
	if sidecarScore.Summary.Cost.PerValidFinding == nil || math.Abs(*sidecarScore.Summary.Cost.PerValidFinding-0.002) > 1e-15 {
		t.Fatalf("sidecar cost per finding = %+v", sidecarScore.Summary.Cost)
	}
	if sidecarScore.Summary.FixAttempts != 1 || sidecarScore.Summary.FixSuccesses != 0 || sidecarScore.Summary.FixSuccessRate == nil || *sidecarScore.Summary.FixSuccessRate != 0 {
		t.Fatalf("sidecar fix metrics = %+v", sidecarScore.Summary)
	}
	if len(sidecarScore.Summary.MissingData) != 0 {
		t.Fatalf("sidecar should be complete: %v", sidecarScore.Summary.MissingData)
	}

	// Filename suffix variant maps without a sidecar.
	if err := os.WriteFile(filepath.Join(dir, "synthetic-pr-command-injection__run2.json"), rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Remove the unmatched custom-name pair to test the inference path.
	if err := os.Remove(filepath.Join(dir, reportName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "custom-name.meta.json")); err != nil {
		t.Fatal(err)
	}
	variantReports, err := LoadReports(dir, corpus)
	if err != nil {
		t.Fatalf("LoadReports variant filename: %v", err)
	}
	if len(variantReports) != 1 || variantReports[0].CaseID != "synthetic-pr-command-injection" {
		t.Fatalf("variant filename mapping failed: %+v", variantReports)
	}
}

func TestLoadReportsErrors(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	dir := t.TempDir()
	if _, err := LoadReports(dir, corpus); err == nil {
		t.Fatal("empty reports directory should fail")
	}
	if _, err := LoadReports(filepath.Join(dir, "missing.json"), corpus); err == nil {
		t.Fatal("missing report path should fail")
	}
	rawPath := testdataPath("reports", "raw", "synthetic-pr-command-injection.json")
	rawBytes, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	unmatched := filepath.Join(dir, "unmatched.json")
	if err := os.WriteFile(unmatched, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(unmatched, corpus); err == nil {
		t.Fatal("unmatched raw report should fail without sidecar")
	}
	badEnvelope := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badEnvelope, []byte(`{"schema_version":1,"case_id":"missing-case","metadata":{},"result":{"status":"completed","verdict":"pass"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(badEnvelope, corpus); err == nil {
		t.Fatal("unknown case envelope should fail")
	}
	for _, version := range []string{"0", "2"} {
		badVersion := filepath.Join(dir, "bad-version-"+version+".json")
		payload := `{"schema_version":` + version + `,"case_id":"synthetic-pr-clean","metadata":{},"result":{"status":"completed","verdict":"pass"}}`
		if err := os.WriteFile(badVersion, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadReports(badVersion, corpus); err == nil {
			t.Fatalf("envelope schema_version %s should fail", version)
		} else if !strings.Contains(err.Error(), "schema_version") {
			t.Fatalf("schema_version error lacks context: %v", err)
		}
	}
	if err := os.WriteFile(unmatched, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Raw reports are validated by review.ReviewResult.Validate (#60), so an
	// invalid pass with findings or malformed previous findings is rejected.
	validationDir := t.TempDir()
	invalidPass := filepath.Join(validationDir, "synthetic-pr-clean.json")
	if err := os.WriteFile(invalidPass, []byte(`{"status":"completed","verdict":"pass","summary":"bad","findings":[{"severity":"low","location":{"path":"a.go","start_line":1},"description":"x"}],"attempts":[{"status":"completed","verdict":"pass"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(invalidPass, corpus); err == nil {
		t.Fatal("pass with findings should fail review result validation")
	}
	invalidPrevious := filepath.Join(validationDir, "synthetic-pr-clean__previous.json")
	if err := os.WriteFile(invalidPrevious, []byte(`{"status":"completed","verdict":"comment","previous_findings":[{"severity":"high","location":{"path":"a.go"},"description":"x","status":"bogus"}],"attempts":[{"status":"completed","verdict":"comment"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(invalidPrevious, corpus); err == nil {
		t.Fatal("invalid previous finding should fail review result validation")
	}
	if _, err := LoadReports(unmatched, corpus); err == nil {
		t.Fatal("malformed JSON should fail")
	}
	sidecarRaw := filepath.Join(dir, "synthetic-pr-clean.json")
	if err := os.WriteFile(sidecarRaw, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Mode mismatch between metadata and corpus case must be rejected.
	if err := os.WriteFile(filepath.Join(dir, "synthetic-pr-clean.meta.json"), []byte(`{"case_id":"synthetic-pr-clean","mode":"local"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(sidecarRaw, corpus); err == nil {
		t.Fatal("mode mismatch should fail")
	}
	if err := os.WriteFile(filepath.Join(dir, "synthetic-pr-clean.meta.json"), []byte(`{"unknown_field":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReports(sidecarRaw, corpus); err == nil {
		t.Fatal("unknown sidecar field should fail")
	}
}

func validTestCorpus() *Corpus {
	return &Corpus{
		SchemaVersion: SchemaVersion,
		Name:          "validation",
		Cases: []Case{{
			ID:              "valid-case",
			Title:           "Valid",
			Mode:            ModeLocal,
			Source:          SourceSynthetic,
			Materials:       []Material{{Label: "local:diff", File: "fixtures/a.diff"}},
			ExpectedVerdict: review.VerdictChangesRequested,
			ExpectedFindings: []ExpectedFinding{{
				ID: "finding", Severity: review.SeverityHigh, Path: "src/a.go", StartLine: 1, EndLine: 1,
				Keywords: []string{"bug"}, Description: "Bug",
			}},
		}},
	}
}

func validTestFS() fstest.MapFS {
	return fstest.MapFS{"fixtures/a.diff": &fstest.MapFile{Data: []byte("diff --git a/src/a.go b/src/a.go\n+bad\n")}}
}

func TestValidateCorpusRejectsInvalidFixtures(t *testing.T) {
	root := validTestFS()
	if err := ValidateCorpus(validTestCorpus(), root); err != nil {
		t.Fatalf("valid corpus rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Corpus)
		fs     fstest.MapFS
	}{
		{"schema", func(c *Corpus) { c.SchemaVersion = 2 }, root},
		{"empty name", func(c *Corpus) { c.Name = "" }, root},
		{"no cases", func(c *Corpus) { c.Cases = nil }, root},
		{"duplicate id", func(c *Corpus) { c.Cases = append(c.Cases, c.Cases[0]) }, root},
		{"bad id", func(c *Corpus) { c.Cases[0].ID = "Bad_ID" }, root},
		{"bad mode", func(c *Corpus) { c.Cases[0].Mode = "cloud" }, root},
		{"bad source", func(c *Corpus) { c.Cases[0].Source = "unknown" }, root},
		{"history provenance", func(c *Corpus) { c.Cases[0].Source = SourceRepositoryHistory }, root},
		{"history sanitization", func(c *Corpus) {
			c.Cases[0].Source = SourceRepositoryHistory
			c.Cases[0].Provenance = &Provenance{Sanitization: ""}
		}, root},
		{"history commit", func(c *Corpus) {
			c.Cases[0].Source = SourceRepositoryHistory
			c.Cases[0].Provenance = &Provenance{Commit: "not-a-sha", Sanitization: "trimmed"}
		}, root},
		{"no materials", func(c *Corpus) { c.Cases[0].Materials = nil }, root},
		{"fixture path traversal", func(c *Corpus) { c.Cases[0].Materials[0].File = "../secret" }, root},
		{"missing fixture", func(c *Corpus) { c.Cases[0].Materials[0].File = "fixtures/missing.diff" }, root},
		{"empty fixture", func(c *Corpus) { c.Cases[0].Materials[0].File = "fixtures/empty.diff" }, fstest.MapFS{"fixtures/a.diff": &fstest.MapFile{Data: []byte("x")}, "fixtures/empty.diff": &fstest.MapFile{Data: []byte(" \n")}}},
		{"invalid verdict", func(c *Corpus) { c.Cases[0].ExpectedVerdict = "approve" }, root},
		{"clean with findings", func(c *Corpus) { c.Cases[0].Clean = true; c.Cases[0].ExpectedVerdict = review.VerdictPass }, root},
		{"bad without findings", func(c *Corpus) { c.Cases[0].ExpectedFindings = nil }, root},
		{"known bad pass verdict", func(c *Corpus) { c.Cases[0].ExpectedVerdict = review.VerdictPass }, root},
		{"clean non-pass verdict", func(c *Corpus) {
			c.Cases[0].Clean = true
			c.Cases[0].ExpectedFindings = nil
		}, root},
		{"duplicate finding", func(c *Corpus) {
			c.Cases[0].ExpectedFindings = append(c.Cases[0].ExpectedFindings, c.Cases[0].ExpectedFindings[0])
		}, root},
		{"bad severity", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Severity = "urgent" }, root},
		{"bad repo path", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Path = "../escape.go" }, root},
		{"bad line", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].StartLine = 0 }, root},
		{"bad range", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].EndLine = 0 }, root},
		{"no keywords", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Keywords = nil }, root},
		{"empty keyword", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Keywords = []string{" "} }, root},
		{"duplicate keyword", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Keywords = []string{"bug", "BUG"} }, root},
		{"empty description", func(c *Corpus) { c.Cases[0].ExpectedFindings[0].Description = " " }, root},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			corpus := validTestCorpus()
			tc.mutate(corpus)
			if err := ValidateCorpus(corpus, tc.fs); err == nil {
				t.Fatalf("ValidateCorpus accepted invalid corpus")
			}
		})
	}
	if _, _, err := LoadCorpusDir(""); err == nil {
		t.Fatal("empty corpus dir should fail")
	}
	if _, _, err := LoadCorpusDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing corpus dir should fail")
	}
	if _, _, err := LoadCorpusDir(testdataPath("corpus")); err != nil {
		t.Fatalf("LoadCorpusDir embedded fixture path: %v", err)
	}
}

func TestThresholdsValidationAndEvaluation(t *testing.T) {
	validData, err := os.ReadFile(testdataPath("thresholds.json"))
	if err != nil {
		t.Fatal(err)
	}
	thresholds, err := ParseThresholds(validData)
	if err != nil {
		t.Fatalf("ParseThresholds: %v", err)
	}
	if thresholds.MinPrecision == nil || *thresholds.MinPrecision != 0.9 || thresholds.MaxDuplicates == nil || *thresholds.MaxDuplicates != 0 {
		t.Fatalf("unexpected parsed thresholds: %+v", thresholds)
	}
	invalid := [][]byte{
		[]byte(`{"schema_version":2}`),
		[]byte(`{"schema_version":1,"min_precision":1.5}`),
		[]byte(`{"schema_version":1,"min_recall":-0.1}`),
		[]byte(`{"schema_version":1,"max_false_approvals":-1}`),
		[]byte(`{"schema_version":1,"max_p95_latency_ms":-1}`),
		[]byte(`{"schema_version":1,"unknown":1}`),
		[]byte(`{"schema_version":1,"min_precision":0.5} trailing`),
		[]byte(`[]`),
	}
	for i, data := range invalid {
		if _, err := ParseThresholds(data); err == nil {
			t.Fatalf("invalid thresholds %d accepted: %s", i, data)
		}
	}
	nan := &Thresholds{SchemaVersion: SchemaVersion, MinPrecision: float64Ptr(math.NaN())}
	if err := ValidateThresholds(nan); err == nil {
		t.Fatal("NaN threshold accepted")
	}
	if _, err := LoadThresholdsFile(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing thresholds file accepted")
	}

	emptyMetrics := Metrics{}
	unavailable := EvaluateThresholds(emptyMetrics, thresholds)
	if unavailable.Passed {
		t.Fatal("all thresholds should fail on empty metrics")
	}
	for _, check := range unavailable.Checks {
		if check.Name == "incomplete_runs" || check.Name == "max_false_approvals" || check.Name == "max_duplicates" {
			if check.Actual == nil || *check.Actual != 0 || !check.Passed {
				t.Fatalf("zero-count threshold should pass: %+v", check)
			}
			continue
		}
		if check.Passed || check.Actual != nil || !strings.Contains(check.Reason, "unavailable") {
			t.Fatalf("missing metric threshold should fail honestly: %+v", check)
		}
	}
	incompleteReport := &Thresholds{SchemaVersion: SchemaVersion, MaxP95LatencyMS: float64Ptr(10000)}
	incompleteEval := EvaluateThresholds(Metrics{IncompleteRuns: 1, LatencyP95MS: float64Ptr(10)}, incompleteReport)
	if incompleteEval.Passed {
		t.Fatal("incomplete runs must fail every regression gate")
	}
	var incompleteCheck *ThresholdCheck
	for i := range incompleteEval.Checks {
		if incompleteEval.Checks[i].Name == "incomplete_runs" {
			incompleteCheck = &incompleteEval.Checks[i]
		}
	}
	if incompleteCheck == nil || incompleteCheck.Passed || incompleteCheck.Actual == nil || *incompleteCheck.Actual != 1 || !strings.Contains(incompleteCheck.Reason, "did not complete") {
		t.Fatalf("incomplete runs check missing or wrong: %+v", incompleteCheck)
	}
	passing := &Thresholds{
		SchemaVersion:     SchemaVersion,
		MinPrecision:      float64Ptr(0.5),
		MaxFalseApprovals: intPtr(0),
		MaxDuplicates:     intPtr(0),
	}
	ok := EvaluateThresholds(Metrics{Precision: float64Ptr(1), FalseApprovals: 0, DuplicateFindings: 0}, passing)
	if !ok.Passed {
		t.Fatalf("passing thresholds failed: %+v", ok)
	}
	failing := EvaluateThresholds(Metrics{Precision: float64Ptr(0.25), FalseApprovals: 2, DuplicateFindings: 1}, passing)
	if failing.Passed {
		t.Fatal("failing thresholds passed")
	}
	for _, check := range failing.Checks {
		if check.Name == "incomplete_runs" {
			if !check.Passed {
				t.Fatalf("incomplete_runs check unexpectedly failed with zero incomplete runs: %+v", check)
			}
			continue
		}
		if check.Passed {
			t.Fatalf("check unexpectedly passed: %+v", check)
		}
	}
}

func TestSummarizeCorpusAndReplayErrors(t *testing.T) {
	corpus, _, err := LoadEmbeddedCorpus()
	if err != nil {
		t.Fatalf("LoadEmbeddedCorpus: %v", err)
	}
	summary := SummarizeCorpus(corpus)
	if summary.SchemaVersion != SchemaVersion || len(summary.Cases) != len(corpus.Cases) {
		t.Fatalf("summary = %+v", summary)
	}
	if _, ok := CaseByID(corpus, "synthetic-local-clean"); !ok {
		t.Fatal("CaseByID did not find known case")
	}
	if _, ok := CaseByID(corpus, "missing"); ok {
		t.Fatal("CaseByID found missing case")
	}
	if _, err := ReplayCase(corpus.Cases[0], nil); err == nil {
		t.Fatal("ReplayCase with nil fs should fail")
	}
	if _, err := ReplayCase(corpus.Cases[0], fstest.MapFS{}); err == nil {
		t.Fatal("ReplayCase with missing material should fail")
	}
	if markdown := RenderCorpusMarkdown(summary); !strings.Contains(markdown, "# Minao Eval Corpus") || !strings.Contains(markdown, "history-incremental-prior-review") {
		t.Fatalf("corpus markdown missing content:\n%s", markdown)
	}
	if RenderMarkdown(nil) != "" {
		t.Fatal("nil result markdown should be empty")
	}
}

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }
func intPtr(v int) *int             { return &v }
func boolPtr(v bool) *bool          { return &v }
