package repoctx

import (
	"context"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// ChangesFunc returns the changed-file scope for a wrapped source.
type ChangesFunc func(context.Context) (ChangeSet, error)

// TreeFunc builds the pinned file tree used for repository context. For
// staged targets it must return the index tree, never a working-tree view.
type TreeFunc func(context.Context, ChangeSet) (FileTree, error)

// Wrap returns an InputSource that appends bounded repository context to the
// base source when collection succeeds. Collection failures other than
// cancellation degrade to an explicit limitation instead of failing the
// review.
func Wrap(base review.InputSource, changes ChangesFunc, tree TreeFunc) review.InputSource {
	return repoContextInput{base: base, changes: changes, tree: tree}
}

type repoContextInput struct {
	base    review.InputSource
	changes ChangesFunc
	tree    TreeFunc
}

func (s repoContextInput) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	if s.base == nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInternal, "repoctx.source", fmt.Errorf("base input source is nil"))
	}
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(err), "repoctx.source", err)
	}
	if s.changes == nil || s.tree == nil {
		return collected, nil
	}
	changeSet, err := s.changes(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(ctxErr), "repoctx.source", ctxErr)
		}
		collected.Limitations = append(collected.Limitations, limitationMessage("repository context unavailable", err))
		return collected, validateContext(collected)
	}
	if len(changeSet.Files) == 0 {
		return collected, nil
	}
	fileTree, err := s.tree(ctx, changeSet)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(ctxErr), "repoctx.source", ctxErr)
		}
		collected.Limitations = append(collected.Limitations, limitationMessage("repository context unavailable", err))
		return collected, validateContext(collected)
	}
	result, err := Collect(ctx, Request{
		Tree:         fileTree,
		ChangedFiles: changeSet.Files,
		Diff:         changeSet.Diff,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(ctxErr), "repoctx.source", ctxErr)
		}
		collected.Limitations = append(collected.Limitations, limitationMessage("repository context unavailable", err))
		return collected, validateContext(collected)
	}
	result.Append(&collected)
	return collected, validateContext(collected)
}

// CommitsFunc returns pinned branch commits for a review range.
type CommitsFunc func(context.Context) ([]Commit, bool, error)

// Commit is one bounded commit summary captured from a pinned range.
type Commit struct {
	SHA     string
	Subject string
}

// PinnedOptions configures pinned PR and branch context wrapping. All
// revisions must already be resolved immutable commit IDs by the caller.
type PinnedOptions struct {
	Title      string
	TitleLabel string
	Intent     *PRIntent
	BaseSHA    string
	HeadSHA    string
	Commits    CommitsFunc
}

// WrapPinned appends pinned PR title/intent/linked requirements and bounded
// branch commit summaries to a source. Configuration metadata is untrusted
// text, and failures degrade to explicit limitations except cancellation.
func WrapPinned(base review.InputSource, opts PinnedOptions) review.InputSource {
	return pinnedInput{base: base, opts: opts}
}

type pinnedInput struct {
	base review.InputSource
	opts PinnedOptions
}

func (s pinnedInput) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	if s.base == nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInternal, "repoctx.pinned", fmt.Errorf("base input source is nil"))
	}
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(err), "repoctx.pinned", err)
	}
	label := strings.TrimSpace(s.opts.TitleLabel)
	if label == "" {
		label = "pr:title"
	}
	if title := truncateUTF8Bytes(sanitizeOneLine(s.opts.Title), MaxPRTitleBytes); title != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: label, Text: title})
	}
	if s.opts.Intent != nil {
		collected.Text = append(collected.Text, s.opts.Intent.Blocks()...)
		collected.Limitations = append(collected.Limitations, s.opts.Intent.LimitationsList()...)
	}
	if s.opts.Commits != nil && strings.TrimSpace(s.opts.BaseSHA) != "" && strings.TrimSpace(s.opts.HeadSHA) != "" {
		commits, truncated, err := s.opts.Commits(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(ctxErr), "repoctx.pinned", ctxErr)
			}
			collected.Limitations = append(collected.Limitations, limitationMessage("branch commit context unavailable", err))
		} else if len(commits) > 0 {
			collected.Text = append(collected.Text, BranchCommitsBlock(s.opts.BaseSHA, s.opts.HeadSHA, commits, truncated))
			if truncated {
				collected.Limitations = append(collected.Limitations, "branch commit context was truncated; later commits may be missing")
			}
		}
	}
	return collected, validateContext(collected)
}

// BranchCommitsBlock renders bounded commit summaries from a pinned range.
func BranchCommitsBlock(baseSHA, headSHA string, commits []Commit, truncated bool) review.LabeledText {
	var b strings.Builder
	fmt.Fprintf(&b, "Pinned branch commit range: %s..%s\n", truncateUTF8Bytes(sanitizeOneLine(baseSHA), 80), truncateUTF8Bytes(sanitizeOneLine(headSHA), 80))
	b.WriteString("Commits (newest first):\n")
	for _, commit := range commits {
		sha := truncateUTF8Bytes(sanitizeOneLine(commit.SHA), 16)
		subject := truncateUTF8Bytes(sanitizeOneLine(commit.Subject), 240)
		if subject == "" {
			subject = "(no subject)"
		}
		fmt.Fprintf(&b, "- %s %s\n", sha, subject)
	}
	if truncated {
		b.WriteString("[... more commits omitted ...]\n")
	}
	return review.LabeledText{Label: "git:commits", Text: strings.TrimRight(b.String(), "\n")}
}

func limitationMessage(prefix string, err error) string {
	message := ""
	if err != nil {
		message = sanitizeOneLine(err.Error())
	}
	if message == "" {
		message = "unknown error"
	}
	return truncateUTF8Bytes(prefix+": "+message, 400)
}

func validateContext(collected review.ReviewContext) error {
	if err := collected.Validate(); err != nil {
		return review.WrapError(review.ClassInvalidRequest, "repoctx.context", err)
	}
	return nil
}
