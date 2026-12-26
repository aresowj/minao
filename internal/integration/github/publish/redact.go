package publish

import "regexp"

// Redactor masks caller-known private details in review bodies, status
// comments and recorded failure messages before they leave the process.
type Redactor interface {
	Redact(string) string
}

// RedactFunc adapts a function to Redactor.
type RedactFunc func(string) string

// Redact calls f when non-nil.
func (f RedactFunc) Redact(value string) string {
	if f == nil {
		return value
	}
	return f(value)
}

// redactText applies a custom redactor (when provided) and built-in credential
// patterns. Built-in masking always runs so callers cannot accidentally publish
// common token shapes.
func redactText(value string, custom Redactor) string {
	if value == "" {
		return value
	}
	if custom != nil {
		value = custom.Redact(value)
	}
	value = privateKeyPattern.ReplaceAllString(value, "[REDACTED PRIVATE KEY]")
	value = bearerPattern.ReplaceAllString(value, "${1}[REDACTED]")
	value = tokenPattern.ReplaceAllString(value, "[REDACTED]")
	value = authHeaderPattern.ReplaceAllString(value, "${1}[REDACTED]")
	value = keyValuePattern.ReplaceAllString(value, "${1}[REDACTED]")
	return value
}

var (
	privateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerPattern     = regexp.MustCompile(`(?i)(Bearer[ \t]+)[A-Za-z0-9._~+/=-]{4,}`)
	authHeaderPattern = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization[ \t]*[:=][ \t]*["']?)(?:[A-Za-z][A-Za-z0-9._-]*[ \t]+)?\S+`)
	tokenPattern      = regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|AIza[A-Za-z0-9_-]{10,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}`)
	keyValuePattern   = regexp.MustCompile(`(?i)\b((?:api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|token|password|passwd|secret|authorization)[ \t]*[:=][ \t]*["']?)([A-Za-z0-9._~+/=-]{4,})`)
)
