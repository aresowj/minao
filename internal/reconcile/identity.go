package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"
	"unicode"

	"github.com/aresowj/minao/internal/review"
)

var stopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "has": true, "have": true,
	"in": true, "is": true, "it": true, "its": true, "may": true, "of": true,
	"on": true, "or": true, "should": true, "that": true, "the": true, "this": true,
	"to": true, "when": true, "will": true, "with": true, "without": true,
}

// NormalizePath canonicalizes a repository-relative path for identity hashing.
func NormalizePath(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\\", "/")
	if value == "" {
		return ""
	}
	cleaned := path.Clean(value)
	cleaned = strings.TrimPrefix(cleaned, "./")
	return cleaned
}

// NormalizeDescription canonicalizes description text for stable matching
// across punctuation, casing, whitespace, and line-reference shifts.
func NormalizeDescription(value string) string {
	tokens := textTokens(value)
	return strings.Join(tokens, " ")
}

func textTokens(value string) []string {
	var tokens []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			tokens = append(tokens, b.String())
			b.Reset()
		}
	}
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func significantTokens(value string) map[string]bool {
	set := make(map[string]bool)
	for _, token := range textTokens(value) {
		if len([]rune(token)) < 3 || stopWords[token] {
			continue
		}
		set[token] = true
	}
	return set
}

// Fingerprint returns the content-derived stable identifier for a finding.
// It intentionally excludes line numbers, severity, and recommendation so
// line shifts or severity changes do not create a new identity.
func Fingerprint(finding review.Finding) string {
	material := NormalizePath(finding.Location.Path) + "\x00" + NormalizeDescription(finding.Description)
	sum := sha256.Sum256([]byte(material))
	return "f-" + hex.EncodeToString(sum[:8])
}

func similarity(a, b review.Finding) float64 {
	if NormalizePath(a.Location.Path) != NormalizePath(b.Location.Path) {
		return 0
	}
	na := NormalizeDescription(a.Description)
	nb := NormalizeDescription(b.Description)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	ta := significantTokens(a.Description)
	tb := significantTokens(b.Description)
	if len(ta) < 2 || len(tb) < 2 {
		return 0
	}
	inter := 0
	for token := range ta {
		if tb[token] {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	if union == 0 {
		return 0
	}
	jaccard := float64(inter) / float64(union)
	contain := float64(inter) / float64(minInt(len(ta), len(tb)))
	return 0.7*jaccard + 0.3*contain
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// mergeDuplicate chooses the stronger of two duplicate observations while
// keeping deterministic field ownership.
func mergeDuplicate(base, incoming review.Finding) review.Finding {
	out := base
	if severityRank(incoming.Severity) > severityRank(out.Severity) {
		out.Severity = incoming.Severity
	}
	if len(strings.TrimSpace(incoming.Description)) > len(strings.TrimSpace(out.Description)) {
		out.Description = incoming.Description
	}
	if len(strings.TrimSpace(incoming.Recommendation)) > len(strings.TrimSpace(out.Recommendation)) {
		out.Recommendation = incoming.Recommendation
	}
	if out.Location.StartLine <= 0 && incoming.Location.StartLine > 0 {
		out.Location = incoming.Location
	} else if out.Location.StartLine > 0 && incoming.Location.StartLine > 0 {
		if incoming.Location.StartLine < out.Location.StartLine {
			out.Location.StartLine = incoming.Location.StartLine
		}
		incomingEnd := incoming.Location.EndLine
		if incomingEnd < incoming.Location.StartLine {
			incomingEnd = incoming.Location.StartLine
		}
		if incomingEnd > out.Location.EndLine {
			out.Location.EndLine = incomingEnd
		}
	}
	out.ID = ""
	out.State = ""
	out.Feedback = ""
	return out
}

func severityRank(severity review.Severity) int {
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

type matchCandidate struct {
	current int
	prior   int
	score   float64
}

// matchFindings maps current findings onto prior records. Exact fingerprints
// match first; unmatched findings may reuse a stable prior ID when the same
// file contains a high-similarity description (for example minor rewording).
func matchFindings(prior []Record, current []review.Finding) (matchedIDs map[int]string, matchedPrior map[int]int) {
	matchedIDs = make(map[int]string)
	matchedPrior = make(map[int]int)
	usedPrior := make(map[int]bool)

	priorByID := make(map[string]int, len(prior))
	for i, record := range prior {
		if _, exists := priorByID[record.ID]; !exists {
			priorByID[record.ID] = i
		}
	}
	// First pass: exact ID matches.
	for ci, finding := range current {
		id := Fingerprint(finding)
		if pi, ok := priorByID[id]; ok && !usedPrior[pi] {
			matchedIDs[ci] = prior[pi].ID
			matchedPrior[ci] = pi
			usedPrior[pi] = true
		}
	}
	// Second pass: fuzzy same-path similarity with unique greedy matching.
	var candidates []matchCandidate
	for ci, finding := range current {
		if _, ok := matchedIDs[ci]; ok {
			continue
		}
		for pi, record := range prior {
			if usedPrior[pi] {
				continue
			}
			score := similarity(finding, record.Finding)
			if score >= 0.68 {
				candidates = append(candidates, matchCandidate{current: ci, prior: pi, score: score})
			}
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].current != candidates[j].current {
			return candidates[i].current < candidates[j].current
		}
		return candidates[i].prior < candidates[j].prior
	})
	for _, candidate := range candidates {
		if _, done := matchedIDs[candidate.current]; done {
			continue
		}
		if usedPrior[candidate.prior] {
			continue
		}
		matchedIDs[candidate.current] = prior[candidate.prior].ID
		matchedPrior[candidate.current] = candidate.prior
		usedPrior[candidate.prior] = true
	}
	// Third pass: deduplicate unmatched current findings against each other.
	assigned := make(map[string]int)
	for ci, id := range matchedIDs {
		assigned[id] = ci
	}
	for ci, finding := range current {
		if _, ok := matchedIDs[ci]; ok {
			continue
		}
		id := Fingerprint(finding)
		if existing, ok := assigned[id]; ok {
			_ = existing
			matchedIDs[ci] = id
			continue
		}
		// Fuzzy dedupe against earlier matched current findings on same path.
		duplicateID := ""
		for otherCI := 0; otherCI < ci; otherCI++ {
			otherID, ok := matchedIDs[otherCI]
			if !ok {
				continue
			}
			if similarity(finding, current[otherCI]) >= 0.84 {
				duplicateID = otherID
				break
			}
		}
		if duplicateID != "" {
			matchedIDs[ci] = duplicateID
			continue
		}
		matchedIDs[ci] = id
		assigned[id] = ci
	}
	return matchedIDs, matchedPrior
}
