// Package verify implements deterministic validation, candidate
// deduplication, and independent verification result merging for review
// findings. It never invokes a model or publishes results.
package verify

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/aresowj/minao/internal/review"
)

const (
	// MaxVerificationCandidates bounds candidates sent to one verifier call.
	// Candidates beyond the limit remain in the result as unverified concerns.
	MaxVerificationCandidates = 16
	maxValidatedLimitations   = 16
	maxReadFileBytes          = 4 << 20
)

// IsSignificant reports whether a candidate severity warrants independent
// model verification in standard and deep modes.
func IsSignificant(finding review.Finding) bool {
	switch finding.Severity {
	case review.SeverityCritical, review.SeverityHigh, review.SeverityMedium:
		return true
	default:
		return false
	}
}

type materialIndex struct {
	knownPaths   map[string]struct{}
	contentLines map[string]int
	changedFiles map[string]struct{}
	changedLines map[string]map[int]struct{}
	hasScope     bool
	hasDiff      bool
	workspace    string
}

type pathMatch struct {
	found         bool
	key           string
	contentLines  int
	fromWorkspace bool
}

var hunkHeaderPattern = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// DeterministicValidate checks candidate findings against pinned material
// without any model call. Findings that cannot be tied to the pinned paths,
// line ranges, and changed scope are preserved with an unverified status and
// an explicit limitation rather than dropped.
func DeterministicValidate(findings []review.Finding, material review.ReviewContext) ([]review.Finding, []string) {
	index := buildMaterialIndex(material)
	out := make([]review.Finding, len(findings))
	limitations := make([]string, 0)
	omitted := 0
	addLimitation := func(text string) {
		if len(limitations) >= maxValidatedLimitations {
			omitted++
			return
		}
		limitations = append(limitations, text)
	}
	for i := range findings {
		finding := findings[i]
		finding.Severity = review.Severity(strings.ToLower(strings.TrimSpace(string(finding.Severity))))
		finding.Description = strings.TrimSpace(finding.Description)
		finding.Evidence = strings.TrimSpace(finding.Evidence)
		finding.Impact = strings.TrimSpace(finding.Impact)
		finding.Remediation = strings.TrimSpace(finding.Remediation)
		finding.Recommendation = strings.TrimSpace(finding.Recommendation)
		finding.Location.Path = strings.TrimSpace(finding.Location.Path)
		confidence := review.Confidence(strings.ToLower(strings.TrimSpace(string(finding.Confidence))))
		issues := make([]string, 0, 4)
		switch {
		case confidence == "":
			confidence = review.ConfidenceUnknown
			issues = append(issues, "confidence is missing")
		case !confidence.Valid():
			confidence = review.ConfidenceUnknown
			issues = append(issues, "confidence is invalid")
		case confidence == review.ConfidenceUnknown:
			issues = append(issues, "confidence is unknown")
		}
		finding.Confidence = confidence
		if finding.Evidence == "" {
			issues = append(issues, "evidence is missing")
		}
		if finding.Impact == "" {
			issues = append(issues, "impact is missing")
		}
		if finding.EffectiveRemediation() == "" {
			issues = append(issues, "remediation is missing")
		}

		match := index.resolve(finding.Location.Path)
		if !match.found {
			issues = append(issues, "location path is absent from pinned material")
		} else {
			lineCount := match.contentLines
			if lineCount == 0 && (match.fromWorkspace || index.workspace != "") {
				if count, ok := index.workspaceLineCount(finding.Location.Path); ok {
					lineCount = count
				}
			}
			start := finding.Location.StartLine
			end := finding.Location.EndLine
			if end == 0 {
				end = start
			}
			if start > 0 && lineCount > 0 && (start > lineCount || end > lineCount) {
				issues = append(issues, "location line range is outside the pinned file")
			}
			if index.hasScope {
				scopeKey, ok := index.matchPath(finding.Location.Path, index.changedFiles)
				if !ok {
					issues = append(issues, "location path is outside the files changed in the pinned scope")
				} else {
					if index.hasDiff && start > 0 {
						lines := index.changedLines[scopeKey]
						if len(lines) > 0 && !rangeIntersectsLines(start, end, lines) {
							issues = append(issues, "location line is not in the changed lines of the pinned diff")
						}
					}
				}
			}
		}

		if len(issues) > 0 {
			finding.VerificationStatus = review.VerificationStatusUnverified
			location := finding.Location.String()
			if location == "" {
				location = "(missing location)"
			}
			addLimitation(fmt.Sprintf("Finding at %s remains unverified: %s.", location, strings.Join(issues, "; ")))
		} else {
			finding.VerificationStatus = review.VerificationStatusDeterministic
		}
		out[i] = finding
	}
	if omitted > 0 {
		limitations = append(limitations, fmt.Sprintf("%d additional unverified finding limitation(s) omitted.", omitted))
	}
	return out, limitations
}

