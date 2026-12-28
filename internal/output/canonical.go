package output

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// StructuredResultVersion is the version of the canonical model-facing
// minao-review JSON envelope. Version 0 is accepted as an omitted legacy
// structured envelope; versions above StructuredResultVersion are rejected.
const StructuredResultVersion = 1

// StructuredBlockTag is the fenced code block info string used for the
// canonical structured model result.
const StructuredBlockTag = "minao-review"

// CanonicalMarkdown generates the deterministic human-readable review body
// from validated structured fields. Machine output and Markdown always derive
// from the same normalized fields, and the only standalone verdict line is the
// generated final line.
func CanonicalMarkdown(verdict review.Verdict, summary string, findings []review.Finding, limitations []string) string {
	return CanonicalReviewMarkdown(verdict, summary, findings, nil, limitations)
}

// CanonicalReviewMarkdown generates deterministic Markdown including the
// structured Previous Findings section when incremental review evidence exists.
func CanonicalReviewMarkdown(verdict review.Verdict, summary string, findings []review.Finding, previous []review.PreviousFinding, limitations []string) string {
	if !verdict.Valid() {
		verdict = review.VerdictComment
	}
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	summary = strings.TrimSpace(sanitizeVerdictLines(summary))
	if summary == "" {
		b.WriteString("No summary provided.")
	} else {
		b.WriteString(summary)
	}
	b.WriteString("\n\n## Findings\n\n")
	if len(findings) == 0 {
		b.WriteString("No findings.")
	} else {
		for i, finding := range findings {
			description := strings.TrimSpace(sanitizeVerdictLines(finding.Description))
			fmt.Fprintf(&b, "- **[%s]** `%s` — %s",
				strings.ToUpper(string(finding.Severity)),
				sanitizeVerdictLines(finding.Location.String()),
				description)
			if recommendation := strings.TrimSpace(sanitizeVerdictLines(finding.Recommendation)); recommendation != "" {
				fmt.Fprintf(&b, "\n  - **Recommendation:** %s", recommendation)
			}
			if i < len(findings)-1 {
				b.WriteString("\n")
			}
		}
	}
	if len(previous) > 0 {
		b.WriteString("\n\n## Previous Findings\n\n")
		for i, finding := range previous {
			description := strings.TrimSpace(sanitizeVerdictLines(finding.Description))
			fmt.Fprintf(&b, "- **[%s]** `%s` — %s",
				strings.ToUpper(string(finding.Severity)),
				sanitizeVerdictLines(finding.Location.String()),
				description)
			fmt.Fprintf(&b, "\n  - **Status:** %s", previousStatusLabel(finding.Status))
			if recommendation := strings.TrimSpace(sanitizeVerdictLines(finding.Recommendation)); recommendation != "" {
				fmt.Fprintf(&b, "\n  - **Recommendation:** %s", recommendation)
			}
			if evidence := strings.TrimSpace(sanitizeVerdictLines(finding.Evidence)); evidence != "" {
				fmt.Fprintf(&b, "\n  - **Evidence:** %s", evidence)
			}
			if i < len(previous)-1 {
				b.WriteString("\n")
			}
		}
	}
	b.WriteString("\n\n## Limitations\n\n")
	written := 0
	for _, limitation := range limitations {
		trimmed := strings.TrimSpace(sanitizeVerdictLines(limitation))
		if trimmed == "" {
			continue
		}
		if written > 0 {
			b.WriteString("\n")
		}
		b.WriteString("- ")
		b.WriteString(trimmed)
		written++
	}
	if written == 0 {
		b.WriteString("No limitations reported.")
	}
	fmt.Fprintf(&b, "\n\nReview verdict: %s\n", verdictLabel(verdict))
	return b.String()
}

// VerdictLabel returns the stable uppercase Markdown verdict label.
func VerdictLabel(verdict review.Verdict) string {
	return verdictLabel(verdict)
}

func verdictLabel(verdict review.Verdict) string {
	switch verdict {
	case review.VerdictPass:
		return "APPROVE"
	case review.VerdictChangesRequested:
		return "REQUEST_CHANGES"
	default:
		return "COMMENT"
	}
}

var verdictLinePattern = regexp.MustCompile(`(?i)review[ \t]+verdict(?:[ \t]*\(quoted\))?[ \t]*:`)

// SanitizeVerdictLines neutralizes verdict-like directives in untrusted text
// so rendered Markdown cannot contain a second authoritative verdict line.
func SanitizeVerdictLines(value string) string {
	if value == "" {
		return value
	}
	return verdictLinePattern.ReplaceAllString(value, "Quoted verdict:")
}

func sanitizeVerdictLines(value string) string {
	return SanitizeVerdictLines(value)
}

// StripVerdictLines removes any lines containing verdict-like directives.
func StripVerdictLines(value string) string {
	if value == "" {
		return ""
	}
	lines := strings.Split(value, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if verdictLinePattern.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// SeverityRank returns 4 for critical through 1 for low and 0 for an unknown
// severity.
func SeverityRank(severity review.Severity) int {
	switch severity {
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

// SortFindings returns a deterministic copy ordered by descending severity,
// then location, description, and recommendation.
func SortFindings(findings []review.Finding) []review.Finding {
	if len(findings) == 0 {
		return nil
	}
	out := append([]review.Finding(nil), findings...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := SeverityRank(a.Severity), SeverityRank(b.Severity); ra != rb {
			return ra > rb
		}
		if a.Location.Path != b.Location.Path {
			return a.Location.Path < b.Location.Path
		}
		if a.Location.StartLine != b.Location.StartLine {
			return a.Location.StartLine < b.Location.StartLine
		}
		if a.Location.EndLine != b.Location.EndLine {
			return a.Location.EndLine < b.Location.EndLine
		}
		if a.Description != b.Description {
			return a.Description < b.Description
		}
		return a.Recommendation < b.Recommendation
	})
	return out
}

func previousStatusLabel(status review.PreviousFindingStatus) string {
	switch status {
	case review.PreviousFindingAddressed:
		return "Addressed"
	case review.PreviousFindingNotAddressed:
		return "Not addressed"
	default:
		return "Unclear"
	}
}

// SortPreviousFindings returns a deterministic copy ordered by severity,
// verification status, location, and description.
func SortPreviousFindings(findings []review.PreviousFinding) []review.PreviousFinding {
	if len(findings) == 0 {
		return nil
	}
	out := append([]review.PreviousFinding(nil), findings...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := SeverityRank(a.Severity), SeverityRank(b.Severity); ra != rb {
			return ra > rb
		}
		if a.Status != b.Status {
			return a.Status < b.Status
		}
		if a.Location.Path != b.Location.Path {
			return a.Location.Path < b.Location.Path
		}
		if a.Location.StartLine != b.Location.StartLine {
			return a.Location.StartLine < b.Location.StartLine
		}
		if a.Location.EndLine != b.Location.EndLine {
			return a.Location.EndLine < b.Location.EndLine
		}
		if a.Description != b.Description {
			return a.Description < b.Description
		}
		return a.Evidence < b.Evidence
	})
	return out
}
