// Package verify implements bounded candidate selection and deterministic
// reconciliation for the optional independent finding verification pass. It
// delegates review-contract parsing and location validation to review/output
// code and never invokes a model itself.
package verify

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

const (
	// MaxCandidates bounds the significant findings sent to one verifier call.
	MaxCandidates = 16
	// RefutationPrefix begins each verifier limitation line that records a
	// refuted candidate and its counterevidence.
	RefutationPrefix = "Refuted candidate "
)

// IsSignificant reports whether a finding warrants independent verification.
func IsSignificant(finding review.Finding) bool {
	switch finding.Severity {
	case review.SeverityCritical, review.SeverityHigh, review.SeverityMedium:
		return true
	default:
		return false
	}
}

// SelectTargets returns significant finding indices within the candidate
// bound plus indices that overflow it and must remain unchanged.
func SelectTargets(findings []review.Finding) (targets, overflow []int) {
	for i, finding := range findings {
		if !IsSignificant(finding) {
			continue
		}
		if len(targets) >= MaxCandidates {
			overflow = append(overflow, i)
			continue
		}
		targets = append(targets, i)
	}
	return targets, overflow
}

type candidate struct {
	Candidate      int             `json:"candidate"`
	Severity       review.Severity `json:"severity"`
	Location       review.Location `json:"location"`
	Description    string          `json:"description"`
	Recommendation string          `json:"recommendation,omitempty"`
}

// CandidatesJSON renders selected findings as bounded untrusted JSON with
// stable 1-based candidate numbers.
func CandidatesJSON(findings []review.Finding, targets []int) (string, error) {
	payload := make([]candidate, 0, len(targets))
	for position, index := range targets {
		if index < 0 || index >= len(findings) {
			return "", fmt.Errorf("candidate index %d is out of range", index)
		}
		finding := findings[index]
		payload = append(payload, candidate{
			Candidate:      position + 1,
			Severity:       finding.Severity,
			Location:       finding.Location,
			Description:    finding.Description,
			Recommendation: finding.Recommendation,
		})
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Reconcile applies a normalized, location-validated verification response to
// the original findings. Every target must either appear unchanged in the
// response findings or be explicitly refuted by a prefixed limitation line;
// any ambiguity or unexpected limitation fails closed without dropping any
// finding.
func Reconcile(original []review.Finding, targets []int, response review.ExecutionResult) ([]review.Finding, int, error) {
	if response.Status != review.StatusCompleted {
		return nil, 0, errors.New("verification response did not complete")
	}
	if len(response.PreviousFindings) > 0 {
		return nil, 0, errors.New("verification response included previous findings")
	}
	targetKeys := make(map[findingKey][]int, len(targets))
	for position, index := range targets {
		if index < 0 || index >= len(original) {
			return nil, 0, fmt.Errorf("candidate index %d is out of range", index)
		}
		key := keyFor(original[index])
		targetKeys[key] = append(targetKeys[key], position+1)
	}
	refuted := make(map[int]bool, len(targets))
	for _, raw := range response.Limitations {
		line := strings.TrimSpace(raw)
		if line == output.DowngradeWarning || line == output.PreviousUnresolvedWarning {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(line), strings.ToLower(RefutationPrefix)) {
			return nil, 0, fmt.Errorf("verification reported an unresolved limitation: %s", truncate(line, 160))
		}
		rest := strings.TrimSpace(line[len(RefutationPrefix):])
		numberText, reason, ok := strings.Cut(rest, ":")
		if !ok {
			return nil, 0, errors.New("verification refutation is missing counterevidence")
		}
		number, err := strconv.Atoi(strings.TrimSpace(numberText))
		if err != nil || number < 1 || number > len(targets) {
			return nil, 0, fmt.Errorf("verification refutation candidate %q is invalid", strings.TrimSpace(numberText))
		}
		if refuted[number] {
			return nil, 0, fmt.Errorf("verification repeated refutation for candidate %d", number)
		}
		if strings.TrimSpace(reason) == "" {
			return nil, 0, fmt.Errorf("verification refutation for candidate %d is missing counterevidence", number)
		}
		refuted[number] = true
	}

	expectedFindings := make(map[findingKey]int, len(targetKeys))
	for key, candidates := range targetKeys {
		kept := 0
		for _, number := range candidates {
			if !refuted[number] {
				kept++
			}
		}
		if kept > 0 {
			expectedFindings[key] = kept
		}
	}
	actualFindings := make(map[findingKey]int, len(response.Findings))
	for _, finding := range response.Findings {
		key := keyFor(finding)
		if _, ok := targetKeys[key]; !ok {
			return nil, 0, errors.New("verification response added or changed a finding")
		}
		actualFindings[key]++
	}
	if len(actualFindings) != len(expectedFindings) {
		return nil, 0, errors.New("verification response did not resolve every candidate")
	}
	for key, want := range expectedFindings {
		if actualFindings[key] != want {
			return nil, 0, errors.New("verification response did not resolve every candidate")
		}
	}

	out := make([]review.Finding, 0, len(original))
	refutedCount := 0
	for index, finding := range original {
		position := -1
		for targetPosition, targetIndex := range targets {
			if targetIndex == index {
				position = targetPosition + 1
				break
			}
		}
		if position > 0 && refuted[position] {
			refutedCount++
			continue
		}
		out = append(out, finding)
	}
	return out, refutedCount, nil
}

type findingKey struct {
	severity       review.Severity
	path           string
	startLine      int
	endLine        int
	description    string
	recommendation string
}

func keyFor(finding review.Finding) findingKey {
	return findingKey{
		severity:       finding.Severity,
		path:           finding.Location.Path,
		startLine:      finding.Location.StartLine,
		endLine:        finding.Location.EndLine,
		description:    finding.Description,
		recommendation: finding.Recommendation,
	}
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}
