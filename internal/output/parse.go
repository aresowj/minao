// Package output parses model review responses into review contracts and
// renders review results as stable JSON or human-readable Markdown.
package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/aresowj/minao/internal/review"
)

// ErrMalformedResponse identifies a response whose structured content could
// not be decoded safely. A malformed response never becomes an approval.
var ErrMalformedResponse = errors.New("output: malformed review response")

const (
	verdictWarning  = "Review verdict missing or invalid; submitting as COMMENT."
	conflictWarning = "Conflicting review verdicts; submitting as COMMENT."
	// DowngradeWarning is the stable diagnostic added when a pass verdict is
	// downgraded because structured findings or limitations were reported.
	DowngradeWarning = "Pass verdict downgraded to comment because findings or limitations were reported."
	// PreviousUnresolvedWarning is the stable diagnostic added when a pass
	// verdict is downgraded because structured previous findings remain
	// unresolved.
	PreviousUnresolvedWarning = "Pass verdict downgraded to comment because previous findings remain unresolved."
	downgradeWarning          = DowngradeWarning
	previousUnresolvedWarning = PreviousUnresolvedWarning
	legacyApprovalWarning     = "Legacy Markdown review verdict cannot approve; submitting as COMMENT."
	legacyResponseWarning     = "Legacy Markdown review response lacks a validated structured minao-review result; findings and limitations were not machine-validated."
)

// VerdictParse is the result of porting the legacy review_event_from_file
// verdict line parser. Verdict always contains a safe mapping: missing,
// ambiguous, or invalid input maps to comment.
type VerdictParse struct {
	Verdict review.Verdict
	Found   bool
	Line    string
	Count   int
	Warning string
}

// ParseVerdict extracts a standalone review verdict line from text. Exactly one
// line containing "Review verdict:" is accepted; a single decoration layer of
// whitespace, CR, backticks, asterisks, a leading "> " or "- ", and a trailing
// period is tolerated. Missing, duplicated, or invalid verdicts map to comment
// with a warning.
func ParseVerdict(text string) VerdictParse {
	lines := strings.Split(text, "\n")
	candidates := make([]string, 0, 1)
	for _, line := range lines {
		if strings.Contains(line, "Review verdict:") {
			candidates = append(candidates, line)
		}
	}
	out := VerdictParse{Verdict: review.VerdictComment, Count: len(candidates)}
	if len(candidates) != 1 {
		out.Warning = verdictWarning
		return out
	}

	line := candidates[0]
	line = strings.ReplaceAll(line, "\r", "")
	line = strings.ReplaceAll(line, "`", "")
	line = strings.ReplaceAll(line, "*", "")
	line = strings.TrimLeftFunc(line, unicode.IsSpace)
	line = strings.TrimPrefix(line, "> ")
	line = strings.TrimPrefix(line, "- ")
	line = strings.TrimRightFunc(line, unicode.IsSpace)
	line = strings.TrimSuffix(line, ".")
	line = strings.TrimRightFunc(line, unicode.IsSpace)

	switch line {
	case "Review verdict: APPROVE":
		out.Verdict = review.VerdictPass
		out.Found = true
		out.Line = line
	case "Review verdict: COMMENT":
		out.Verdict = review.VerdictComment
		out.Found = true
		out.Line = line
	case "Review verdict: REQUEST_CHANGES":
		out.Verdict = review.VerdictChangesRequested
		out.Found = true
		out.Line = line
	default:
		out.Warning = verdictWarning
	}
	return out
}

// ParseOptions configures response parsing.
type ParseOptions struct {
	// Diagnostics receives non-fatal warning lines for malformed, missing, or
	// downgraded verdicts. It is never written to stdout unless the caller
	// explicitly supplies stdout.
	Diagnostics io.Writer
}

// Envelope is the canonical structured review result accepted as the entire
// response or inside one fenced block tagged minao-review. Version 1 is the
// current canonical shape; omitted version 0 is accepted for compatibility.
// Markdown is ignored for machine output and never overrides validated fields.
type Envelope struct {
	Version          int                      `json:"version,omitempty"`
	Verdict          string                   `json:"verdict,omitempty"`
	Summary          string                   `json:"summary,omitempty"`
	Findings         []review.Finding         `json:"findings,omitempty"`
	PreviousFindings []review.PreviousFinding `json:"previous_findings,omitempty"`
	Limitations      []string                 `json:"limitations,omitempty"`
	Markdown         string                   `json:"markdown,omitempty"`
}

