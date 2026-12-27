package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
)

// PreparedAction is opaque prepared state owned by an Action-backed backend.
type PreparedAction interface {
	Close() error
}

// ActionPreparer prepares an isolated backend invocation whose execution is
// completed outside the engine, such as the Claude Code Action.
type ActionPreparer interface {
	PrepareAction(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error)
}

// ActionResumer finalizes evidence from an Action-backed execution.
type ActionResumer interface {
	ResumeAction(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error)
}

// ActionBridge adapts a backend's prepare/finalize pair for Action-backed runs.
type ActionBridge struct {
	Prepare func(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error)
	Resume  func(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error)
}

// PrepareAction invokes the configured prepare hook.
func (b *ActionBridge) PrepareAction(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error) {
	if b == nil || b.Prepare == nil {
		return nil, review.WrapError(review.ClassUnsupported, "engine.action", errors.New("action prepare is not configured"))
	}
	return b.Prepare(ctx, request)
}

// ResumeAction invokes the configured resume hook.
func (b *ActionBridge) ResumeAction(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error) {
	if b == nil || b.Resume == nil {
		return review.ExecutionResult{}, review.WrapError(review.ClassUnsupported, "engine.action", errors.New("action resume is not configured"))
	}
	return b.Resume(ctx, request, prepared, completion)
}

// ActionCompletion carries evidence from an external Action execution.
type ActionCompletion struct {
	ExecutionFile   string
	Stdout          []byte
	Stderr          []byte
	ExitCode        int
	StdoutTruncated bool
	TimedOut        bool
	Canceled        bool
}

// ActionInvocation is isolated prepared state for an external Action-backed
// execution. Call ResumeAction or Close exactly once.
type ActionInvocation struct {
	Request   review.ReviewRequest
	Execution review.ExecutionRequest
	Route     RoutePlan
	Prepared  PreparedAction `json:"-"`

	engine     *Engine
	profile    *effectiveProfile
	material   review.ReviewContext
	opts       RunOptions
	preparedAt time.Time
	budgetEnd  time.Time
	hasBudget  bool
	closed     bool
}

// Close releases prepared resources. Repeated calls are safe.
func (a *ActionInvocation) Close() error {
	if a == nil || a.closed {
		return nil
	}
	a.closed = true
	if a.Prepared == nil {
		return nil
	}
	prepared := a.Prepared
	a.Prepared = nil
	return prepared.Close()
}

