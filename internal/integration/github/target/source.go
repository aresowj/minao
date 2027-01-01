package target

import (
	"context"
	"errors"
	"strings"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/review"
)

// scopeSource turns one resolved GitHub change scope into review material.
type scopeSource struct {
	scope       gitinput.ScopeResult
	workspace   string
	limitations []string
}

func (s scopeSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, sourceContextError("github.scope", err)
	}
	collected := changesContext(s.scope.Changes)
	collected.Workspace = s.workspace
	collected.Git = &review.GitScope{
		BaseSHA: s.scope.BaseSHA,
		HeadSHA: s.scope.HeadSHA,
	}
	collected.Limitations = append(collected.Limitations, s.limitations...)
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return collected, nil
}

func changesContext(changes gitinput.ChangeSet) review.ReviewContext {
	files := "(no reviewable changes)"
	if len(changes.Files) > 0 {
		files = strings.Join(changes.Files, "\n")
	}
	reviewChanges, changeLimitations := changes.ReviewChanges()
	collected := review.ReviewContext{
		Units:       append([]review.ReviewUnit(nil), changes.Units...),
		Coverage:    cloneCoverage(changes.Coverage),
		Changes:     reviewChanges,
		Limitations: changeLimitations,
	}
	collected.Text = append(collected.Text, review.LabeledText{Label: "git:changed-files", Text: files})
	if changes.Stat != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: changes.Stat})
	}
	if changes.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: changes.Diff})
	}
	return collected
}

func cloneCoverage(c *review.Coverage) *review.Coverage {
	if c == nil {
		return nil
	}
	copy := *c
	return &copy
}

func sourceContextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}
