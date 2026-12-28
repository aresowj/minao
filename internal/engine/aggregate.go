package engine

import (
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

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
		strconv.Itoa(f.Location.StartLine),
		strconv.Itoa(f.Location.EndLine),
		normalizeFindingText(f.Description),
	}, "|")
}

// dedupeFindings merges findings from batches deterministically, keeping the
// highest severity and richest recommendation for duplicate observations.
func dedupeFindings(results []review.ExecutionResult) []review.Finding {
	out := make([]review.Finding, 0)
	index := map[string]int{}
	for _, result := range results {
		for _, finding := range result.Findings {
			key := findingDedupeKey(finding)
			if existing, ok := index[key]; ok {
				current := out[existing]
				if output.SeverityRank(finding.Severity) > output.SeverityRank(current.Severity) {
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
	return out
}

func previousFindingDedupeKey(f review.PreviousFinding) string {
	return strings.Join([]string{
		normalizedFindingPath(f.Location.Path),
		strconv.Itoa(f.Location.StartLine),
		strconv.Itoa(f.Location.EndLine),
		normalizeFindingText(f.Description),
	}, "|")
}

func previousStatusRank(status review.PreviousFindingStatus) int {
	switch status {
	case review.PreviousFindingNotAddressed:
		return 3
	case review.PreviousFindingUnclear:
		return 2
	case review.PreviousFindingAddressed:
		return 1
	default:
		return 0
	}
}

// dedupePreviousFindings keeps the strictest verification status when the same
// previous finding is reported by multiple batches.
func dedupePreviousFindings(results []review.ExecutionResult) []review.PreviousFinding {
	out := make([]review.PreviousFinding, 0)
	index := map[string]int{}
	for _, result := range results {
		for _, finding := range result.PreviousFindings {
			key := previousFindingDedupeKey(finding)
			if existing, ok := index[key]; ok {
				current := out[existing]
				if output.SeverityRank(finding.Severity) > output.SeverityRank(current.Severity) {
					current.Severity = finding.Severity
				}
				if previousStatusRank(finding.Status) > previousStatusRank(current.Status) {
					current.Status = finding.Status
					current.Evidence = finding.Evidence
				} else if strings.TrimSpace(current.Evidence) == "" && strings.TrimSpace(finding.Evidence) != "" {
					current.Evidence = finding.Evidence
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

func aggregateUsage(results []review.ExecutionResult) review.Usage {
	var usage review.Usage
	for _, result := range results {
		if result.Usage != nil {
			usage.Add(*result.Usage)
		}
	}
	return usage
}

func aggregateVerdict(results []review.ExecutionResult) review.Verdict {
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
	return verdict
}

// aggregateExecutionResults combines parsed batch results before the central
// #60 completion policy applies severity gates, previous-finding policy,
// verdict downgrade/escalation, and canonical Markdown rendering.
func aggregateExecutionResults(results []review.ExecutionResult) review.ExecutionResult {
	limitations := []string{}
	for _, result := range results {
		limitations = mergeUniqueStrings(limitations, result.Limitations)
	}
	aggregated := review.ExecutionResult{
		Status:           review.StatusCompleted,
		ResponseFormat:   review.ResponseFormatStructured,
		Verdict:          aggregateVerdict(results),
		Summary:          aggregateSummary(results),
		Findings:         dedupeFindings(results),
		PreviousFindings: dedupePreviousFindings(results),
		Limitations:      limitations,
	}
	if usage := aggregateUsage(results); !usage.Empty() {
		aggregated.Usage = &usage
	}
	return aggregated
}

func (e *Engine) aggregateReviewResult(results []review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, profile *effectiveProfile, meta *resultMeta, completed bool) review.ReviewResult {
	parsed := aggregateExecutionResults(results)
	final, err := e.completeResultWithMeta(parsed, attempts, material, profile, meta)
	if err != nil {
		failed := failedReviewResultWithMeta(attempts, &material, meta)
		if completed {
			failed.Limitations = mergeUniqueStrings(failed.Limitations, []string{"review result was incomplete: " + safeText(err.Error())})
			return failed.Normalize()
		}
		final = failed
	}
	if !completed {
		final.Status = review.StatusFailed
		final.Verdict = ""
		final.Markdown = ""
	}
	return final.Normalize()
}

func (e *Engine) buildCompletedReview(results []review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, profile *effectiveProfile, meta *resultMeta) (review.ReviewResult, error) {
	parsed := aggregateExecutionResults(results)
	final, err := e.completeResultWithMeta(parsed, attempts, material, profile, meta)
	if err != nil {
		return review.ReviewResult{}, err
	}
	if err := final.Validate(); err != nil {
		return review.ReviewResult{}, review.WrapError(review.ClassIncomplete, "engine.aggregate", err)
	}
	return final, nil
}
