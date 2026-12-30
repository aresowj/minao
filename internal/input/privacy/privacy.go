// Package privacy centralizes sensitive path, content, and trusted exclusion
// filtering shared by local material and Git/PR input sources. Its zero-value
// behavior is fail-closed: built-in secret and generated paths are always
// excluded, and excluded content is redacted before a provider can receive it.
package privacy

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxExclusionPatterns     = 256
	maxExclusionPatternChars = 512
	maxExclusionFileBytes    = 128 << 10
)

var excludedDirectoryNames = map[string]bool{
	".git":         true,
	".expo":        true,
	".next":        true,
	".venv":        true,
	"__pycache__":  true,
	"build":        true,
	"coverage":     true,
	"dist":         true,
	"node_modules": true,
	"target":       true,
	"vendor":       true,
}

var secretDirectoryNames = map[string]bool{
	".aws":   true,
	".gnupg": true,
	".ssh":   true,
}

var secretFileNames = map[string]bool{
	".git-credentials": true,
	".htpasswd":        true,
	".netrc":           true,
	".npmrc":           true,
	".pypirc":          true,
	"auth.json":        true,
	"credentials":      true,
	"credentials.json": true,
	"id_dsa":           true,
	"id_ecdsa":         true,
	"id_ed25519":       true,
	"id_rsa":           true,
	"secret":           true,
	"secrets":          true,
}

var secretFileSuffixes = []string{
	".jks",
	".key",
	".keystore",
	".p12",
	".pem",
	".pfx",
	".secret",
}

var allowedEnvTemplates = map[string]bool{
	".env.example":  true,
	".env.sample":   true,
	".env.template": true,
}

// PathDecision is the result of classifying one repository or filesystem path.
type PathDecision struct {
	Excluded bool
	// Silent skips are internal repository metadata such as .git that should
	// not be reported as missing review coverage.
	Silent bool
	Reason string
}

// IsSecretFile reports whether a final file basename is a built-in sensitive
// file. Template-ish .env names are allowed only as final files.
func IsSecretFile(name string) bool {
	return isSecretComponent(name, true)
}

func isSecretComponent(name string, allowEnvTemplates bool) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if secretFileNames[lower] {
		return true
	}
	if strings.HasPrefix(lower, ".env") && !(allowEnvTemplates && allowedEnvTemplates[lower]) {
		return true
	}
	if strings.HasPrefix(lower, "secret.") || strings.HasPrefix(lower, "secrets.") {
		return true
	}
	for _, suffix := range secretFileSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// ClassifyPath applies the built-in exclusion and secret path policy. The path
// is treated as slash-separated relative data; every component is classified
// consistently so secret-looking directory names cannot smuggle files past
// filtering.
func ClassifyPath(rel string, isDir bool) PathDecision {
	return classifyPath(rel, isDir, true)
}

// ClassifySensitivePath applies only the built-in secret and repository
// metadata rules, ignoring generated/vendor directory names. It is used for
// absolute explicit inputs where host ancestor directories such as "build" or
// "target" are outside the reviewed root.
func ClassifySensitivePath(rel string, isDir bool) PathDecision {
	return classifyPath(rel, isDir, false)
}

func classifyPath(rel string, isDir, includeExcludedDirs bool) PathDecision {
	normalized := normalizePath(rel)
	if normalized == "" {
		return PathDecision{}
	}
	parts := strings.Split(normalized, "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		lower := strings.ToLower(part)
		if lower == ".git" {
			return PathDecision{Excluded: true, Silent: true, Reason: "repository metadata"}
		}
		isDirectoryComponent := i < len(parts)-1 || isDir
		if isDirectoryComponent {
			if includeExcludedDirs && excludedDirectoryNames[lower] {
				return PathDecision{Excluded: true, Reason: "excluded directory"}
			}
			if secretDirectoryNames[lower] {
				return PathDecision{Excluded: true, Reason: "secret directory"}
			}
			if isSecretComponent(part, false) {
				return PathDecision{Excluded: true, Reason: "secret directory"}
			}
			continue
		}
		if IsSecretFile(part) {
			return PathDecision{Excluded: true, Reason: "secret file"}
		}
	}
	return PathDecision{}
}

// Policy holds trusted narrowing exclusion patterns. Nil and zero values apply
// only the built-in secret/excluded-path policy.
type Policy struct {
	patterns []compiledPattern
}

type compiledPattern struct {
	raw     string
	regex   *regexp.Regexp
	dirOnly bool
}