// CandidateIndices returns the significant candidate indices that should be
// verified plus indices over the verifier candidate budget that must remain
// unverified.
func CandidateIndices(findings []review.Finding) (targets []int, overflow []int) {
	for i, finding := range findings {
		if !IsSignificant(finding) {
			continue
		}
		if len(targets) >= MaxVerificationCandidates {
			overflow = append(overflow, i)
			continue
		}
		targets = append(targets, i)
	}
	return targets, overflow
}

// CandidatesJSON renders selected candidates as bounded untrusted JSON for a
// verifier prompt.
func CandidatesJSON(findings []review.Finding, indices []int) (string, error) {
	type candidate struct {
		Index          int                       `json:"index"`
		CandidateID    string                    `json:"candidate_id"`
		Severity       review.Severity           `json:"severity"`
		Location       review.Location           `json:"location"`
		Description    string                    `json:"description"`
		Evidence       string                    `json:"evidence,omitempty"`
		Impact         string                    `json:"impact,omitempty"`
		Confidence     review.Confidence         `json:"confidence,omitempty"`
		Remediation    string                    `json:"remediation,omitempty"`
		Recommendation string                    `json:"recommendation,omitempty"`
		Status         review.VerificationStatus `json:"verification_status,omitempty"`
	}
	payload := make([]candidate, 0, len(indices))
	for _, idx := range indices {
		if idx < 0 || idx >= len(findings) {
			continue
		}
		finding := findings[idx]
		payload = append(payload, candidate{
			Index:          idx,
			CandidateID:    verifierCandidateID(idx),
			Severity:       finding.Severity,
			Location:       finding.Location,
			Description:    finding.Description,
			Evidence:       finding.Evidence,
			Impact:         finding.Impact,
			Confidence:     finding.Confidence,
			Remediation:    finding.Remediation,
			Recommendation: finding.Recommendation,
			Status:         finding.VerificationStatus,
		})
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// MergeVerification applies verifier decisions to target candidates. Missing,
// invalid, or unverified decisions preserve the candidate as unverified and
// are counted in unresolved so callers can attach an explicit limitation.
func verifierCandidateID(index int) string {
	return fmt.Sprintf("candidate-%d", index)
}

func MergeVerification(all []review.Finding, targets []int, outputs []review.Finding) ([]review.Finding, int, int) {
	updated := append([]review.Finding(nil), all...)
	matches := matchVerificationTargets(updated, targets, outputs)
	refuted := 0
	unresolved := 0
	for position, target := range targets {
		if target < 0 || target >= len(updated) {
			continue
		}
		candidate := updated[target]
		candidate.CandidateID = ""
		match := matches[position]
		if match < 0 || match >= len(outputs) {
			candidate.VerificationStatus = review.VerificationStatusUnverified
			updated[target] = candidate
			unresolved++
			continue
		}
		output := outputs[match]
		status := review.VerificationStatus(strings.ToLower(strings.TrimSpace(string(output.VerificationStatus))))
		switch status {
		case review.VerificationStatusRefuted:
			if strings.TrimSpace(output.Evidence) == "" {
				candidate.VerificationStatus = review.VerificationStatusUnverified
				updated[target] = candidate
				unresolved++
				continue
			}
			candidate.VerificationStatus = review.VerificationStatusRefuted
			updated[target] = candidate
			refuted++
		case review.VerificationStatusVerified:
			merged := mergeFinding(candidate, output)
			merged.CandidateID = ""
			merged.VerificationStatus = review.VerificationStatusVerified
			confidence := review.Confidence(strings.ToLower(strings.TrimSpace(string(output.Confidence))))
			if strings.TrimSpace(output.Evidence) == "" || !validVerifierConfidence(confidence) {
				merged.VerificationStatus = review.VerificationStatusUnverified
				unresolved++
			}
			updated[target] = merged
		case review.VerificationStatusUncertain:
			merged := mergeFinding(candidate, output)
			merged.CandidateID = ""
			merged.VerificationStatus = review.VerificationStatusUncertain
			updated[target] = merged
		default:
			merged := mergeFinding(candidate, output)
			merged.CandidateID = ""
			merged.VerificationStatus = review.VerificationStatusUnverified
			updated[target] = merged
			unresolved++
		}
	}
	return updated, refuted, unresolved
}

// FilterRefuted removes refuted candidates from a result while preserving
// order and all unresolved concerns.
func FilterRefuted(findings []review.Finding) []review.Finding {
	out := make([]review.Finding, 0, len(findings))
	for _, finding := range findings {
		if finding.VerificationStatus == review.VerificationStatusRefuted {
			continue
		}
		out = append(out, finding)
	}
	return out
}

// Deduplicate merges duplicate candidates from multiple specialist reviews,
// preserving the first-seen order and the richest available detail.
func Deduplicate(findings []review.Finding) []review.Finding {
	out := make([]review.Finding, 0, len(findings))
	for _, finding := range findings {
		duplicate := -1
		for i := range out {
			if sameFinding(out[i], finding) {
				duplicate = i
				break
			}
		}
		if duplicate < 0 {
			out = append(out, finding)
			continue
		}
		out[duplicate] = mergeFinding(out[duplicate], finding)
	}
	return out
}

func validVerifierConfidence(confidence review.Confidence) bool {
	switch confidence {
	case review.ConfidenceHigh, review.ConfidenceMedium, review.ConfidenceLow:
		return true
	default:
		return false
	}
}

func mergeFinding(base, extra review.Finding) review.Finding {
	out := base
	if severityRank(extra.Severity) > severityRank(out.Severity) {
		out.Severity = extra.Severity
	}
	if strings.TrimSpace(out.Location.Path) == "" && strings.TrimSpace(extra.Location.Path) != "" {
		out.Location = extra.Location
	}
	if len(strings.TrimSpace(extra.Description)) > len(strings.TrimSpace(out.Description)) {
		out.Description = extra.Description
	}
	out.Evidence = mergeText(out.Evidence, extra.Evidence)
	out.Impact = mergeText(out.Impact, extra.Impact)
	if confidenceRank(extra.Confidence) > confidenceRank(out.Confidence) {
		out.Confidence = extra.Confidence
	}
	if strings.TrimSpace(out.Remediation) == "" {
		out.Remediation = extra.Remediation
	} else if extra.Remediation != "" && !strings.Contains(out.Remediation, extra.Remediation) && len(extra.Remediation) > len(out.Remediation) {
		out.Remediation = extra.Remediation
	}
	if strings.TrimSpace(out.Recommendation) == "" {
		out.Recommendation = extra.Recommendation
	}
	if out.VerificationStatus == "" {
		out.VerificationStatus = extra.VerificationStatus
	}
	return out
}

func mergeText(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "", base == extra, strings.Contains(base, extra):
		return base
	case strings.Contains(extra, base):
		return extra
	default:
		return base + "; " + extra
	}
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

func confidenceRank(confidence review.Confidence) int {
	switch confidence {
	case review.ConfidenceHigh:
		return 4
	case review.ConfidenceMedium:
		return 3
	case review.ConfidenceLow:
		return 2
	case review.ConfidenceUnknown:
		return 1
	default:
		return 0
	}
}

func sameFinding(a, b review.Finding) bool {
	if !samePath(a.Location.Path, b.Location.Path) {
		return false
	}
	if !locationsOverlap(a.Location, b.Location) {
		return false
	}
	if tokenSimilarity(a.Description, b.Description) >= 0.6 {
		return true
	}
	return tokenSimilarity(a.Evidence, b.Evidence) >= 0.6 && tokenSimilarity(a.Description, b.Description) >= 0.3
}

func matchVerificationTargets(findings []review.Finding, targets []int, outputs []review.Finding) []int {
	matches := make([]int, len(targets))
	for i := range matches {
		matches[i] = -1
	}
	used := make([]bool, len(outputs))
	outputsByID := make(map[string][]int)
	for i, output := range outputs {
		id := strings.TrimSpace(output.CandidateID)
		if id == "" {
			continue
		}
		outputsByID[id] = append(outputsByID[id], i)
		// An explicit ID never falls back to heuristic identity matching.
		used[i] = true
	}
	for position, target := range targets {
		if id := verifierCandidateID(target); len(outputsByID[id]) == 1 {
			matches[position] = outputsByID[id][0]
		}
	}
	remainingTargets := make([]int, 0, len(targets))
	for position := range targets {
		if matches[position] < 0 {
			remainingTargets = append(remainingTargets, position)
		}
	}
	targetEdges := make(map[int][]int, len(remainingTargets))
	outputEdges := make(map[int][]int, len(remainingTargets))
	for _, position := range remainingTargets {
		target := targets[position]
		if target < 0 || target >= len(findings) {
			continue
		}
		for outputIndex, output := range outputs {
			if used[outputIndex] || strings.TrimSpace(output.CandidateID) != "" {
				continue
			}
			if !compatibleVerifierIdentity(findings[target], output) {
				continue
			}
			targetEdges[position] = append(targetEdges[position], outputIndex)
			outputEdges[outputIndex] = append(outputEdges[outputIndex], position)
		}
	}
	// Accept only unique mutual matches without positional or greedy guesses.
	for _, position := range remainingTargets {
		edges := targetEdges[position]
		if len(edges) != 1 {
			continue
		}
		outputIndex := edges[0]
		reverse := outputEdges[outputIndex]
		if len(reverse) == 1 && reverse[0] == position {
			matches[position] = outputIndex
			used[outputIndex] = true
		}
	}
	return matches
}

func compatibleVerifierIdentity(candidate, output review.Finding) bool {
	if !samePath(candidate.Location.Path, output.Location.Path) {
		return false
	}
	if !locationsOverlap(candidate.Location, output.Location) {
		return false
	}
	descriptionSimilarity := tokenSimilarity(candidate.Description, output.Description)
	if descriptionSimilarity >= 0.5 {
		return true
	}
	return descriptionSimilarity >= 0.3 && tokenSimilarity(candidate.Evidence, output.Evidence) >= 0.5
}

func exactLocation(a, b review.Location) bool {
	return samePath(a.Path, b.Path) && a.StartLine == b.StartLine && a.EndLine == b.EndLine
}

func locationsOverlap(a, b review.Location) bool {
	aStart, aEnd := lineRange(a)
	bStart, bEnd := lineRange(b)
	if aStart == 0 || bStart == 0 {
		return true
	}
	return aStart <= bEnd && bStart <= aEnd
}

func lineRange(location review.Location) (int, int) {
	start := location.StartLine
	end := location.EndLine
	if end == 0 {
		end = start
	}
	return start, end
}

func samePath(a, b string) bool {
	ca := cleanPath(a)
	cb := cleanPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if ca == cb {
		return true
	}
	return strings.HasSuffix(ca, "/"+cb) || strings.HasSuffix(cb, "/"+ca)
}

func tokenSimilarity(a, b string) float64 {
	ta := tokens(a)
	tb := tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	seen := make(map[string]bool, len(ta))
	for _, token := range ta {
		seen[token] = true
	}
	common := 0
	for _, token := range tb {
		if seen[token] {
			common++
			delete(seen, token)
		}
	}
	union := len(ta) + len(tb) - common
	if union == 0 {
		return 0
	}
	return float64(common) / float64(union)
}

func tokens(value string) []string {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if len(field) < 2 || seen[field] {
			continue
		}
		seen[field] = true
		out = append(out, field)
	}
	return out
}

func rangeIntersectsLines(start, end int, lines map[int]struct{}) bool {
	if end < start {
		end = start
	}
	// Iterate over the bounded changed-line map rather than over the
	// model-controlled line range so huge end_line values cannot hang or
	// overflow the review runner.
	for line := range lines {
		if line >= start && line <= end {
			return true
		}
	}
	return false
}

func cleanPath(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	value = strings.Trim(value, "`\"'")
	if value == "" {
		return ""
	}
	cleaned := path.Clean(value)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func buildMaterialIndex(material review.ReviewContext) materialIndex {
	index := materialIndex{
		knownPaths:   make(map[string]struct{}),
		contentLines: make(map[string]int),
		changedFiles: make(map[string]struct{}),
		changedLines: make(map[string]map[int]struct{}),
		workspace:    strings.TrimSpace(material.Workspace),
	}
	for _, block := range material.Text {
		label := strings.TrimSpace(block.Label)
		switch label {
		case "git:changed-files":
			index.hasScope = true
			for _, line := range strings.Split(block.Text, "\n") {
				for _, field := range strings.Fields(line) {
					cleaned := cleanPath(field)
					if cleaned == "" || strings.HasPrefix(cleaned, "(") {
						continue
					}
					index.changedFiles[cleaned] = struct{}{}
				}
			}
		case "git:diff":
			index.hasScope = true
			index.hasDiff = true
			index.parseDiff(block.Text)
		case "git:stat":
			// Stat lines are informational; changed-files and diff carry the
			// authoritative paths and line locations.
		default:
			if strings.HasPrefix(label, "git:") || label == "stdin" && strings.TrimSpace(block.Text) == "" {
				continue
			}
			cleaned := cleanPath(label)
			if cleaned == "" {
				continue
			}
			index.addKnownPath(cleaned)
			if count := countLines(block.Text); count > 0 {
				index.contentLines[cleaned] = count
			}
		}
	}
	return index
}

func (index *materialIndex) addKnownPath(cleaned string) {
	if _, exists := index.knownPaths[cleaned]; exists {
		return
	}
	index.knownPaths[cleaned] = struct{}{}
}

func (index *materialIndex) parseDiff(diff string) {
	currentPath := ""
	newLine := 0
	inHunk := false
	lines := strings.Split(diff, "\n")
	for _, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			fields := strings.Fields(line)
			currentPath = ""
			if len(fields) >= 4 {
				if candidate := trimDiffPrefix(fields[3]); candidate != "" {
					currentPath = cleanPath(candidate)
				}
			}
			if currentPath != "" {
				index.addKnownPath(currentPath)
				index.changedFiles[currentPath] = struct{}{}
			}
			inHunk = false
		case !inHunk && strings.HasPrefix(line, "+++ "):
			candidate := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if candidate == "/dev/null" {
				currentPath = ""
				inHunk = false
				continue
			}
			candidate = trimDiffPrefix(candidate)
			if cleaned := cleanPath(candidate); cleaned != "" {
				currentPath = cleaned
				index.addKnownPath(currentPath)
				index.changedFiles[currentPath] = struct{}{}
			}
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			if currentPath == "" {
				continue
			}
			match := hunkHeaderPattern.FindStringSubmatch(line)
			if len(match) < 2 {
				continue
			}
			start, err := strconv.Atoi(match[1])
			if err != nil {
				continue
			}
			if start < 1 {
				start = 1
			}
			newLine = start
			inHunk = true
		case inHunk && currentPath != "":
			if line == "" {
				continue
			}
			switch line[0] {
			case '+':
				if _, ok := index.changedLines[currentPath]; !ok {
					index.changedLines[currentPath] = make(map[int]struct{})
				}
				index.changedLines[currentPath][newLine] = struct{}{}
				newLine++
			case ' ':
				newLine++
			case '-', '\\':
				// Deleted lines and no-newline markers do not advance the new
				// file line counter.
			default:
				inHunk = false
			}
		}
	}
}

