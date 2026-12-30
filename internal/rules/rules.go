// Package rules implements trusted, declarative path-specific review rules.
// Rules are configuration data only: they validate bounded repository-relative
// glob patterns and operator-authored review instructions. They never declare
// commands, code, endpoints, permissions, or other executable policy, and
// changed target paths are matched as untrusted data.
package rules

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxRulesPerList bounds rules declared in one trusted config document.
	MaxRulesPerList = 32
	// MaxEffectiveRules bounds the combined trusted rule list across layers.
	MaxEffectiveRules = 64
	// MaxPatternsPerRule bounds both include and exclude path pattern lists.
	MaxPatternsPerRule = 16
	// MaxPatternBytes bounds one repository-relative path pattern.
	MaxPatternBytes = 256
	// MaxRuleIDBytes bounds a rule identifier.
	MaxRuleIDBytes = 64
	// MaxInstructionsRunes bounds one rule's trusted review instructions.
	MaxInstructionsRunes = 4096
)

// Rule is one trusted path-scoped review rule. Paths are repository-relative
// glob patterns using "/" separators, "*" (one segment), "?" (one non-slash
// character), and "**" (a complete segment matching zero or more segments).
// ExcludePaths narrows Paths for the same rule.
type Rule struct {
	ID           string   `json:"id"`
	Paths        []string `json:"paths"`
	ExcludePaths []string `json:"excludePaths,omitempty"`
	Instructions string   `json:"instructions"`
}

// Change is one changed path entry supplied as untrusted target metadata.
// For renames (and any Git-reported copy entry), OldPath carries the source
// path. Deletions carry the deleted path in Path.
type Change struct {
	Status  string
	Path    string
	OldPath string
}

func cloneRule(rule Rule) Rule {
	return Rule{
		ID:           rule.ID,
		Paths:        append([]string(nil), rule.Paths...),
		ExcludePaths: append([]string(nil), rule.ExcludePaths...),
		Instructions: rule.Instructions,
	}
}

// Clone returns a defensive copy of a rule list.
func Clone(list []Rule) []Rule {
	if list == nil {
		return nil
	}
	out := make([]Rule, len(list))
	for i, rule := range list {
		out[i] = cloneRule(rule)
	}
	return out
}

// ValidateList verifies a rule list strictly: bounded size, unique IDs, and
// every rule valid. It returns nil for an empty list.
func ValidateList(list []Rule) error {
	return validateRuleList(list, MaxRulesPerList, "pathRules")
}

// ValidateEffective verifies an already-combined effective rule list, such as
// merged trusted config layers or the matched rules passed to prompt
// composition. It allows up to MaxEffectiveRules (64) rules while still
// enforcing valid rules and unique ids.
func ValidateEffective(list []Rule) error {
	return validateRuleList(list, MaxEffectiveRules, "effective pathRules")
}

func validateRuleList(list []Rule, limit int, label string) error {
	if len(list) > limit {
		return fmt.Errorf("%s must contain at most %d rules", label, limit)
	}
	seen := make(map[string]int, len(list))
	for i, rule := range list {
		if err := Validate(rule); err != nil {
			return fmt.Errorf("%s[%d]: %w", label, i, err)
		}
		if prior, exists := seen[rule.ID]; exists {
			return fmt.Errorf("%s[%d]: duplicate rule id %q (also %s[%d])", label, i, rule.ID, label, prior)
		}
		seen[rule.ID] = i
	}
	return nil
}

// Validate verifies one rule's identifier, patterns, and instructions.
func Validate(rule Rule) error {
	if err := validateRuleID(rule.ID); err != nil {
		return err
	}
	if len(rule.Paths) == 0 {
		return fmt.Errorf("rule %q: paths must contain at least one pattern", rule.ID)
	}
	if len(rule.Paths) > MaxPatternsPerRule {
		return fmt.Errorf("rule %q: paths must contain at most %d patterns", rule.ID, MaxPatternsPerRule)
	}
	if err := validatePatternList("paths", rule.Paths); err != nil {
		return fmt.Errorf("rule %q: %w", rule.ID, err)
	}
	if len(rule.ExcludePaths) > MaxPatternsPerRule {
		return fmt.Errorf("rule %q: excludePaths must contain at most %d patterns", rule.ID, MaxPatternsPerRule)
	}
	if err := validatePatternList("excludePaths", rule.ExcludePaths); err != nil {
		return fmt.Errorf("rule %q: %w", rule.ID, err)
	}
	if err := validateInstructions(rule.ID, rule.Instructions); err != nil {
		return err
	}
	return nil
}

