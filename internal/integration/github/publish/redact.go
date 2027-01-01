package publish

import "github.com/aresowj/minao/internal/output"

type Redactor = output.Redactor
type RedactFunc = output.RedactFunc

// Status comments and submission errors can bypass review rendering.
func redactText(value string, custom Redactor) string {
	return output.RedactText(value, custom)
}
