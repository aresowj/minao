package repoctx

import (
	"context"
	"fmt"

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
