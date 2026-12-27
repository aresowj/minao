// Package output parses model review responses into review contracts and
// renders review results as stable JSON or human-readable Markdown.
package output

import (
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

const verdictWarning = "Review verdict missing or invalid; submitting as COMMENT."
const conflictWarning = "Conflicting review verdicts; submitting as COMMENT."
const downgradeWarning = "Pass verdict downgraded to comment because findings or limitations were reported."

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
	// Diagnostics receives non-fatal warning lines for malformed or missing
	// verdicts. It is never written to stdout unless the caller explicitly
	// supplies stdout.
	Diagnostics io.Writer
}

// Envelope is the structured representation accepted either as the entire
// response or inside one fenced block tagged minao-review.
type Envelope struct {
	Verdict     string           `json:"verdict,omitempty"`
	Summary     string           `json:"summary,omitempty"`
	Findings    []review.Finding `json:"findings,omitempty"`
	Limitations []string         `json:"limitations,omitempty"`
	Markdown    string           `json:"markdown,omitempty"`
}

// ParseResponse decodes a backend's final response into an execution result.
// Original Markdown is retained verbatim in Markdown. Structured findings are
// decoded only from a JSON envelope or one tagged fenced block; findings are
// validated strictly and a missing or invalid location is rejected rather than
// invented. Diagnostic-like prose outside structured data is never interpreted
// as findings. Missing, invalid, or conflicting verdicts map to comment.
func ParseResponse(response string, opts ParseOptions) (review.ExecutionResult, error) {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		vp := ParseVerdict(response)
		result := review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  vp.Verdict,
			Markdown: response,
		}
		finishResult(&result, vp.Warning, opts.Diagnostics)
		return result, nil
	}

	if strings.HasPrefix(trimmed, "{") {
		env, err := decodeEnvelope([]byte(trimmed))
		if err != nil {
			return review.ExecutionResult{}, malformed("invalid JSON envelope: %v", err)
		}
		if err := validateEnvelopeFindings(&env); err != nil {
			return review.ExecutionResult{}, err
		}
		result := review.ExecutionResult{
			Status:      review.StatusCompleted,
			Summary:     env.Summary,
			Findings:    append([]review.Finding(nil), env.Findings...),
			Limitations: append([]string(nil), env.Limitations...),
			Markdown:    env.Markdown,
		}
		warning := resolveStructuredVerdict(&result, env.Verdict, env.Markdown)
		finishResult(&result, warning, opts.Diagnostics)
		return result, nil
	}

	block, found, err := extractStructuredBlock(response)
	if err != nil {
		return review.ExecutionResult{}, malformed("%v", err)
	}
	result := review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: response,
	}
	if !found {
		vp := ParseVerdict(response)
		result.Verdict = vp.Verdict
		finishResult(&result, vp.Warning, opts.Diagnostics)
		return result, nil
	}

	env, err := decodeEnvelope([]byte(block))
	if err != nil {
		return review.ExecutionResult{}, malformed("invalid minao-review block: %v", err)
	}
	if err := validateEnvelopeFindings(&env); err != nil {
		return review.ExecutionResult{}, err
	}
	result.Summary = env.Summary
	result.Findings = append([]review.Finding(nil), env.Findings...)
	result.Limitations = append([]string(nil), env.Limitations...)
	// The outer Markdown is authoritative and retained verbatim.
	result.Markdown = response

	outer := ParseVerdict(response)
	warning := ""
	if strings.TrimSpace(env.Verdict) != "" {
		explicit, ok := parseEnvelopeVerdict(env.Verdict)
		switch {
		case !ok:
			result.Verdict = review.VerdictComment
			warning = verdictWarning
		case outer.Count > 0 && !outer.Found:
			result.Verdict = review.VerdictComment
			warning = verdictWarning
		case outer.Found && outer.Verdict != explicit:
			result.Verdict = review.VerdictComment
			warning = conflictWarning
		default:
			result.Verdict = explicit
		}
	} else {
		result.Verdict = outer.Verdict
		warning = outer.Warning
	}
	finishResult(&result, warning, opts.Diagnostics)
	return result, nil
}

