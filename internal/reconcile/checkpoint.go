package reconcile

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

var checkpointMarkerPattern = regexp.MustCompile(`<!--\s*minao-findings-state:v1\s+[A-Za-z0-9_-]+\s*-->`)

const checkpointPrefix = "<!-- " + CheckpointVersion + " "
const checkpointSuffix = " -->"

// StripCheckpoint removes any structured checkpoint marker text. Published
// review content is sanitized with this before the trusted marker is
// prepended, so model Markdown cannot forge or duplicate a checkpoint.
func StripCheckpoint(value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	cleaned := checkpointMarkerPattern.ReplaceAllString(value, "")
	cleaned = strings.TrimLeft(cleaned, "\r\n")
	return cleaned
}

// EncodeCheckpoint serializes a bounded, integrity-checked checkpoint marker
// for the given repository/scope. It intentionally omits human feedback notes
// and redacts credential-shaped text.
func EncodeCheckpoint(scope Scope, state State) (string, error) {
	if err := scope.Validate(); err != nil {
		return "", err
	}
	if state.Version == "" {
		state = NewState(scope)
	}
	if err := state.Verify(scope); err != nil {
		return "", err
	}
	payloadBudget := MaxCheckpointBytes - len(checkpointPrefix) - len(checkpointSuffix)
	if payloadBudget < 512 {
		return "", invalid("checkpoint byte budget is too small")
	}
	state = cloneState(state)
	state.Integrity = ""
	// Remove private notes from any portable marker and compact public fields.
	cleanRecords := make([]Record, 0, len(state.Records))
	for _, record := range state.Records {
		sanitized, err := sanitizeRecord(record)
		if err != nil {
			continue
		}
		if sanitized.Feedback != nil {
			sanitized.Feedback.Note = ""
		}
		sanitized.Finding.Description = truncateUTF8(sanitized.Finding.Description, 500)
		sanitized.Finding.Recommendation = truncateUTF8(sanitized.Finding.Recommendation, 200)
		cleanRecords = append(cleanRecords, sanitized)
	}
	state.Records = cleanRecords
	sort.SliceStable(state.Records, func(i, j int) bool { return state.Records[i].ID < state.Records[j].ID })
	for {
		if err := state.Seal(); err != nil {
			return "", review.WrapError(review.ClassInternal, "reconcile.checkpoint", err)
		}
		data, err := json.Marshal(state)
		if err != nil {
			return "", review.WrapError(review.ClassInternal, "reconcile.checkpoint", err)
		}
		encodedLen := hex.EncodedLen(len(data))
		if encodedLen <= payloadBudget {
			encoded := hex.EncodeToString(data)
			marker := checkpointPrefix + encoded + checkpointSuffix
			if len(marker) > MaxCheckpointBytes {
				return "", invalid("checkpoint exceeds %d bytes", MaxCheckpointBytes)
			}
			return marker, nil
		}
		if !dropOldestCheckpointResolved(&state) {
			return "", invalid("active findings exceed the %d-byte checkpoint bound", MaxCheckpointBytes)
		}
	}
}

func dropOldestCheckpointResolved(state *State) bool {
	// Prefer dropping verified records, then older addressed records. Active
	// blockers are never dropped from a portable checkpoint.
	for _, status := range []Status{StatusVerified, StatusAddressed} {
		idx := -1
		for i, record := range state.Records {
			if record.Status != status {
				continue
			}
			if idx == -1 || record.UpdatedAt < state.Records[idx].UpdatedAt || (record.UpdatedAt == state.Records[idx].UpdatedAt && record.ID < state.Records[idx].ID) {
				idx = i
			}
		}
		if idx >= 0 {
			state.Records = append(state.Records[:idx], state.Records[idx+1:]...)
			return true
		}
	}
	return false
}