// ParseResponse decodes a backend's final response into an execution result.
// A canonical response is one JSON envelope or one fenced minao-review block
// containing validated verdict, summary, findings, and limitations. Findings
// and limitations are validated strictly; unknown JSON fields, invalid
// locations, duplicate or unterminated blocks, and malformed JSON fail as
// incomplete. Legacy prose responses are retained only as COMMENT or
// REQUEST_CHANGES and can never approve. Canonical Markdown is regenerated from
// the validated structured fields so machine and human output stay consistent.
func ParseResponse(response string, opts ParseOptions) (review.ExecutionResult, error) {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		result := review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatMarkdown,
			Verdict:        review.VerdictComment,
		}
		applyWarning(&result, verdictWarning, opts.Diagnostics)
		result.Markdown = canonicalExecutionMarkdown(result)
		return result, nil
	}

	if strings.HasPrefix(trimmed, "{") {
		env, err := decodeEnvelope([]byte(trimmed))
		if err != nil {
			return review.ExecutionResult{}, malformed("invalid JSON envelope: %v", err)
		}
		return parseStructuredEnvelope(env, "", opts)
	}

	block, outer, found, err := extractStructuredBlock(response)
	if err != nil {
		return review.ExecutionResult{}, malformed("%v", err)
	}
	if !found {
		return parseLegacyResponse(response, opts), nil
	}
	env, err := decodeEnvelope([]byte(block))
	if err != nil {
		return review.ExecutionResult{}, malformed("invalid %s block: %v", StructuredBlockTag, err)
	}
	return parseStructuredEnvelope(env, outer, opts)
}

func parseLegacyResponse(response string, opts ParseOptions) review.ExecutionResult {
	vp := ParseVerdict(response)
	result := review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatMarkdown,
		Verdict:        review.VerdictComment,
		Summary:        legacyProseSummary(response),
	}
	warning := ""
	switch {
	case vp.Found && vp.Verdict == review.VerdictPass:
		result.Verdict = review.VerdictComment
		warning = legacyApprovalWarning
	case vp.Found && vp.Verdict.Valid():
		result.Verdict = vp.Verdict
		warning = legacyResponseWarning
	default:
		result.Verdict = review.VerdictComment
		warning = vp.Warning
		if warning == "" {
			warning = verdictWarning
		}
	}
	if warning != "" {
		applyWarning(&result, warning, opts.Diagnostics)
	}
	result.Markdown = canonicalExecutionMarkdown(result)
	return result
}