func trimDiffPrefix(value string) string {
	value = strings.TrimSpace(value)
	if cut := strings.IndexByte(value, '\t'); cut >= 0 {
		value = value[:cut]
	}
	value = strings.Trim(value, "\"")
	if strings.HasPrefix(value, "a/") || strings.HasPrefix(value, "b/") {
		return value[2:]
	}
	return value
}

func countLines(value string) int {
	if value == "" {
		return 0
	}
	trimmed := strings.TrimSuffix(value, "\n")
	if trimmed == "" {
		return 1
	}
	return strings.Count(trimmed, "\n") + 1
}

func (index *materialIndex) resolve(value string) pathMatch {
	cleaned := cleanPath(value)
	if cleaned == "" {
		return pathMatch{}
	}
	if key, ok := index.matchPath(cleaned, index.knownPaths); ok {
		return pathMatch{found: true, key: key, contentLines: index.contentLines[key]}
	}
	if index.workspace != "" {
		if key, ok := index.matchWorkspace(cleaned); ok {
			return pathMatch{found: true, key: key, fromWorkspace: true}
		}
	}
	return pathMatch{}
}

func (index *materialIndex) matchPath(value string, set map[string]struct{}) (string, bool) {
	cleaned := cleanPath(value)
	if cleaned == "" {
		return "", false
	}
	if _, ok := set[cleaned]; ok {
		return cleaned, true
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if samePath(key, cleaned) {
			return key, true
		}
	}
	return "", false
}

