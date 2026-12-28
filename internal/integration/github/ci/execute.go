package ci

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/autofix"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

// Execute runs the local (non-action) review chain, publishes through one
// durable status handle, and pushes guarded snapshot fixes after publication.
func (r *Runner) Execute(ctx context.Context, req RunRequest) (RunResult, error) {
	return r.runPhase(ctx, req, false)
}

// Resume finalizes an OAuth/WIF Claude composite execution through Go,
// including provider failover through local backends and publication.
func (r *Runner) Resume(ctx context.Context, req RunRequest) (RunResult, error) {
	return r.runPhase(ctx, req, true)
}

func (r *Runner) runPhase(ctx context.Context, req RunRequest, actionMode bool) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	phase := "execute"
	if actionMode {
		phase = "resume"
	}
	if err := ctx.Err(); err != nil {
		return RunResult{Phase: phase}, wrapContext("ci."+phase, err)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	state, err := r.loadRunnerState(stateDir)
	if err != nil {
		if workspaceDir, workspaceErr := cleanAbsPath(req.Workspace, "workspace"); workspaceErr == nil {
			r.neutralizeWorkspaceHooksOnStateFailure(workspaceDir)
		}
		return RunResult{Phase: phase}, err
	}
	if err := validateRunPaths(stateDir, &state, req.TrustedRoot, req.PolicyRoot, req.Workspace); err != nil {
		return RunResult{Phase: phase}, err
	}
	if state.SkipReason != "" || state.AuthMode == AuthModeSkip || state.Phase == PhaseSkipped {
		return RunResult{Phase: phase, Reason: state.SkipReason}, invalid("ci."+phase, "prepared state is skipped and cannot execute")
	}
	if state.Finalized || state.Phase == PhaseCompleted || state.Phase == PhaseFailed || state.Phase == PhaseCanceled {
		return RunResult{Phase: phase, Reason: "phase state is already terminal"}, invalid("ci."+phase, "review phase was already finalized")
	}
	if actionMode {
		if state.AuthMode != AuthModeOAuth && state.AuthMode != AuthModeWIF {
			return RunResult{Phase: phase}, invalid("ci.resume", "prepared auth mode %q does not use the Claude action path", state.AuthMode)
		}
	} else if state.AuthMode != AuthModeLocal {
		return RunResult{Phase: phase}, invalid("ci.execute", "prepared auth mode %q does not use the local execution path", state.AuthMode)
	}
	legacyProfileState := state.Version == legacyStateVersionV1 && strings.TrimSpace(state.Profile) != ""
	baseSettings := provider.Settings{
		Provider: state.Provider,
		Model:    state.Model,
		Effort:   state.Effort,
	}
	if state.ProfileRoute {
		baseSettings.Provider = ""
		baseSettings.Model = ""
		baseSettings.Effort = state.EffortOverride
	}
	if legacyProfileState {
		// Legacy v1 state predates snapshots. Reconstruct its profile binding
		// from trusted configuration before any head or publication work.
		baseSettings.Profile = state.Profile
	}
	explicitSettings, err := r.envSettings(baseSettings)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".config", err)
	}
	cfg, err := r.loadConfig(ctx, state.PolicyRoot, state.Workspace, explicitSettings)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".config", err)
	}
	if state.Version == legacyStateVersionV1 {
		if err := migrateLegacyProfileState(&state, cfg); err != nil {
			return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".profile", err)
		}
	}
	client, err := r.githubClient()
	if err != nil {
		return RunResult{Phase: phase}, wrapClass(err, review.ClassInvalidRequest, "ci."+phase)
	}
	// Delayed SHA changes must fail closed before any model work or publication.
	// A successful Claude auto-fix action is the one expected writer; allow the
	// PR head to advance only to a pushed commit descended from the prepared
	// head and checked out as the workspace HEAD.
	live, err := intake.FetchPullRequest(ctx, client, state.Repository, state.PRNumber)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci."+phase+".head", err)
	}
	actionSucceeded := false
	if actionMode {
		outcome := strings.ToLower(strings.TrimSpace(req.ActionOutcome))
		actionSucceeded = outcome == "" || outcome == "success"
	}
	expectedHeadSHA := state.HeadSHA
	if live.HeadSHA != state.HeadSHA {
		var verifyErr error
		if actionMode && state.AutoFix && state.FixGrant.AllowFix && actionSucceeded {
			if workspaceErr := r.validateActionWorkspace(ctx, stateDir, &state); workspaceErr != nil {
				verifyErr = fmt.Errorf("auto-fix workspace validation failed: %w", workspaceErr)
			} else {
				verifyErr = r.verifyActionFixDelivery(ctx, &state, live.HeadSHA)
			}
		} else {
			verifyErr = errors.New("head advanced without an eligible successful auto-fix action")
		}
		if verifyErr != nil {
			reason := fmt.Sprintf("PR head moved from %s to %s; review was not run", state.HeadSHA, live.HeadSHA)
			r.markFailure(ctx, stateDir, &state, publish.StatusFailed, reason, 3)
			headErr := fmt.Errorf("%w: %s", ErrHeadMoved, reason)
			if actionMode && state.AutoFix && actionSucceeded {
				headErr = fmt.Errorf("%w (auto-fix head check: %v)", headErr, verifyErr)
			}
			return RunResult{Phase: phase, Status: "failed", Reason: reason},
				review.WrapError(review.ClassUnavailable, "ci."+phase+".head", headErr)
		}
		expectedHeadSHA = live.HeadSHA
	}

	reg := cfg.Registry.Clone()
	rp, err := reg.ValidateProvider(state.Provider)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".route", err)
	}
	if rp.HarnessName != state.Harness {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".route",
			fmt.Errorf("prepared harness %q no longer matches provider %q", state.Harness, state.Provider))
	}
	if state.EffortOverride != "" {
		for name, entry := range reg.Providers {
			entry.Effort = state.EffortOverride
			reg.Providers[name] = entry
		}
	}

	// Validate any action-mode fix checkout target before building snapshots or
	// running remote verification. Local commits or working-tree edits are
	// accepted only on the vetted branch and descended from the pinned head;
	// delivery still routes through runner validation, checks, re-review,
	// commit, and verified push.
	if actionMode && state.AutoFix {
		if err := r.validateActionWorkspace(ctx, stateDir, &state); err != nil {
			return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci.resume.fix",
				fmt.Errorf("auto-fix workspace is not a valid guarded target: %w", err))
		}
	}

	snapshot, source, err := r.buildPhaseSource(ctx, stateDir, &state, client)
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	defer func() { _ = snapshot.Close() }()

	fixAuth := FixAuthorization{Requested: state.AutoFixRequested, Authorized: false, Grant: state.FixGrant}
	if !actionMode && state.AutoFix && state.FixGrant.AllowFix {
		enabledGrant, enableErr := snapshot.EnableFix(ctx, workspace.FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  state.Harness,
			Grant:      state.FixGrant,
		})
		if enableErr != nil {
			if ctx.Err() != nil {
				return RunResult{Phase: phase}, wrapContext("ci."+phase+".fix", ctx.Err())
			}
			return RunResult{Phase: phase}, enableErr
		}
		if enabledGrant.AllowFix && snapshot.FixEnabled() {
			state.FixGrant = enabledGrant
			fixAuth.Authorized = true
		} else {
			reason := firstNonEmpty(snapshot.DenyReason(), enabledGrant.DenyReason, "auto-fix could not be enabled")
			state.AutoFix = false
			state.FixGrant = enabledGrant
			state.AutoFixDeniedReason = reason
			fixAuth.Grant = enabledGrant
		}
	} else if actionMode && state.AutoFix && state.FixGrant.AllowFix {
		// The Claude composite action runs in the workspace; Go only resumes
		// and publishes its evidence, so fallback providers stay read-only.
		fixAuth.Authorized = false
	}

	handlePath := StatusHandlePath(stateDir)
	handle, err := publish.LoadStatusHandle(handlePath)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".status", err)
	}
	meta := publish.RunMetadata{
		Provider:       state.Provider,
		Harness:        state.Harness,
		Model:          state.Model,
		Effort:         state.Effort,
		WorkflowRunURL: r.workflowRunURL(state.Repository, state.RunID),
	}
	pub, err := publish.NewPublisher(publish.PublisherOptions{
		Client:          client,
		Repository:      state.Repository,
		PRNumber:        state.PRNumber,
		ExpectedHeadSHA: expectedHeadSHA,
		Metadata:        meta,
		StatusHandle:    handle,
		Reviewers:       append([]string(nil), state.Reviewers...),
		Trigger:         state.Trigger,
		Actor:           r.env("GITHUB_ACTOR"),
	})
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".publish", err)
	}
	wrappedPub := &ciPublisher{pub: pub}
	observer := r.newObserver()

	var profile *provider.ResolvedProfile
	if state.Profile != "" {
		if state.ProfileSnapshot == nil {
			return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".profile",
				errors.New("prepared profile snapshot is missing"))
		}
		resolved := state.ProfileSnapshot.resolvedProfile()
		profile = &resolved
	}
	profileName := ""
	if profile != nil {
		profileName = state.Profile
	}
	promptOptions := engine.PromptOptions{ProjectInstructions: cfg.ProjectInstructions}
	if profile != nil {
		promptOptions.Focus = profile.Focus
		promptOptions.Criteria = profile.Criteria
	}
	engineOpts := engine.Options{
		Registry:    reg,
		Discovery:   r.discovery(),
		Source:      source,
		BackendFor:  r.backendResolver(cfg, reg, &state, &fixAuth),
		Publisher:   wrappedPub,
		Diagnostics: r.opts.Stderr,
		Observer:    observer,
		Profile:     profile,
		ProfileName: profileName,
		Prompt:      promptOptions,
	}
	if actionMode {
		if r.opts.ActionFor == nil {
			return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci.resume.action", errors.New("Claude action bridge is not configured"))
		}
		bridge, bridgeErr := r.opts.ActionFor(cfg, reg, rp)
		if bridgeErr != nil {
			return RunResult{Phase: phase}, bridgeErr
		}
		engineOpts.Action = bridge
		engineOpts.Worktree = actionWorktreeChecker{primary: snapshot.Dir(), extra: state.Workspace, extraHeadOID: expectedHeadSHA}
	}
	eng, err := engine.New(engineOpts)
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	stepBudget := req.StepBudget
	if stepBudget == 0 && actionMode {
		stepBudget = DefaultStepBudget
	} else if stepBudget == 0 {
		if raw := strings.TrimSpace(r.env("MINAO_STEP_DEADLINE_SECONDS")); raw != "" {
			if seconds, convErr := strconv.Atoi(raw); convErr == nil && seconds > 0 {
				stepBudget = time.Duration(seconds) * time.Second
			}
		}
	}
	runOpts := engine.RunOptions{
		Profile:          profile,
		ProfileName:      profileName,
		Check:            provider.CheckOptions{FreshOpenCode: r.envBool("MINAO_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")},
		StepBudget:       stepBudget,
		TimeoutOverride:  req.TimeoutOverride,
		AuthorizePublish: true,
		AutoFix:          !actionMode && state.AutoFix && snapshot.FixEnabled(),
		FixAuthorized:    !actionMode && fixAuth.Authorized,
		FixGrant:         state.FixGrant,
	}
	if !state.ProfileRoute {
		runOpts.ExplicitProvider = state.Provider
		runOpts.ExplicitModel = state.Model
	}
	if actionMode {
		completion, compErr := actionCompletion(req)
		if compErr != nil {
			return RunResult{Phase: phase}, compErr
		}
		runOpts.ActionCompletion = &completion
	}

	outcome, runErr := eng.Run(ctx, state.Request, runOpts, observer)
	var fixOutcome *review.FixOutcome
	if runErr == nil && outcome.Result.Status == review.StatusCompleted {
		switch {
		case !actionMode && state.AutoFix && snapshot.FixEnabled() && fixAuth.Authorized:
			original := autofix.OriginalReviewFromResult(outcome.Result)
			delivery := r.deliverLocalFix(ctx, &state, cfg, reg, profile, profileName, promptOptions, snapshot, fixAuth, original, observer)
			fixOutcome = &delivery.Outcome
			outcome.Result.AutoFix = fixOutcome
			if delivery.Err != nil {
				runErr = delivery.Err
			}
		case state.AutoFixRequested && !state.AutoFix:
			reason := firstNonEmpty(state.AutoFixDeniedReason, "auto-fix was not authorized for this target")
			fixOutcome = &review.FixOutcome{
				Status:     review.FixStatusDisabled,
				ReasonCode: autofix.ReasonDisabled,
				Reason:     reason,
			}
			outcome.Result.AutoFix = fixOutcome
		case actionMode && state.AutoFixRequested && state.AutoFix:
			actionOutcome, actionErr := r.actionFixOutcome(ctx, stateDir, &state, live.HeadSHA, cfg, reg, profile, profileName, promptOptions, snapshot, fixAuth, outcome.Result, observer)
			fixOutcome = actionOutcome
			outcome.Result.AutoFix = fixOutcome
			if actionErr != nil {
				runErr = actionErr
			}
		}
	}
	runResult := RunResult{
		Phase:          phase,
		Published:      outcome.Published,
		Verdict:        string(outcome.Result.Verdict),
		Status:         string(outcome.Result.Status),
		RequestedEvent: string(wrappedPub.outcome.RequestedEvent),
		SubmittedEvent: string(wrappedPub.outcome.SubmittedEvent),
		Fallback:       wrappedPub.outcome.Fallback,
		Dismissed:      wrappedPub.outcome.Dismissed,
		AutoFix:        fixOutcome,
	}
	if runErr == nil && outcome.Result.Status == review.StatusCompleted {
		state.Phase = PhaseCompleted
		state.Finalized = true
		state.Result = &ResultState{
			Status:         string(outcome.Result.Status),
			Verdict:        string(outcome.Result.Verdict),
			Published:      outcome.Published,
			RequestedEvent: runResult.RequestedEvent,
			SubmittedEvent: runResult.SubmittedEvent,
			Fallback:       runResult.Fallback,
			Dismissed:      runResult.Dismissed,
			AutoFix:        fixOutcome,
		}
		state.FixGrant = fixAuth.Grant
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return runResult, err
		}
		return runResult, nil
	}

	reason := safeMessage(firstError(runErr, context.Canceled), r.secretValues())
	if runErr == nil {
		reason = "review did not complete"
	}
	runResult.Reason = reason
	deliveryFailed := fixOutcome != nil && fixOutcome.Status == review.FixStatusFailedVerification
	if deliveryFailed {
		// The review may already have been published as completed; terminalize
		// the durable status as failed and include the auto-fix failure outcome.
		state.Result = &ResultState{
			Status:   string(review.StatusFailed),
			Verdict:  string(outcome.Result.Verdict),
			ExitCode: engine.ExitCodeFor(runErr),
			Reason:   reason,
			AutoFix:  fixOutcome,
		}
	}
	finalized := wrappedPub.statusUpdated()
	if deliveryFailed && state.StatusHandleWritten {
		updateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		kind := publish.StatusFailed
		if ctx.Err() != nil || errors.Is(runErr, context.Canceled) || review.ErrorClassOf(runErr) == review.ClassCanceled {
			kind = publish.StatusCancelled
		}
		updateErr := r.updateStatusTerminal(updateCtx, stateDir, &state, kind, reason, engine.ExitCodeFor(runErr))
		cancel()
		finalized = updateErr == nil
	}
	if ctx.Err() != nil || errors.Is(runErr, context.Canceled) || review.ErrorClassOf(runErr) == review.ClassCanceled {
		if !finalized {
			r.markFinish(stateDir, &state, PhaseCanceled, &ResultState{
				Status:   string(review.StatusFailed),
				ExitCode: engine.ExitCodeFor(runErr),
				Reason:   reason,
				AutoFix:  fixOutcome,
			}, false)
			return runResult, firstError(runErr, review.WrapError(review.ClassCanceled, "ci."+phase, context.Canceled))
		}
		r.markFinish(stateDir, &state, PhaseCanceled, &ResultState{
			Status:   string(review.StatusFailed),
			ExitCode: engine.ExitCodeFor(runErr),
			Reason:   reason,
			AutoFix:  fixOutcome,
		}, true)
		return runResult, firstError(runErr, review.WrapError(review.ClassCanceled, "ci."+phase, context.Canceled))
	}
	if !finalized && state.StatusHandleWritten {
		updateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := r.updateStatusTerminal(updateCtx, stateDir, &state, publish.StatusFailed, reason, engine.ExitCodeFor(runErr))
		cancel()
		if err == nil {
			finalized = true
		}
	}
	state.Phase = PhaseFailed
	state.Finalized = finalized
	state.FixGrant = fixAuth.Grant
	state.Result = &ResultState{
		Status:   string(review.StatusFailed),
		ExitCode: engine.ExitCodeFor(runErr),
		Reason:   reason,
		AutoFix:  fixOutcome,
	}
	_ = r.saveCheckedState(stateDir, &state, client)
	if runErr == nil {
		runErr = review.WrapError(review.ClassIncomplete, "ci."+phase, errors.New("review did not complete"))
	}
	return runResult, runErr
}

