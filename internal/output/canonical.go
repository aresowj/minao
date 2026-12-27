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

var verdictLinePattern = regexp.MustCompile(`(?i)review[ \t]+verdict[ \t]*:`)

func sanitizeVerdictLines(value string) string {
	if value == "" {
		return value
	}
	return verdictLinePattern.ReplaceAllString(value, "Review verdict (quoted):")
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
