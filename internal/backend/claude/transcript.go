package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aresowj/freshayes/internal/review"
)

// ErrNoResult reports that a Claude transcript did not contain a final result
// record.
var ErrNoResult = errors.New("claude: transcript has no final result record")

// ResultRecord is the final structured result record emitted by Claude Code.
// Only these fields are used for outcome and failure classification; tool
// results and other stream events are ignored.
type ResultRecord struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Result  string `json:"result,omitempty"`
}

// Transcript is the parsed outcome of a Claude execution transcript.
type Transcript struct {
	Final    ResultRecord
	HasFinal bool
}

// ParseTranscript parses a Claude transcript in any of the supported forms:
// a single JSON result object, a JSON array of stream events (the Claude Code
// Action execution file shape), or newline-delimited stream-json events. Only
// the last result record is returned. Invalid JSON or a missing result yields
// an error or ErrNoResult so incomplete evidence is never mistaken for
// success.
func ParseTranscript(data []byte) (Transcript, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Transcript{}, ErrNoResult
	}
	if trimmed[0] == '[' {
		var events []json.RawMessage
		if err := json.Unmarshal(trimmed, &events); err != nil {
			return Transcript{}, fmt.Errorf("claude: invalid transcript JSON: %w", err)
		}
		var transcript Transcript
		for _, event := range events {
			if rec, ok, err := decodeResultEvent(event, true); err != nil {
				return Transcript{}, err
			} else if ok {
				transcript.Final = rec
				transcript.HasFinal = true
			}
		}
		if !transcript.HasFinal {
			return Transcript{}, ErrNoResult
		}
		return transcript, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var transcript Transcript
	events := 0
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return Transcript{}, fmt.Errorf("claude: invalid transcript JSON: %w", err)
		}
		events++
		rec, ok, err := decodeResultEvent(raw, events == 1)
		if err != nil {
			return Transcript{}, err
		}
		if ok {
			transcript.Final = rec
			transcript.HasFinal = true
		}
	}
	if events == 0 {
		return Transcript{}, ErrNoResult
	}
	if !transcript.HasFinal {
		return Transcript{}, ErrNoResult
	}
	return transcript, nil
}

func decodeResultEvent(raw json.RawMessage, allowBareResult bool) (ResultRecord, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		// Non-object stream entries carry no result.
		return ResultRecord{}, false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return ResultRecord{}, false, fmt.Errorf("claude: invalid transcript event: %w", err)
	}
	var rec ResultRecord
	if value, ok := fields["type"]; ok {
		if err := json.Unmarshal(value, &rec.Type); err != nil {
			return ResultRecord{}, false, fmt.Errorf("claude: invalid result type: %w", err)
		}
	}
	_, hasResultField := fields["result"]
	if rec.Type != "result" {
		// Action execution files can be a bare object with a result field.
		if !(allowBareResult && rec.Type == "" && hasResultField) {
			return ResultRecord{}, false, nil
		}
		rec.Type = "result"
	}
	if value, ok := fields["subtype"]; ok && string(bytes.TrimSpace(value)) != "null" {
		if err := json.Unmarshal(value, &rec.Subtype); err != nil {
			return ResultRecord{}, false, fmt.Errorf("claude: invalid result subtype: %w", err)
		}
	}
	if value, ok := fields["is_error"]; ok && string(bytes.TrimSpace(value)) != "null" {
		if err := json.Unmarshal(value, &rec.IsError); err != nil {
			return ResultRecord{}, false, fmt.Errorf("claude: invalid result is_error: %w", err)
		}
	}
	if value, ok := fields["result"]; ok && string(bytes.TrimSpace(value)) != "null" {
		if err := json.Unmarshal(value, &rec.Result); err != nil {
			return ResultRecord{}, false, fmt.Errorf("claude: invalid result text: %w", err)
		}
	}
	return rec, true, nil
}

// FinalResult returns the final structured result record from a transcript.
func FinalResult(data []byte) (ResultRecord, bool) {
	transcript, err := ParseTranscript(data)
	if err != nil || !transcript.HasFinal {
		return ResultRecord{}, false
	}
	return transcript.Final, true
}

