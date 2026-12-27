package publish

import (
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

const downgradeLimitation = "Approval withheld because the pass verdict was downgraded to comment; the review is not fully approved."
const advisoryApprovalLimitation = "Publication is advisory by default; approval requires an explicit trusted approval policy."

// publicationLimitations returns the displayed limitations that agree with the
// normalized result, including any downgrade or advisory-policy disclosure.
func publicationLimitations(original, normalized review.ReviewResult, policy ApprovalPolicy) []string {
	var out []string
	seen := make(map[string]bool)
	appendLimitation := func(value string) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	for _, limitation := range normalized.Limitations {
		appendLimitation(limitation)
	}
	if normalized.Status == review.StatusCompleted &&
		original.Status == review.StatusCompleted &&
		original.Verdict == review.VerdictPass &&
		normalized.Verdict != review.VerdictPass {
		appendLimitation(downgradeLimitation)
	}
	if normalized.Status == review.StatusCompleted &&
		normalized.Verdict == review.VerdictPass &&
		policy != ApprovalPolicyApprove {
		appendLimitation(advisoryApprovalLimitation)
	}
	return out
}

func appendUniqueLimitation(limitations []string, value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return limitations
	}
	for _, existing := range limitations {
		if strings.TrimSpace(existing) == trimmed {
			return limitations
		}
	}
	return append(append([]string(nil), limitations...), trimmed)
}

func stripReviewVerdictLines(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "review verdict:") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func writeFindingsSummary(b *strings.Builder, findings []review.Finding) {
	if len(findings) == 0 {
		return
	}
	b.WriteString("\n### Findings\n")
	for _, finding := range findings {
		fmt.Fprintf(b, "- **[%s]**", finding.Severity)
		if loc := finding.Location.String(); loc != "" {
			fmt.Fprintf(b, " `%s`", loc)
		}
		fmt.Fprintf(b, " — %s\n", strings.TrimSpace(finding.Description))
		if rec := strings.TrimSpace(finding.Recommendation); rec != "" {
			fmt.Fprintf(b, "  - Recommendation: %s\n", rec)
		}
	}
}

func writeLimitationsSummary(b *strings.Builder, limitations []string) {
	written := false
	for _, limitation := range limitations {
		trimmed := strings.TrimSpace(limitation)
		if trimmed == "" {
			continue
		}
		if !written {
			b.WriteString("\n### Limitations\n")
			written = true
		}
		fmt.Fprintf(b, "- %s\n", trimmed)
	}
}

// renderReviewBody builds a review body whose displayed verdict and
// limitations agree with the normalized result and effective GitHub event.
func renderReviewBody(result review.ReviewResult, event ReviewEvent, limitations []string) string {
	var b strings.Builder
	presentation := strings.TrimSpace(stripReviewVerdictLines(result.Markdown))
	if presentation == "" {
		presentation = strings.TrimSpace(stripReviewVerdictLines(result.Summary))
	}
	if presentation != "" {
		b.WriteString(presentation)
		b.WriteString("\n")
	}
	// Always keep the structured findings summary as a fallback for findings
	// that could not be attached to validated changed lines.
	writeFindingsSummary(&b, result.Findings)
	writeLimitationsSummary(&b, limitations)
	trimmed := strings.TrimSpace(b.String())
	if trimmed == "" {
		trimmed = "_Review completed with no findings or output._"
	}
	verdictLine := fmt.Sprintf("Review verdict: %s", event)
	if verdictLine == "Review verdict: " {
		verdictLine = "Review verdict: COMMENT"
	}
	return trimmed + "\n\n" + verdictLine
}
