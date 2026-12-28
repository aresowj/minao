package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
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

var (
	lineReferencePattern  = regexp.MustCompile(`(?i)\b(?:lines?|ln)\.?\s*(?:numbers?|nos?\.?)?\s*[:#-]?\s*\d+(?:\s*(?:-|–|—|to)\s*\d+)?\b`)
	pathLineSuffixPattern = regexp.MustCompile(`([A-Za-z0-9_./\\-]+):(\d+(?:-\d+)?)\b`)
)

func normalizeDescriptionInput(value string) string {
	value = lineReferencePattern.ReplaceAllString(value, " ")
	return stripPathLineSuffixes(value)
}

func stripPathLineSuffixes(value string) string {
	matches := pathLineSuffixPattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 0 {
		return value
	}
	var b strings.Builder
	last := 0
	for _, match := range matches {
		end := match[1]
		tokenStart, tokenEnd := match[2], match[3]
		token := value[tokenStart:tokenEnd]
		if !pathLikeLineSuffixContext(value, tokenStart, token) {
			continue
		}
		b.WriteString(value[last:tokenEnd])
		last = end
	}
	if last == 0 {
		return value
	}
	b.WriteString(value[last:])
	return b.String()
}

var recognizedFileExtensions = map[string]bool{
	"go": true, "mod": true, "sum": true, "txt": true, "markdown": true,
	"json": true, "yaml": true, "yml": true, "toml": true, "xml": true, "csv": true,
	"ts": true, "tsx": true, "js": true, "jsx": true, "mjs": true, "cjs": true,
	"rb": true, "java": true, "kt": true, "kts": true,
	"c": true, "h": true, "cpp": true, "cxx": true, "hpp": true,
	"php": true, "swift": true, "bash": true, "zsh": true, "fish": true, "ps1": true,
	"sql": true, "html": true, "htm": true, "css": true, "scss": true, "sass": true,
	"less": true, "vue": true, "svelte": true, "hcl": true, "proto": true,
	"graphql": true, "gql": true, "lock": true, "env": true, "ini": true, "cfg": true,
	"conf": true, "properties": true, "dockerfile": true, "makefile": true,
	"gradle": true, "groovy": true, "scala": true, "dart": true, "lua": true,
	"erl": true, "hrl": true, "fs": true, "fsx": true, "vb": true, "asm": true,
	"cmake": true, "rst": true, "adoc": true, "tex": true,
	"pdf": true, "png": true, "jpg": true, "jpeg": true, "gif": true, "svg": true,
	"webp": true, "wasm": true,
}

// Extensions that are also delegated DNS TLDs cannot safely be treated as
// file extensions unless the token has an explicit path separator and is not
// multi-dot host-shaped.
var ambiguousTLDExtensions = map[string]bool{
	"sh": true, "py": true, "pl": true, "rs": true, "cc": true, "md": true,
	"mk": true, "mm": true, "tf": true, "cs": true, "ex": true,
}

