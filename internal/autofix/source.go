package autofix

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

// OriginalReview carries the verified findings from the initial review so the
// read-only re-review can verify that the candidate patch addresses those
// issues and nothing unrelated. It is untrusted model output and is supplied to
// the reviewer only inside delimited untrusted review material.
type OriginalReview struct {
	Summary          string
	Verdict          review.Verdict
	Findings         []review.Finding
	PreviousFindings []review.PreviousFinding
}

// OriginalReviewFromResult captures the review summary, verdict, and verified
// findings for re-review and patch-scope gating.
func OriginalReviewFromResult(result review.ReviewResult) *OriginalReview {
	return &OriginalReview{
		Summary:          result.Summary,
		Verdict:          result.Verdict,
		Findings:         append([]review.Finding(nil), result.Findings...),
		PreviousFindings: append([]review.PreviousFinding(nil), result.PreviousFindings...),
	}
}

// StaticSource supplies pre-collected, already delimited review context for a
// read-only re-review of a committed auto-fix patch.
type StaticSource struct {
	Context review.ReviewContext
}

// Collect returns the configured review context after cancellation checks.
func (s StaticSource) Collect(ctx context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			class := review.ClassCanceled
			if errors.Is(err, context.DeadlineExceeded) {
				class = review.ClassTimeout
			}
			return review.ReviewContext{}, review.WrapError(class, "autofix.rereview.source", err)
		}
	}
	collected := s.Context
	collected.Text = append([]review.LabeledText(nil), s.Context.Text...)
	collected.Attachments = append([]review.Attachment(nil), s.Context.Attachments...)
	collected.Limitations = append([]string(nil), s.Context.Limitations...)
	if s.Context.Git != nil {
		git := *s.Context.Git
		collected.Git = &git
	}
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "autofix.rereview.source", err)
	}
	return collected, nil
}

// PatchContext builds the review context for a candidate fix patch, including
// the original review findings as a separate untrusted evidence block.
func PatchContext(workspaceDir string, patch workspace.FixPatch, original *OriginalReview) review.ReviewContext {
	files := "(no changed files)"
	if len(patch.Files) > 0 {
		files = strings.Join(patch.Files, "\n")
	}
	collected := review.ReviewContext{
		Workspace: workspaceDir,
		Git: &review.GitScope{
			BaseSHA: patch.BaseSHA,
			HeadSHA: patch.HeadSHA,
		},
	}
	findingsText, truncated := formatOriginalReview(original)
	collected.Text = append(collected.Text,
		review.LabeledText{Label: "git:changed-files", Text: files},
		review.LabeledText{Label: "review:original-findings", Text: findingsText},
	)
	if truncated {
		collected.Limitations = append(collected.Limitations,
			"The original review findings exceeded the context limit and were truncated; verification is incomplete and delivery must fail closed.")
	}
	if strings.TrimSpace(patch.Stat) != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: patch.Stat})
	}
	if patch.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: patch.Diff})
	}
	if patch.DiffTruncated {
		collected.Limitations = append(collected.Limitations, "The auto-fix patch diff exceeded the output limit and was truncated; later changes may be missing.")
	}
	redacted := false
	for i, block := range collected.Text {
		mask := privacy.RedactContent
		if block.Label == "git:diff" {
			mask = privacy.RedactDiff
		}
		if cleaned, changed := mask(block.Text); changed {
			collected.Text[i].Text = cleaned
			redacted = true
		}
	}
	if redacted {
		collected.Limitations = append(collected.Limitations, "Sensitive content was redacted from the candidate fix review.")
	}
	return collected
}

func formatOriginalReview(original *OriginalReview) (string, bool) {
	if original == nil {
		return "(no verified issues were supplied)", false
	}
	var b strings.Builder
	if verdict := strings.TrimSpace(string(original.Verdict)); verdict != "" {
		fmt.Fprintf(&b, "Original verdict: %s\n", verdict)
	}
	if summary := strings.TrimSpace(original.Summary); summary != "" {
		fmt.Fprintf(&b, "Original summary: %s\n", summary)
	}
	if len(original.Findings) == 0 {
		b.WriteString("Findings: (none reported)\n")
	} else {
		b.WriteString("Findings:\n")
		for i, finding := range original.Findings {
			fmt.Fprintf(&b, "%d. [%s] %s — %s\n",
				i+1, strings.ToUpper(string(finding.Severity)), finding.Location.String(), strings.TrimSpace(finding.Description))
			if recommendation := strings.TrimSpace(finding.Recommendation); recommendation != "" {
				fmt.Fprintf(&b, "   Recommendation: %s\n", recommendation)
			}
		}
	}
	if len(original.PreviousFindings) > 0 {
		b.WriteString("Previous findings:\n")
		for i, finding := range original.PreviousFindings {
			fmt.Fprintf(&b, "%d. [%s] [%s] %s — %s\n",
				i+1, strings.ToUpper(string(finding.Status)), strings.ToUpper(string(finding.Severity)),
				finding.Location.String(), strings.TrimSpace(finding.Description))
			if recommendation := strings.TrimSpace(finding.Recommendation); recommendation != "" {
				fmt.Fprintf(&b, "   Recommendation: %s\n", recommendation)
			}
			if evidence := strings.TrimSpace(finding.Evidence); evidence != "" {
				fmt.Fprintf(&b, "   Evidence: %s\n", evidence)
			}
		}
	}
	text := b.String()
	const maxBytes = 16 * 1024
	if len(text) > maxBytes {
		return truncateUTF8(text, maxBytes) + "\n(original findings truncated)\n", true
	}
	return text, false
}

func truncateUTF8(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// ReReviewRequest builds the trusted request for a read-only re-review of a
// committed auto-fix patch.
func ReReviewRequest(base review.ReviewRequest, patch workspace.FixPatch) review.ReviewRequest {
	metadata := make(map[string]string, len(base.Metadata)+1)
	for key, value := range base.Metadata {
		metadata[key] = value
	}
	metadata["input_mode"] = "auto-fix-re-review"
	request := base
	request.ID = base.ID + "-fix-rereview"
	request.Subject = fmt.Sprintf("%s guarded auto-fix patch", strings.TrimSpace(base.Subject))
	request.Title = base.Title
	request.Metadata = metadata
	request.Instructions = fmt.Sprintf(
		"Re-review the guarded auto-fix patch for %s from commit %s to commit %s. "+
			"Verify that every changed file and behavior addresses only the verified issues in the untrusted `review:original-findings` block. "+
			"Reject unrelated, speculative, or out-of-scope changes and report them as findings; verify that the patch introduces no regressions or secret exposure. "+
			"Report only actionable findings with exact locations and include validated structured findings and limitations in the required versioned minao-review envelope; the runner generates canonical Markdown and the verdict line. "+
			"Do not modify files, commit, push, or post comments; this is a read-only verification review.",
		strings.TrimSpace(base.Subject), patch.BaseSHA, patch.HeadSHA,
	)
	return request
}
