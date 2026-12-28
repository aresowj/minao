package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/review"
)

// Format selects a rendered output format.
type Format string

const (
	FormatJSON     Format = "json"
	FormatMarkdown Format = "markdown"
)

// ParseFormat parses a format name. Empty input defaults to Markdown.
func ParseFormat(value string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "markdown", "md":
		return FormatMarkdown, nil
	case "json":
		return FormatJSON, nil
	default:
		return "", review.WrapError(review.ClassInvalidRequest, "output.ParseFormat",
			fmt.Errorf("unsupported format %q", value))
	}
}

// Redactor masks private details in rendered output. It matches the Redact
// method exposed by the runtime environment redactor.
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

// RenderOptions configures rendering.
type RenderOptions struct {
	// Redactor masks caller-known private details. Built-in masking of common
	// credential shapes is always applied as well.
	Redactor Redactor
}

// RenderJSON renders a stable, normalized, redacted JSON review result.
func RenderJSON(result review.ReviewResult, opts RenderOptions) ([]byte, error) {
	prepared, err := prepare(result, opts)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(prepared); err != nil {
		return nil, review.WrapError(review.ClassInternal, "output.RenderJSON", err)
	}
	return buf.Bytes(), nil
}

// RenderMarkdown renders a stable Markdown report. The original review
// Markdown is retained verbatim under its own heading (after redaction), while
// limitations and machine status stay in clearly separate sections.
func RenderMarkdown(result review.ReviewResult, opts RenderOptions) (string, error) {
	prepared, err := prepare(result, opts)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s Review\n\n", brand.DisplayName)
	fmt.Fprintf(&b, "- **Status:** %s\n", prepared.Status)
	if prepared.Verdict != "" {
		fmt.Fprintf(&b, "- **Verdict:** %s\n", prepared.Verdict)
	}
	if prepared.AutoFix != nil {
		fmt.Fprintf(&b, "- **Auto-Fix:** %s\n", prepared.AutoFix.Status)
		if prepared.AutoFix.CommitSHA != "" {
			fmt.Fprintf(&b, "- **Auto-Fix Commit:** `%s`\n", prepared.AutoFix.CommitSHA)
		}
		if prepared.AutoFix.RemoteSHA != "" {
			fmt.Fprintf(&b, "- **Auto-Fix Remote:** `%s`\n", prepared.AutoFix.RemoteSHA)
		}
		if prepared.AutoFix.Reason != "" {
			fmt.Fprintf(&b, "- **Auto-Fix Detail:** %s\n", prepared.AutoFix.Reason)
		}
	}
	b.WriteString("\n")

	if prepared.Summary != "" {
		b.WriteString("## Summary\n\n")
		b.WriteString(prepared.Summary)
		if !strings.HasSuffix(prepared.Summary, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	b.WriteString("## Findings\n\n")
	if len(prepared.Findings) == 0 {
		b.WriteString("No structured findings.\n\n")
	} else {
		for _, finding := range prepared.Findings {
			fmt.Fprintf(&b, "- **[%s]** `%s` — %s\n",
				strings.ToUpper(string(finding.Severity)), finding.Location.String(), finding.Description)
			if finding.Recommendation != "" {
				fmt.Fprintf(&b, "  - **Recommendation:** %s\n", finding.Recommendation)
			}
		}
		b.WriteString("\n")
	}

	if len(prepared.PreviousFindings) > 0 {
		b.WriteString("## Previous Findings\n\n")
		for _, finding := range prepared.PreviousFindings {
			fmt.Fprintf(&b, "- **[%s]** `%s` — %s\n",
				strings.ToUpper(string(finding.Severity)), finding.Location.String(), finding.Description)
			fmt.Fprintf(&b, "  - **Status:** %s\n", previousStatusLabel(finding.Status))
			if finding.Recommendation != "" {
				fmt.Fprintf(&b, "  - **Recommendation:** %s\n", finding.Recommendation)
			}
			if finding.Evidence != "" {
				fmt.Fprintf(&b, "  - **Evidence:** %s\n", finding.Evidence)
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## Limitations\n\n")
	if len(prepared.Limitations) == 0 {
		b.WriteString("No limitations reported.\n\n")
	} else {
		for _, limitation := range prepared.Limitations {
			fmt.Fprintf(&b, "- %s\n", limitation)
		}
		b.WriteString("\n")
	}

	if len(prepared.Attempts) > 0 {
		b.WriteString("## Attempts\n\n")
		for _, attempt := range prepared.Attempts {
			b.WriteString(formatAttempt(attempt))
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	if strings.TrimSpace(prepared.Markdown) != "" {
		b.WriteString("## Review\n\n")
		b.WriteString(prepared.Markdown)
		if !strings.HasSuffix(prepared.Markdown, "\n") {
			b.WriteString("\n")
		}
	}

	return strings.TrimRight(b.String(), "\n") + "\n", nil
}

// Render writes a result in the requested format to w. Output is rendered
// completely before writing, so errors never emit partial data to stdout.
func Render(w io.Writer, result review.ReviewResult, format Format, opts RenderOptions) error {
	if w == nil {
		return review.WrapError(review.ClassInternal, "output.Render", fmt.Errorf("writer is nil"))
	}
	switch format {
	case FormatJSON:
		data, err := RenderJSON(result, opts)
		if err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return review.WrapError(review.ClassInternal, "output.Render", err)
		}
		return nil
	case FormatMarkdown:
		markdown, err := RenderMarkdown(result, opts)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, markdown); err != nil {
			return review.WrapError(review.ClassInternal, "output.Render", err)
		}
		return nil
	default:
		return review.WrapError(review.ClassInvalidRequest, "output.Render",
			fmt.Errorf("unsupported format %q", format))
	}
}

func prepare(result review.ReviewResult, opts RenderOptions) (review.ReviewResult, error) {
	prepared := result.Normalize()
	if err := prepared.Validate(); err != nil {
		return review.ReviewResult{}, err
	}
	redactResult(&prepared, opts.Redactor)
	return prepared, nil
}

func redactResult(result *review.ReviewResult, custom Redactor) {
	result.Summary = redactText(result.Summary, custom)
	result.Markdown = redactText(result.Markdown, custom)
	for i := range result.Limitations {
		result.Limitations[i] = redactText(result.Limitations[i], custom)
	}
	for i := range result.Findings {
		finding := &result.Findings[i]
		finding.Location.Path = redactText(finding.Location.Path, custom)
		finding.Description = redactText(finding.Description, custom)
		finding.Recommendation = redactText(finding.Recommendation, custom)
	}
	for i := range result.PreviousFindings {
		finding := &result.PreviousFindings[i]
		finding.Location.Path = redactText(finding.Location.Path, custom)
		finding.Description = redactText(finding.Description, custom)
		finding.Recommendation = redactText(finding.Recommendation, custom)
		finding.Evidence = redactText(finding.Evidence, custom)
	}
	for i := range result.Attempts {
		attempt := &result.Attempts[i]
		attempt.Backend = redactText(attempt.Backend, custom)
		attempt.Model.Provider = redactText(attempt.Model.Provider, custom)
		attempt.Model.ID = redactText(attempt.Model.ID, custom)
		attempt.Model.Effort = redactText(attempt.Model.Effort, custom)
		attempt.Reason = redactText(attempt.Reason, custom)
	}
	if result.AutoFix != nil {
		result.AutoFix.Reason = redactText(result.AutoFix.Reason, custom)
		for i := range result.AutoFix.Checks {
			result.AutoFix.Checks[i].Name = redactText(result.AutoFix.Checks[i].Name, custom)
			result.AutoFix.Checks[i].Reason = redactText(result.AutoFix.Checks[i].Reason, custom)
		}
		for i := range result.AutoFix.ChangedFiles {
			result.AutoFix.ChangedFiles[i] = redactText(result.AutoFix.ChangedFiles[i], custom)
		}
	}
}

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

func formatAttempt(attempt review.Attempt) string {
	var b strings.Builder
	b.WriteString("- ")
	labelParts := make([]string, 0, 2)
	if attempt.Backend != "" {
		labelParts = append(labelParts, "`"+attempt.Backend+"`")
	}
	if model := attempt.Model.String(); model != "" {
		labelParts = append(labelParts, "`"+model+"`")
	}
	if len(labelParts) > 0 {
		b.WriteString(strings.Join(labelParts, " / "))
		b.WriteString(": ")
	}
	b.WriteString(string(attempt.Status))
	if attempt.Verdict.Valid() {
		b.WriteString(", verdict ")
		b.WriteString(string(attempt.Verdict))
	}
	if attempt.DurationMilliseconds > 0 {
		fmt.Fprintf(&b, " (%dms)", attempt.DurationMilliseconds)
	}
	if attempt.Reason != "" {
		b.WriteString(" — ")
		b.WriteString(attempt.Reason)
	}
	return b.String()
}
