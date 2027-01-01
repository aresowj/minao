package engine

import (
	"github.com/aresowj/minao/internal/prompt"
	"github.com/aresowj/minao/internal/review"
)

func (e *Engine) composePrompt(request review.ReviewRequest, material review.ReviewContext) (prompt.Composition, error) {
	input := prompt.Input{
		Request:             request,
		Context:             material,
		ProjectInstructions: e.opts.Prompt.ProjectInstructions,
		PathRules:           e.opts.Prompt.PathRules,
		Focus:               e.opts.Prompt.Focus,
		Criteria:            e.opts.Prompt.Criteria,
		InstructionsFile:    e.opts.Prompt.InstructionsFile,
		BackendGuidance:     e.opts.Prompt.BackendGuidance,
	}
	composed, err := e.compose(input)
	if err != nil {
		if review.ErrorClassOf(err) == review.ClassInternal {
			return prompt.Composition{}, review.WrapError(review.ClassInvalidRequest, "engine.prompt", err)
		}
		return prompt.Composition{}, err
	}
	return composed, nil
}