// ParseStructuredVerdict returns the explicit verdict carried by one valid
// structured envelope (a whole JSON object or one fenced minao-review block).
// It emits no warnings and returns false for missing, invalid, malformed, or
// conflicting verdicts so callers can distinguish a real envelope approval
// from legacy missing-verdict handling.
func ParseStructuredVerdict(response string) (review.Verdict, bool) {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, "{") {
		env, err := decodeEnvelope([]byte(trimmed))
		if err != nil {
			return "", false
		}
		if err := validateEnvelopeFindings(&env); err != nil {
			return "", false
		}
		explicit := strings.TrimSpace(env.Verdict)
		if explicit == "" {
			if strings.TrimSpace(env.Markdown) == "" {
				return "", false
			}
			markdownVerdict := ParseVerdict(env.Markdown)
			if markdownVerdict.Count == 1 && markdownVerdict.Found {
				return markdownVerdict.Verdict, true
			}
			return "", false
		}
		verdict, ok := parseEnvelopeVerdict(explicit)
		if !ok {
			return "", false
		}
		if markdownVerdict := ParseVerdict(env.Markdown); markdownVerdict.Count > 0 &&
			(!markdownVerdict.Found || markdownVerdict.Verdict != verdict) {
			return "", false
		}
		return verdict, true
	}
	block, found, err := extractStructuredBlock(response)
	if err != nil || !found {
		return "", false
	}
	env, err := decodeEnvelope([]byte(block))
	if err != nil {
		return "", false
	}
	if err := validateEnvelopeFindings(&env); err != nil {
		return "", false
	}
	explicit := strings.TrimSpace(env.Verdict)
	if explicit == "" {
		return "", false
	}
	verdict, ok := parseEnvelopeVerdict(explicit)
	if !ok {
		return "", false
	}
	if outer := ParseVerdict(response); outer.Count > 0 && (!outer.Found || outer.Verdict != verdict) {
		return "", false
	}
	return verdict, true
}

func resolveStructuredVerdict(result *review.ExecutionResult, explicit, markdown string) string {
	md := ParseVerdict(markdown)
	explicitTrimmed := strings.TrimSpace(explicit)
	if explicitTrimmed == "" {
		if markdown == "" {
			result.Verdict = review.VerdictComment
			return verdictWarning
		}
		result.Verdict = md.Verdict
		return md.Warning
	}
	explicitVerdict, ok := parseEnvelopeVerdict(explicit)
	if !ok {
		result.Verdict = review.VerdictComment
		return verdictWarning
	}
	if md.Count > 0 {
		if !md.Found || md.Verdict != explicitVerdict {
			result.Verdict = review.VerdictComment
			if md.Found || md.Count > 1 {
				return conflictWarning
			}
			return verdictWarning
		}
	}
	result.Verdict = explicitVerdict
	return ""
}

func decodeEnvelope(data []byte) (Envelope, error) {
	trimmed := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trimmed, "{") {
		return Envelope{}, errors.New("structured response must be a JSON object")
	}
	var env Envelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

func validateEnvelopeFindings(env *Envelope) error {
	for i := range env.Findings {
		normalizeFindingEnums(&env.Findings[i])
		if err := env.Findings[i].Validate(); err != nil {
			return malformed("findings[%d]: %v", i, err)
		}
	}
	return nil
}

func normalizeFindingEnums(finding *review.Finding) {
	if finding == nil {
		return
	}
	finding.Severity = review.Severity(strings.ToLower(strings.TrimSpace(string(finding.Severity))))
	finding.Confidence = review.Confidence(strings.ToLower(strings.TrimSpace(string(finding.Confidence))))
	finding.VerificationStatus = review.VerificationStatus(strings.ToLower(strings.TrimSpace(string(finding.VerificationStatus))))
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

func finishResult(result *review.ExecutionResult, warning string, diagnostics io.Writer) {
	if warning != "" {
		result.Limitations = appendUnique(result.Limitations, warning)
		if diagnostics != nil {
			fmt.Fprintf(diagnostics, "WARN: %s\n", warning)
		}
	}
	if !result.Verdict.Valid() {
		result.Verdict = review.VerdictComment
	}
	if result.Verdict == review.VerdictPass && (len(result.Findings) > 0 || len(result.Limitations) > 0) {
		result.Verdict = review.VerdictComment
		result.Limitations = appendUnique(result.Limitations, downgradeWarning)
	}
}

func appendUnique(values []string, value string) []string {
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

func extractStructuredBlock(text string) (string, bool, error) {
	lines := strings.Split(text, "\n")
	var blocks []string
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
			if isFenceClose(line, otherChar, otherLen) {
				inOther = false
			}
			continue
		}
		fenceChar, fenceLen, info, ok := parseFenceOpen(line)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(info), "minao-review") {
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
	}
	if inTarget {
		return "", false, fmt.Errorf("unterminated minao-review block starting at line %d", targetStart)
	}
	if len(blocks) == 0 {
		return "", false, nil
	}
	if len(blocks) > 1 {
		return "", false, fmt.Errorf("multiple minao-review blocks found")
	}
	return blocks[0], true, nil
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