func (index *materialIndex) matchWorkspace(value string) (string, bool) {
	_, relative, ok := index.workspaceFile(value)
	if !ok {
		return "", false
	}
	return relative, true
}

func safeRelative(relative string) bool {
	if relative == "" || strings.ContainsRune(relative, '\x00') || strings.HasPrefix(relative, "/") {
		return false
	}
	cleaned := path.Clean(relative)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	return true
}

func (index *materialIndex) workspaceLineCount(value string) (int, bool) {
	info, relative, ok := index.workspaceFile(value)
	if !ok || info.Size() > maxReadFileBytes {
		return 0, false
	}
	root, err := os.OpenRoot(index.workspace)
	if err != nil {
		return 0, false
	}
	defer root.Close()
	file, err := root.Open(filepath.FromSlash(relative))
	if err != nil {
		return 0, false
	}
	defer file.Close()
	fileInfo, err := file.Stat()
	if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Size() > maxReadFileBytes {
		return 0, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxReadFileBytes+1))
	if err != nil || len(data) > maxReadFileBytes {
		return 0, false
	}
	return countLines(string(data)), true
}

func (index *materialIndex) workspaceFile(value string) (os.FileInfo, string, bool) {
	cleaned := cleanPath(value)
	if cleaned == "" {
		return nil, "", false
	}
	workspace := filepath.Clean(index.workspace)
	var relative string
	if filepath.IsAbs(filepath.FromSlash(cleaned)) {
		rel, err := filepath.Rel(workspace, filepath.FromSlash(cleaned))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, "", false
		}
		relative = filepath.ToSlash(rel)
	} else {
		relative = cleaned
	}
	if !safeRelative(relative) {
		return nil, "", false
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, "", false
	}
	defer root.Close()
	info, err := root.Lstat(filepath.FromSlash(relative))
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, "", false
	}
	return info, relative, true
}
