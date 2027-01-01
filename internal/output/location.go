package output

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// ValidateLocations checks every finding location against the material that
// was actually collected for the review. For Git targets, current finding
// paths must belong to the pinned changed-file scope and line ranges must fit
// the collected diff hunks (new-file ranges for changed files and old-file
// ranges for deleted files). Previous-review findings are validated separately
// against the previous review context text rather than the current diff scope.
func ValidateLocations(result review.ExecutionResult, material review.ReviewContext) error {
	result.PreviousFindings = slices.Clone(result.PreviousFindings)
	return NormalizeAndValidateLocations(&result, material)
}

// NormalizeAndValidateLocations also restores the original range when a
// previous finding cites an expanded range in the current diff.
func NormalizeAndValidateLocations(result *review.ExecutionResult, material review.ReviewContext) error {
	scope := buildLocationScope(material)
	for i, finding := range result.Findings {
		if err := validateFindingLocation(finding, scope); err != nil {
			return malformed("findings[%d]: %v", i, err)
		}
	}
	previousScope, hasPrevious := buildPreviousScope(material)
	for i, finding := range result.PreviousFindings {
		if !hasPrevious {
			return malformed("previous_findings[%d]: previous review context is unavailable", i)
		}
		if err := validatePreviousFindingLocation(finding, previousScope); err != nil {
			original, ok := originalExpandedRange(finding.Location, previousScope, scope)
			if !ok {
				return malformed("previous_findings[%d]: %v", i, err)
			}
			result.PreviousFindings[i].Location = original
		}
	}
	return nil
}

type lineHunk struct {
	start int
	count int
}

func (h lineHunk) end() int {
	if h.count <= 1 {
		return h.start
	}
	return h.start + h.count - 1
}

type materialFile struct {
	path     string
	lines    int
	hunks    []lineHunk
	oldHunks []lineHunk
	deleted  bool
	hasDiff  bool
}

type locationScope struct {
	git             bool
	hasChangedFiles bool
	allowed         map[string]bool
	files           map[string]materialFile
	order           []string
}

func buildLocationScope(material review.ReviewContext) locationScope {
	scope := locationScope{
		files:   make(map[string]materialFile),
		allowed: make(map[string]bool),
	}
	for _, block := range material.Text {
		if strings.HasPrefix(block.Label, "git:") {
			scope.git = true
		}
	}
	if material.Git != nil {
		scope.git = true
	}

	if scope.git {
		for _, block := range material.Text {
			if block.Label != "git:changed-files" {
				continue
			}
			scope.hasChangedFiles = true
			for _, line := range strings.Split(block.Text, "\n") {
				value := strings.TrimSpace(line)
				if value == "" || value == "(no reviewable changes)" {
					continue
				}
				if normalized, ok := normalizeReviewPath(value); ok {
					scope.allowed[normalized] = true
					scope.add(normalized, materialFile{path: normalized})
				}
			}
		}
		for _, block := range material.Text {
			if block.Label == "git:diff" || (material.Git != nil && block.Label == "diff") {
				parseUnifiedDiff(&scope, block.Text)
			}
		}
		for _, unit := range material.Units {
			if unit.SourceLabel == "git:diff" || strings.HasPrefix(unit.Label, "git:diff") {
				parseUnifiedDiff(&scope, unit.Text)
			}
		}
	} else {
		for _, block := range material.Text {
			if strings.HasPrefix(block.Label, "git:") || strings.HasPrefix(block.Label, "pr:") {
				continue
			}
			scope.add(block.Label, materialFile{path: block.Label, lines: lineCount(block.Text)})
		}
	}
	for _, attachment := range material.Attachments {
		if strings.TrimSpace(attachment.Name) != "" {
			scope.add(attachment.Name, materialFile{path: attachment.Name})
		}
		if strings.TrimSpace(attachment.Path) != "" {
			scope.add(attachment.Path, materialFile{path: attachment.Path})
		}
	}
	sort.Strings(scope.order)
	return scope
}

func (s *locationScope) add(rawPath string, file materialFile) {
	normalized, ok := normalizeReviewPath(rawPath)
	if !ok {
		return
	}
	file.path = normalized
	existing, found := s.files[normalized]
	if !found {
		s.files[normalized] = file
		s.order = append(s.order, normalized)
		return
	}
	if file.lines > existing.lines {
		existing.lines = file.lines
	}
	if file.hasDiff {
		existing.hasDiff = true
		existing.deleted = existing.deleted || file.deleted
		existing.hunks = append(existing.hunks, file.hunks...)
		existing.oldHunks = append(existing.oldHunks, file.oldHunks...)
	}
	s.files[normalized] = existing
}

var diffHunkPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