func pathLikeLineSuffixContext(text string, tokenStart int, token string) bool {
	hasSeparator := strings.ContainsAny(token, `/\`)
	dot := strings.LastIndex(token, ".")
	if dot <= 0 || dot == len(token)-1 {
		return false
	}
	ext := strings.ToLower(token[dot+1:])
	if !recognizedFileExtensions[ext] {
		return false
	}
	if ambiguousTLDExtensions[ext] && !hasSeparator {
		return false
	}
	if !hasSeparator && strings.Count(token, ".") > 1 {
		return false
	}
	hasLetter := false
	for _, r := range token {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return false
	}
	if tokenStart > 0 {
		switch text[tokenStart-1] {
		case '@', ':', '=':
			return false
		}
	}
	if tokenStart >= 2 && text[tokenStart-2:tokenStart] == "//" {
		return false
	}
	return true
}
func textTokens(value string) []string {
	value = normalizeDescriptionInput(value)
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
// It excludes line numbers, severity, and recommendation so line shifts or
// severity changes do not create a new identity.
func Fingerprint(finding review.Finding) string {
	material := NormalizePath(finding.Location.Path) + "\x00" + NormalizeDescription(finding.Description)
	sum := sha256.Sum256([]byte(material))
	return "f-" + hex.EncodeToString(sum[:8])
}

func validFindingID(id string) bool {
	if len(id) != len("f-")+16 || !strings.HasPrefix(id, "f-") {
		return false
	}
	for _, c := range id[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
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
	outStart, outEnd := effectiveLineRange(out.Location)
	inStart, inEnd := effectiveLineRange(incoming.Location)
	if outStart <= 0 && inStart > 0 {
		out.Location = incoming.Location
	} else if outStart > 0 && inStart > 0 {
		start := outStart
		if inStart < start {
			start = inStart
		}
		end := outEnd
		if inEnd > end {
			end = inEnd
		}
		out.Location.StartLine = start
		if end > start {
			out.Location.EndLine = end
		} else if out.Location.EndLine > start {
			// Keep an explicitly provided end line only when it is still valid.
			out.Location.EndLine = start
		}
	}
	return out
}

func effectiveLineRange(location review.Location) (start, end int) {
	if location.StartLine <= 0 {
		return 0, 0
	}
	start = location.StartLine
	end = location.EndLine
	if end < start {
		end = start
	}
	return start, end
}

type matchCandidate struct {
	current int
	prior   int
	score   float64
}

// matchFindings maps current findings onto prior records. Exact fingerprints
// match first; unmatched findings may reuse a stable prior ID when the same
// file contains a high-similarity description (for example minor rewording).
func matchFindings(prior []Record, current []review.Finding) map[int]string {
	matchedIDs := make(map[int]string)
	usedPrior := make(map[int]bool)

	priorByID := make(map[string]int, len(prior))
	for i, record := range prior {
		if _, exists := priorByID[record.ID]; !exists {
			priorByID[record.ID] = i
		}
	}
	for ci, finding := range current {
		id := Fingerprint(finding)
		if pi, ok := priorByID[id]; ok && !usedPrior[pi] {
			matchedIDs[ci] = prior[pi].ID
			usedPrior[pi] = true
		}
	}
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
		usedPrior[candidate.prior] = true
	}
	assigned := make(map[string]bool)
	for _, id := range matchedIDs {
		assigned[id] = true
	}
	for ci, finding := range current {
		if _, ok := matchedIDs[ci]; ok {
			continue
		}
		id := Fingerprint(finding)
		if assigned[id] {
			matchedIDs[ci] = id
			continue
		}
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
		assigned[id] = true
	}
	return matchedIDs
}

// Deduplicate assigns stable IDs and merges duplicate observations.
func Deduplicate(prior []Record, findings []review.Finding, now time.Time) []Record {
	if len(findings) == 0 {
		return nil
	}
	matched := matchFindings(prior, findings)
	order := make([]string, 0, len(findings))
	byID := make(map[string]review.Finding, len(findings))
	for i, finding := range findings {
		id := matched[i]
		if existing, ok := byID[id]; ok {
			byID[id] = mergeDuplicate(existing, finding)
			continue
		}
		byID[id] = finding
		order = append(order, id)
	}
	at := nowString(now)
	records := make([]Record, 0, len(order))
	for _, id := range order {
		records = append(records, Record{ID: id, Finding: byID[id], UpdatedAt: at})
	}
	return records
}

// Findings returns copies of the recorded active findings in state order.
func Findings(records []Record) []review.Finding {
	if len(records) == 0 {
		return nil
	}
	out := make([]review.Finding, 0, len(records))
	for _, record := range records {
		out = append(out, record.Finding)
	}
	return out
}

func findingFromPrevious(previous review.PreviousFinding) review.Finding {
	return review.Finding{
		Severity:       previous.Severity,
		Location:       previous.Location,
		Description:    previous.Description,
		Recommendation: previous.Recommendation,
	}
}

// MergePrevious preserves prior active findings that the model did not report
// on in its previous_findings list, so unresolved blockers are never silently
// dropped.
func MergePrevious(prior []Record, provided []review.PreviousFinding) []review.PreviousFinding {
	if len(prior) == 0 {
		return provided
	}
	matchedPrior := make([]bool, len(prior))
	for _, previous := range provided {
		finding := findingFromPrevious(previous)
		best := -1
		bestScore := 0.0
		exact := false
		for i, record := range prior {
			if matchedPrior[i] {
				continue
			}
			if Fingerprint(finding) == record.ID {
				best = i
				exact = true
				break
			}
			if score := similarity(finding, record.Finding); score > bestScore {
				bestScore = score
				best = i
			}
		}
		if best >= 0 && (exact || bestScore >= 0.68) {
			matchedPrior[best] = true
		}
	}
	out := append([]review.PreviousFinding(nil), provided...)
	for i, record := range prior {
		if matchedPrior[i] {
			continue
		}
		out = append(out, review.PreviousFinding{
			Severity:       record.Finding.Severity,
			Location:       record.Finding.Location,
			Description:    record.Finding.Description,
			Recommendation: record.Finding.Recommendation,
			Status:         review.PreviousFindingUnclear,
			Evidence:       "Preserved from prior local review state because this review did not re-evaluate it.",
		})
	}
	return out
}

// UpdateState records the active findings from a completed incremental review.
// Current findings and unresolved previous findings stay active; explicitly
// addressed previous findings are dropped.
func UpdateState(scope Scope, prior State, target string, hasAttachments bool, findings []review.Finding, previous []review.PreviousFinding, now time.Time) State {
	active := append([]review.Finding(nil), findings...)
	for _, previousFinding := range previous {
		if previousFinding.Status == review.PreviousFindingAddressed {
			continue
		}
		active = append(active, findingFromPrevious(previousFinding))
	}
	return State{
		Version:          StateVersion,
		RepositoryDigest: scope.RepositoryDigest(),
		ScopeDigest:      scope.ScopeDigest(),
		Name:             scope.Name,
		Target:           target,
		HasAttachments:   hasAttachments,
		UpdatedAt:        nowString(now),
		Findings:         Deduplicate(prior.Findings, active, now),
	}
}
