package material

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/privacy"
)

// Path classification is shared with Git and PR collection in internal/input/privacy.

func (s *collectState) collectDirectory(ctx context.Context, rootArg, op string) error {
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	absRoot, err := filepath.Abs(rootArg)
	if err != nil {
		return invalidError(op, "input directory %q: %v", rootArg, err)
	}
	canonical, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return invalidError(op, "input directory %q: %v", rootArg, err)
	}
	if decision := s.checkExplicitDirectory(rootArg, canonical); decision.Excluded {
		s.coverage.Excluded++
		if !decision.Silent {
			label := sanitizeLabel(filepath.ToSlash(filepath.Clean(rootArg)))
			s.addLimitation("skipped %s %q", decision.Reason, label)
		}
		return nil
	}
	rootLabel := sanitizeLabel(filepath.ToSlash(filepath.Clean(rootArg)))
	if redactedLabel, changed := privacy.RedactContent(rootLabel); changed {
		s.coverage.Excluded++
		s.addLimitation("skipped sensitive-content path %q", redactedLabel)
		return nil
	}
	return s.walkDirectory(ctx, canonical, canonical, "", rootArg, nil, op)
}

func cleanPolicyPath(value string) string {
	value = filepath.ToSlash(filepath.Clean(value))
	if value == "." || value == "/" {
		return ""
	}
	return value
}

func appendUniqueValues(base []string, values ...string) []string {
	for _, value := range values {
		if value == "" {
			continue
		}
		found := false
		for _, existing := range base {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			base = append(base, value)
		}
	}
	return base
}

func relativePolicyCandidates(arg, canonical string) []string {
	var candidates []string
	cleanedArg := cleanPolicyPath(arg)
	if cleanedArg != "" {
		if filepath.IsAbs(arg) {
			candidates = appendUniqueValues(candidates, path.Base(cleanedArg))
		} else {
			candidates = appendUniqueValues(candidates, cleanedArg)
		}
	}
	cleanedCanonical := cleanPolicyPath(canonical)
	if cleanedCanonical != "" {
		candidates = appendUniqueValues(candidates, path.Base(cleanedCanonical))
	}
	if wd, err := os.Getwd(); err == nil && canonical != "" {
		if rel, relErr := filepath.Rel(wd, canonical); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			candidates = appendUniqueValues(candidates, filepath.ToSlash(rel))
		}
	}
	return candidates
}

func (s *collectState) checkExplicitDirectory(arg, canonical string) privacy.PathDecision {
	abs, absErr := filepath.Abs(arg)
	if absErr != nil {
		abs = arg
	}
	// Secret directory/file names are checked across every component of the
	// absolute argument and resolved symlink target, even when those ancestors
	// are above cwd. Generated/vendor directory names are excluded from these
	// host-path checks and applied only to the selected root basename below.
	secretChecks := []string{
		filepath.ToSlash(abs),
		cleanPolicyPath(canonical),
		cleanPolicyPath(arg),
	}
	for _, candidate := range secretChecks {
		if candidate == "" {
			continue
		}
		if decision := privacy.ClassifySensitivePath(candidate, true); decision.Excluded {
			return decision
		}
	}
	var roots []string
	if cleanedArg := cleanPolicyPath(arg); cleanedArg != "" && !filepath.IsAbs(arg) && cleanedArg != "." {
		roots = appendUniqueValues(roots, path.Base(cleanedArg))
	}
	if cleanedAbs := cleanPolicyPath(abs); cleanedAbs != "" {
		roots = appendUniqueValues(roots, path.Base(cleanedAbs))
	}
	if cleanedCanonical := cleanPolicyPath(canonical); cleanedCanonical != "" {
		roots = appendUniqueValues(roots, path.Base(cleanedCanonical))
	}
	for _, root := range roots {
		if decision := privacy.ClassifyPath(root, true); decision.Excluded {
			return decision
		}
	}
	for _, candidate := range relativePolicyCandidates(arg, canonical) {
		if s.policy.Excluded(candidate, true) {
			return privacy.PathDecision{Excluded: true, Reason: "excluded path"}
		}
	}
	return privacy.PathDecision{}
}