// FailureKind classifies a failed final structured result.
type FailureKind string

const (
	// FailureNone means the final result did not report an error.
	FailureNone FailureKind = ""
	// FailureQuota is a quota, rate-limit, or authentication failure suitable
	// for handing off to another provider.
	FailureQuota FailureKind = "quota_rate_limit_auth"
	// FailureMaxTurns is a turn-budget stop; it is never a provider handoff.
	FailureMaxTurns FailureKind = "max_turns"
	// FailureExecution is another final execution error.
	FailureExecution FailureKind = "execution_error"
)

var quotaErrorRe = regexp.MustCompile(`(?i)(rate.?limit|usage limit|weekly limit|quota|too many requests|resource.?exhausted|insufficient.?balance|credit balance|overloaded|unauthori[sz]ed|forbidden|invalid.{0,12}key|authenticat|\b(401|403|429)\b)`)

// ProviderFailureEligible reports whether a final result record is a quota,
// rate-limit, or authentication failure. Only an error result record counts;
// a turn-budget stop and prose mentioning rate limits never qualify.
func ProviderFailureEligible(rec ResultRecord) bool {
	if rec.Type != "" && rec.Type != "result" {
		return false
	}
	if !rec.IsError {
		return false
	}
	if rec.Subtype == "error_max_turns" {
		return false
	}
	if strings.TrimSpace(rec.Result) == "" {
		return false
	}
	return quotaErrorRe.MatchString(rec.Result)
}

// IsProviderFailure parses a transcript and reports whether its final result
// is an eligible provider failure. Malformed transcripts and missing results
// are never eligible.
func IsProviderFailure(data []byte) bool {
	rec, ok := FinalResult(data)
	if !ok {
		return false
	}
	return ProviderFailureEligible(rec)
}

// ClassifyFailure classifies a final result record. The bool is true only for
// FailureQuota.
func ClassifyFailure(rec ResultRecord) (FailureKind, bool) {
	if rec.Type != "" && rec.Type != "result" {
		return FailureNone, false
	}
	if rec.Subtype == "error_max_turns" {
		return FailureMaxTurns, false
	}
	if !rec.IsError {
		return FailureNone, false
	}
	if ProviderFailureEligible(rec) {
		return FailureQuota, true
	}
	return FailureExecution, false
}

var orderedListPrefixRe = regexp.MustCompile(`^\d+[.)]\s+`)

// ParseVerdict extracts the single standalone Review verdict from review
// markdown. Markdown quote, list, and formatting decorators around the whole
// line are stripped, but the entire cleaned line must be a verdict line so
// prose that mentions "Review verdict:" never approves. Missing, invalid, or
// conflicting verdicts return COMMENT and false.
func ParseVerdict(markdown string) (review.Verdict, bool) {
	normalized := strings.ReplaceAll(markdown, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	var found []review.Verdict
	for _, line := range strings.Split(normalized, "\n") {
		verdict, ok := parseVerdictLine(line)
		if ok {
			found = append(found, verdict)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return review.VerdictComment, false
}

func parseVerdictLine(line string) (review.Verdict, bool) {
	cleaned := strings.TrimSpace(line)
	for {
		next := strings.TrimSpace(strings.TrimLeft(cleaned, " \t>+-*_~`#"))
		if orderedListPrefixRe.MatchString(next) {
			next = strings.TrimSpace(orderedListPrefixRe.ReplaceAllString(next, ""))
		}
		if next == cleaned {
			break
		}
		cleaned = next
	}
	cleaned = strings.TrimRight(cleaned, " \t>+-*_~`#.")
	const prefix = "Review verdict:"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", false
	}
	value := strings.TrimSpace(strings.TrimPrefix(cleaned, prefix))
	value = strings.Trim(value, " \t*_~`")
	switch value {
	case "APPROVE":
		return review.VerdictPass, true
	case "COMMENT":
		return review.VerdictComment, true
	case "REQUEST_CHANGES":
		return review.VerdictChangesRequested, true
	default:
		return "", false
	}
}