func validateRuleID(id string) error {
	if id == "" {
		return errors.New("rule id is required")
	}
	if len(id) > MaxRuleIDBytes {
		return fmt.Errorf("rule id must be at most %d bytes", MaxRuleIDBytes)
	}
	if id[0] < 'a' || id[0] > 'z' {
		return fmt.Errorf("rule id %q must start with a lowercase letter", id)
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return fmt.Errorf("rule id %q may contain only lowercase letters, digits, '.', '_', and '-'", id)
	}
	return nil
}

func validatePatternList(field string, patterns []string) error {
	seen := make(map[string]int, len(patterns))
	for i, pattern := range patterns {
		if err := ValidatePattern(pattern); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		if prior, exists := seen[pattern]; exists {
			return fmt.Errorf("%s[%d]: duplicate pattern %q (also %s[%d])", field, i, pattern, field, prior)
		}
		seen[pattern] = i
	}
	return nil
}

// ValidatePattern verifies one bounded repository-relative path glob.
func ValidatePattern(pattern string) error {
	if pattern == "" {
		return errors.New("path pattern must not be empty")
	}
	if len(pattern) > MaxPatternBytes {
		return fmt.Errorf("path pattern must be at most %d bytes", MaxPatternBytes)
	}
	if !utf8.ValidString(pattern) {
		return errors.New("path pattern must be valid UTF-8")
	}
	if strings.ContainsAny(pattern, "\\\x00") {
		return errors.New("path pattern must not contain backslashes or NUL")
	}
	for _, r := range pattern {
		if r < 0x20 || r == 0x7f {
			return errors.New("path pattern must not contain control characters")
		}
		if r == '[' || r == ']' || r == '{' || r == '}' {
			return errors.New("path pattern supports only '*', '?', and '**' wildcards")
		}
	}
	if strings.HasPrefix(pattern, "/") || strings.HasSuffix(pattern, "/") {
		return errors.New("path pattern must be repository-relative without leading or trailing '/'")
	}
	if strings.Contains(pattern, "//") {
		return errors.New("path pattern must not contain empty segments")
	}
	for _, segment := range strings.Split(pattern, "/") {
		if segment == "." || segment == ".." {
			return errors.New("path pattern must not contain '.' or '..' segments")
		}
		if strings.Contains(segment, "**") && segment != "**" {
			return errors.New("path pattern '**' must be a complete path segment")
		}
	}
	return nil
}

func validateInstructions(id, instructions string) error {
	if strings.TrimSpace(instructions) == "" {
		return fmt.Errorf("rule %q: instructions must not be empty", id)
	}
	if !utf8.ValidString(instructions) {
		return fmt.Errorf("rule %q: instructions must be valid UTF-8", id)
	}
	if utf8.RuneCountInString(instructions) > MaxInstructionsRunes {
		return fmt.Errorf("rule %q: instructions must be at most %d characters", id, MaxInstructionsRunes)
	}
	for _, r := range instructions {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return fmt.Errorf("rule %q: instructions contain control characters", id)
		}
	}
	return nil
}

type compiledPattern struct {
	segments []string
}

type compiledRule struct {
	include []compiledPattern
	exclude []compiledPattern
}

type compiledChange struct {
	path       []string
	oldPath    []string
	hasPath    bool
	hasOldPath bool
}

func compileRule(rule Rule) (compiledRule, bool) {
	if err := Validate(rule); err != nil {
		return compiledRule{}, false
	}
	compile := func(patterns []string) []compiledPattern {
		out := make([]compiledPattern, len(patterns))
		for i, pattern := range patterns {
			out[i] = compiledPattern{segments: strings.Split(pattern, "/")}
		}
		return out
	}
	return compiledRule{
		include: compile(rule.Paths),
		exclude: compile(rule.ExcludePaths),
	}, true
}