func (s *collectState) checkExplicitFile(arg, resolved string) privacy.PathDecision {
	cleanedArg := cleanPolicyPath(arg)
	abs, absErr := filepath.Abs(arg)
	if absErr != nil {
		abs = arg
	}
	// Generated/vendor directory names apply only to the argument-visible
	// relative path for relative inputs or the basename for absolute inputs.
	// Never classify cwd-relative ancestors for an absolute argument.
	var builtinCandidates []string
	if cleanedArg != "" {
		if filepath.IsAbs(arg) {
			builtinCandidates = appendUniqueValues(builtinCandidates, path.Base(cleanedArg))
		} else {
			builtinCandidates = appendUniqueValues(builtinCandidates, cleanedArg)
		}
	}
	if resolved != "" {
		builtinCandidates = appendUniqueValues(builtinCandidates, path.Base(filepath.ToSlash(filepath.Clean(resolved))))
	}
	for _, candidate := range builtinCandidates {
		if decision := privacy.ClassifyPath(candidate, false); decision.Excluded {
			return decision
		}
	}
	// Secret directory/file names apply consistently to every component,
	// including absolute paths and resolved symlink targets outside cwd.
	for _, candidate := range []string{cleanedArg, cleanPolicyPath(resolved), filepath.ToSlash(abs)} {
		if candidate == "" {
			continue
		}
		if decision := privacy.ClassifySensitivePath(candidate, false); decision.Excluded {
			return decision
		}
	}
	// Trusted exclusions may use argument-visible or cwd-relative paths.
	var trustedCandidates []string
	if cleanedArg != "" {
		if filepath.IsAbs(arg) {
			trustedCandidates = appendUniqueValues(trustedCandidates, path.Base(cleanedArg))
		} else {
			trustedCandidates = appendUniqueValues(trustedCandidates, cleanedArg)
		}
	}
	if resolved != "" {
		trustedCandidates = appendUniqueValues(trustedCandidates, path.Base(filepath.ToSlash(filepath.Clean(resolved))))
	}
	if wd, err := os.Getwd(); err == nil {
		for _, target := range []string{resolved, abs} {
			if target == "" {
				continue
			}
			if rel, relErr := filepath.Rel(wd, target); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				trustedCandidates = appendUniqueValues(trustedCandidates, filepath.ToSlash(rel))
			}
		}
	}
	for _, candidate := range trustedCandidates {
		if s.policy.Excluded(candidate, false) {
			return privacy.PathDecision{Excluded: true, Reason: "excluded path"}
		}
	}
	return privacy.PathDecision{}
}

func (s *collectState) decideWalkPath(rootArg, absPath, rel string, isDir bool) privacy.PathDecision {
	if decision := privacy.ClassifyPath(rel, isDir); decision.Excluded {
		return decision
	}
	candidates := []string{rel}
	if rootArg != "" && rootArg != "." && !filepath.IsAbs(rootArg) {
		candidates = appendUniqueValues(candidates, filepath.ToSlash(filepath.Clean(filepath.Join(rootArg, filepath.FromSlash(rel)))))
	}
	if wd, err := os.Getwd(); err == nil {
		if relCwd, relErr := filepath.Rel(wd, absPath); relErr == nil && relCwd != ".." && !strings.HasPrefix(relCwd, ".."+string(filepath.Separator)) {
			candidates = appendUniqueValues(candidates, filepath.ToSlash(relCwd))
		}
	}
	for _, candidate := range candidates {
		if s.policy.Excluded(candidate, isDir) {
			return privacy.PathDecision{Excluded: true, Reason: "excluded path"}
		}
	}
	return privacy.PathDecision{}
}

