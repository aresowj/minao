package autofix

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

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

// PatchContext builds the review context for a candidate fix patch.
func PatchContext(workspaceDir string, patch workspace.FixPatch) review.ReviewContext {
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
	collected.Text = append(collected.Text, review.LabeledText{Label: "git:changed-files", Text: files})
	if strings.TrimSpace(patch.Stat) != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: patch.Stat})
	}
	if patch.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: patch.Diff})
	}
	if patch.DiffTruncated {
		collected.Limitations = append(collected.Limitations, "The auto-fix patch diff exceeded the output limit and was truncated; later changes may be missing.")
	}
	return collected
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
			"Verify that the patch addresses only verified issues, introduces no regressions or secret exposure, "+
			"and makes no unrelated changes. Report only actionable findings with exact locations and end with the required review verdict line. "+
			"Do not modify files, commit, push, or post comments; this is a read-only verification review.",
		strings.TrimSpace(base.Subject), patch.BaseSHA, patch.HeadSHA,
	)
	return request
}