func legacyProseSummary(response string) string {
	lines := strings.Split(strings.ReplaceAll(response, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if strings.Contains(line, "Review verdict:") {
			continue
		}
		kept = append(kept, line)
	}
	summary := strings.TrimSpace(strings.Join(kept, "\n"))
	if summary == "" {
		return ""
	}
	return summary
}

func parseStructuredEnvelope(env Envelope, outerProse string, opts ParseOptions) (review.ExecutionResult, error) {
	if err := validateEnvelope(&env); err != nil {
		return review.ExecutionResult{}, err
	}
	summary := strings.TrimSpace(env.Summary)
	if summary == "" && len(env.Findings) == 0 && len(env.PreviousFindings) == 0 && len(env.Limitations) == 0 {
		return review.ExecutionResult{}, malformed("structured result has no summary, findings, previous findings, or limitations")
	}
	result := review.ExecutionResult{
		Status:           review.StatusCompleted,
		ResponseFormat:   review.ResponseFormatStructured,
		Summary:          summary,
		Findings:         append([]review.Finding(nil), env.Findings...),
		PreviousFindings: append([]review.PreviousFinding(nil), env.PreviousFindings...),
		Limitations:      append([]string(nil), env.Limitations...),
	}

	warning := ""
	explicitRaw := strings.TrimSpace(env.Verdict)
	if explicitRaw == "" {
		result.Verdict = review.VerdictComment
		warning = verdictWarning
	} else {
		explicit, ok := parseEnvelopeVerdict(explicitRaw)
		if !ok {
			result.Verdict = review.VerdictComment
			warning = verdictWarning
		} else {
			result.Verdict = explicit
			outer := ParseVerdict(outerProse)
			legacy := ParseVerdict(env.Markdown)
			switch {
			case outer.Count > 0 && !outer.Found:
				result.Verdict = review.VerdictComment
				warning = verdictWarning
			case outer.Count > 0 && outer.Verdict != explicit:
				result.Verdict = review.VerdictComment
				warning = conflictWarning
			case legacy.Count > 0 && !legacy.Found:
				result.Verdict = review.VerdictComment
				warning = verdictWarning
			case legacy.Count > 0 && legacy.Verdict != explicit:
				result.Verdict = review.VerdictComment
				warning = conflictWarning
			}
		}
	}
	if warning != "" {
		applyWarning(&result, warning, opts.Diagnostics)
	}
	if result.Verdict == review.VerdictPass {
		unresolved := hasUnresolvedPrevious(result.PreviousFindings)
		if len(result.Findings) > 0 || len(result.Limitations) > 0 {
			result.Verdict = review.VerdictComment
			applyWarning(&result, downgradeWarning, opts.Diagnostics)
		} else if unresolved {
			result.Verdict = review.VerdictComment
			applyWarning(&result, previousUnresolvedWarning, opts.Diagnostics)
		}
	}
	if !result.Verdict.Valid() {
		result.Verdict = review.VerdictComment
	}
	result.Markdown = canonicalExecutionMarkdown(result)
	return result, nil
}

func hasUnresolvedPrevious(findings []review.PreviousFinding) bool {
	for _, finding := range findings {
		if finding.Status != review.PreviousFindingAddressed {
			return true
		}
	}
	return false
}

func canonicalExecutionMarkdown(result review.ExecutionResult) string {
	return CanonicalReviewMarkdown(result.Verdict, result.Summary, result.Findings, result.PreviousFindings, result.Limitations)
}

func applyWarning(result *review.ExecutionResult, warning string, diagnostics io.Writer) {
	if warning == "" {
		return
	}
	result.Limitations = appendUniqueString(result.Limitations, warning)
	if diagnostics != nil {
		fmt.Fprintf(diagnostics, "WARN: %s\n", warning)
	}
}

func decodeEnvelope(data []byte) (Envelope, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Envelope{}, errors.New("structured response must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var env Envelope
	if err := decoder.Decode(&env); err != nil {
		return Envelope{}, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return Envelope{}, errors.New("multiple JSON values")
		}
		return Envelope{}, err
	}
	return env, nil
}

func validateEnvelope(env *Envelope) error {
	if env.Version < 0 || env.Version > StructuredResultVersion {
		return malformed("unsupported structured result version %d", env.Version)
	}
	for i := range env.Findings {
		finding := &env.Findings[i]
		finding.Severity = review.Severity(strings.ToLower(strings.TrimSpace(string(finding.Severity))))
		finding.Location.Path = strings.TrimSpace(finding.Location.Path)
		finding.Description = strings.TrimSpace(finding.Description)
		finding.Recommendation = strings.TrimSpace(finding.Recommendation)
		if err := finding.Validate(); err != nil {
			return malformed("findings[%d]: %v", i, err)
		}
	}
	env.Findings = SortFindings(env.Findings)
	previous, err := normalizePreviousFindings(env.PreviousFindings)
	if err != nil {
		return err
	}
	env.PreviousFindings = previous
	limitations := make([]string, 0, len(env.Limitations))
	seen := make(map[string]bool, len(env.Limitations))
	for i, limitation := range env.Limitations {
		trimmed := strings.TrimSpace(limitation)
		if trimmed == "" || strings.ContainsRune(trimmed, 0) {
			return malformed("limitations[%d] must be a non-empty text value", i)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		limitations = append(limitations, trimmed)
	}
	env.Limitations = limitations
	return nil
}

func normalizePreviousFindings(values []review.PreviousFinding) ([]review.PreviousFinding, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]review.PreviousFinding, len(values))
	for i, finding := range values {
		finding.Severity = review.Severity(strings.ToLower(strings.TrimSpace(string(finding.Severity))))
		finding.Location.Path = strings.TrimSpace(finding.Location.Path)
		finding.Description = strings.TrimSpace(finding.Description)
		finding.Recommendation = strings.TrimSpace(finding.Recommendation)
		finding.Evidence = strings.TrimSpace(finding.Evidence)
		finding.Status = normalizePreviousFindingStatus(finding.Status)
		if err := finding.Validate(); err != nil {
			return nil, malformed("previous_findings[%d]: %v", i, err)
		}
		out[i] = finding
	}
	return SortPreviousFindings(out), nil
}