func (s *collectState) walkDirectory(ctx context.Context, rootCanon, dirAbs, relDir, rootArg string, inherited []ignoreRule, op string) error {
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	rules := inherited
	ignoreLabel := sourceLabel(rootArg, joinRel(relDir, ".gitignore"))
	ignorePath := filepath.Join(dirAbs, ".gitignore")
	ignoreInfo, err := os.Lstat(ignorePath)
	switch {
	case err == nil:
		if ignoreInfo.Mode()&os.ModeSymlink != 0 {
			s.coverage.Excluded++
			s.addLimitation("skipped symlink ignore file %q; treating its directory as ignored", ignoreLabel)
			rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "symlink .gitignore"))
		} else if ignoreInfo.Mode().IsRegular() {
			if ignoreInfo.Size() > maxIgnoreFileBytes {
				s.coverage.Excluded++
				s.addLimitation("ignore file %q exceeds %d bytes; treating its directory as ignored", ignoreLabel, maxIgnoreFileBytes)
				rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "oversized .gitignore"))
			} else {
				f, openErr := os.Open(ignorePath)
				if openErr != nil {
					s.coverage.Excluded++
					s.addLimitation("ignore file %q could not be read; treating its directory as ignored", ignoreLabel)
					rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "unreadable .gitignore"))
				} else {
					data, tooLarge, readErr := readLimited(ctx, f, maxIgnoreFileBytes)
					f.Close()
					if readErr != nil {
						if ctxErr := ctx.Err(); ctxErr != nil {
							return contextError(op, ctxErr)
						}
						s.coverage.Excluded++
						s.addLimitation("ignore file %q could not be read; treating its directory as ignored", ignoreLabel)
						rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "unreadable .gitignore"))
					} else if tooLarge || !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
						s.coverage.Excluded++
						s.addLimitation("ignore file %q is invalid or oversized; treating its directory as ignored", ignoreLabel)
						rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "invalid .gitignore"))
					} else {
						parsed, warnings := parseIgnoreFile(string(data), relDir, ignoreLabel)
						for _, warning := range warnings {
							s.addLimitation("%s", warning)
						}
						rules = appendRules(rules, parsed)
					}
				}
			}
		} else {
			s.coverage.Excluded++
			s.addLimitation("ignore path %q is not a regular file; treating its directory as ignored", ignoreLabel)
			rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "non-regular .gitignore"))
		}
	case errors.Is(err, os.ErrNotExist):
		// No ignore file in this directory.
	default:
		s.coverage.Excluded++
		s.addLimitation("ignore file %q could not be read; treating its directory as ignored", ignoreLabel)
		rules = appendRule(rules, ignoreAllRule(relDir, ignoreLabel, "unreadable .gitignore"))
	}

	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		if relDir != "" {
			s.coverage.Selected++
			s.coverage.Failed++
			s.addLimitation("skipped unreadable directory %q: %v", sourceLabel(rootArg, relDir), err)
			return nil
		}
		return invalidError(op, "input directory %q could not be read: %v", rootArg, err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return contextError(op, err)
		}
		name := entry.Name()
		if name == ".git" {
			continue
		}
		rel := joinRel(relDir, name)
		label := sourceLabel(rootArg, rel)
		if redactedLabel, changed := privacy.RedactContent(label); changed {
			s.coverage.Excluded++
			s.addLimitation("skipped sensitive-content path %q", redactedLabel)
			continue
		}
		absEntry := filepath.Join(dirAbs, name)

		info, lstatErr := os.Lstat(absEntry)
		if lstatErr != nil {
			s.coverage.Selected++
			s.coverage.Failed++
			s.addLimitation("skipped entry %q: %v", label, lstatErr)
			continue
		}
		effectivePath := absEntry
		effectiveInfo := info
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, resolveErr := filepath.EvalSymlinks(absEntry)
			if resolveErr != nil {
				s.coverage.Excluded++
				s.addLimitation("skipped unresolvable symlink %q", label)
				continue
			}
			if !withinRoot(rootCanon, resolved) {
				s.coverage.Excluded++
				s.addLimitation("skipped symlink outside scope %q", label)
				continue
			}
			targetInfo, statErr := os.Stat(resolved)
			if statErr != nil {
				s.coverage.Selected++
				s.coverage.Failed++
				s.addLimitation("skipped symlink %q: %v", label, statErr)
				continue
			}
			if targetInfo.IsDir() {
				s.coverage.Excluded++
				s.addLimitation("skipped symlink to directory %q", label)
				continue
			}
			targetRel, relErr := filepath.Rel(rootCanon, resolved)
			if relErr != nil {
				s.coverage.Selected++
				s.coverage.Failed++
				s.addLimitation("skipped symlink %q: %v", label, relErr)
				continue
			}
			targetRel = filepath.ToSlash(targetRel)
			if decision := s.decideWalkPath(rootArg, resolved, targetRel, targetInfo.IsDir()); decision.Excluded {
				if decision.Silent {
					continue
				}
				s.coverage.Excluded++
				s.addLimitation("skipped symlink %q to %s %q", label, decision.Reason, targetRel)
				continue
			}
			if ignoreDecision(rules, targetRel, false) {
				s.coverage.Excluded++
				s.addLimitation("skipped ignored path %q", label)
				continue
			}
			effectivePath = resolved
			effectiveInfo = targetInfo
		}

		isDir := effectiveInfo.IsDir()
		if !isDir && !effectiveInfo.Mode().IsRegular() {
			s.coverage.Excluded++
			s.addLimitation("skipped non-regular entry %q", label)
			continue
		}
		if decision := s.decideWalkPath(rootArg, effectivePath, rel, isDir); decision.Excluded {
			if !decision.Silent {
				s.coverage.Excluded++
				s.addLimitation("skipped %s %q", decision.Reason, label)
			}
			continue
		}

		if ignoreDecision(rules, rel, isDir) {
			s.coverage.Excluded++
			s.addLimitation("skipped ignored path %q", label)
			continue
		}

		if isDir {
			if err := s.walkDirectory(ctx, rootCanon, effectivePath, rel, rootArg, rules, op); err != nil {
				return err
			}
			continue
		}
		if err := s.collectWalkFile(ctx, effectivePath, label, effectiveInfo, op); err != nil {
			return err
		}
	}
	return nil
}

