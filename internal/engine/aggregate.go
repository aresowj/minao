package engine

import (
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

func severityRank(s review.Severity) int {
	switch s {
	case review.SeverityCritical:
		return 4
	case review.SeverityHigh:
		return 3
	case review.SeverityMedium:
		return 2
	case review.SeverityLow:
		return 1
	default:
		return 0
	}
}

func normalizeFindingText(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(value)), " "))
}

func normalizedFindingPath(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	value = strings.TrimPrefix(value, "./")
	return value
}

func findingDedupeKey(f review.Finding) string {
	return strings.Join([]string{
		normalizedFindingPath(f.Location.Path),
		strings.TrimSpace(stringOfInt(f.Location.StartLine)),
		strings.TrimSpace(stringOfInt(f.Location.EndLine)),
		normalizeFindingText(f.Description),
	}, "|")
}

func stringOfInt(value int) string {
	if value == 0 {
		return "0"
	}
	neg := value < 0
	if neg {
		value = -value
	}
	var buf [20]byte
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// dedupeFindings merges findings from overlapping batches deterministically,
// keeping the highest severity and preserving first-seen order.
func dedupeFindings(groups ...[]review.Finding) []review.Finding {
	out := make([]review.Finding, 0)
	index := map[string]int{}
	for _, findings := range groups {
		for _, finding := range findings {
			key := findingDedupeKey(finding)
			if existing, ok := index[key]; ok {
				current := out[existing]
				if severityRank(finding.Severity) > severityRank(current.Severity) {
					current.Severity = finding.Severity
				}
				if strings.TrimSpace(current.Recommendation) == "" && strings.TrimSpace(finding.Recommendation) != "" {
					current.Recommendation = finding.Recommendation
				}
				out[existing] = current
				continue
			}
			index[key] = len(out)
			out = append(out, finding)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return severityRank(out[i].Severity) > severityRank(out[j].Severity)
	})
	return out
}

func aggregateSummary(results []review.ExecutionResult) string {
	parts := make([]string, 0, len(results))
	for _, result := range results {
		if summary := strings.TrimSpace(result.Summary); summary != "" {
			parts = append(parts, summary)
		}
	}
	return strings.Join(parts, "\n\n")
}

func stripStandaloneVerdictLines(markdown string) string {
	lines := strings.Split(markdown, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		cleaned := strings.Trim(trimmed, "`*>- ")
		if strings.HasPrefix(cleaned, "Review verdict:") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

func aggregateMarkdown(results []review.ExecutionResult) string {
	nonEmpty := make([]string, 0, len(results))
	for _, result := range results {
		if markdown := strings.TrimSpace(result.Markdown); markdown != "" {
			nonEmpty = append(nonEmpty, markdown)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	if len(nonEmpty) == 1 && len(results) == 1 {
		return results[0].Markdown
	}
	var b strings.Builder
	for i, result := range results {
		markdown := strings.TrimSpace(result.Markdown)
		if markdown == "" {
			continue
		}
		if len(nonEmpty) > 1 || len(results) > 1 {
			markdown = stripStandaloneVerdictLines(markdown)
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		if len(results) > 1 {
			b.WriteString("### Batch ")
			b.WriteString(stringOfInt(i + 1))
			b.WriteString("\n\n")
		}
		b.WriteString(markdown)
	}
	return strings.TrimRight(b.String(), "\n")
}

func aggregateUsage(results []review.ExecutionResult) review.Usage {
	var usage review.Usage
	for _, result := range results {
		if result.Usage != nil {
			usage.Add(*result.Usage)
		}
	}
	return usage
}

func verdictForResults(results []review.ExecutionResult, findings []review.Finding, limitations []string, coverage *review.Coverage) review.Verdict {
	verdict := review.VerdictPass
	for _, result := range results {
		switch result.Verdict {
		case review.VerdictChangesRequested:
			return review.VerdictChangesRequested
		case review.VerdictComment:
			verdict = review.VerdictComment
		case review.VerdictPass:
		default:
			verdict = review.VerdictComment
		}
	}
	if len(findings) > 0 || len(limitations) > 0 || (coverage != nil && !coverage.Complete()) {
		if verdict == review.VerdictPass {
			verdict = review.VerdictComment
		}
	}
	if verdict == "" {
		verdict = review.VerdictComment
	}
	return verdict
}

func aggregateReviewResult(results []review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, meta *resultMeta, failedBatches map[int]bool, completed bool) review.ReviewResult {
	var findingGroups [][]review.Finding
	for _, result := range results {
		findingGroups = append(findingGroups, result.Findings)
	}
	findings := dedupeFindings(findingGroups...)
	limitations := append([]string(nil), material.Limitations...)
	for _, result := range results {
		limitations = mergeUniqueStrings(limitations, result.Limitations)
	}
	if meta != nil {
		limitations = mergeUniqueStrings(limitations, meta.limitations)
	}
	var coverage *review.Coverage
	if meta != nil && meta.coverage != nil {
		copied := *meta.coverage
		coverage = &copied
	}
	if coverage != nil && coverage.HasGaps() {
		limitations = appendUniqueString(limitations, "approval withheld because review coverage is incomplete")
	}
	var usagePtr *review.Usage
	if usage := aggregateUsage(results); !usage.Empty() {
		usagePtr = &usage
	}
	verdict := verdictForResults(results, findings, limitations, coverage)
	if len(limitations) > 0 && verdict == review.VerdictPass {
		verdict = review.VerdictComment
	}
	result := review.ReviewResult{
		Status:      review.StatusCompleted,
		Verdict:     verdict,
		Summary:     aggregateSummary(results),
		Findings:    findings,
		Limitations: limitations,
		Attempts:    append([]review.Attempt(nil), attempts...),
		Markdown:    aggregateMarkdown(results),
		Coverage:    coverage,
		Usage:       usagePtr,
	}
	if meta != nil && meta.budget != nil {
		budget := *meta.budget
		result.Budget = &budget
	}
	if !completed {
		result.Status = review.StatusFailed
		result.Verdict = ""
	}
	return result.Normalize()
}

func buildCompletedReview(results []review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, meta *resultMeta) (review.ReviewResult, error) {
	final := aggregateReviewResult(results, attempts, material, meta, nil, true)
	if err := final.Validate(); err != nil {
		return review.ReviewResult{}, review.WrapError(review.ClassIncomplete, "engine.aggregate", err)
	}
	return final, nil
}