// PrepareAction runs the local preparation phase for an Action-backed
// execution (for example Claude Code Action) without starting a model call.
func (e *Engine) PrepareAction(ctx context.Context, request review.ReviewRequest, opts RunOptions, observer review.Observer) (*ActionInvocation, error) {
	if e == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("engine is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.opts.Action == nil {
		return nil, review.WrapError(review.ClassUnsupported, "engine.PrepareAction", errors.New("action bridge is not configured"))
	}
	opts = cloneRunOptions(opts)
	if opts.TimeoutOverride < 0 || opts.StepBudget < 0 || opts.MaxAttempts < 0 {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.PrepareAction", errors.New("limits must not be negative"))
	}
	profile, err := e.effectiveProfile(opts.Profile, opts.ProfileName)
	if err != nil {
		return nil, err
	}
	mode, err := effectiveVerificationMode(opts, profile)
	if err != nil {
		return nil, err
	}
	opts.VerificationMode = mode
	applyProfileLimits(&opts, profile)
	if profile != nil {
		canonical := profile.profile.Clone()
		opts.Profile = &canonical
	}
	if err := request.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.PrepareAction", err)
	}
	if opts.AutoFix && !opts.FixAuthorized {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.fix", errors.New("auto-fix requires explicit authorization"))
	}
	if e.opts.Source == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("input source is not configured"))
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	parentCtx := ctx
	var (
		hasBudget bool
		budgetEnd time.Time
	)
	if profile != nil && profile.profile.TotalBudgetSeconds > 0 {
		totalBudget := time.Duration(profile.profile.TotalBudgetSeconds) * time.Second
		budgetEnd = e.clock.Now().Add(totalBudget)
		hasBudget = true
		deadlineCtx, cancelDeadline := context.WithTimeout(ctx, totalBudget)
		defer cancelDeadline()
		ctx = deadlineCtx
	}
	review.NotifyObserver(observer, review.Progress{Stage: "collect", Message: "collecting review material"})
	material, err := e.opts.Source.Collect(ctx, request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, wrapContextError("engine.collect", ctxErr)
		}
		if review.ErrorClassOf(err) == review.ClassInternal {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		}
		return nil, err
	}
	if err := material.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
	}
	material = cloneReviewContext(material)
	verificationStage, verificationRole := initialVerificationStage(mode)
	composed, err := e.composePromptFor(request, material, profile, mode, verificationStage, verificationRole)
	if err != nil {
		return nil, err
	}
	instructions := composed.Instructions
	if strings.TrimSpace(instructions) == "" {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.prompt", errors.New("composed prompt has no trusted instructions"))
	}
	routeInput := RouteInput{
		ExplicitProvider:    opts.ExplicitProvider,
		ExplicitModel:       opts.ExplicitModel,
		RepoProvider:        opts.RepoProvider,
		RepoModel:           opts.RepoModel,
		Profile:             opts.Profile,
		resolvedProfile:     profile,
		Excludes:            append([]string(nil), opts.Excludes...),
		Check:               opts.Check,
		RequireAuth:         true,
		AllowWrite:          opts.AutoFix && opts.FixAuthorized,
		RequiredMedia:       requiredMediaTypes(material),
		EstimatedInputBytes: estimateInputBytes(instructions, material),
	}
	if profile != nil {
		canonical := profile.profile.Clone()
		routeInput.Profile = &canonical
		routeInput.resolvedProfile = profile
	}
	route, err := e.PlanRoute(ctx, routeInput)
	if err != nil {
		return nil, err
	}
	if opts.AutoFix {
		if err := validateAutoFixTarget(material, route, opts); err != nil {
			return nil, err
		}
	}
	timeout := route.TimeoutSeconds
	if opts.TimeoutOverride > 0 {
		if override := int(opts.TimeoutOverride / time.Second); override > 0 && override < timeout {
			timeout = override
		}
	}
	if opts.StepBudget > 0 {
		remaining := opts.StepBudget - StepBudgetReserve
		if remaining < MinimumAttemptBudget {
			return nil, review.WrapError(review.ClassUnavailable, "engine.budget",
				fmt.Errorf("the %ds step budget leaves no room for a review attempt", durationSeconds(opts.StepBudget)))
		}
		if narrowed := durationSeconds(remaining); narrowed > 0 && narrowed < timeout {
			timeout = narrowed
		}
	}
	attemptTimeout := time.Duration(timeout) * time.Second
	if remaining, ok := remainingRunBudget(parentCtx, hasBudget, budgetEnd, e.clock.Now()); ok {
		if remaining <= 0 {
			return nil, review.WrapError(review.ClassTimeout, "engine.PrepareAction", context.DeadlineExceeded)
		}
		timeout, attemptTimeout = attemptBudget(timeout, remaining, true)
	}
	route.TimeoutSeconds = timeout
	execRequest := review.ExecutionRequest{
		RequestID:      request.ID,
		Model:          route.Model,
		Instructions:   instructions,
		Context:        cloneReviewContext(material),
		TimeoutSeconds: timeout,
	}
	if err := execRequest.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.attempt", err)
	}
	prepareCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	prepared, prepareErr := e.opts.Action.PrepareAction(prepareCtx, execRequest)
	prepareCtxErr := prepareCtx.Err()
	cancel()
	parentErr := ctx.Err()
	logicalExpired := deadlineExpired(hasBudget, budgetEnd, e.clock.Now())
	if prepareErr == nil && (parentErr != nil || logicalExpired) {
		if prepared != nil {
			_ = prepared.Close()
		}
		if (parentErr != nil && errors.Is(parentErr, context.DeadlineExceeded)) ||
			(parentErr == nil && logicalExpired) {
			return nil, review.WrapError(review.ClassTimeout, "engine.PrepareAction", context.DeadlineExceeded)
		}
		return nil, wrapContextError("engine.PrepareAction", parentErr)
	}
	if prepareCtxErr == context.DeadlineExceeded && (prepareErr == nil || !isTimeoutError(prepareErr)) {
		if prepared != nil {
			_ = prepared.Close()
		}
		return nil, review.WrapError(review.ClassTimeout, "engine.PrepareAction",
			fmt.Errorf("action preparation hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
	}
	if prepareErr != nil {
		if prepared != nil {
			_ = prepared.Close()
		}
		if review.ErrorClassOf(prepareErr) == review.ClassInternal {
			prepareErr = review.WrapError(review.ClassInternal, "engine.PrepareAction", prepareErr)
		}
		return nil, prepareErr
	}
	if prepared == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("action prepare returned nil preparation"))
	}
	review.NotifyObserver(observer, review.Progress{
		Stage: "prepare", Message: "prepared Action-backed invocation",
		Backend: route.BackendID, Model: route.Model.String(),
	})
	return &ActionInvocation{
		Request:    request,
		Execution:  execRequest,
		Route:      route,
		Prepared:   prepared,
		engine:     e,
		profile:    profile,
		material:   material,
		opts:       opts,
		preparedAt: e.clock.Now(),
		budgetEnd:  budgetEnd,
		hasBudget:  hasBudget,
	}, nil
}

