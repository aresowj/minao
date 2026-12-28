package repoctx

import (
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

const (
	// MaxPRTitleBytes bounds a pinned pull request title.
	MaxPRTitleBytes = 512
	// MaxPRBodyBytes bounds a pinned pull request description.
	MaxPRBodyBytes = 16 * 1024
	// MaxLinkedRequirements bounds linked requirement records kept in context.
	MaxLinkedRequirements = 5
	// MaxLinkedTitleBytes bounds one linked requirement title.
	MaxLinkedTitleBytes = 512
	// MaxLinkedBodyBytes bounds one linked requirement description.
	MaxLinkedBodyBytes = 4 * 1024
	// MaxLinkedURLBytes bounds one linked requirement URL.
	MaxLinkedURLBytes = 2048
	// MaxPRIntentNotes bounds coverage notes stored with pinned PR intent.
	MaxPRIntentNotes = 10
)

// LinkedRequirement is one referenced issue or requirement pinned alongside a
// pull request description. All fields are untrusted target content.
type LinkedRequirement struct {
	Number     int    `json:"number,omitempty"`
	Repository string `json:"repository,omitempty"`
	URL        string `json:"url,omitempty"`
	Title      string `json:"title,omitempty"`
	Body       string `json:"body,omitempty"`
}

// PRIntent is the bounded, pinned pull request intent and linked requirements
// captured during target preparation. It is stored in CI phase state without
// credentials and rendered as untrusted labeled text blocks.
type PRIntent struct {
	Title         string              `json:"title,omitempty"`
	Body          string              `json:"body,omitempty"`
	BodyTruncated bool                `json:"body_truncated,omitempty"`
	Linked        []LinkedRequirement `json:"linked,omitempty"`
	Notes         []string            `json:"notes,omitempty"`
	Limitations   []string            `json:"limitations,omitempty"`
}

// Validate checks bounds and control characters for persisted PR intent.
func (p PRIntent) Validate() error {
	const op = "repoctx.PRIntent.Validate"
	if len(p.Title) > MaxPRTitleBytes*4 || strings.ContainsRune(p.Title, 0) {
		return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("PR title is too long or contains NUL"))
	}
	if len(p.Body) > MaxPRBodyBytes*4 || strings.ContainsRune(p.Body, 0) {
		return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("PR description is too long or contains NUL"))
	}
	if len(p.Linked) > MaxLinkedRequirements*2 {
		return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("too many linked requirements"))
	}
	for i, issue := range p.Linked {
		if issue.Number < 0 || issue.Number > 1_000_000_000 {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("linked[%d] has an invalid number", i))
		}
		if len(issue.Repository) > 256 || len(issue.URL) > MaxLinkedURLBytes*2 ||
			len(issue.Title) > MaxLinkedTitleBytes*4 || len(issue.Body) > MaxLinkedBodyBytes*4 {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("linked[%d] exceeds size limits", i))
		}
		if strings.ContainsRune(issue.Repository+issue.URL+issue.Title+issue.Body, 0) {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("linked[%d] contains NUL", i))
		}
	}
	if len(p.Notes) > MaxPRIntentNotes*2 {
		return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("too many PR intent notes"))
	}
	for i, note := range p.Notes {
		if len(note) > 1024 || strings.ContainsRune(note, 0) {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("notes[%d] is too long or contains NUL", i))
		}
	}
	for i, limitation := range p.Limitations {
		if len(limitation) > 1024 || strings.ContainsRune(limitation, 0) {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("limitations[%d] is too long or contains NUL", i))
		}
	}
	return nil
}

// Blocks renders the pinned PR description, linked requirements, and coverage
// notes as untrusted labeled text. The PR title is rendered by WrapPinned so
// integrations can keep the existing pr:title block stable.
func (p PRIntent) Blocks() []review.LabeledText {
	var blocks []review.LabeledText
	if strings.TrimSpace(p.Body) != "" {
		var b strings.Builder
		b.WriteString("Pinned pull request description captured at preparation.\n")
		b.WriteString("Description:\n")
		b.WriteString(p.Body)
		blocks = append(blocks, review.LabeledText{Label: "pr:description", Text: strings.TrimRight(b.String(), "\n")})
	}
	for _, issue := range p.Linked {
		var b strings.Builder
		label := "pr:linked-requirement"
		if issue.Number > 0 {
			label = fmt.Sprintf("pr:linked-requirement:%d", issue.Number)
			repo := issue.Repository
			if repo == "" {
				repo = "this repository"
			}
			fmt.Fprintf(&b, "Linked requirement #%d in %s\n", issue.Number, repo)
		} else {
			b.WriteString("Linked requirement\n")
		}
		if issue.URL != "" {
			fmt.Fprintf(&b, "URL: %s\n", issue.URL)
		}
		if issue.Title != "" {
			fmt.Fprintf(&b, "Title: %s\n", issue.Title)
		}
		b.WriteString("Description:\n")
		if strings.TrimSpace(issue.Body) == "" {
			b.WriteString("(empty)\n")
		} else {
			b.WriteString(issue.Body)
			if !strings.HasSuffix(issue.Body, "\n") {
				b.WriteString("\n")
			}
		}
		blocks = append(blocks, review.LabeledText{Label: label, Text: strings.TrimRight(b.String(), "\n")})
	}
	var coverage []string
	if p.BodyTruncated {
		coverage = append(coverage, fmt.Sprintf("PR description was truncated at the %d-byte context limit.", MaxPRBodyBytes))
	}
	for _, note := range p.Notes {
		if strings.TrimSpace(note) != "" {
			coverage = append(coverage, sanitizeOneLine(note))
		}
	}
	for _, limitation := range p.Limitations {
		if strings.TrimSpace(limitation) != "" {
			coverage = append(coverage, sanitizeOneLine(limitation))
		}
	}
	if len(coverage) > 0 {
		blocks = append(blocks, review.LabeledText{
			Label: "pr:coverage",
			Text:  "PR context coverage:\n- " + strings.Join(coverage, "\n- "),
		})
	}
	return blocks
}

// LimitationsList returns the review limitations associated with pinned PR
// intent (truncated descriptions, skipped/unavailable linked requirements,
// and explicit intent limitations). Coverage notes representing incomplete
// requested context are promoted so approval is withheld when they occur.
func (p PRIntent) LimitationsList() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(value string) {
		trimmed := sanitizeOneLine(value)
		if trimmed == "" || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		out = append(out, truncateUTF8Bytes(trimmed, 400))
	}
	if p.BodyTruncated {
		add(fmt.Sprintf("PR description was truncated at the %d-byte context limit", MaxPRBodyBytes))
	}
	for _, note := range p.Notes {
		add(note)
	}
	for _, limitation := range p.Limitations {
		add(limitation)
	}
	return out
}
