package eval

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// RenderMarkdown renders a scored evaluation result as human-readable
// Markdown. Missing metrics are shown as "n/a" with notes rather than zero.
func RenderMarkdown(result *Result) string {
	if result == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Minao Eval Report\n\n")
	fmt.Fprintf(&b, "- **Corpus:** %s", markdownCell(result.Corpus.Name))
	if strings.TrimSpace(result.Corpus.Description) != "" {
		fmt.Fprintf(&b, " — %s", markdownCell(result.Corpus.Description))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- **Corpus cases:** %d\n", result.Corpus.Cases)
	fmt.Fprintf(&b, "- **Scored runs:** %d\n\n", len(result.Cases))

	b.WriteString("## Summary\n\n")
	summary := result.Summary
	b.WriteString("| Metric | Value |\n| --- | --- |\n")
	fmt.Fprintf(&b, "| Cases | %d |\n", summary.Cases)
	fmt.Fprintf(&b, "| Expected findings | %d (%d critical) |\n", summary.ExpectedFindings, summary.CriticalFindings)
	fmt.Fprintf(&b, "| Reported findings | %d |\n", summary.ReportedFindings)
	fmt.Fprintf(&b, "| Matched findings | %d (%d critical) |\n", summary.MatchedFindings, summary.CriticalMatched)
	fmt.Fprintf(&b, "| False positives | %d |\n", summary.FalsePositives)
	fmt.Fprintf(&b, "| Duplicate findings | %d |\n", summary.DuplicateFindings)
	fmt.Fprintf(&b, "| False approvals | %d |\n", summary.FalseApprovals)
	fmt.Fprintf(&b, "| Incomplete runs (failed/skipped) | %d |\n", summary.IncompleteRuns)
	fmt.Fprintf(&b, "| Precision | %s |\n", formatRatio(summary.Precision))
	fmt.Fprintf(&b, "| Recall | %s |\n", formatRatio(summary.Recall))
	fmt.Fprintf(&b, "| Critical recall | %s |\n", formatRatio(summary.CriticalRecall))
	fmt.Fprintf(&b, "| Location accuracy | %s |\n", formatRatio(summary.LocationAccuracy))
	if summary.FixAttempts > 0 {
		fmt.Fprintf(&b, "| Fix success | %s (%d/%d) |\n", formatRatio(summary.FixSuccessRate), summary.FixSuccesses, summary.FixAttempts)
	} else {
		fmt.Fprintf(&b, "| Fix success | n/a (no known fix attempts) |\n")
	}
	fmt.Fprintf(&b, "| P95 latency | %s |\n", formatDuration(summary.LatencyP95MS))
	fmt.Fprintf(&b, "| Tokens per valid finding | %s |\n", formatMetric(summary.Tokens.PerValidFinding, summary.Tokens.Note))
	fmt.Fprintf(&b, "| Cost per valid finding | %s |\n", formatCost(summary.Cost.PerValidFinding, summary.Cost.Note))
	if summary.Tokens.Available {
		fmt.Fprintf(&b, "| Total tokens (%d runs) | %d (input %d, output %d) |\n",
			summary.Tokens.RunsWithData, summary.Tokens.TotalTokens, summary.Tokens.InputTokens, summary.Tokens.OutputTokens)
	}
	if summary.Cost.Available {
		fmt.Fprintf(&b, "| Total cost (%d runs) | $%s |\n", summary.Cost.RunsWithData, strconv.FormatFloat(summary.Cost.TotalUSD, 'f', 6, 64))
	}
	b.WriteString("\n")
	if len(summary.MissingData) > 0 {
		b.WriteString("Missing data (runs missing each field, never fabricated):\n\n")
		for _, field := range sortedKeys(summary.MissingData) {
			fmt.Fprintf(&b, "- `%s`: %d\n", field, summary.MissingData[field])
		}
		b.WriteString("\n")
	}

	if result.Thresholds != nil {
		b.WriteString("## Regression Thresholds\n\n")
		if result.Thresholds.Passed {
			b.WriteString("Status: **PASS**\n\n")
		} else {
			b.WriteString("Status: **FAIL**\n\n")
		}
		if len(result.Thresholds.Checks) == 0 {
			b.WriteString("No thresholds configured.\n\n")
		} else {
			b.WriteString("| Check | Requirement | Actual | Result | Detail |\n| --- | --- | --- | --- | --- |\n")
			for _, check := range result.Thresholds.Checks {
				operator := ">="
				if check.Comparison == "max" {
					operator = "<="
				}
				status := "PASS"
				if !check.Passed {
					status = "FAIL"
				}
				fmt.Fprintf(&b, "| %s | %s %s | %s | %s | %s |\n",
					markdownCell(check.Name), operator, formatLimit(check.Limit),
					formatOptional(check.Actual), status, markdownCell(check.Reason))
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("## Comparisons\n\n")
	dimensionOrder := []string{
		DimensionProvider,
		DimensionModel,
		DimensionPromptVersion,
		DimensionMode,
		DimensionContextStrategy,
	}
	for _, dimension := range dimensionOrder {
		groups := result.Comparisons[dimension]
		if len(groups) == 0 {
			continue
		}
		fmt.Fprintf(&b, "### %s\n\n", dimension)
		b.WriteString("| Value | Runs | Precision | Recall | Critical recall | Location accuracy | False approvals | Duplicates | P95 latency | Tokens / valid finding | Cost / valid finding | Fix success |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, value := range sortedKeys(groups) {
			metrics := groups[value]
			fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s | %d | %d | %s | %s | %s | %s |\n",
				markdownCell(value), metrics.Cases,
				formatRatio(metrics.Precision), formatRatio(metrics.Recall),
				formatRatio(metrics.CriticalRecall), formatRatio(metrics.LocationAccuracy),
				metrics.FalseApprovals, metrics.DuplicateFindings,
				formatDuration(metrics.LatencyP95MS),
				formatMetric(metrics.Tokens.PerValidFinding, metrics.Tokens.Note),
				formatCost(metrics.Cost.PerValidFinding, metrics.Cost.Note),
				formatRatio(metrics.FixSuccessRate))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Cases\n\n")
	b.WriteString("| Case | Mode | Status | Provider / Model | Prompt | Context | Verdict | Found | FP | Dup | False approval | Location | Latency | Fix | Missing |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, item := range result.Cases {
		model := item.Dimensions.Model
		if item.Dimensions.Provider != unknownDimension && item.Dimensions.Model != unknownDimension &&
			!strings.HasPrefix(item.Dimensions.Model, item.Dimensions.Provider+"/") {
			model = item.Dimensions.Provider + "/" + item.Dimensions.Model
		}
		fix := "n/a"
		if item.Metrics.FixAttempts > 0 {
			if item.Metrics.FixSuccesses > 0 {
				fix = "fixed"
			} else {
				fix = "failed"
			}
		} else if item.Run.Fix != nil && !item.Run.Fix.Attempted {
			fix = "not attempted"
		}
		missing := "none"
		if len(item.MissingData) > 0 {
			missing = strings.Join(item.MissingData, ", ")
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %d/%d | %d | %d | %t | %s | %s | %s | %s |\n",
			markdownCell(item.CaseID), markdownCell(item.Mode), markdownCell(string(item.Status)),
			markdownCell(model), markdownCell(item.Dimensions.PromptVersion), markdownCell(item.Dimensions.ContextStrategy),
			markdownCell(string(item.Verdict)), item.Metrics.MatchedFindings, item.Metrics.ExpectedFindings,
			item.Metrics.FalsePositives, item.Metrics.DuplicateFindings, item.FalseApproval,
			formatRatio(item.Metrics.LocationAccuracy), formatDuration(item.Metrics.LatencyP95MS),
			markdownCell(fix), markdownCell(missing))
	}
	b.WriteString("\n")

	hasDetails := false
	for _, item := range result.Cases {
		if len(item.UnmatchedExpected) == 0 && len(item.FalsePositives) == 0 && len(item.Duplicates) == 0 &&
			!item.FalseApproval && len(item.MissingData) == 0 {
			continue
		}
		if !hasDetails {
			b.WriteString("### Case Details\n\n")
			hasDetails = true
		}
		fmt.Fprintf(&b, "- **%s** (`%s`):", markdownCell(item.CaseID), markdownCell(item.ReportPath))
		if len(item.UnmatchedExpected) > 0 {
			fmt.Fprintf(&b, " missed [%s]", strings.Join(item.UnmatchedExpected, ", "))
		}
		if item.FalseApproval {
			b.WriteString(" FALSE APPROVAL")
		}
		if len(item.FalsePositives) > 0 {
			fmt.Fprintf(&b, " false-positives=%d", len(item.FalsePositives))
			for _, ref := range item.FalsePositives {
				fmt.Fprintf(&b, " [`%s`]", findingRefLabel(ref))
			}
		}
		if len(item.Duplicates) > 0 {
			fmt.Fprintf(&b, " duplicates=%d", len(item.Duplicates))
			for _, ref := range item.Duplicates {
				fmt.Fprintf(&b, " [`%s`]", findingRefLabel(ref))
			}
		}
		if len(item.MissingData) > 0 {
			fmt.Fprintf(&b, " missing=[%s]", strings.Join(item.MissingData, ", "))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// RenderCorpusMarkdown renders a corpus summary as human-readable Markdown.
func RenderCorpusMarkdown(summary CorpusSummary) string {
	var b strings.Builder
	b.WriteString("# Minao Eval Corpus\n\n")
	fmt.Fprintf(&b, "- **Name:** %s\n", markdownCell(summary.Name))
	if strings.TrimSpace(summary.Description) != "" {
		fmt.Fprintf(&b, "- **Description:** %s\n", markdownCell(summary.Description))
	}
	fmt.Fprintf(&b, "- **Cases:** %d\n\n", len(summary.Cases))
	b.WriteString("| Case | Mode | Source | Title | Verdict | Findings | Critical | Materials |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, item := range summary.Cases {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %d | %d | %s |\n",
			markdownCell(item.ID), markdownCell(item.Mode), markdownCell(item.Source),
			markdownCell(item.Title), markdownCell(string(item.ExpectedVerdict)),
			item.ExpectedFindings, item.CriticalFindings, markdownCell(strings.Join(item.MaterialLabels, ", ")))
	}
	b.WriteString("\n")
	for _, item := range summary.Cases {
		if item.Provenance != nil {
			fmt.Fprintf(&b, "- **%s** provenance: repository `%s`, commit `%s`, PR #%d; sanitization: %s\n",
				markdownCell(item.ID), markdownCell(item.Provenance.Repository),
				markdownCell(item.Provenance.Commit), item.Provenance.PullRequest,
				markdownCell(item.Provenance.Sanitization))
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// WriteMarkdown writes the rendered result to w.
func WriteMarkdown(w io.Writer, result *Result) error {
	_, err := io.WriteString(w, RenderMarkdown(result))
	return err
}

// WriteCorpusMarkdown writes the rendered corpus summary to w.
func WriteCorpusMarkdown(w io.Writer, summary CorpusSummary) error {
	_, err := io.WriteString(w, RenderCorpusMarkdown(summary))
	return err
}

func formatRatio(value *float64) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *value*100)
}

func formatDuration(value *float64) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.0f ms", *value)
}

func formatMetric(value *float64, note string) string {
	if value == nil {
		if strings.TrimSpace(note) != "" {
			return "n/a (" + markdownCell(note) + ")"
		}
		return "n/a"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

func formatCost(value *float64, note string) string {
	if value == nil {
		if strings.TrimSpace(note) != "" {
			return "n/a (" + markdownCell(note) + ")"
		}
		return "n/a"
	}
	return "$" + strconv.FormatFloat(*value, 'f', 6, 64)
}

func formatOptional(value *float64) string {
	if value == nil {
		return "n/a"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

func formatLimit(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func findingRefLabel(ref FindingRef) string {
	location := ref.Path
	if ref.StartLine > 0 {
		if ref.EndLine > ref.StartLine {
			location += fmt.Sprintf(":%d-%d", ref.StartLine, ref.EndLine)
		} else {
			location += fmt.Sprintf(":%d", ref.StartLine)
		}
	}
	if strings.TrimSpace(ref.Description) != "" {
		return location + " — " + markdownCell(truncateUTF8(ref.Description, 80))
	}
	return location
}

// truncateUTF8 bounds a description by bytes without splitting a UTF-8 rune.
func truncateUTF8(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	if maxBytes <= 3 {
		return "..."
	}
	cutoff := maxBytes - 3
	for cutoff > 0 && !utf8.RuneStart(value[cutoff]) {
		cutoff--
	}
	return value[:cutoff] + "..."
}

func markdownCell(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