func parseUnifiedDiff(scope *locationScope, diff string) {
	current := ""
	pendingOldPath := ""
	deleted := false
	inHunk := false
	oldRemaining, newRemaining := 0, 0

	pathAllowed := func(candidate string) bool {
		if candidate == "" {
			return false
		}
		normalized, ok := normalizeReviewPath(candidate)
		if !ok {
			return false
		}
		if scope.hasChangedFiles && !scope.allowed[normalized] {
			return false
		}
		return true
	}
	ensureCurrent := func(candidate string, isDeleted bool) {
		current = ""
		deleted = isDeleted
		if !pathAllowed(candidate) {
			return
		}
		normalized, _ := normalizeReviewPath(candidate)
		current = normalized
		file, ok := scope.files[normalized]
		if !ok {
			file = materialFile{path: normalized}
			scope.files[normalized] = file
			scope.order = append(scope.order, normalized)
		}
		file.hasDiff = true
		file.deleted = file.deleted || isDeleted
		scope.files[normalized] = file
	}

	for _, raw := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if inHunk {
			if strings.HasPrefix(line, `\`) {
				continue
			}
			recognized := true
			switch {
			case strings.HasPrefix(line, "+"):
				newRemaining--
			case strings.HasPrefix(line, "-"):
				oldRemaining--
			case strings.HasPrefix(line, " "), line == "":
				oldRemaining--
				newRemaining--
			default:
				recognized = false
			}
			if recognized {
				if oldRemaining < 0 {
					oldRemaining = 0
				}
				if newRemaining < 0 {
					newRemaining = 0
				}
				if oldRemaining == 0 && newRemaining == 0 {
					inHunk = false
				}
				continue
			}
			inHunk = false
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			current = ""
			pendingOldPath = ""
			deleted = false
		case strings.HasPrefix(line, "--- "):
			if decoded, ok := decodeDiffPath(strings.TrimPrefix(line, "--- ")); ok && decoded != "/dev/null" {
				pendingOldPath = decoded
			} else {
				pendingOldPath = ""
			}
		case strings.HasPrefix(line, "+++ "):
			decoded, ok := decodeDiffPath(strings.TrimPrefix(line, "+++ "))
			if !ok {
				current = ""
				continue
			}
			if decoded == "/dev/null" {
				ensureCurrent(pendingOldPath, true)
			} else {
				ensureCurrent(decoded, false)
			}
		case strings.HasPrefix(line, "@@"):
			oldStart, oldCount, newStart, newCount, ok := parseHunkHeader(line)
			if !ok {
				continue
			}
			if current != "" {
				file := scope.files[current]
				file.hasDiff = true
				if deleted {
					file.deleted = true
				}
				file.hunks = append(file.hunks, lineHunk{start: newStart, count: newCount})
				file.oldHunks = append(file.oldHunks, lineHunk{start: oldStart, count: oldCount})
				scope.files[current] = file
			}
			oldRemaining, newRemaining = oldCount, newCount
			inHunk = oldRemaining > 0 || newRemaining > 0
		}
	}
}

func parseHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	match := diffHunkPattern.FindStringSubmatch(line)
	if match == nil {
		return 0, 0, 0, 0, false
	}
	parse := func(value string, fallback int) int {
		if value == "" {
			return fallback
		}
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return fallback
		}
		return parsed
	}
	oldStart, _ = strconv.Atoi(match[1])
	oldCount = parse(match[2], 1)
	newStart, _ = strconv.Atoi(match[3])
	newCount = parse(match[4], 1)
	return oldStart, oldCount, newStart, newCount, true
}

func decodeDiffPath(raw string) (string, bool) {
	decoded, ok := unquoteGitPath(raw)
	if !ok {
		return "", false
	}
	if decoded == "/dev/null" {
		return decoded, true
	}
	if strings.HasPrefix(decoded, "a/") || strings.HasPrefix(decoded, "b/") {
		decoded = decoded[2:]
	}
	if decoded == "" {
		return "", false
	}
	return decoded, true
}

// unquoteGitPath decodes Git's C-style quoted diff header paths and trims the
// trailing tab Git emits after unquoted header paths containing spaces.
func unquoteGitPath(raw string) (string, bool) {
	value := strings.TrimSuffix(raw, "\r")
	if value == "" {
		return "", false
	}
	if value[0] != '"' {
		return strings.TrimRight(value, "\t"), true
	}
	var out strings.Builder
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c == '"' {
			if strings.TrimSpace(value[i+1:]) != "" {
				return "", false
			}
			return out.String(), true
		}
		if c != '\\' {
			out.WriteByte(c)
			continue
		}
		i++
		if i >= len(value) {
			return "", false
		}
		switch escaped := value[i]; escaped {
		case 'a':
			out.WriteByte('\a')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		case '\\', '"':
			out.WriteByte(escaped)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			octal := string(escaped)
			for len(octal) < 3 && i+1 < len(value) && value[i+1] >= '0' && value[i+1] <= '7' {
				i++
				octal += string(value[i])
			}
			parsed, err := strconv.ParseUint(octal, 8, 8)
			if err != nil {
				return "", false
			}
			out.WriteByte(byte(parsed))
		default:
			return "", false
		}
	}
	return "", false
}

func lineCount(text string) int {
	if text == "" {
		return 0
	}
	lines := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lines++
	}
	if lines == 0 {
		return 1
	}
	return lines
}

func validateFindingLocation(finding review.Finding, scope locationScope) error {
	target, ok := normalizeReviewPath(finding.Location.Path)
	if !ok {
		return fmt.Errorf("location.path %q is not a valid material path", finding.Location.Path)
	}
	if finding.Location.StartLine == 0 && finding.Location.EndLine > 0 {
		return fmt.Errorf("location %s has end_line without start_line", finding.Location.String())
	}
	if len(scope.files) == 0 {
		return fmt.Errorf("location %s cannot be verified: no file material was collected", finding.Location.String())
	}
	var matches []materialFile
	if scope.git && scope.hasChangedFiles {
		if !scope.allowed[target] {
			return fmt.Errorf("location.path %q is not present in the pinned changed-file scope", finding.Location.Path)
		}
		if exact, found := scope.files[target]; found {
			matches = append(matches, exact)
		}
	} else if exact, found := scope.files[target]; found {
		matches = append(matches, exact)
	} else {
		for _, key := range scope.order {
			if pathMatches(key, target) {
				matches = append(matches, scope.files[key])
			}
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("location.path %q is not present in the reviewed material or pinned scope", finding.Location.Path)
	}
	var firstErr error
	for _, file := range matches {
		if err := validateLinesInFile(finding.Location, file); err == nil {
			return nil
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func validateLinesInFile(location review.Location, file materialFile) error {
	if location.StartLine <= 0 {
		return nil
	}
	start := location.StartLine
	end := location.EndLine
	if end == 0 {
		end = start
	}
	if file.lines > 0 {
		if start > file.lines || end > file.lines {
			return fmt.Errorf("location %s exceeds the %d lines available for %q", location.String(), file.lines, file.path)
		}
		return nil
	}
	if file.hasDiff {
		if len(file.hunks) > 0 && containsLines(file.hunks, start, end) {
			return nil
		}
		if file.deleted && len(file.oldHunks) > 0 && containsLines(file.oldHunks, start, end) {
			return nil
		}
		if len(file.hunks) == 0 && len(file.oldHunks) > 0 && containsLines(file.oldHunks, start, end) {
			return nil
		}
		if len(file.hunks) == 0 && len(file.oldHunks) == 0 {
			return fmt.Errorf("location %s lines cannot be verified from the collected diff for %q", location.String(), file.path)
		}
		return fmt.Errorf("location %s is outside the collected diff hunks for %q", location.String(), file.path)
	}
	return fmt.Errorf("location %s lines cannot be verified from the collected material for %q", location.String(), file.path)
}

func containsLines(hunks []lineHunk, start, end int) bool {
	for _, hunk := range hunks {
		if start >= hunk.start && end <= hunk.end() {
			return true
		}
		// A pure deletion hunk has no lines on this side; allow the reported
		// deletion position itself without inventing a range.
		if hunk.count == 0 && start == hunk.start && end == hunk.start {
			return true
		}
	}
	return false
}

func normalizeReviewPath(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" || strings.ContainsRune(value, 0) {
		return "", false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	value = strings.ReplaceAll(value, `\`, "/")
	value = path.Clean(value)
	if value == "." || value == "/" {
		return "", false
	}
	return value, true
}

// pathMatches allows a finding to cite a shorter relative suffix of a
// collected material path (for example widget.go for an absolute collected
// path), but never a longer path with an invented directory prefix.
func pathMatches(collected, finding string) bool {
	if collected == finding {
		return true
	}
	if strings.HasPrefix(finding, "/") || len(collected) <= len(finding) {
		return false
	}
	return strings.HasSuffix(collected, "/"+finding)
}

type previousScope struct {
	paths  map[string]bool
	ranges map[string][]lineHunk
}

var (
	previousCanonicalBullet = regexp.MustCompile("(?m)^\\s*-\\s*\\*\\*\\[[A-Za-z]+\\]\\*\\*\\s+`([^`\n]+)`")
	previousBacktick        = regexp.MustCompile("`([^`\n]+)`")
	previousLocationSuffix  = regexp.MustCompile(`^(.*):([0-9]+)(?:-([0-9]+))?$`)
	previousJSONPath        = regexp.MustCompile(`"path"[ \t]*:[ \t]*("(?:[^"\\]|\\.)*")`)
)

func (s *previousScope) addLocation(raw string, start, end int) {
	value := strings.TrimSpace(raw)
	if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		} else {
			value = strings.Trim(value, `"`)
		}
	}
	normalized, ok := normalizeReviewPath(value)
	if !ok {
		return
	}
	s.paths[normalized] = true
	if start > 0 {
		if end < start {
			end = start
		}
		s.ranges[normalized] = append(s.ranges[normalized], lineHunk{start: start, count: end - start + 1})
	}
}

func (s *previousScope) addBacktickLocation(token string) {
	value := strings.TrimSpace(token)
	if value == "" {
		return
	}
	if match := previousLocationSuffix.FindStringSubmatch(value); match != nil && match[1] != "" {
		start, startErr := strconv.Atoi(match[2])
		if startErr != nil {
			return
		}
		end := start
		if match[3] != "" {
			if parsed, err := strconv.Atoi(match[3]); err == nil && parsed >= start {
				end = parsed
			}
		}
		s.addLocation(match[1], start, end)
		return
	}
	if looksLikePath(value) {
		s.addLocation(value, 0, 0)
	}
}

func buildPreviousScope(material review.ReviewContext) (previousScope, bool) {
	scope := previousScope{paths: make(map[string]bool), ranges: make(map[string][]lineHunk)}
	found := false
	for _, block := range material.Text {
		if block.Label != "pr:previous-review" {
			continue
		}
		found = true
		text := block.Text
		// Canonical Markdown locations are wrapped in backticks and may contain
		// spaces, Unicode, or quotes in the full path before the line suffix.
		for _, match := range previousCanonicalBullet.FindAllStringSubmatch(text, -1) {
			scope.addBacktickLocation(match[1])
		}
		for _, match := range previousBacktick.FindAllStringSubmatch(text, -1) {
			scope.addBacktickLocation(match[1])
		}
		for _, match := range previousJSONPath.FindAllStringSubmatch(text, -1) {
			var decoded string
			if err := json.Unmarshal([]byte(match[1]), &decoded); err != nil {
				continue
			}
			scope.addLocation(decoded, 0, 0)
		}
	}
	return scope, found
}

func looksLikePath(value string) bool {
	return strings.Contains(value, "/") || strings.Contains(value, ".")
}

func validatePreviousFindingLocation(finding review.PreviousFinding, scope previousScope) error {
	target, ok := normalizeReviewPath(finding.Location.Path)
	if !ok {
		return fmt.Errorf("location.path %q is not a valid previous-review path", finding.Location.Path)
	}
	if finding.Location.StartLine == 0 && finding.Location.EndLine > 0 {
		return fmt.Errorf("location %s has end_line without start_line", finding.Location.String())
	}
	var candidates []string
	if scope.paths[target] {
		candidates = append(candidates, target)
	} else {
		for candidate := range scope.paths {
			if pathMatches(candidate, target) {
				candidates = append(candidates, candidate)
			}
		}
		sort.Strings(candidates)
	}
	if len(candidates) == 0 {
		return fmt.Errorf("location.path %q is not anchored to the previous review context", finding.Location.Path)
	}
	if finding.Location.StartLine <= 0 {
		return nil
	}
	start := finding.Location.StartLine
	end := finding.Location.EndLine
	if end == 0 {
		end = start
	}
	var firstErr error
	for _, matched := range candidates {
		ranges := scope.ranges[matched]
		if len(ranges) == 0 || containsLines(ranges, start, end) {
			return nil
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("location %s is outside the previous-review context ranges for %q", finding.Location.String(), matched)
		}
	}
	return firstErr
}

// A reviewer may cite the updated text when reporting a previous finding.
// Require an unambiguous original anchor and matching growth in the same
// diff hunk. A current diff location alone cannot identify a prior finding.
func originalExpandedRange(loc review.Location, previous previousScope, current locationScope) (review.Location, bool) {
	file := current.files[loc.Path]
	if loc.StartLine <= 0 || file.deleted || !file.hasDiff {
		return loc, false
	}
	end := 0
	for _, anchor := range previous.ranges[loc.Path] {
		if anchor.start != loc.StartLine {
			continue
		}
		if end != 0 && end != anchor.end() {
			return loc, false
		}
		end = anchor.end()
	}
	if end == 0 || loc.EndLine <= end {
		return loc, false
	}
	for i, updated := range file.hunks {
		old := file.oldHunks[i]
		if old.count > 0 && old.start == updated.start && loc.StartLine >= old.start && end <= old.end() &&
			loc.EndLine <= updated.end() && loc.EndLine-end == updated.count-old.count {
			loc.EndLine = end
			return loc, true
		}
	}
	return loc, false
}
