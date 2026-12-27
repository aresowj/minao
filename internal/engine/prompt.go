package engine

import (
	"github.com/aresowj/minao/internal/prompt"
	"github.com/aresowj/minao/internal/review"
)

func (e *Engine) composePrompt(request review.ReviewRequest, material review.ReviewContext) (prompt.Composition, error) {
	return e.composePromptStage(request, material, e.opts.Prompt, "", "", "")
}

func (e *Engine) composePromptStage(request review.ReviewRequest, material review.ReviewContext, opts PromptOptions, mode review.VerificationMode, stage, role string) (prompt.Composition, error) {
	input := prompt.Input{
		Request:             request,
		Context:             material,
		ProjectInstructions: opts.ProjectInstructions,
		Focus:               opts.Focus,
		Criteria:            opts.Criteria,
		InstructionsFile:    opts.InstructionsFile,
		BackendGuidance:     opts.BackendGuidance,
		VerificationMode:    mode,
		VerificationStage:   stage,
		SpecialistRole:      role,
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