func (s *collectState) collectWalkFile(ctx context.Context, absPath, label string, info os.FileInfo, op string) error {
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	sourceID := canonicalSourceIdentity(absPath)
	if s.hasSource(sourceID) {
		return nil
	}
	if s.stopped {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Truncated++
		return nil
	}
	if info.Size() > s.limits.MaxTextBytes {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Truncated++
		s.addLimitation("skipped oversized file %q: %d bytes exceeds the %d-byte limit", label, info.Size(), s.limits.MaxTextBytes)
		return nil
	}
	if s.fileCount >= s.limits.MaxFiles {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Truncated++
		s.addLimitation("stopped collecting after %d files; further entries were skipped", s.limits.MaxFiles)
		s.stopped = true
		return nil
	}
	remaining := s.limits.MaxTotalTextBytes - s.textBytes
	if remaining <= 0 {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Truncated++
		s.addLimitation("stopped collecting at the %d-byte total text limit", s.limits.MaxTotalTextBytes)
		s.stopped = true
		return nil
	}
	readLimit := s.limits.MaxTextBytes
	if remaining < readLimit {
		readLimit = remaining
	}
	f, err := os.Open(absPath)
	if err != nil {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Failed++
		s.addLimitation("skipped unreadable file %q: %v", label, err)
		return nil
	}
	defer f.Close()
	data, tooLarge, err := readLimited(ctx, f, readLimit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return contextError(op, ctxErr)
		}
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Failed++
		s.addLimitation("skipped unreadable file %q: %v", label, err)
		return nil
	}
	if tooLarge {
		s.markSource(sourceID)
		s.coverage.Selected++
		s.coverage.Truncated++
		if readLimit < s.limits.MaxTextBytes {
			s.addLimitation("stopped collecting at the %d-byte total text limit before %q", s.limits.MaxTotalTextBytes, label)
			s.stopped = true
			return nil
		}
		s.addLimitation("skipped oversized file %q: exceeds the %d-byte limit", label, s.limits.MaxTextBytes)
		return nil
	}
	if err := validateTextBytes(data); err != nil {
		s.coverage.Excluded++
		if strings.Contains(err.Error(), "empty") {
			s.addLimitation("skipped empty file %q", label)
		} else {
			s.addLimitation("skipped binary or non-UTF-8 file %q", label)
		}
		return nil
	}
	text, changed := privacy.RedactContent(string(data))
	if changed {
		s.addLimitation("redacted sensitive content in %q", label)
	}
	s.markSource(sourceID)
	s.addText(label, text)
	s.fileCount++
	s.textBytes += int64(len(text))
	return nil
}

