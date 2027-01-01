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

	"github.com/aresowj/minao/internal/review"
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
	// MaxMatchWork bounds the deterministic matcher work performed for one
	// Match call across all trusted rules and changed paths. When the bound is
	// reached, callers receive the rules evaluated so far plus an
	// incomplete-evaluation limitation instead of unbounded CPU work.
	MaxMatchWork = 4_000_000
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
		if isDisallowedReviewRune(r) {
			return errors.New("path pattern must not contain control characters or Unicode format controls")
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
		if r == '\n' || r == '\t' {
			continue
		}
		if isDisallowedReviewRune(r) {
			return fmt.Errorf("rule %q: instructions contain control characters or Unicode format controls", id)
		}
	}
	return nil
}

func isDisallowedReviewRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

type segmentKind uint8

const (
	segmentLiteral segmentKind = iota
	segmentWildcard
	segmentDoubleStar
)

type compiledSegment struct {
	kind    segmentKind
	literal string
	runes   []rune
}

type compiledPattern struct {
	segments []compiledSegment
}

type compiledRule struct {
	include []compiledPattern
	exclude []compiledPattern
}

type workBudget struct {
	remaining  int
	incomplete bool
}

func (b *workBudget) spend(units int) bool {
	if units < 1 {
		units = 1
	}
	if b.remaining < units {
		b.remaining = 0
		b.incomplete = true
		return false
	}
	b.remaining -= units
	return true
}

func compilePattern(pattern string) compiledPattern {
	raw := strings.Split(pattern, "/")
	segments := make([]compiledSegment, 0, len(raw))
	for _, part := range raw {
		switch {
		case part == "**":
			if n := len(segments); n > 0 && segments[n-1].kind == segmentDoubleStar {
				continue
			}
			segments = append(segments, compiledSegment{kind: segmentDoubleStar})
		case strings.ContainsAny(part, "*?"):
			segments = append(segments, compiledSegment{kind: segmentWildcard, literal: part, runes: []rune(part)})
		default:
			segments = append(segments, compiledSegment{kind: segmentLiteral, literal: part})
		}
	}
	return compiledPattern{segments: segments}
}

func compileRule(rule Rule) (compiledRule, bool) {
	if err := Validate(rule); err != nil {
		return compiledRule{}, false
	}
	compile := func(patterns []string) []compiledPattern {
		out := make([]compiledPattern, len(patterns))
		for i, pattern := range patterns {
			out[i] = compilePattern(pattern)
		}
		return out
	}
	return compiledRule{
		include: compile(rule.Paths),
		exclude: compile(rule.ExcludePaths),
	}, true
}

func splitMatchPathInto(dst []string, path string, budget *workBudget) ([]string, bool) {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return nil, false
	}
	if !budget.spend(len(path)) {
		return nil, false
	}
	dst = dst[:0]
	start := 0
	for i := 0; i <= len(path); i++ {
		if i == len(path) || path[i] == '/' {
			dst = append(dst, path[start:i])
			start = i + 1
		}
	}
	return dst, true
}

func (r compiledRule) matchesPath(path []string, budget *workBudget) bool {
	if len(path) == 0 {
		return false
	}
	included := false
	for _, pattern := range r.include {
		if matchSegments(pattern, path, budget) {
			included = true
			break
		}
		if budget.incomplete {
			return false
		}
	}
	if !included {
		return false
	}
	for _, pattern := range r.exclude {
		if matchSegments(pattern, path, budget) {
			return false
		}
		if budget.incomplete {
			return false
		}
	}
	return true
}

func (r compiledRule) matchesChange(path []string, hasPath bool, oldPath []string, hasOldPath bool, budget *workBudget) bool {
	if hasPath && r.matchesPath(path, budget) {
		return true
	}
	if budget.incomplete {
		return false
	}
	if hasOldPath && r.matchesPath(oldPath, budget) {
		return true
	}
	return false
}

const matchIncompleteLimitation = "Path-specific review rule matching reached the bounded work limit and stopped early; some rules or changed paths were not evaluated, so applicable rules may be incomplete."