// NewPolicy compiles trusted exclusion patterns. Patterns use .gitignore-like
// glob syntax but support only exclusions: negation lines are ignored so a
// policy can only narrow collected material. Invalid patterns are rejected.
func NewPolicy(patterns []string) (*Policy, error) {
	normalized, err := NormalizeExclusions(patterns)
	if err != nil {
		return nil, err
	}
	policy := &Policy{patterns: make([]compiledPattern, 0, len(normalized))}
	for _, raw := range normalized {
		pattern, err := compileExclusion(raw)
		if err != nil {
			return nil, err
		}
		policy.patterns = append(policy.patterns, pattern)
	}
	return policy, nil
}

// NormalizeExclusions validates, trims, de-duplicates, and returns trusted
// exclusion patterns in input order.
func NormalizeExclusions(patterns []string) ([]string, error) {
	if len(patterns) > maxExclusionPatterns {
		return nil, fmt.Errorf("exclusions must contain at most %d patterns", maxExclusionPatterns)
	}
	seen := make(map[string]bool, len(patterns))
	out := make([]string, 0, len(patterns))
	for i, raw := range patterns {
		pattern := strings.TrimSuffix(raw, "\r")
		pattern = strings.TrimLeft(pattern, " \t")
		pattern = trimTrailingUnescapedWhitespace(pattern)
		if pattern == "" {
			return nil, fmt.Errorf("exclusions[%d] must not be empty", i)
		}
		if !utf8.ValidString(pattern) || strings.ContainsAny(pattern, "\x00\r\n") {
			return nil, fmt.Errorf("exclusions[%d] must be single-line UTF-8 text without NUL", i)
		}
		for _, r := range pattern {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("exclusions[%d] contains control characters", i)
			}
		}
		if len(pattern) > maxExclusionPatternChars {
			return nil, fmt.Errorf("exclusions[%d] must be at most %d characters", i, maxExclusionPatternChars)
		}
		if strings.HasPrefix(pattern, "!") && !strings.HasPrefix(pattern, `\!`) {
			// Negations are not allowed to widen the policy.
			continue
		}
		if _, err := compileExclusion(pattern); err != nil {
			return nil, fmt.Errorf("exclusions[%d] %q: %w", i, pattern, err)
		}
		if seen[pattern] {
			continue
		}
		seen[pattern] = true
		out = append(out, pattern)
	}
	return out, nil
}

// ParseExclusionLines parses a trusted .minaoignore document into validated
// exclusion patterns. Blank lines and comments are ignored; negation lines
// are ignored because exclusions can never re-include paths.
func ParseExclusionLines(content string) ([]string, error) {
	content = strings.TrimPrefix(content, "\ufeff")
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) || len(content) > maxExclusionFileBytes {
		return nil, errors.New(".minaoignore must be UTF-8 text without NUL bytes and within the size limit")
	}
	var patterns []string
	for number, raw := range strings.Split(content, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		line = trimTrailingUnescapedWhitespace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "!") && !strings.HasPrefix(line, `\!`) {
			continue
		}
		normalized, err := NormalizeExclusions([]string{line})
		if err != nil {
			return nil, fmt.Errorf(".minaoignore line %d: %w", number+1, err)
		}
		patterns = append(patterns, normalized...)
	}
	if len(patterns) > maxExclusionPatterns {
		return nil, fmt.Errorf(".minaoignore must contain at most %d patterns", maxExclusionPatterns)
	}
	return patterns, nil
}

func compileExclusion(raw string) (compiledPattern, error) {
	pattern := raw
	dirOnly := false
	if hasUnescapedTrailingSlash(pattern) {
		dirOnly = true
		pattern = pattern[:len(pattern)-1]
	}
	anchored := false
	if strings.HasPrefix(pattern, "/") {
		anchored = true
		pattern = pattern[1:]
	}
	if pattern == "" {
		return compiledPattern{}, errors.New("pattern is empty")
	}
	hasSlash := anchored || containsUnescapedSlash(pattern)
	regexPattern, err := globToRegex(pattern)
	if err != nil {
		return compiledPattern{}, err
	}
	if !hasSlash {
		regexPattern = `(?:.*/)?` + regexPattern
	}
	re, err := regexp.Compile(`^` + regexPattern + `$`)
	if err != nil {
		return compiledPattern{}, err
	}
	return compiledPattern{raw: raw, regex: re, dirOnly: dirOnly}, nil
}

// DecidePath combines built-in secret/excluded path rules with trusted policy
// exclusions. Built-in rules always win and cannot be negated.
func (p *Policy) DecidePath(rel string, isDir bool) PathDecision {
	if decision := ClassifyPath(rel, isDir); decision.Excluded {
		return decision
	}
	if p != nil && p.Excluded(rel, isDir) {
		return PathDecision{Excluded: true, Reason: "excluded path"}
	}
	return PathDecision{}
}

