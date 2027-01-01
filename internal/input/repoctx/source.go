package repoctx

import (
	"context"
	"fmt"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

// TreeFunc builds the pinned file tree used for repository context. For
// staged targets it must return the index tree, never a working-tree view.
type TreeFunc func(context.Context) (FileTree, error)

// Wrap returns an InputSource that appends bounded repository context to the
// base source when collection succeeds. Collection failures other than
// cancellation degrade to an explicit limitation instead of failing the
// review.
func Wrap(base review.InputSource, exclusions []string, changes []string, tree TreeFunc) review.InputSource {
	return repoContextInput{base: base, exclusions: exclusions, changes: changes, tree: tree}
}

type repoContextInput struct {
	base       review.InputSource
	exclusions []string
	changes    []string
	tree       TreeFunc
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
	if len(s.changes) == 0 || s.tree == nil {
		return collected, nil
	}
	fileTree, err := s.tree(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return review.ReviewContext{}, review.WrapError(review.ErrorClassOf(ctxErr), "repoctx.source", ctxErr)
		}
		collected.Limitations = append(collected.Limitations, limitationMessage("repository context unavailable", err))
		return collected, validateContext(collected)
	}
	policy, err := privacy.NewPolicy(s.exclusions)
	if err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "repoctx.exclusions", err)
	}
	result, err := Collect(ctx, Request{
		Policy:       policy,
		Tree:         fileTree,
		ChangedFiles: s.changes,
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
