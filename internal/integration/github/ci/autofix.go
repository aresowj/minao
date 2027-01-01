package ci

import (
	"context"

	"github.com/aresowj/minao/internal/autofix"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

func (r *Runner) deliverLocalFix(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, snapshot *workspace.Snapshot, fixAuth FixAuthorization, original *autofix.OriginalReview, observer review.Observer) error {
	return autofix.Deliver(ctx, autofix.Options{
		Exclusions:     cfg.InputExclusions(),
		Snapshot:       snapshot,
		Grant:          fixAuth.Grant,
		OriginalReview: original,
		ReReview: func(reviewCtx context.Context, patch workspace.FixPatch, original *autofix.OriginalReview) (review.ReviewResult, error) {
			return r.reReviewFixPatch(reviewCtx, state, cfg, reg, profile, profileName, promptOptions, snapshot.Dir(), patch, original, observer)
		},
	})
}

func (r *Runner) reReviewFixPatch(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, workspaceDir string, patch workspace.FixPatch, original *autofix.OriginalReview, observer review.Observer) (review.ReviewResult, error) {
	readOnlyAuth := FixAuthorization{
		Requested:  state.AutoFixRequested,
		Authorized: false,
		Grant:      state.FixGrant,
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   r.discovery(),
		Source:      autofix.StaticSource{Context: autofix.PatchContext(workspaceDir, patch, original)},
		BackendFor:  r.backendResolver(cfg, reg, state, &readOnlyAuth),
		Diagnostics: r.opts.Stderr,
		Observer:    observer,
		Profile:     profile,
		ProfileName: profileName,
		Prompt:      promptOptions,
	})
	if err != nil {
		return review.ReviewResult{}, err
	}
	runOpts := engine.RunOptions{
		Profile:     profile,
		ProfileName: profileName,
		Check:       provider.CheckOptions{FreshOpenCode: r.envBool("MINAO_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")},
	}
	if !state.ProfileRoute {
		runOpts.ExplicitProvider = state.Provider
		runOpts.ExplicitModel = state.Model
	}
	outcome, runErr := eng.Run(ctx, autofix.ReReviewRequest(state.Request, patch), runOpts, observer)
	return outcome.Result, runErr
}