func normalizePreviousFindingStatus(status review.PreviousFindingStatus) review.PreviousFindingStatus {
	normalized := strings.ToLower(strings.TrimSpace(string(status)))
	normalized = strings.NewReplacer("-", "_", " ", "_").Replace(normalized)
	for strings.Contains(normalized, "__") {
		normalized = strings.ReplaceAll(normalized, "__", "_")
	}
	switch normalized {
	case "addressed":
		return review.PreviousFindingAddressed
	case "not_addressed", "notaddressed", "unaddressed", "blocked":
		return review.PreviousFindingNotAddressed
	case "unclear", "unknown":
		return review.PreviousFindingUnclear
	default:
		return review.PreviousFindingStatus(strings.TrimSpace(string(status)))
	}
}

func parseEnvelopeVerdict(value string) (review.Verdict, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "`", "")
	normalized = strings.ReplaceAll(normalized, "*", "")
	normalized = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(normalized), "."))
	switch normalized {
	case "pass", "approve":
		return review.VerdictPass, true
	case "comment":
		return review.VerdictComment, true
	case "changes_requested", "request_changes", "request-changes":
		return review.VerdictChangesRequested, true
	default:
		return "", false
	}
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func malformed(format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	return review.WrapError(review.ClassIncomplete, "output.ParseResponse",
		fmt.Errorf("%w: %s", ErrMalformedResponse, message))
}

// extractStructuredBlock finds exactly one minao-review fenced block and
// returns its body plus the outer response with that block removed.
func extractStructuredBlock(text string) (string, string, bool, error) {
	lines := strings.Split(text, "\n")
	var blocks []string
	var outerLines []string
	inOther := false
	otherChar := byte(0)
	otherLen := 0
	inTarget := false
	targetChar := byte(0)
	targetLen := 0
	targetStart := 0
	var targetLines []string

	for idx, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if inTarget {
			if isFenceClose(line, targetChar, targetLen) {
				blocks = append(blocks, strings.Join(targetLines, "\n"))
				inTarget = false
				targetLines = nil
				continue
			}
			targetLines = append(targetLines, raw)
			continue
		}
		if inOther {
			outerLines = append(outerLines, raw)
			if isFenceClose(line, otherChar, otherLen) {
				inOther = false
			}
			continue
		}
		fenceChar, fenceLen, info, ok := parseFenceOpen(line)
		if !ok {
			outerLines = append(outerLines, raw)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(info), StructuredBlockTag) {
			inTarget = true
			targetChar = fenceChar
			targetLen = fenceLen
			targetStart = idx + 1
			targetLines = nil
			continue
		}
		inOther = true
		otherChar = fenceChar
		otherLen = fenceLen
		outerLines = append(outerLines, raw)
	}
	if inTarget {
		return "", "", false, fmt.Errorf("unterminated %s block starting at line %d", StructuredBlockTag, targetStart)
	}
	if len(blocks) == 0 {
		return "", text, false, nil
	}
	if len(blocks) > 1 {
		return "", "", false, fmt.Errorf("multiple %s blocks found", StructuredBlockTag)
	}
	return blocks[0], strings.Join(outerLines, "\n"), true, nil
}

func parseFenceOpen(line string) (byte, int, string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	count := 0
	for count < len(trimmed) && trimmed[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, "", false
	}
	info := trimmed[count:]
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, count, info, true
}

func isFenceClose(line string, ch byte, min int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	count := 0
	for count < len(trimmed) && trimmed[count] == ch {
		count++
	}
	if count < min {
		return false
	}
	return strings.TrimSpace(trimmed[count:]) == ""
}