func sourceLabel(rootArg, rel string) string {
	if rel == "" {
		return sanitizeLabel(filepath.ToSlash(filepath.Clean(rootArg)))
	}
	cleanRoot := filepath.Clean(rootArg)
	var joined string
	if cleanRoot == "." {
		joined = filepath.FromSlash(rel)
	} else {
		joined = filepath.Join(cleanRoot, filepath.FromSlash(rel))
	}
	return sanitizeLabel(filepath.ToSlash(joined))
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	if name == "" {
		return dir
	}
	return path.Join(dir, name)
}

func withinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// --- Ignore matcher ---------------------------------------------------------

type ignoreRule struct {
	base     string
	pattern  string
	source   string
	regex    *regexp.Regexp
	negate   bool
	dirOnly  bool
	matchAll bool
}

func ignoreAllRule(base, source, reason string) ignoreRule {
	return ignoreRule{base: base, pattern: reason, source: source, matchAll: true}
}

func appendRule(rules []ignoreRule, rule ignoreRule) []ignoreRule {
	out := make([]ignoreRule, len(rules), len(rules)+1)
	copy(out, rules)
	return append(out, rule)
}

func appendRules(rules, extra []ignoreRule) []ignoreRule {
	if len(extra) == 0 {
		return rules
	}
	out := make([]ignoreRule, len(rules), len(rules)+len(extra))
	copy(out, rules)
	return append(out, extra...)
}

func parseIgnoreFile(content, baseRel, source string) ([]ignoreRule, []string) {
	var rules []ignoreRule
	var warnings []string
	lines := strings.Split(content, "\n")
	for number, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		line = trimTrailingUnescapedSpaces(line)
		if line == "" || line[0] == '#' {
			continue
		}
		original := line
		negate := false
		if line[0] == '!' {
			negate = true
			line = line[1:]
			if line == "" {
				continue
			}
		}
		dirOnly := false
		if hasUnescapedTrailingSlash(line) {
			dirOnly = true
			line = line[:len(line)-1]
		}
		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = line[1:]
		}
		if line == "" {
			continue
		}
		hasSlash := anchored || containsUnescapedSlash(line)
		regexPattern, err := globToRegex(line)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("unsupported ignore pattern %q in %q (line %d): %v; treating its directory scope as ignored", original, source, number+1, err))
			rules = append(rules, ignoreRule{base: baseRel, pattern: original, source: source, matchAll: true})
			continue
		}
		if !hasSlash {
			regexPattern = `(?:.*/)?` + regexPattern
		}
		re, err := regexp.Compile(`^` + regexPattern + `$`)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("unsupported ignore pattern %q in %q (line %d); treating its directory scope as ignored", original, source, number+1))
			rules = append(rules, ignoreRule{base: baseRel, pattern: original, source: source, matchAll: true})
			continue
		}
		rules = append(rules, ignoreRule{
			base:    baseRel,
			pattern: original,
			source:  source,
			regex:   re,
			negate:  negate,
			dirOnly: dirOnly,
		})
	}
	return rules, warnings
}

func ignoreDecision(rules []ignoreRule, rel string, isDir bool) bool {
	ignored := false
	for _, rule := range rules {
		sub, ok := rule.relative(rel)
		if !ok {
			continue
		}
		if rule.matchAll {
			ignored = true
			continue
		}
		if rule.dirOnly && !isDir {
			continue
		}
		if rule.regex.MatchString(sub) {
			ignored = !rule.negate
		}
	}
	return ignored
}

func (r ignoreRule) relative(rel string) (string, bool) {
	if r.base == "" {
		return rel, true
	}
	prefix := r.base + "/"
	if !strings.HasPrefix(rel, prefix) {
		return "", false
	}
	return strings.TrimPrefix(rel, prefix), true
}

func trimTrailingUnescapedSpaces(line string) string {
	for len(line) > 0 && line[len(line)-1] == ' ' {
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
			// Keep a range only when it sits between two class members.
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