// MatchWithLimitations evaluates the trusted rule list in order against
// changed entries and returns the rules that apply plus any limitation when
// the bounded matching work budget stopped evaluation early. A rule matches
// when either the current path or the old path (rename/copy) satisfies its
// include patterns and does not satisfy its exclude patterns. Patterns and
// paths are validated and split once per call; wildcard matching uses
// precompiled pattern runes and does not allocate per path segment.
func MatchWithLimitations(list []Rule, changes []review.ChangedFile) ([]Rule, []string) {
	if len(list) == 0 || len(changes) == 0 {
		return nil, nil
	}
	compiled := make([]compiledRule, len(list))
	valid := make([]bool, len(list))
	for i, rule := range list {
		if c, ok := compileRule(rule); ok {
			compiled[i] = c
			valid[i] = true
		}
	}
	matched := make([]bool, len(list))
	budget := workBudget{remaining: MaxMatchWork}
	var pathSegments, oldPathSegments []string
	for _, change := range changes {
		if budget.incomplete {
			break
		}
		if !budget.spend(1) {
			break
		}
		var hasPath, hasOldPath bool
		pathSegments, hasPath = splitMatchPathInto(pathSegments, change.Path, &budget)
		if budget.incomplete {
			break
		}
		if change.OldPath != "" && change.OldPath != change.Path {
			oldPathSegments, hasOldPath = splitMatchPathInto(oldPathSegments, change.OldPath, &budget)
			if budget.incomplete {
				break
			}
		}
		if !hasPath && !hasOldPath {
			continue
		}
		for i := range compiled {
			if !valid[i] || matched[i] {
				continue
			}
			if !budget.spend(1) {
				break
			}
			if compiled[i].matchesChange(pathSegments, hasPath, oldPathSegments, hasOldPath, &budget) {
				matched[i] = true
			}
			if budget.incomplete {
				break
			}
		}
	}
	var result []Rule
	for i, ok := range matched {
		if ok {
			result = append(result, cloneRule(list[i]))
		}
	}
	if budget.incomplete {
		return result, []string{matchIncompleteLimitation}
	}
	return result, nil
}

// Match evaluates the trusted rule list in order and returns the applicable
// rules. It is the compatibility wrapper around MatchWithLimitations; callers
// that must surface incomplete evaluation should use MatchWithLimitations.
func Match(list []Rule, changes []review.ChangedFile) []Rule {
	matched, _ := MatchWithLimitations(list, changes)
	return matched
}

func matchSegments(pattern compiledPattern, path []string, budget *workBudget) bool {
	segments := pattern.segments
	pi, ti := 0, 0
	starPi, starTi := -1, -1
	for ti < len(path) {
		if !budget.spend(1) {
			return false
		}
		if pi < len(segments) && segments[pi].kind == segmentDoubleStar {
			starPi = pi
			starTi = ti
			pi++
			continue
		}
		if pi < len(segments) && matchCompiledSegment(segments[pi], path[ti], budget) {
			pi++
			ti++
			continue
		}
		if budget.incomplete {
			return false
		}
		if starTi >= 0 {
			starTi++
			ti = starTi
			pi = starPi + 1
			continue
		}
		return false
	}
	for pi < len(segments) && segments[pi].kind == segmentDoubleStar {
		if !budget.spend(1) {
			return false
		}
		pi++
	}
	return pi == len(segments)
}

func matchCompiledSegment(pattern compiledSegment, segment string, budget *workBudget) bool {
	if pattern.kind == segmentLiteral {
		if len(pattern.literal) != len(segment) {
			budget.spend(1)
			return false
		}
		if !budget.spend(1 + len(pattern.literal)) {
			return false
		}
		return pattern.literal == segment
	}
	if pattern.kind != segmentWildcard {
		return false
	}
	p := pattern.runes
	pi, si := 0, 0
	starPi, starSi := -1, -1
	for si < len(segment) {
		if !budget.spend(1) {
			return false
		}
		r, width := utf8.DecodeRuneInString(segment[si:])
		if pi < len(p) && (p[pi] == '?' || p[pi] == r) {
			pi++
			si += width
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			starPi = pi
			starSi = si
			pi++
			continue
		}
		if starPi >= 0 {
			if starSi >= len(segment) {
				return false
			}
			_, width = utf8.DecodeRuneInString(segment[starSi:])
			starSi += width
			si = starSi
			pi = starPi + 1
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		if !budget.spend(1) {
			return false
		}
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