// ResumeAction finalizes external Action evidence for a prepared invocation.
func (e *Engine) ResumeAction(ctx context.Context, inv *ActionInvocation, completion ActionCompletion, observer review.Observer) (RunOutcome, error) {
	if e == nil || inv == nil || inv.engine != e {
		err := review.WrapError(review.ClassInvalidRequest, "engine.ResumeAction", errors.New("invalid action invocation"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if e.opts.Action == nil {
		err := review.WrapError(review.ClassUnsupported, "engine.ResumeAction", errors.New("action bridge is not configured"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if inv.closed || inv.Prepared == nil {
		err := review.WrapError(review.ClassInvalidRequest, "engine.ResumeAction", errors.New("action invocation is already closed"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	timeout := inv.Execution.TimeoutSeconds
	if timeout <= 0 {
		timeout = inv.Route.TimeoutSeconds
	}
	if timeout <= 0 {
		timeout = 1
	}
	prepared := inv.Prepared
	inv.Prepared = nil
	inv.closed = true
	attemptTimeout := time.Duration(timeout) * time.Second
	if remaining, ok := remainingRunBudget(ctx, inv.hasBudget, inv.budgetEnd, e.clock.Now()); ok {
		if remaining <= 0 {
			_ = prepared.Close()
			err := review.WrapError(review.ClassTimeout, "engine.ResumeAction", context.DeadlineExceeded)
			final := failedReviewResult(nil, &inv.material)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
		}
		timeout, attemptTimeout = attemptBudget(timeout, remaining, true)
	}
	attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
	result, execErr := e.opts.Action.ResumeAction(attemptCtx, inv.Execution, prepared, completion)
	parentErr := ctx.Err()
	parentCanceled := parentErr != nil
	logicalExpired := deadlineExpired(inv.hasBudget, inv.budgetEnd, e.clock.Now())
	deadlineFailure := parentCanceled || logicalExpired
	timedOut := !deadlineFailure && attemptCtx.Err() == context.DeadlineExceeded
	cancel()
	_ = prepared.Close()
	durationMS := durationMilliseconds(e.clock.Now().Sub(inv.preparedAt))

	if deadlineFailure {
		var err error
		if (parentErr != nil && errors.Is(parentErr, context.DeadlineExceeded)) ||
			(parentErr == nil && logicalExpired) {
			err = review.WrapError(review.ClassTimeout, "engine.ResumeAction", context.DeadlineExceeded)
		} else {
			err = review.WrapError(review.ClassCanceled, "engine.ResumeAction", context.Canceled)
		}
		final := failedReviewResult(nil, &inv.material)
		return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
	}
	if timedOut && (execErr == nil || !isTimeoutError(execErr)) {
		execErr = review.WrapError(review.ClassTimeout, "engine.ResumeAction",
			fmt.Errorf("action resume hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: fmt.Sprintf("attempt timed out after %ds", timeout)}
	}
	if execErr == nil && result.Status == "" {
		execErr = review.WrapError(review.ClassIncomplete, "engine.ResumeAction", errors.New("action resume returned no execution result"))
	}
	if execErr == nil && result.Status == review.StatusSkipped {
		execErr = review.WrapError(review.ClassIncomplete, "engine.ResumeAction", errors.New("action skipped the review"))
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: "action skipped the review"}
	}
	var parsed review.ExecutionResult
	if execErr == nil && result.Status == review.StatusCompleted {
		parsed, execErr = e.parseResponse(result)
		if execErr != nil {
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: failureReason(execErr, review.ExecutionResult{})}
		}
	}
	if execErr == nil && result.Status == review.StatusCompleted && parsed.Status == review.StatusCompleted {
		if inv.opts.VerificationMode != "" && parsed.Verdict == review.VerdictPass && len(parsed.Findings) == 0 && missingStructuredEnvelope(result) {
			parsed.Limitations = append(parsed.Limitations, "Verification mode requires the structured minao-review envelope; the response did not include one.")
		}
		attempts := []review.Attempt{{
			Backend: inv.Route.BackendID, Model: inv.Route.Model,
			Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
		}}
		mode := inv.opts.VerificationMode
		if mode != "" {
			notify := func(stage, message string, attempt int, route *RoutePlan) {
				progress := review.Progress{Stage: stage, Message: message, Attempt: attempt}
				if route != nil {
					progress.Backend = route.BackendID
					progress.Model = route.Model.String()
				}
				review.NotifyObserver(observer, progress)
			}
			state := &verificationState{
				engine: e, ctx: ctx, parentCtx: ctx,
				hasRunDeadline: inv.hasBudget, runDeadline: inv.budgetEnd,
				chainStart: inv.preparedAt, stepBudget: inv.opts.StepBudget,
				request: inv.Request, material: inv.material, profile: inv.profile,
				opts: inv.opts, route: inv.Route, observer: observer, notify: notify, mode: mode,
			}
			verified, extraAttempts, verifyErr := e.verifyCandidates(state, parsed)
			attempts = append(attempts, extraAttempts...)
			if verifyErr != nil {
				return RunOutcome{Result: failedReviewResult(attempts, &inv.material), ExitCode: ExitCodeFor(verifyErr)}, verifyErr
			}
			parsed = verified
		}
		final, finishErr := e.completeResult(parsed, attempts, inv.material, mode)
		if finishErr != nil {
			return RunOutcome{Result: failedReviewResult(attempts, &inv.material), ExitCode: ExitCodeFor(finishErr)}, finishErr
		}
		outcome := RunOutcome{Result: final, ExitCode: ExitSuccess}
		if err := e.maybePublish(ctx, inv.Request, final, inv.opts, observer); err != nil {
			outcome.ExitCode = ExitCodeFor(err)
			return outcome, err
		}
		if inv.opts.AuthorizePublish && e.opts.Publisher != nil {
			outcome.Published = true
		}
		return outcome, nil
	}
	failure := result
	if failure.Status == review.StatusCompleted {
		failure.Status = review.StatusFailed
	}
	if failure.Reason == "" {
		failure.Reason = failureReason(execErr, failure)
	}
	attempts := []review.Attempt{{
		Backend: inv.Route.BackendID, Model: inv.Route.Model,
		Status: review.StatusFailed, Reason: safeText(failure.Reason), DurationMilliseconds: durationMS,
	}}
	final := failedReviewResult(attempts, &inv.material)
	errOut := execErr
	if errOut == nil {
		if isTimeoutFailure(failure, nil) {
			errOut = review.WrapError(review.ClassTimeout, "engine.ResumeAction", fmt.Errorf("%s: %w", safeText(failure.Reason), context.DeadlineExceeded))
		} else {
			errOut = review.WrapError(review.ClassUnavailable, "engine.ResumeAction", errors.New(safeText(failure.Reason)))
		}
	}
	published := false
	if pubErr := e.maybePublish(ctx, inv.Request, final, inv.opts, observer); pubErr != nil {
		_ = pubErr
	} else if inv.opts.AuthorizePublish && e.opts.Publisher != nil && ctx.Err() == nil {
		published = true
	}
	return RunOutcome{Result: final, ExitCode: ExitCodeFor(errOut), Published: published}, errOut
}
