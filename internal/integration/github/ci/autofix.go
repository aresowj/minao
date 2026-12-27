package ci

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/autofix"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

func (r *Runner) deliverLocalFix(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, snapshot *workspace.Snapshot, fixAuth FixAuthorization, observer review.Observer) autofix.Result {
	return autofix.Deliver(ctx, autofix.Options{
		Snapshot: snapshot,
		Grant:    fixAuth.Grant,
		ReReview: func(reviewCtx context.Context, patch workspace.FixPatch) (review.ReviewResult, error) {
			return r.reReviewFixPatch(reviewCtx, state, cfg, reg, profile, profileName, promptOptions, snapshot.Dir(), patch, observer)
		},
	})
}

func (r *Runner) reReviewFixPatch(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, workspaceDir string, patch workspace.FixPatch, observer review.Observer) (review.ReviewResult, error) {
	readOnlyAuth := FixAuthorization{
		Requested:  state.AutoFixRequested,
		Authorized: false,
		Grant:      state.FixGrant,
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   r.discovery(),
		Source:      autofix.StaticSource{Context: autofix.PatchContext(workspaceDir, patch)},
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

func (r *Runner) actionFixOutcome(ctx context.Context, state *PhaseState, liveHead string) (*review.FixOutcome, error) {
	if state == nil {
		return &review.FixOutcome{
			Status:     review.FixStatusFailedVerification,
			ReasonCode: autofix.ReasonBranchInvalid,
			Reason:     "auto-fix phase state is unavailable",
		}, review.WrapError(review.ClassIncomplete, "ci.resume.fix", errors.New("auto-fix phase state is unavailable"))
	}
	if strings.EqualFold(liveHead, state.HeadSHA) {
		changes, err := workspace.DetectChanges(ctx, state.Workspace, state.HeadSHA)
		if err != nil {
			reason := "auto-fix workspace inspection failed: " + err.Error()
			return &review.FixOutcome{
				Status:     review.FixStatusFailedVerification,
				ReasonCode: autofix.ReasonChangesFailed,
				Reason:     safeMessage(errors.New(reason), r.secretValues()),
			}, review.WrapError(review.ClassIncomplete, "ci.resume.fix", err)
		}
		if !changes.Empty() {
			reason := "auto-fix action left uncommitted or unpushed changes; refusing silent cleanup"
			if changes.HeadChanged {
				reason = "auto-fix action committed changes without pushing them; refusing silent cleanup"
			}
			files := make([]string, 0, len(changes.Files))
			for _, file := range changes.Files {
				files = append(files, file.Path)
			}
			return &review.FixOutcome{
				Status:       review.FixStatusFailedVerification,
				ReasonCode:   autofix.ReasonPatchInvalid,
				Reason:       safeMessage(errors.New(reason), r.secretValues()),
				ChangedFiles: files,
			}, review.WrapError(review.ClassIncomplete, "ci.resume.fix", errors.New(reason))
		}
		return &review.FixOutcome{Status: review.FixStatusNoFixes}, nil
	}
	// A live head advance was already verified as a descendant of the prepared
	// head and checked out as the workspace HEAD.
	return &review.FixOutcome{
		Status:    review.FixStatusDelivered,
		CommitSHA: strings.ToLower(liveHead),
		RemoteSHA: strings.ToLower(liveHead),
	}, nil
}

func (r *Runner) verifyActionFixDelivery(ctx context.Context, state *PhaseState, liveHead string) error {
	if state == nil || !state.AutoFix || !state.FixGrant.AllowFix {
		return errors.New("auto-fix was not authorized")
	}
	if err := r.verifyPushedFixHead(ctx, state.Workspace, state.HeadSHA, liveHead); err != nil {
		return err
	}
	target := "refs/heads/" + state.HeadRef
	remoteHead, err := r.gitRemoteRef(ctx, state.Workspace, "origin", target)
	if err != nil {
		return fmt.Errorf("verify remote fix head: %w", err)
	}
	if !strings.EqualFold(remoteHead, liveHead) {
		return fmt.Errorf("remote branch %s is %s, expected pushed fix %s", state.HeadRef, remoteHead, liveHead)
	}
	changes, err := workspace.DetectChanges(ctx, state.Workspace, liveHead)
	if err != nil {
		return fmt.Errorf("inspect action fix workspace: %w", err)
	}
	if !changes.Empty() {
		return errors.New("action fix workspace has uncommitted or unpushed changes")
	}
	return nil
}