type ciPublisher struct {
	pub     *publish.Publisher
	outcome publish.PublishOutcome
	called  bool
	err     error
}

func (p *ciPublisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	if p == nil || p.pub == nil {
		return review.WrapError(review.ClassPublish, "ci.publish", errors.New("publisher is not configured"))
	}
	out, err := p.pub.PublishWithOutcome(ctx, request, result)
	p.called = true
	p.outcome = out
	p.err = err
	return err
}

func (p *ciPublisher) statusUpdated() bool {
	if p == nil {
		return false
	}
	return p.outcome.StatusUpdated || p.outcome.ReviewSubmitted
}

func actionCompletion(req RunRequest) (engine.ActionCompletion, error) {
	outcome := strings.ToLower(strings.TrimSpace(req.ActionOutcome))
	if outcome == "" {
		outcome = "success"
	}
	completion := engine.ActionCompletion{ExecutionFile: strings.TrimSpace(req.ExecutionFile), ExitCode: req.ActionExitCode}
	switch outcome {
	case "success":
		completion.ExitCode = 0
	case "failure", "failed":
		if completion.ExitCode == 0 {
			completion.ExitCode = 1
		}
	case "timeout", "timed_out":
		completion.TimedOut = true
		completion.ExitCode = 124
	case "canceled", "cancelled":
		completion.Canceled = true
		completion.ExitCode = 130
	case "skipped":
		return completion, invalid("ci.resume", "skipped Claude action outcome cannot be resumed")
	default:
		return completion, invalid("ci.resume", "unsupported action outcome %q", req.ActionOutcome)
	}
	return completion, nil
}