// decodeCheckpointState accepts the current lowercase-hex v1 payload and the
// legacy base64url v1 payload that earlier builds published, selecting the
// decoding that yields a valid scope-bound checksummed state.
func decodeCheckpointState(scope Scope, encoded string) (State, error) {
	var candidates [][]byte
	if len(encoded)%2 == 0 {
		if data, err := hex.DecodeString(encoded); err == nil {
			candidates = append(candidates, data)
		}
	}
	if data, err := base64.RawURLEncoding.DecodeString(encoded); err == nil {
		candidates = append(candidates, data)
	}
	if len(candidates) == 0 {
		return State{}, corrupt("checkpoint payload is not valid hex or base64url")
	}
	var lastErr error
	for _, data := range candidates {
		if len(data) > MaxCheckpointBytes {
			lastErr = corrupt("checkpoint payload exceeds bound")
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var state State
		if err := decoder.Decode(&state); err != nil {
			lastErr = corrupt("checkpoint decode: %v", err)
			continue
		}
		if err := ensureJSONEOF(decoder); err != nil {
			lastErr = corrupt("checkpoint decode: %v", err)
			continue
		}
		if err := state.Verify(scope); err != nil {
			lastErr = err
			continue
		}
		if err := validateRecords(state.Records); err != nil {
			lastErr = corrupt("checkpoint records: %v", err)
			continue
		}
		return state, nil
	}
	if lastErr == nil {
		lastErr = corrupt("checkpoint payload is not valid hex or base64url")
	}
	return State{}, lastErr
}

// ExtractCheckpoint parses a structured checkpoint marker only when it starts
// the published body. Prose elsewhere is never interpreted as state.
func ExtractCheckpoint(scope Scope, body string) (State, bool, error) {
	if err := scope.Validate(); err != nil {
		return State{}, false, err
	}
	trimmed := strings.TrimLeft(body, " \t\r\n")
	if !strings.HasPrefix(trimmed, checkpointPrefix) {
		return State{}, false, nil
	}
	rest := trimmed[len(checkpointPrefix):]
	end := strings.Index(rest, checkpointSuffix)
	if end < 0 {
		return State{}, false, corrupt("checkpoint marker is unterminated")
	}
	encoded := rest[:end]
	if encoded == "" || strings.ContainsAny(encoded, " \t\r\n") {
		return State{}, false, corrupt("checkpoint payload is malformed")
	}
	payloadBudget := MaxCheckpointBytes - len(checkpointPrefix) - len(checkpointSuffix)
	if len(encoded) > payloadBudget {
		return State{}, false, corrupt("checkpoint payload exceeds bound")
	}
	state, err := decodeCheckpointState(scope, encoded)
	if err != nil {
		return State{}, false, err
	}
	// Checkpoints are public; notes are never serialized, but defensively drop
	// any note if an externally supplied marker carries one.
	for i := range state.Records {
		if state.Records[i].Feedback != nil {
			state.Records[i].Feedback.Note = ""
		}
	}
	state.Records = sanitizeRecordsForMemory(state.Records)
	return state, true, nil
}

// SanitizePublication returns a copy of result with every checkpoint-like
// marker removed from model-authored fields. Publication paths call this even
// when the durable ledger has zero records so a prompt-injected model cannot
// smuggle a forged checkpoint into a published review body.
func SanitizePublication(result review.ReviewResult) review.ReviewResult {
	out := cloneReviewResult(result)
	out.Markdown = StripCheckpoint(out.Markdown)
	out.Summary = StripCheckpoint(out.Summary)
	for i := range out.Findings {
		out.Findings[i].Location.Path = StripCheckpoint(out.Findings[i].Location.Path)
		out.Findings[i].Description = StripCheckpoint(out.Findings[i].Description)
		out.Findings[i].Recommendation = StripCheckpoint(out.Findings[i].Recommendation)
	}
	for i := range out.Limitations {
		out.Limitations[i] = StripCheckpoint(out.Limitations[i])
	}
	return out
}

// EmbedCheckpoint returns a copy of result with a trusted checkpoint marker
// prepended to the published body carrier. It strips any marker text from
// model-authored Markdown first so a model cannot forge checkpoint state.
func EmbedCheckpoint(scope Scope, state State, result review.ReviewResult) (review.ReviewResult, error) {
	marker, err := EncodeCheckpoint(scope, state)
	if err != nil {
		return review.ReviewResult{}, err
	}
	out := SanitizePublication(result)
	if strings.TrimSpace(out.Markdown) != "" {
		out.Markdown = marker + "\n" + out.Markdown
	} else {
		out.Summary = marker + "\n" + out.Summary
	}
	return out, nil
}

// CheckpointTooLarge reports whether err means the bounded checkpoint could
// not carry active findings; callers may continue without a portable marker.
func CheckpointTooLarge(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCorrupt) {
		return false
	}
	return strings.Contains(err.Error(), "checkpoint bound") || strings.Contains(err.Error(), "checkpoint byte budget")
}
