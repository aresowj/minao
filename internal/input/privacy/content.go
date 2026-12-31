package privacy

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// MaxPreviewBytes bounds one opt-in safe preview block.
	MaxPreviewBytes = 2048
	// MaxTotalPreviewBytes bounds all preview blocks in one dry run.
	MaxTotalPreviewBytes = 8192

	privateKeyMarker = "[REDACTED PRIVATE KEY]"
)

var (
	privateKeyBegin = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	privateKeyEnd   = regexp.MustCompile(`(?i)-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	privateKeyBlock = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)

	tokenValuePattern = regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|glpat-[A-Za-z0-9_-]{10,}|xox[baprs]-[A-Za-z0-9-]{10,}|sk-[A-Za-z0-9_-]{12,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)

	urlUserInfoPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s@]+)@`)

	authSchemePattern = regexp.MustCompile(`(?i)\b(Bearer\s+)(\S+)`)
	basicAuthPattern  = regexp.MustCompile(`(?i)\b(Basic\s+)([A-Za-z0-9+/=]+)`)

	sensitiveQuotedKeyPattern   = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.-])(["']?[A-Za-z0-9_.-]*(?:api[-_]?key|secret[-_]?(?:access[-_]?)?key|access[-_]?key|private[-_]?key|auth[-_]?token|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|bearer[-_]?token|client[-_]?secret|api[-_]?secret|token|secret|password|passwd|passphrase|credentials?|auth|authorization|cookie|set[-_]?cookie)["']?\s*(?::=|=>|[:=])\s*)("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\[REDACTED[^\]]*\])`)
	sensitiveUnquotedKeyPattern = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.-])(["']?[A-Za-z0-9_.-]*(?:api[-_]?key|secret[-_]?(?:access[-_]?)?key|access[-_]?key|private[-_]?key|auth[-_]?token|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|bearer[-_]?token|client[-_]?secret|api[-_]?secret|token|secret|password|passwd|passphrase|credentials?|auth|authorization|cookie|set[-_]?cookie)["']?\s*(?:=|:)\s*)((?:\[REDACTED[^\]]*\](?:"[^\s]+|[ \t]+(?:\[REDACTED[^\]]*\]|[^\s"]+))*|\S[^\r\n]*))`)
)

type lineReplacement struct {
	re   *regexp.Regexp
	repl string
}

var lineReplacements = []lineReplacement{
	{tokenValuePattern, "[REDACTED]"},
	{urlUserInfoPattern, "${1}[REDACTED]@"},
	{authSchemePattern, "${1}[REDACTED]"},
	{basicAuthPattern, "${1}[REDACTED]"},
	{sensitiveQuotedKeyPattern, "${1}${2}[REDACTED]"},
	{sensitiveUnquotedKeyPattern, "${1}${2}[REDACTED]"},
}

// RedactContent removes common secret values from untrusted text while keeping
// line structure and other review content intact. Multiline private-key blocks
// are replaced line by line so line counts stay stable for location validation.
// It is idempotent and never returns a marker containing the original value.
func RedactContent(content string) (string, bool) {
	return redactContent(content, false)
}

// RedactDiff applies content redaction to a unified diff. Deleted, added, and
// context lines are all filtered so secrets removed from history cannot leak
// through a '-' line. Diff line prefixes are preserved for every redacted line
// so hunk structure and location validation remain valid.
func RedactDiff(diff string) (string, bool) {
	return redactContent(diff, true)
}

// DiffRedactor carries multiline redaction state across lines of one Git patch.
// The zero value starts outside a private key block.
type DiffRedactor struct{ inBlock bool }

// Line masks one diff line, preserving its original line ending.
func (r *DiffRedactor) Line(line string, truncated bool) (string, bool) {
	// A discarded suffix may contain a BEGIN marker. Withhold the line and
	// subsequent content until a complete END marker or the next file.
	if truncated {
		r.inBlock = true
		masked, _, _ := redactLine(line, true, true)
		return masked + "\n", true
	}
	raw := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	masked, changed, next := redactLine(raw, r.inBlock, true)
	r.inBlock = next
	if !changed {
		return line, false
	}
	return masked + line[len(raw):], true
}

func redactContent(content string, preserveDiffPrefix bool) (string, bool) {
	if content == "" {
		return content, false
	}
	var b strings.Builder
	b.Grow(len(content))
	inBlock := false
	changed := false
	for start := 0; start < len(content); {
		relativeEnd := strings.IndexByte(content[start:], '\n')
		var raw string
		ending := ""
		if relativeEnd < 0 {
			raw = content[start:]
			start = len(content)
		} else {
			raw = content[start : start+relativeEnd]
			ending = "\n"
			start += relativeEnd + 1
		}
		if strings.HasSuffix(raw, "\r") {
			raw = raw[:len(raw)-1]
			ending = "\r" + ending
		}
		line, lineChanged, nextInBlock := redactLine(raw, inBlock, preserveDiffPrefix)
		if lineChanged {
			changed = true
		}
		b.WriteString(line)
		b.WriteString(ending)
		inBlock = nextInBlock
	}
	return b.String(), changed
}

func redactLine(line string, inBlock, preserveDiffPrefix bool) (string, bool, bool) {
	prefix := ""
	body := line
	if preserveDiffPrefix && len(line) > 0 {
		switch line[0] {
		case '+', '-', ' ', '\\':
			prefix, body = line[:1], line[1:]
		}
	}
	if inBlock {
		next := !privateKeyEnd.MatchString(body)
		out := prefix + privateKeyMarker
		return out, out != line, next
	}
	if begin := privateKeyBegin.FindStringIndex(body); begin != nil {
		if privateKeyEnd.MatchString(body[begin[1]:]) {
			newBody := privateKeyBlock.ReplaceAllString(body, privateKeyMarker)
			out := prefix + redactLineValues(newBody)
			return out, out != line, false
		}
		newBody := body[:begin[0]] + privateKeyMarker
		out := prefix + redactLineValues(newBody)
		return out, true, true
	}
	newBody := redactLineValues(body)
	out := prefix + newBody
	return out, out != line, false
}

func redactLineValues(line string) string {
	out := line
	for _, item := range lineReplacements {
		out = item.re.ReplaceAllString(out, item.repl)
	}
	return out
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
		} else if room := maxBytes - len(marker); room < 0 {
			out = trimUTF8Bytes(marker, maxBytes)
		} else {
			out = trimUTF8Bytes(out, room) + marker
		}
	}
	return out, changed
}

// trimUTF8Bytes returns a prefix of value no longer than maxBytes without
// splitting a multibyte UTF-8 rune.
func trimUTF8Bytes(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}