func compileChange(change Change) compiledChange {
	var out compiledChange
	if segments, ok := splitMatchPath(change.Path); ok {
		out.path = segments
		out.hasPath = true
	}
	if change.OldPath != "" && change.OldPath != change.Path {
		if segments, ok := splitMatchPath(change.OldPath); ok {
			out.oldPath = segments
			out.hasOldPath = true
		}
	}
	return out
}

func splitMatchPath(path string) ([]string, bool) {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return nil, false
	}
	return strings.Split(path, "/"), true
}

func (r compiledRule) matchesPath(path []string) bool {
	included := false
	for _, pattern := range r.include {
		if matchSegments(pattern.segments, path) {
			included = true
			break
		}
	}
	if !included {
		return false
	}
	for _, pattern := range r.exclude {
		if matchSegments(pattern.segments, path) {
			return false
		}
	}
	return true
}

func (r compiledRule) matchesChange(change compiledChange) bool {
	if change.hasPath && r.matchesPath(change.path) {
		return true
	}
	if change.hasOldPath && r.matchesPath(change.oldPath) {
		return true
	}
	return false
}

// Match evaluates the trusted rule list in order against changed entries and
// returns the rules that apply, without retaining per-hit change details. A
// rule matches when either the current path or the old path (rename/copy)
// satisfies its include patterns and does not satisfy its exclude patterns.
// Patterns and paths are validated and split once per call rather than per
// rule/path pair.
func Match(list []Rule, changes []Change) []Rule {
	if len(list) == 0 || len(changes) == 0 {
		return nil
	}
	compiledChanges := make([]compiledChange, len(changes))
	for i, change := range changes {
		compiledChanges[i] = compileChange(change)
	}
	var matched []Rule
	for _, rule := range list {
		compiled, ok := compileRule(rule)
		if !ok {
			continue
		}
		for _, change := range compiledChanges {
			if compiled.matchesChange(change) {
				matched = append(matched, cloneRule(rule))
				break
			}
		}
	}
	return matched
}

// MatchPath reports whether a repository-relative slash path matches a
// validated rule pattern. Invalid patterns match nothing.
func MatchPath(pattern, path string) bool {
	if err := ValidatePattern(pattern); err != nil {
		return false
	}
	target, ok := splitMatchPath(path)
	if !ok {
		return false
	}
	return matchSegments(strings.Split(pattern, "/"), target)
}

func matchSegments(pattern, path []string) bool {
	pi, ti := 0, 0
	starPi, starTi := -1, -1
	for ti < len(path) {
		if pi < len(pattern) && pattern[pi] == "**" {
			starPi = pi
			starTi = ti
			pi++
			continue
		}
		if pi < len(pattern) && matchSegment(pattern[pi], path[ti]) {
			pi++
			ti++
			continue
		}
		if starPi >= 0 {
			starTi++
			ti = starTi
			pi = starPi + 1
			continue
		}
		return false
	}
	for pi < len(pattern) && pattern[pi] == "**" {
		pi++
	}
	return pi == len(pattern)
}

func matchSegment(pattern, segment string) bool {
	if pattern == segment {
		return true
	}
	if !strings.ContainsAny(pattern, "*?") {
		return false
	}
	p := []rune(pattern)
	s := []rune(segment)
	pi, si := 0, 0
	starPi, starSi := -1, -1
	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == s[si]) {
			pi++
			si++
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			starPi = pi
			starSi = si
			pi++
			continue
		}
		if starPi >= 0 {
			pi = starPi + 1
			starSi++
			si = starSi
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// RenderTrustedMarkdown renders applicable rules as trusted instruction text.
// Only validated rule IDs and instructions are emitted; untrusted target paths
// are intentionally never interpolated into the trusted prompt or config text.
func RenderTrustedMarkdown(applicable []Rule) string {
	if len(applicable) == 0 {
		return ""
	}
	var b strings.Builder
	for i, rule := range applicable {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("### Rule `")
		b.WriteString(rule.ID)
		b.WriteString("`\n\n")
		b.WriteString(strings.TrimSpace(rule.Instructions))
	}
	return b.String()
}
