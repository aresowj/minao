package privacy

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// MaxPreviewBytes bounds one opt-in safe preview block.
	MaxPreviewBytes = 2048
	// MaxTotalPreviewBytes bounds all preview blocks in one dry run.
	MaxTotalPreviewBytes = 8192
)

var (
	privateKeyBlock = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	privateKeyOpen  = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*`)

	tokenValuePattern = regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|glpat-[A-Za-z0-9_-]{10,}|xox[baprs]-[A-Za-z0-9-]{10,}|sk-[A-Za-z0-9_-]{12,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)

	urlUserInfoPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s@]+)@`)

	authSchemePattern = regexp.MustCompile(`(?i)\b(Bearer\s+)([A-Za-z0-9._~+/=-]{4,})`)
	basicAuthPattern  = regexp.MustCompile(`(?i)\b(Basic\s+)([A-Za-z0-9+/=]{4,})`)

	sensitiveQuotedKeyPattern   = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.-])(["']?[A-Za-z0-9_.-]*(?:api[-_]?key|secret[-_]?(?:access[-_]?)?key|access[-_]?key|private[-_]?key|auth[-_]?token|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|bearer[-_]?token|client[-_]?secret|api[-_]?secret|token|secret|password|passwd|passphrase|credentials?|auth|authorization|cookie|set[-_]?cookie)["']?\s*(?::=|=>|[:=])\s*)("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\[REDACTED[^\]]*\])`)
	sensitiveUnquotedKeyPattern = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.-])(["']?[A-Za-z0-9_.-]*(?:api[-_]?key|secret[-_]?(?:access[-_]?)?key|access[-_]?key|private[-_]?key|auth[-_]?token|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|bearer[-_]?token|client[-_]?secret|api[-_]?secret|token|secret|password|passwd|passphrase|credentials?|auth|authorization|cookie|set[-_]?cookie)["']?\s*(?:=|:)\s*)(\[REDACTED[^\]]*\]|[^\s,;(){}\[\]=][^\s,;(){}\[\]]*)`)
)

// RedactContent removes common secret values from untrusted text while keeping
// line structure and other review content intact. It is idempotent and never
// returns a marker containing the original value.
func RedactContent(content string) (string, bool) {
	if content == "" {
		return content, false
	}
	out := content
	replacements := []struct {
		re   *regexp.Regexp
		repl string
	}{
		{privateKeyBlock, "[REDACTED PRIVATE KEY]"},
		{privateKeyOpen, "[REDACTED PRIVATE KEY]"},
		{tokenValuePattern, "[REDACTED]"},
		{urlUserInfoPattern, "${1}[REDACTED]@"},
		{authSchemePattern, "${1}[REDACTED]"},
		{basicAuthPattern, "${1}[REDACTED]"},
		{sensitiveQuotedKeyPattern, "${1}${2}[REDACTED]"},
		{sensitiveUnquotedKeyPattern, "${1}${2}[REDACTED]"},
	}
	for _, item := range replacements {
		out = item.re.ReplaceAllString(out, item.repl)
	}
	return out, out != content
}

// RedactDiff applies content redaction to a unified diff. Deleted, added, and
// context lines are all filtered so secrets removed from history cannot leak
// through a '-' line.
func RedactDiff(diff string) (string, bool) {
	return RedactContent(diff)
}

// SanitizePreview bounds and escapes redacted content for an opt-in safe
// preview. It always applies content redaction again as defense in depth.
func SanitizePreview(content string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = MaxPreviewBytes
	}
	redacted, changed := RedactContent(content)
	const marker = "\n[preview truncated]"
	var b strings.Builder
	b.Grow(len(redacted))
	truncated := false
	writeRune := func(r rune) bool {
		piece := string(r)
		if b.Len()+len(piece) > maxBytes {
			return false
		}
		b.WriteString(piece)
		return true
	}
	for _, r := range redacted {
		switch r {
		case '\n':
			if !writeRune(r) {
				truncated = true
				break
			}
		case '\t':
			if !writeRune(r) {
				truncated = true
				break
			}
		default:
			if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' {
				var escaped string
				const hex = "0123456789abcdef"
				if r <= 0xffff {
					escaped = fmt.Sprintf("\\u%04x", r)
				} else {
					escaped = fmt.Sprintf("\\u%06x", r)
				}
				if b.Len()+len(escaped) > maxBytes {
					truncated = true
					break
				}
				b.WriteString(escaped)
				changed = true
				continue
			}
			if !writeRune(r) {
				truncated = true
				break
			}
		}
		if truncated {
			break
		}
	}
	out := b.String()
	if truncated {
		changed = true
		if len(out)+len(marker) <= maxBytes {
			out += marker
		} else {
			cut := maxBytes - len(marker)
			if cut < 0 {
				cut = 0
			}
			out = out[:cut] + marker
		}
	}
	return out, changed
}
