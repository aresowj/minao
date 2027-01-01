package publish

import (
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

const downgradeLimitation = "Approval withheld because the pass verdict was downgraded to comment; the review is not fully approved."
const advisoryApprovalLimitation = "Publication is advisory by default; approval requires an explicit trusted approval policy."

// canonicalReviewSentinel marks a body rendered from the normalized review
// fields with output.CanonicalReviewMarkdown. Truncation and fallback rewriting
// use it to distinguish rendered canonical bodies from arbitrary caller input.
// It is removed before posting.
const canonicalReviewSentinel = "\x00minao-review-canonical:v1\x00"

func fallbackEventLimitation(requested, effective ReviewEvent) string {
	return fmt.Sprintf("GitHub rejected %s; the review was published as %s.", requested, effective)
}

func reviewVerdictLine(event ReviewEvent) string {
	if !event.Valid() {
		event = EventComment
	}
	return fmt.Sprintf("Review verdict: %s", string(event))
}

func reviewVerdictForEvent(event ReviewEvent) review.Verdict {
	switch event {
	case EventApprove:
		return review.VerdictPass
	case EventRequestChanges:
		return review.VerdictChangesRequested
	default:
		return review.VerdictComment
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

func sanitizeCanonicalField(value string) string {
	return strings.TrimSpace(output.StripVerdictLines(value))
}

var canonicalHeadingLines = map[string]bool{
	"## Summary":           true,
	"## Findings":          true,
	"## Previous Findings": true,
	"## Limitations":       true,
}

func neutralizeCanonicalHeadingLines(value string) string {
	if value == "" || !strings.Contains(value, "##") {
		return value
	}
	lines := strings.Split(value, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if canonicalHeadingLines[trimmed] {
			lines[i] = "Quoted heading: " + trimmed
			changed = true
		}
	}
	if !changed {
		return value
	}
	return strings.Join(lines, "\n")
}

func sanitizeResultForCanonicalMarkdown(result review.ReviewResult) review.ReviewResult {
	out := result
	out.Summary = neutralizeCanonicalHeadingLines(result.Summary)
	out.Findings = make([]review.Finding, len(result.Findings))
	for i, finding := range result.Findings {
		finding.Location.Path = neutralizeCanonicalHeadingLines(finding.Location.Path)
		finding.Description = neutralizeCanonicalHeadingLines(finding.Description)
		finding.Recommendation = neutralizeCanonicalHeadingLines(finding.Recommendation)
		out.Findings[i] = finding
	}
	out.PreviousFindings = make([]review.PreviousFinding, len(result.PreviousFindings))
	for i, finding := range result.PreviousFindings {
		finding.Location.Path = neutralizeCanonicalHeadingLines(finding.Location.Path)
		finding.Description = neutralizeCanonicalHeadingLines(finding.Description)
		finding.Recommendation = neutralizeCanonicalHeadingLines(finding.Recommendation)
		finding.Evidence = neutralizeCanonicalHeadingLines(finding.Evidence)
		out.PreviousFindings[i] = finding
	}
	out.Limitations = make([]string, len(result.Limitations))
	for i, limitation := range result.Limitations {
		out.Limitations[i] = neutralizeCanonicalHeadingLines(limitation)
	}
	return out
}

// renderReviewBody builds the published review body from the normalized result
// fields using the shared canonical Markdown generator. The displayed verdict
// reflects the effective GitHub event, and publication-specific limitations
// are rendered in the canonical Limitations section.
func renderReviewBody(result review.ReviewResult, event ReviewEvent, limitations []string) string {
	safe := sanitizeResultForCanonicalMarkdown(result)
	safeLimitations := make([]string, len(limitations))
	for i, limitation := range limitations {
		safeLimitations[i] = neutralizeCanonicalHeadingLines(limitation)
	}
	canonical := output.CanonicalReviewMarkdown(
		reviewVerdictForEvent(event),
		safe.Summary,
		safe.Findings,
		safe.PreviousFindings,
		safeLimitations,
	)
	canonical = strings.TrimRight(canonical, "\n")
	return canonicalReviewSentinel + canonical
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
	return prefix + "\n" + canonicalReviewSentinel + canonical
}

// submissionBody starts from the original redacted body on each attempt.
// Reserve the effective event verdict before truncating user-provided text.
func submissionBody(body string, requested, effective ReviewEvent, maxBytes int) (string, bool) {
	const notice = TruncatedReviewNotice
	limitation := ""
	if requested != effective {
		limitation = fallbackEventLimitation(requested, effective)
	}
	if prefix, canonical, ok := splitReviewBodySentinel(body); ok {
		if limitation != "" {
			canonical = rewriteCanonicalForEvent(canonical, effective, limitation)
		}
		if len(prefix)+1+len(canonical) <= maxBytes {
			return joinReviewBodySentinel(prefix, canonical), false
		}
		return truncateCanonicalReviewBody(prefix, canonical, maxBytes, notice)
	}

	if limitation == "" && len(body) <= maxBytes {
		return body, false
	}
	marker := ReviewOwnershipMarker + "\n"
	content := body
	if strings.HasPrefix(content, ReviewOwnershipMarker) {
		content = strings.TrimPrefix(content, ReviewOwnershipMarker)
		content = strings.TrimPrefix(content, "\n")
	}
	cleaned := output.StripVerdictLines(content)
	if limitation == "" && cleaned == content {
		if maxBytes < len(marker) && len(body) > maxBytes {
			return truncateUTF8Prefix(body, maxBytes+len(notice)), true
		}
		return truncateBody(body, maxBytes, notice)
	}
	verdict := reviewVerdictLine(effective)
	cleaned = strings.TrimSpace(cleaned)
	fullTail := verdict
	if bodyPart := insertLimitationIntoBody(cleaned, limitation); bodyPart != "" {
		fullTail = bodyPart + "\n\n" + fullTail
	}
	full := marker + fullTail
	if len(full) <= maxBytes {
		return full, false
	}
	budget, useNotice := canonicalContentBudget(ReviewOwnershipMarker, len(verdict), maxBytes, notice)
	if useNotice {
		marker += notice
	}
	remaining := budget - len(verdict) - 2
	tail := verdict
	if limitation != "" {
		block := truncateMarkdownBlock("## Limitations\n\n- "+limitation, remaining)
		if block != "" {
			tail = block + "\n\n" + tail
			remaining -= len(block) + 2
		}
	}
	if prefix := truncateMarkdownBlock(cleaned, remaining); prefix != "" {
		tail = prefix + "\n\n" + tail
	}
	return marker + tail, true
}

func splitOwnershipPrefix(prefix string) (string, bool) {
	idx := strings.Index(prefix, "\n")
	if idx < 0 {
		if strings.TrimSpace(prefix) == ReviewOwnershipMarker {
			return ReviewOwnershipMarker, true
		}
		return "", false
	}
	if strings.TrimSpace(prefix[:idx]) != ReviewOwnershipMarker {
		return "", false
	}
	return ReviewOwnershipMarker, true
}

type canonicalMarkdownSections struct {
	summary     string
	findings    string
	previous    string
	limitations string
	hasSummary  bool
	hasFindings bool
	hasPrevious bool
	hasLimits   bool
	verdict     string
}

func parseCanonicalMarkdown(canonical string) (canonicalMarkdownSections, bool) {
	parsed, ok := splitVerdictBody(canonical)
	if !ok {
		return canonicalMarkdownSections{}, false
	}
	sections := canonicalMarkdownSections{verdict: strings.TrimSpace(parsed.lines[parsed.verdictIdx])}
	lines := parsed.lines[:parsed.verdictIdx]
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	findLastHeading := func(end int, heading string) int {
		for i := end - 1; i >= 0; i-- {
			if strings.TrimSpace(lines[i]) == heading {
				return i
			}
		}
		return -1
	}
	limitsIdx := findLastHeading(len(lines), "## Limitations")
	previousEnd := len(lines)
	if limitsIdx >= 0 {
		previousEnd = limitsIdx
	}
	previousIdx := findLastHeading(previousEnd, "## Previous Findings")
	findingsEnd := previousEnd
	if previousIdx >= 0 {
		findingsEnd = previousIdx
	}
	findingsIdx := findLastHeading(findingsEnd, "## Findings")
	summaryEnd := findingsEnd
	if findingsIdx >= 0 {
		summaryEnd = findingsIdx
	}
	summaryIdx := findLastHeading(summaryEnd, "## Summary")
	if summaryIdx < 0 || limitsIdx < 0 {
		return canonicalMarkdownSections{}, false
	}
	bodyBetween := func(start, end int) string {
		if start < 0 || end < start {
			return ""
		}
		part := lines[start:end]
		for len(part) > 0 && strings.TrimSpace(part[0]) == "" {
			part = part[1:]
		}
		for len(part) > 0 && strings.TrimSpace(part[len(part)-1]) == "" {
			part = part[:len(part)-1]
		}
		return strings.Join(part, "\n")
	}
	sections.hasSummary = true
	sections.summary = bodyBetween(summaryIdx+1, summaryEnd)
	if findingsIdx >= 0 {
		sections.hasFindings = true
		findingsBodyEnd := previousIdx
		if findingsBodyEnd < 0 {
			findingsBodyEnd = limitsIdx
		}
		sections.findings = bodyBetween(findingsIdx+1, findingsBodyEnd)
	}
	if previousIdx >= 0 {
		sections.hasPrevious = true
		sections.previous = bodyBetween(previousIdx+1, limitsIdx)
	}
	sections.hasLimits = true
	sections.limitations = bodyBetween(limitsIdx+1, len(lines))
	return sections, true
}

func renderCanonicalSection(heading, body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return heading
	}
	return heading + "\n\n" + body
}

func truncateMarkdownBlock(block string, maxLen int) string {
	if maxLen <= 0 || block == "" {
		return ""
	}
	if len(block) <= maxLen {
		return block
	}
	lines := strings.Split(block, "\n")
	out := make([]string, 0, len(lines))
	used := 0
	for _, line := range lines {
		add := len(line)
		if len(out) > 0 {
			add++
		}
		if used+add <= maxLen {
			out = append(out, line)
			used += add
			continue
		}
		remaining := maxLen - used
		if len(out) > 0 {
			remaining--
		}
		if remaining >= 4 {
			if prefix := truncateUTF8Prefix(line, remaining-3); prefix != "" {
				out = append(out, prefix+"...")
			}
		}
		break
	}
	return strings.Join(out, "\n")
}

func extractLimitationsSection(canonical string) string {
	parsed, ok := splitVerdictBody(canonical)
	if !ok {
		return ""
	}
	lines := parsed.lines[:parsed.verdictIdx]
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "## Limitations" {
			return strings.TrimSpace(strings.Join(lines[i:], "\n"))
		}
	}
	return ""
}

func canonicalContentBudget(marker string, verdictLen, maxBytes int, notice string) (budget int, useNotice bool) {
	budget = maxBytes - len(marker) - 1
	if budget >= verdictLen {
		return budget, true
	}
	budget = maxBytes + len(notice) - len(marker) - 1
	return budget, false
}

func fallbackTruncateCanonicalReviewBody(marker, canonical string, maxBytes int, notice string) string {
	verdict := ""
	if parsed, ok := splitVerdictBody(canonical); ok {
		verdict = strings.TrimSpace(parsed.lines[parsed.verdictIdx])
	}
	if verdict == "" {
		trimmed := strings.TrimSpace(canonical)
		lines := strings.Split(trimmed, "\n")
		verdict = strings.TrimSpace(lines[len(lines)-1])
	}
	contentBudget, useNotice := canonicalContentBudget(marker, len(verdict), maxBytes, notice)
	if contentBudget < len(verdict) {
		return marker + "\n" + canonicalReviewSentinel + verdict
	}
	allowed := contentBudget - len(verdict) - 2
	if allowed < 0 {
		allowed = 0
	}
	limitationsText := extractLimitationsSection(canonical)
	if len(limitationsText) > allowed {
		limitationsText = truncateMarkdownBlock(limitationsText, allowed)
	}
	tail := limitationsText
	if tail != "" {
		tail += "\n\n"
	}
	tail += verdict
	noticePrefix := ""
	if useNotice {
		noticePrefix = notice
	}
	return marker + "\n" + noticePrefix + canonicalReviewSentinel + tail
}

func truncateCanonicalReviewBody(prefix, canonical string, maxBytes int, notice string) (string, bool) {
	marker, ok := splitOwnershipPrefix(prefix)
	if !ok {
		return truncateBody(prefix+"\n"+stripReviewBodySentinel(canonical), maxBytes, notice)
	}
	sections, ok := parseCanonicalMarkdown(canonical)
	if !ok {
		return fallbackTruncateCanonicalReviewBody(marker, canonical, maxBytes, notice), true
	}
	verdictLine := sections.verdict
	contentBudget, useNotice := canonicalContentBudget(marker, len(verdictLine), maxBytes, notice)
	if len(verdictLine) > contentBudget {
		return marker + "\n" + canonicalReviewSentinel + verdictLine, true
	}
	sectionsBudget := contentBudget - len(verdictLine)
	if sectionsBudget >= 2 {
		sectionsBudget -= 2
	} else {
		sectionsBudget = 0
	}

	limitationsText := ""
	if sections.hasLimits {
		limitationsText = renderCanonicalSection("## Limitations", sections.limitations)
		if len(limitationsText) > sectionsBudget {
			limitationsText = truncateMarkdownBlock(limitationsText, sectionsBudget)
		}
	}
	remaining := sectionsBudget - len(limitationsText)
	if limitationsText != "" && remaining >= 2 {
		remaining -= 2
	} else if limitationsText != "" {
		remaining = 0
	}

	meaningfulFindings := sections.hasFindings && strings.TrimSpace(sections.findings) != "No findings."
	summaryText := ""
	if sections.hasSummary && remaining > 0 {
		summaryBudget := remaining
		if meaningfulFindings || sections.hasPrevious {
			summaryBudget = remaining / 4
		}
		if summaryBudget > 0 {
			rendered := renderCanonicalSection("## Summary", sections.summary)
			if len(rendered) > summaryBudget {
				rendered = truncateMarkdownBlock(rendered, summaryBudget)
			}
			summaryText = rendered
		}
	}
	optionalRemaining := remaining - len(summaryText)

	findingsText := ""
	if sections.hasFindings && optionalRemaining > 0 {
		sep := 0
		if summaryText != "" {
			sep = 2
		}
		if optionalRemaining > sep {
			allowed := optionalRemaining - sep
			rendered := renderCanonicalSection("## Findings", sections.findings)
			if len(rendered) > allowed {
				rendered = truncateMarkdownBlock(rendered, allowed)
			}
			if rendered != "" {
				findingsText = rendered
				optionalRemaining -= sep + len(rendered)
			}
		}
	}

	previousText := ""
	if sections.hasPrevious && optionalRemaining > 0 {
		sep := 0
		if summaryText != "" || findingsText != "" {
			sep = 2
		}
		if optionalRemaining > sep {
			allowed := optionalRemaining - sep
			rendered := renderCanonicalSection("## Previous Findings", sections.previous)
			if len(rendered) > allowed {
				rendered = truncateMarkdownBlock(rendered, allowed)
			}
			if rendered != "" {
				previousText = rendered
				optionalRemaining -= sep + len(rendered)
			}
		}
	}

	parts := make([]string, 0, 4)
	for _, part := range []string{summaryText, findingsText, previousText, limitationsText} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	canonicalTail := strings.Join(parts, "\n\n")
	if canonicalTail != "" {
		canonicalTail += "\n\n"
	}
	canonicalTail += verdictLine
	noticePrefix := ""
	if useNotice {
		noticePrefix = notice
	}
	return marker + "\n" + noticePrefix + canonicalReviewSentinel + canonicalTail, true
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

func insertLimitationIntoLines(lines []string, limitation string) []string {
	limitation = strings.TrimSpace(limitation)
	if limitation == "" {
		return lines
	}
	headingIdx := -1
	heading := "## Limitations"
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "## Limitations" || trimmed == "### Limitations" {
			headingIdx = i
			heading = trimmed
			break
		}
	}
	if headingIdx >= 0 {
		bodyLines := make([]string, 0, len(lines)-headingIdx)
		for _, line := range lines[headingIdx+1:] {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || trimmed == "No limitations reported." {
				continue
			}
			bodyLines = append(bodyLines, line)
		}
		bodyLines = append([]string{"- " + limitation}, bodyLines...)
		out := make([]string, 0, len(lines)+4)
		out = append(out, lines[:headingIdx+1]...)
		out = append(out, "")
		out = append(out, bodyLines...)
		return out
	}
	prefixLines := append([]string(nil), lines...)
	for len(prefixLines) > 0 && strings.TrimSpace(prefixLines[len(prefixLines)-1]) == "" {
		prefixLines = prefixLines[:len(prefixLines)-1]
	}
	out := make([]string, 0, len(lines)+4)
	out = append(out, prefixLines...)
	if len(prefixLines) > 0 {
		out = append(out, "")
	}
	out = append(out, heading, "", "- "+limitation)
	return out
}

func insertLimitationLine(lines []string, verdictIdx int, limitation string) []string {
	if strings.TrimSpace(limitation) == "" {
		return lines
	}
	prefix := insertLimitationIntoLines(lines[:verdictIdx], limitation)
	out := make([]string, 0, len(prefix)+2+len(lines)-verdictIdx)
	out = append(out, prefix...)
	out = append(out, "")
	out = append(out, lines[verdictIdx:]...)
	return out
}

func insertLimitationIntoBody(body, limitation string) string {
	if strings.TrimSpace(limitation) == "" {
		return body
	}
	trimmed := strings.TrimRight(body, " \t\r\n")
	var lines []string
	if trimmed != "" {
		lines = strings.Split(trimmed, "\n")
	}
	lines = insertLimitationIntoLines(lines, limitation)
	return strings.Join(lines, "\n")
}

func rewriteNonCanonicalFallback(body string, effective ReviewEvent, limitation string) string {
	stripped := output.StripVerdictLines(body)
	stripped = strings.TrimRight(stripped, " \t\r\n")
	withLimitation := insertLimitationIntoBody(stripped, limitation)
	return withLimitation + "\n\n" + reviewVerdictLine(effective)
}

func rewriteCanonicalForEvent(canonical string, event ReviewEvent, limitation string) string {
	parsed, ok := splitVerdictBody(canonical)
	if !ok {
		return rewriteNonCanonicalFallback(canonical, event, limitation)
	}
	lines := parsed.lines
	if limitation != "" {
		lines = insertLimitationLine(lines, parsed.verdictIdx, limitation)
		parsed.verdictIdx = len(lines) - 1
	}
	rewriteVerdictLine(lines, parsed.verdictIdx, event)
	return strings.Join(lines, "\n")
}
