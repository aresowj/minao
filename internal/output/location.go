package output

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// ValidateLocations checks every finding location against the material that
// was actually collected for the review. For Git targets, paths must be in the
// pinned changed-file scope and line ranges must be verifiable from the
// collected diff hunks. For non-Git material, paths must match a collected
// text block or attachment and line ranges must fit the collected file.
func ValidateLocations(result review.ExecutionResult, material review.ReviewContext) error {
	if len(result.Findings) == 0 {
		return nil
	}
	scope := buildLocationScope(material)
	for i, finding := range result.Findings {
		if err := validateFindingLocation(finding, scope); err != nil {
			return malformed("findings[%d]: %v", i, err)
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
	path    string
	lines   int
	hunks   []lineHunk
	hasDiff bool
}

type locationScope struct {
	git   bool
	files map[string]materialFile
	order []string
}

func buildLocationScope(material review.ReviewContext) locationScope {
	scope := locationScope{files: make(map[string]materialFile)}
	for _, block := range material.Text {
		if block.Label == "git:changed-files" || block.Label == "git:diff" || block.Label == "git:stat" ||
			strings.HasPrefix(block.Label, "git:") || block.Label == "pr:title" || block.Label == "pr:previous-review" {
			scope.git = scope.git || block.Label != "pr:title" && block.Label != "pr:previous-review"
		}
	}
	if material.Git != nil {
		scope.git = true
	}

	var changedFiles []string
	if scope.git {
		for _, block := range material.Text {
			if block.Label == "git:changed-files" {
				for _, line := range strings.Split(block.Text, "\n") {
					value := strings.TrimSpace(line)
					if value == "" || value == "(no reviewable changes)" {
						continue
					}
					changedFiles = append(changedFiles, value)
				}
			}
		}
		for _, value := range changedFiles {
			scope.add(value, materialFile{path: value})
		}
		for _, block := range material.Text {
			if block.Label == "git:diff" || (material.Git != nil && block.Label == "diff") {
				parseUnifiedDiff(&scope, block.Text)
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
		existing.hunks = append(existing.hunks, file.hunks...)
	}
	s.files[normalized] = existing
}

var diffHunkPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

func parseUnifiedDiff(scope *locationScope, diff string) {
	current := ""
	ensureCurrent := func() {
		if current == "" {
			return
		}
		file, ok := scope.files[current]
		if !ok {
			file = materialFile{path: current}
			scope.files[current] = file
			scope.order = append(scope.order, current)
		}
		file.hasDiff = true
		scope.files[current] = file
	}
	for _, raw := range strings.Split(diff, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		switch {
		case strings.HasPrefix(line, "+++ "):
			value := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if value == "/dev/null" {
				current = ""
				continue
			}
			value = strings.Trim(value, `"`)
			value = strings.TrimPrefix(value, "b/")
			current = value
			ensureCurrent()
		case strings.HasPrefix(line, "--- "):
			continue
		case strings.HasPrefix(line, "@@"):
			if current == "" {
				continue
			}
			match := diffHunkPattern.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			start, err := strconv.Atoi(match[3])
			if err != nil {
				continue
			}
			count := 1
			if match[4] != "" {
				if parsed, parseErr := strconv.Atoi(match[4]); parseErr == nil {
					count = parsed
				}
			}
			file, ok := scope.files[current]
			if !ok {
				file = materialFile{path: current}
				scope.files[current] = file
				scope.order = append(scope.order, current)
			}
			file.hasDiff = true
			file.hunks = append(file.hunks, lineHunk{start: start, count: count})
			scope.files[current] = file
		}
	}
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
	if exact, found := scope.files[target]; found {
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
		if len(file.hunks) == 0 {
			return fmt.Errorf("location %s lines cannot be verified from the collected diff for %q", location.String(), file.path)
		}
		for _, hunk := range file.hunks {
			if start >= hunk.start && end <= hunk.end() {
				return nil
			}
			// A pure deletion hunk has no new-file lines; allow the reported
			// deletion position itself without inventing a range.
			if hunk.count == 0 && start == hunk.start && end == hunk.start {
				return nil
			}
		}
		return fmt.Errorf("location %s is outside the collected diff hunks for %q", location.String(), file.path)
	}
	return fmt.Errorf("location %s lines cannot be verified from the collected material for %q", location.String(), file.path)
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
