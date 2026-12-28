package output

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// NormalizeExecutionResult validates a backend's execution result at the
// engine boundary. Raw Markdown results use ParseResponse and retain its
// warning diagnostics; structured results are validated directly and their
// Markdown is never reparsed over authoritative fields. Canonical Markdown is
// regenerated from the normalized fields for every completed result.
func NormalizeExecutionResult(result review.ExecutionResult, opts ParseOptions) (review.ExecutionResult, error) {
	if !result.ResponseFormat.Valid() {
		return review.ExecutionResult{}, normalizeMalformed("unsupported response format %q", result.ResponseFormat)
	}
	if result.Status != review.StatusCompleted {
		return copyExecutionResult(result), nil
	}
	if result.ResponseFormat == review.ResponseFormatStructured {
		return normalizeStructuredResult(result)
	}

	if strings.TrimSpace(result.Markdown) == "" {
		return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "output.NormalizeExecutionResult",
			errors.New("completed review response is empty"))
	}
	parsed, err := ParseResponse(result.Markdown, opts)
	if err != nil {
		return review.ExecutionResult{}, err
	}
	if parsed.Status != review.StatusCompleted {
		return parsed, review.WrapError(review.ClassIncomplete, "output.NormalizeExecutionResult",
			errors.New("parser returned an incomplete result"))
	}
	parsed.ResponseFormat = review.ResponseFormatStructured
	if parsed.Summary == "" {
		parsed.Summary = strings.TrimSpace(result.Summary)
	}
	if len(parsed.Findings) == 0 && len(result.Findings) > 0 {
		parsed.Findings = append([]review.Finding(nil), result.Findings...)
	}
	if len(parsed.PreviousFindings) == 0 && len(result.PreviousFindings) > 0 {
		parsed.PreviousFindings = append([]review.PreviousFinding(nil), result.PreviousFindings...)
	}
	parsed.Limitations = mergeUniqueStrings(parsed.Limitations, result.Limitations)
	return normalizeStructuredResult(parsed)
}

func normalizeStructuredResult(result review.ExecutionResult) (review.ExecutionResult, error) {
	out := copyExecutionResult(result)
	if !out.Verdict.Valid() {
		return review.ExecutionResult{}, normalizeMalformed("verdict is missing or invalid")
	}
	for i := range out.Findings {
		finding := &out.Findings[i]
		finding.Severity = review.Severity(strings.ToLower(strings.TrimSpace(string(finding.Severity))))
		finding.Location.Path = strings.TrimSpace(finding.Location.Path)
		finding.Description = strings.TrimSpace(finding.Description)
		finding.Recommendation = strings.TrimSpace(finding.Recommendation)
		if err := finding.Validate(); err != nil {
			return review.ExecutionResult{}, normalizeMalformed("findings[%d]: %v", i, err)
		}
	}
	out.Findings = SortFindings(out.Findings)
	previous, err := normalizePreviousFindings(out.PreviousFindings)
	if err != nil {
		return review.ExecutionResult{}, err
	}
	out.PreviousFindings = previous
	out.Summary = strings.TrimSpace(out.Summary)
	limitations := make([]string, 0, len(out.Limitations))
	seen := make(map[string]bool, len(out.Limitations))
	for i, limitation := range out.Limitations {
		trimmed := strings.TrimSpace(limitation)
		if trimmed == "" || strings.ContainsRune(trimmed, 0) {
			return review.ExecutionResult{}, normalizeMalformed("limitations[%d] must be a non-empty text value", i)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		limitations = append(limitations, trimmed)
	}
	out.Limitations = limitations
	if !hasMeaningfulContent(out) {
		return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "output.NormalizeExecutionResult",
			errors.New("completed review response has no content"))
	}
	if out.Verdict == review.VerdictPass {
		unresolved := hasUnresolvedPrevious(out.PreviousFindings)
		if len(out.Findings) > 0 || len(out.Limitations) > 0 {
			out.Verdict = review.VerdictComment
			out.Limitations = appendUniqueString(out.Limitations, downgradeWarning)
		} else if unresolved {
			out.Verdict = review.VerdictComment
			out.Limitations = appendUniqueString(out.Limitations, previousUnresolvedWarning)
		}
	}
	out.ResponseFormat = review.ResponseFormatStructured
	out.Markdown = CanonicalReviewMarkdown(out.Verdict, out.Summary, out.Findings, out.PreviousFindings, out.Limitations)
	return out, nil
}

func hasMeaningfulContent(result review.ExecutionResult) bool {
	if strings.TrimSpace(result.Summary) != "" || strings.TrimSpace(result.Markdown) != "" {
		return true
	}
	if len(result.Findings) > 0 || len(result.PreviousFindings) > 0 {
		return true
	}
	for _, limitation := range result.Limitations {
		if strings.TrimSpace(limitation) != "" {
			return true
		}
	}
	return false
}

func copyExecutionResult(result review.ExecutionResult) review.ExecutionResult {
	out := result
	out.Findings = append([]review.Finding(nil), result.Findings...)
	out.PreviousFindings = append([]review.PreviousFinding(nil), result.PreviousFindings...)
	out.Limitations = append([]string(nil), result.Limitations...)
	if result.Usage != nil {
		usage := *result.Usage
		out.Usage = &usage
	}
	return out
}

func mergeUniqueStrings(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]bool, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, value := range list {
			trimmed := strings.TrimSpace(value)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			out = append(out, value)
		}
	}
	return out
}

func normalizeMalformed(format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	return review.WrapError(review.ClassIncomplete, "output.NormalizeExecutionResult",
		fmt.Errorf("%w: %s", ErrMalformedResponse, message))
}