// Excluded reports whether a path matches any trusted exclusion pattern.
func (p *Policy) Excluded(rel string, isDir bool) bool {
	if p == nil || len(p.patterns) == 0 {
		return false
	}
	normalized := normalizePath(rel)
	if normalized == "" || normalized == "." {
		return false
	}
	parts := strings.Split(normalized, "/")
	// Match the full path and every ancestor directory, mirroring directory
	// pruning in a gitignore-style walk.
	for end := 1; end <= len(parts); end++ {
		candidate := strings.Join(parts[:end], "/")
		candidateIsDir := end < len(parts) || isDir
		for _, pattern := range p.patterns {
			if pattern.dirOnly && !candidateIsDir {
				continue
			}
			if pattern.regex.MatchString(candidate) {
				return true
			}
		}
	}
	return false
}

func normalizePath(rel string) string {
	if rel == "" {
		return ""
	}
	// Treat untrusted paths as raw slash-separated data. Preserve backslashes
	// and `..` components literally instead of letting path.Clean collapse them
	// and hide a sensitive directory traversal.
	rawParts := strings.Split(rel, "/")
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/")
}

func hasUnescapedTrailingSlash(line string) bool {
	if !strings.HasSuffix(line, "/") {
		return false
	}
	backslashes := 0
	for i := len(line) - 2; i >= 0 && line[i] == '\\'; i-- {
		backslashes++
	}
	return backslashes%2 == 0
}

func containsUnescapedSlash(line string) bool {
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '/' {
			return true
		}
	}
	return false
}

func trimTrailingUnescapedWhitespace(line string) string {
	for len(line) > 0 && (line[len(line)-1] == ' ' || line[len(line)-1] == '\t') {
		backslashes := 0
		for i := len(line) - 2; i >= 0 && line[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	return line
}

func globToRegex(pattern string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(pattern); {
		c := pattern[i]
		switch c {
		case '\\':
			if i+1 >= len(pattern) {
				return "", errors.New("trailing escape")
			}
			i++
			b.WriteString(regexp.QuoteMeta(string(pattern[i])))
			i++
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				j := i
				for j < len(pattern) && pattern[j] == '*' {
					j++
				}
				if j < len(pattern) && pattern[j] == '/' {
					b.WriteString(`(?:.*/)?`)
					i = j + 1
				} else {
					b.WriteString(`.*`)
					i = j
				}
			} else {
				b.WriteString(`[^/]*`)
				i++
			}
		case '?':
			if i+1 < len(pattern) && pattern[i+1] == '(' {
				return "", errors.New("extglob is not supported")
			}
			b.WriteString(`[^/]`)
			i++
		case '[':
			class, next, err := translateCharacterClass(pattern, i)
			if err != nil {
				return "", err
			}
			b.WriteString(class)
			i = next
		case '{':
			return "", errors.New("brace patterns are not supported")
		case '@', '+', '!':
			if i+1 < len(pattern) && pattern[i+1] == '(' {
				return "", errors.New("extglob is not supported")
			}
			b.WriteString(regexp.QuoteMeta(string(c)))
			i++
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
			i++
		}
	}
	return b.String(), nil
}

func translateCharacterClass(pattern string, start int) (string, int, error) {
	i := start + 1
	if i >= len(pattern) {
		return "", 0, errors.New("unterminated character class")
	}
	negated := false
	if pattern[i] == '!' || pattern[i] == '^' {
		negated = true
		i++
	}
	var content strings.Builder
	if i < len(pattern) && pattern[i] == ']' {
		content.WriteString(`\]`)
		i++
	}
	for i < len(pattern) && pattern[i] != ']' {
		c := pattern[i]
		if c == '[' {
			return "", 0, errors.New("nested character classes are not supported")
		}
		if c == '\\' {
			if i+1 >= len(pattern) {
				return "", 0, errors.New("trailing escape in character class")
			}
			i++
			escaped := pattern[i]
			if strings.ContainsRune(`\.+*?()|[]{}^$-`, rune(escaped)) {
				content.WriteByte('\\')
			}
			content.WriteByte(escaped)
			i++
			continue
		}
		if c == '^' {
			content.WriteString(`\^`)
			i++
			continue
		}
		if c == '-' {
			if content.Len() == 0 || i+1 >= len(pattern) || pattern[i+1] == ']' {
				content.WriteString(`\-`)
			} else {
				content.WriteByte('-')
			}
			i++
			continue
		}
		content.WriteByte(c)
		i++
	}
	if i >= len(pattern) {
		return "", 0, errors.New("unterminated character class")
	}
	if content.Len() == 0 {
		return "", 0, errors.New("empty character class")
	}
	var out strings.Builder
	out.WriteByte('[')
	if negated {
		out.WriteByte('^')
	}
	out.WriteString(content.String())
	out.WriteByte(']')
	return out.String(), i + 1, nil
}
