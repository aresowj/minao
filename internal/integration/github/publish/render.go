package publish

import (
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

const downgradeLimitation = "Approval withheld because the pass verdict was downgraded to comment; the review is not fully approved."
const advisoryApprovalLimitation = "Publication is advisory by default; approval requires an explicit trusted approval policy."

// canonicalReviewSentinel separates model presentation from the mandatory
// canonical sections (findings summary, limitations, verdict). It lets
// truncation preserve those sections and is removed before posting.
const canonicalReviewSentinel = "\x00minao-review-canonical:v1\x00"

func fallbackEventLimitation(requested, effective ReviewEvent) string {
	return fmt.Sprintf("GitHub rejected %s; the review was published as %s.", requested, effective)
}

func reviewVerdictLine(event ReviewEvent) string {
	switch event {
	case EventApprove, EventRequestChanges:
		return fmt.Sprintf("Review verdict: %s", event)
	default:
		return "Review verdict: COMMENT"
	}
}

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
	presentation := strings.TrimSpace(stripReviewVerdictLines(result.Markdown))
	if presentation == "" {
		presentation = strings.TrimSpace(stripReviewVerdictLines(result.Summary))
	}
	if presentation == "" {
		presentation = "_Review completed with no findings or output._"
	}
	var tail strings.Builder
	// Always keep the structured findings summary as a fallback for findings
	// that could not be attached to validated changed lines.
	writeFindingsSummary(&tail, result.Findings)
	writeLimitationsSummary(&tail, limitations)
	canonical := strings.TrimSpace(tail.String())
	verdictLine := reviewVerdictLine(event)
	if canonical != "" {
		canonical += "\n\n" + verdictLine
	} else {
		canonical = verdictLine
	}
	return presentation + "\n\n" + canonicalReviewSentinel + canonical
}

func stripReviewBodySentinel(body string) string {
	return strings.ReplaceAll(body, canonicalReviewSentinel, "")
}

func splitReviewBodySentinel(body string) (prefix, canonical string, ok bool) {
	idx := strings.Index(body, canonicalReviewSentinel)
	if idx < 0 {
		return "", "", false
	}
	prefix = strings.TrimRight(body[:idx], "\n")
	canonical = body[idx+len(canonicalReviewSentinel):]
	return prefix, canonical, true
}

func joinReviewBodySentinel(prefix, canonical string) string {
	if prefix == "" {
		return canonicalReviewSentinel + canonical
	}
	return prefix + "\n\n" + canonicalReviewSentinel + canonical
}

// truncateReviewBody keeps the canonical findings summary, limitations, and
// verdict line when truncating a rendered review body. Arbitrary non-rendered
// bodies retain the legacy prefix truncation behavior.
func truncateReviewBody(body string, maxBytes int, notice string) (string, bool) {
	prefix, canonical, ok := splitReviewBodySentinel(body)
	if !ok {
		return truncateBody(body, maxBytes, notice)
	}
	if maxBytes <= 0 || len(prefix)+2+len(canonical) <= maxBytes {
		return body, false
	}
	prefix = strings.TrimSuffix(prefix, strings.TrimRight(notice, "\n"))
	prefix = strings.TrimRight(prefix, "\n")
	// Reserve room for the canonical tail and the truncation notice, and never
	// cut the ownership marker on the first line.
	maxPrefixLen := maxBytes - 1 - len(canonical)
	if maxPrefixLen <= len(ReviewOwnershipMarker)+1 {
		return truncateBody(stripReviewBodySentinel(body), maxBytes, notice)
	}
	if maxPrefixLen > len(prefix) {
		maxPrefixLen = len(prefix)
	}
	truncatedPrefix := prefix[:maxPrefixLen]
	return truncatedPrefix + notice + "\n" + canonicalReviewSentinel + canonical, true
}

type reviewBodyLines struct {
	lines      []string
	verdictIdx int
}

func splitVerdictBody(body string) (reviewBodyLines, bool) {
	trimmed := strings.TrimRight(body, " \t\r\n")
	if trimmed == "" {
		return reviewBodyLines{}, false
	}
	lines := strings.Split(trimmed, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(strings.ToLower(last), "review verdict:") {
		return reviewBodyLines{}, false
	}
	return reviewBodyLines{lines: lines, verdictIdx: len(lines) - 1}, true
}

func rewriteVerdictLine(lines []string, verdictIdx int, event ReviewEvent) {
	lines[verdictIdx] = reviewVerdictLine(event)
}

func insertLimitationLine(lines []string, verdictIdx int, limitation string) []string {
	limitation = strings.TrimSpace(limitation)
	if limitation == "" {
		return lines
	}
	headingIdx := -1
	for i := verdictIdx - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "### Limitations" {
			headingIdx = i
			break
		}
	}
	if headingIdx >= 0 {
		insertAt := verdictIdx
		for insertAt > headingIdx+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		out := make([]string, 0, len(lines)+1)
		out = append(out, lines[:insertAt]...)
		out = append(out, "- "+limitation)
		out = append(out, lines[insertAt:]...)
		return out
	}
	prefixLines := append([]string(nil), lines[:verdictIdx]...)
	for len(prefixLines) > 0 && strings.TrimSpace(prefixLines[len(prefixLines)-1]) == "" {
		prefixLines = prefixLines[:len(prefixLines)-1]
	}
	out := make([]string, 0, len(lines)+4)
	out = append(out, prefixLines...)
	if len(prefixLines) > 0 {
		out = append(out, "")
	}
	out = append(out, "### Limitations", "- "+limitation, "", lines[verdictIdx])
	return out
}

func rewriteCanonicalForEvent(canonical string, event ReviewEvent, limitation string) string {
	parsed, ok := splitVerdictBody(canonical)
	if !ok {
		return canonical
	}
	lines := parsed.lines
	if limitation != "" {
		lines = insertLimitationLine(lines, parsed.verdictIdx, limitation)
		parsed.verdictIdx = len(lines) - 1
	}
	rewriteVerdictLine(lines, parsed.verdictIdx, event)
	return strings.Join(lines, "\n")
}

// renderFallbackReviewBody rewrites a rejected-event review body so its
// displayed verdict and limitations match the effective COMMENT fallback.
func renderFallbackReviewBody(body string, requested, effective ReviewEvent) string {
	limitation := fallbackEventLimitation(requested, effective)
	if prefix, canonical, ok := splitReviewBodySentinel(body); ok {
		canonical = rewriteCanonicalForEvent(canonical, effective, limitation)
		return joinReviewBodySentinel(prefix, canonical)
	}
	parsed, ok := splitVerdictBody(body)
	if ok {
		lines := parsed.lines
		lines = insertLimitationLine(lines, parsed.verdictIdx, limitation)
		parsed.verdictIdx = len(lines) - 1
		rewriteVerdictLine(lines, parsed.verdictIdx, effective)
		return strings.Join(lines, "\n")
	}
	trimmed := strings.TrimSpace(body)
	fallback := "### Limitations\n- " + limitation + "\n\n" + reviewVerdictLine(effective)
	if trimmed == "" {
		return fallback
	}
	return trimmed + "\n\n" + fallback
}
