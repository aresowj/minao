package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
)

// Run executes one review pipeline end to end.
func (e *Engine) Run(ctx context.Context, request review.ReviewRequest, opts RunOptions, observer review.Observer) (RunOutcome, error) {
	if e == nil {
		err := review.WrapError(review.ClassInternal, "engine.Run", errors.New("engine is nil"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts = cloneRunOptions(opts)
	if opts.MaxAttempts < 0 || opts.StepBudget < 0 || opts.TimeoutOverride < 0 ||
		opts.MaxRequests < 0 || opts.MaxTotalInputBytes < 0 || opts.MaxRequestBytes < 0 {
		err := review.WrapError(review.ClassInvalidRequest, "engine.Run", errors.New("run limits must not be negative"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	profile, err := e.effectiveProfile(opts.Profile, opts.ProfileName)
	if err != nil {
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	applyProfileLimits(&opts, profile)
	if opts.MaxAttempts == 0 {
		opts.MaxAttempts = DefaultMaxAttempts
	}
	if opts.TimeoutOverride > 0 && opts.TimeoutOverride < time.Second {
		err := review.WrapError(review.ClassInvalidRequest, "engine.Run", errors.New("timeout override must be at least one second"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if err := request.Validate(); err != nil {
		wrapped := review.WrapError(review.ClassInvalidRequest, "engine.Run", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	if opts.AutoFix && !opts.FixAuthorized {
		err := review.WrapError(review.ClassInvalidRequest, "engine.fix", errors.New("auto-fix requires explicit authorization"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if opts.ActionCompletion != nil && e.opts.Action == nil {
		err := review.WrapError(review.ClassInvalidRequest, "engine.action", errors.New("action completion supplied without an action bridge"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if e.opts.Source == nil {
		err := review.WrapError(review.ClassInternal, "engine.Run", errors.New("input source is not configured"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	notify := func(stage, message string, attempt int, route *RoutePlan) {
		progress := review.Progress{Stage: stage, Message: message, Attempt: attempt}
		if route != nil {
			progress.Backend = route.BackendID
			progress.Model = route.Model.String()
		}
		review.NotifyObserver(observer, progress)
	}

	parentCtx := ctx
	var (
		hasRunDeadline bool
		runDeadline    time.Time
	)
	if profile != nil && profile.profile.TotalBudgetSeconds > 0 {
		totalBudget := time.Duration(profile.profile.TotalBudgetSeconds) * time.Second
		runDeadline = e.clock.Now().Add(totalBudget)
		hasRunDeadline = true
		deadlineCtx, cancelDeadline := context.WithTimeout(ctx, totalBudget)
		defer cancelDeadline()
		ctx = deadlineCtx
	}
	if err := ctx.Err(); err != nil {
		wrapped := wrapContextError("engine.Run", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	notify("collect", "collecting review material", 0, nil)
	material, err := e.opts.Source.Collect(ctx, request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = wrapContextError("engine.collect", ctxErr)
		} else if review.ErrorClassOf(err) == review.ClassInternal {
			err = review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		}
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if err := material.Validate(); err != nil {
		wrapped := review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	material = cloneReviewContext(material)
	structured := len(material.Units) > 0 && opts.ActionCompletion == nil
	if len(material.Units) > 0 && !structured {
		material = materialForUnbatchedExecution(material)
	}

	composed, err := e.composePromptFor(request, material, profile)
	if err != nil {
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	instructions := composed.Instructions
	if strings.TrimSpace(instructions) == "" {
		err := review.WrapError(review.ClassInvalidRequest, "engine.prompt", errors.New("composed prompt has no trusted instructions"))
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	notify("compose", "composed trusted instructions and delimited review material", 0, nil)

	makeRouteInput := func(estimated int64, media []string) RouteInput {
		input := RouteInput{
			ExplicitProvider:    opts.ExplicitProvider,
			ExplicitModel:       opts.ExplicitModel,
			RepoProvider:        opts.RepoProvider,
			RepoModel:           opts.RepoModel,
			Profile:             opts.Profile,
			resolvedProfile:     profile,
			Excludes:            append([]string(nil), opts.Excludes...),
			Check:               opts.Check,
			RequireAuth:         !opts.DryRun,
			AllowWrite:          opts.AutoFix && opts.FixAuthorized,
			RequiredMedia:       append([]string(nil), media...),
			EstimatedInputBytes: estimated,
		}
		if profile != nil {
			canonical := profile.profile.Clone()
			opts.Profile = &canonical
			input.Profile = &canonical
			input.resolvedProfile = profile
		}
		return input
	}
	var (
		plan       *batchPlan
		routeInput RouteInput
	)
	if structured {
		routeInput = makeRouteInput(minimalStructuredEstimate(instructions, material), requiredMediaTypes(material))
	} else {
		routeInput = makeRouteInput(estimateInputBytes(instructions, material), requiredMediaTypes(material))
	}
	route, err := e.PlanRoute(ctx, routeInput)
	if err != nil {
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	if structured {
		plan, err = planBatches(material, instructions, opts, route.Capabilities.MaxInputBytes)
		if err != nil {
			wrapped := err
			if review.ErrorClassOf(wrapped) == review.ClassInternal {
				wrapped = review.WrapError(review.ClassInvalidRequest, "engine.batch", wrapped)
			}
			return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		if opts.AutoFix && len(plan.Batches) > 1 {
			err := review.WrapError(review.ClassUnsupported, "engine.fix",
				errors.New("auto-fix does not support batched reviews spanning multiple requests"))
			return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
		}
	}
	if opts.AutoFix {
		if err := validateAutoFixTarget(material, route, opts); err != nil {
			return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
		}
	}
	notify("route", "selected review provider and model", 0, &route)

	baseTimeout := route.TimeoutSeconds
	if opts.TimeoutOverride > 0 {
		if override := int(opts.TimeoutOverride / time.Second); override > 0 && override < baseTimeout {
			baseTimeout = override
		}
	}
	route.TimeoutSeconds = baseTimeout

	if structured && len(plan.Batches) == 0 {
		err := review.WrapError(review.ClassIncomplete, "engine.batch",
			errors.New("no reviewable batch fits within the configured request and input budgets"))
		meta := metaForPlan(plan, opts, profile, nil, nil, 0, 0, 0)
		final := failedReviewResultWithMeta(nil, &material, meta)
		notify("complete", "review could not start within budgets", 0, &route)
		return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
	}

	if opts.DryRun {
		var preview Preview
		if structured {
			preview, err = e.buildStructuredPreview(route, composed.Full, instructions, material, plan, request, opts, profile)
			if err != nil {
				return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
			}
		} else {
			preview = e.buildPreview(route, composed.Full, instructions, material, opts, profile)
			if preview.Limits.MaxRequestBytes == 0 {
				preview.Limits.MaxRequestBytes = route.Capabilities.MaxInputBytes
			}
			coverage := deriveSingleCoverage(material, true)
			preview.Coverage = &coverage
			preview.Budget = &review.BudgetReport{
				Batches:            1,
				MaxRequests:        normalizedMaxRequests(opts),
				InputBytes:         estimateInputBytes(instructions, material),
				MaxRequestBytes:    preview.Limits.MaxRequestBytes,
				MaxTotalInputBytes: normalizedMaxTotalBytes(opts),
				StepBudgetSeconds:  durationSeconds(opts.StepBudget),
			}
			if profile != nil {
				preview.Budget.TotalBudgetSeconds = profile.profile.TotalBudgetSeconds
			}
		}
		result := review.ReviewResult{Status: review.StatusSkipped}
		notify("dry_run", "preview only; no model call or publication performed", 0, &route)
		return RunOutcome{Result: result, Preview: &preview, ExitCode: ExitSuccess}, nil
	}

	if structured && len(plan.Batches) > 1 {
		outcome, runErr := e.runBatches(ctx, request, instructions, material, plan, opts, profile, routeInput, observer, notify, parentCtx, hasRunDeadline, runDeadline, opts.MaxAttempts)
		return outcome, runErr
	}

	runStart := e.clock.Now()
	if structured {
		if plan.SingleFull {
			routeInput.EstimatedInputBytes = estimateInputBytes(instructions, material)
		} else {
			material = plan.Batches[0].Context
			routeInput.EstimatedInputBytes = plan.Batches[0].EstimatedBytes
		}
		routeInput.RequiredMedia = requiredMediaTypes(material)
	}
	attemptInputBytes := routeInput.EstimatedInputBytes
	maxTotalInputBytes := normalizedMaxTotalBytes(opts)
	var totalInput int64
	failedResult := func(attempts []review.Attempt) review.ReviewResult {
		if !structured {
			coverage := deriveSingleCoverage(material, false)
			meta := metaForSingleMaterial(material, opts, profile, coverage, attempts, totalInput, runStart)
			return failedReviewResultWithMeta(attempts, &material, meta)
		}
		failedBatches := map[int]bool{}
		if len(plan.Batches) > 0 {
			failedBatches[1] = true
		}
		meta := metaForPlan(plan, opts, profile, attempts, failedBatches, 0, totalInput, e.clock.Now().Sub(runStart))
		return failedReviewResultWithMeta(attempts, &material, meta)
	}
	completedMeta := func(attempts []review.Attempt) *resultMeta {
		if structured {
			return metaForPlan(plan, opts, profile, attempts, nil, 1, totalInput, e.clock.Now().Sub(runStart))
		}
		coverage := deriveSingleCoverage(material, true)
		return metaForSingleMaterial(material, opts, profile, coverage, attempts, totalInput, runStart)
	}

	maxAttempts := opts.MaxAttempts
	maxRequests := normalizedMaxRequests(opts)
	seen := make(map[string]bool)
	excludeList := normalizeExcludes(opts.Excludes)
	attempts := make([]review.Attempt, 0, maxAttempts)
	var chainStart time.Time
	if opts.StepBudget > 0 {
		chainStart = e.clock.Now()
	}
	current := route

	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			wrapped := wrapContextError("engine.Run", err)
			final := failedResult(attempts)
			message := "review canceled"
			if errors.Is(err, context.DeadlineExceeded) {
				message = "review deadline exceeded"
			}
			notify("complete", message, attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		if deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now()) {
			err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
			final := failedResult(attempts)
			notify("complete", "review deadline exceeded", attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
		}
		if totalInput+attemptInputBytes > maxTotalInputBytes {
			err := review.WrapError(review.ClassUnavailable, "engine.budget",
				fmt.Errorf("total input budget of %d bytes would be exceeded by attempt %d", maxTotalInputBytes, attempt))
			final := failedResult(attempts)
			notify("complete", "review input budget exhausted", attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
		}
		key := routeKey(current.Selection.Provider, current.Selection.Model)
		if seen[key] {
			err := review.WrapError(review.ClassInternal, "engine.route", fmt.Errorf("candidate %s repeated", key))
			final := failedResult(attempts)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
		}
		seen[key] = true
		excludeList = appendUniqueString(excludeList, key)

		hasNext := false
		var nextRoute RoutePlan
		if attempt < maxAttempts && attempt < maxRequests &&
			totalInput+2*attemptInputBytes <= maxTotalInputBytes {
			nextInput := routeInput
			nextInput.ExplicitProvider = ""
			nextInput.ExplicitModel = ""
			nextInput.RepoProvider = ""
			nextInput.RepoModel = ""
			nextInput.Excludes = append([]string(nil), excludeList...)
			if candidate, nextErr := e.NextRoute(ctx, nextInput); nextErr == nil {
				nextKey := routeKey(candidate.Selection.Provider, candidate.Selection.Model)
				if !seen[nextKey] {
					nextRoute = candidate
					hasNext = true
				}
			} else if ctx.Err() != nil {
				wrapped := wrapContextError("engine.route", ctx.Err())
				final := failedResult(attempts)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
		}

		timeout := baseTimeout
		if opts.StepBudget > 0 {
			remaining := opts.StepBudget - StepBudgetReserve - e.clock.Now().Sub(chainStart)
			if remaining < MinimumAttemptBudget {
				if attempt == 1 {
					err := review.WrapError(review.ClassUnavailable, "engine.budget",
						fmt.Errorf("the %ds step budget leaves no room for a review attempt", durationSeconds(opts.StepBudget)))
					final := failedResult(attempts)
					notify("complete", "step budget too small for an attempt", attempt, &current)
					return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
				}
				notify("budget", fmt.Sprintf("only %ds of the %ds step budget remains; this is the last attempt",
					durationSecondsClamped(remaining), durationSeconds(opts.StepBudget)), attempt, &current)
				remaining = MinimumAttemptBudget
				hasNext = false
			}
			if narrowed := durationSeconds(remaining); narrowed > 0 && narrowed < timeout {
				timeout = narrowed
				notify("route", fmt.Sprintf("narrowing '%s' to %ds to stay inside the %ds step budget",
					key, timeout, durationSeconds(opts.StepBudget)), attempt, &current)
			}
		}
		attemptTimeout := time.Duration(timeout) * time.Second
		if remaining, ok := remainingRunBudget(parentCtx, hasRunDeadline, runDeadline, e.clock.Now()); ok {
			if remaining <= 0 {
				err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
				final := failedResult(attempts)
				notify("complete", "review deadline exceeded", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
			}
			previous := timeout
			timeout, attemptTimeout = attemptBudget(timeout, remaining, true)
			if timeout < previous && hasRunDeadline {
				notify("route", fmt.Sprintf("narrowing '%s' to %ds to stay inside the run deadline",
					key, timeout), attempt, &current)
			}
		}
		if attempt >= maxAttempts {
			hasNext = false
		}

		requestID := request.ID
		execRequest := review.ExecutionRequest{
			RequestID:      requestID,
			Model:          current.Model,
			Instructions:   instructions,
			Context:        cloneReviewContext(material),
			TimeoutSeconds: timeout,
		}
		if err := execRequest.Validate(); err != nil {
			wrapped := review.WrapError(review.ClassInvalidRequest, "engine.attempt", err)
			final := failedResult(attempts)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		totalInput += attemptInputBytes

		notify("attempt", "starting review attempt", attempt, &current)
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		started := e.clock.Now()
		// Action completion evidence belongs to the initial prepared Action
		// invocation. A later failover attempt must execute its own backend
		// rather than replaying stale completion evidence.
		useAction := attempt == 1 && e.opts.Action != nil && opts.ActionCompletion != nil
		var (
			result   review.ExecutionResult
			execErr  error
			prepared PreparedAction
		)
		if useAction {
			prepared, execErr = e.opts.Action.PrepareAction(attemptCtx, execRequest)
			if execErr == nil && prepared == nil {
				execErr = review.WrapError(review.ClassInternal, "engine.action", errors.New("action prepare returned nil preparation"))
			}
			if execErr == nil {
				result, execErr = e.opts.Action.ResumeAction(attemptCtx, execRequest, prepared, *opts.ActionCompletion)
			}
			if prepared != nil {
				_ = prepared.Close()
			}
		} else {
			result, execErr = current.Backend.Execute(attemptCtx, execRequest, observer)
		}
		parentErr := ctx.Err()
		parentCanceled := parentErr != nil
		logicalDeadlineExceeded := deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now())
		deadlineFailure := parentCanceled || logicalDeadlineExceeded
		attemptTimedOut := !deadlineFailure && attemptCtx.Err() == context.DeadlineExceeded
		cancel()
		durationMS := durationMilliseconds(e.clock.Now().Sub(started))

		if deadlineFailure {
			reason := "review canceled"
			var wrapped error
			if (parentErr != nil && errors.Is(parentErr, context.DeadlineExceeded)) ||
				(parentErr == nil && logicalDeadlineExceeded) {
				reason = "review deadline exceeded"
				wrapped = review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
			} else {
				wrapped = review.WrapError(review.ClassCanceled, "engine.Run", context.Canceled)
			}
			attempts = append(attempts, review.Attempt{
				Backend: current.BackendID, Model: current.Model,
				Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
			})
			final := failedResult(attempts)
			notify("complete", reason, attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		if attemptTimedOut {
			if execErr == nil || !isTimeoutError(execErr) {
				execErr = review.WrapError(review.ClassTimeout, "engine.attempt",
					fmt.Errorf("attempt hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
			}
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: fmt.Sprintf("attempt timed out after %ds", timeout)}
		}
		if execErr == nil && result.Status == "" {
			execErr = review.WrapError(review.ClassIncomplete, "engine.attempt", errors.New("backend returned no execution result"))
		}
		if execErr == nil && result.Status == review.StatusSkipped {
			execErr = review.WrapError(review.ClassIncomplete, "engine.attempt", errors.New("backend skipped the review"))
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: "backend skipped the review"}
		}

		var parsed review.ExecutionResult
		if execErr == nil && result.Status == review.StatusCompleted {
			parsed, execErr = e.parseResponse(result, material)
			if execErr != nil {
				result = review.ExecutionResult{Status: review.StatusFailed, Reason: failureReason(execErr, review.ExecutionResult{})}
			}
		}
		if execErr == nil && result.Status == review.StatusCompleted && parsed.Status == review.StatusCompleted {
			completedAttempt := review.Attempt{
				Backend: current.BackendID, Model: current.Model,
				Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
			}
			if parsed.Usage != nil {
				usage := *parsed.Usage
				completedAttempt.Usage = &usage
			}
			attempts = append(attempts, completedAttempt)
			final, finishErr := e.completeResultWithMeta(parsed, attempts, material, profile, completedMeta(attempts))
			if finishErr != nil {
				final = failedResult(attempts)
				notify("complete", "review result was incomplete", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(finishErr)}, finishErr
			}
			notify("complete", "review completed", attempt, &current)
			outcome := RunOutcome{Result: final, ExitCode: ExitSuccess}
			if err := e.maybePublish(ctx, request, final, opts, observer); err != nil {
				outcome.ExitCode = ExitCodeFor(err)
				return outcome, err
			}
			if opts.AuthorizePublish && e.opts.Publisher != nil {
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
		attempts = append(attempts, review.Attempt{
			Backend: current.BackendID, Model: current.Model,
			Status: review.StatusFailed, Reason: safeText(failure.Reason), DurationMilliseconds: durationMS,
		})
		notify("attempt", "attempt failed: "+safeText(failure.Reason), attempt, &current)

		eligible := e.failoverEligible(failure, execErr)
		blockReason := ""
		if eligible && hasNext {
			if ctx.Err() != nil {
				wrapped := wrapContextError("engine.Run", ctx.Err())
				final := failedResult(attempts)
				notify("complete", "review canceled", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
			if deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now()) {
				err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
				final := failedResult(attempts)
				notify("complete", "review deadline exceeded", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
			}
			expectedHead := ""
			if material.Git != nil {
				expectedHead = material.Git.HeadSHA
			}
			if opts.AutoFix {
				expectedHead = opts.FixGrant.HeadOID
			}
			untouched, reason, checkErr := e.checkUntouched(ctx, material.Workspace, expectedHead)
			if ctx.Err() != nil {
				wrapped := wrapContextError("engine.Run", ctx.Err())
				final := failedResult(attempts)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
			if !untouched {
				blockReason = reason
				if blockReason == "" && checkErr != nil {
					blockReason = safeText(checkErr.Error())
				}
				if blockReason == "" {
					blockReason = "review checkout was modified; refusing failover"
				}
				eligible = false
			}
		}

		if eligible && hasNext {
			if opts.OfferHandoff {
				final := failedResult(attempts)
				handoffErr := review.WrapError(review.ClassUnavailable, "engine.failover",
					fmt.Errorf("%w: %s did not finish; next candidate is available", ErrHandoff, key))
				notify("failover", "eligible failure with another candidate available", attempt, &current)
				return RunOutcome{Result: final, Handoff: true, ExitCode: ExitHandoff}, handoffErr
			}
			notify("failover", fmt.Sprintf("'%s' did not finish (quota, rate-limit, auth error, or timeout); handing off", key), attempt, &current)
			current = nextRoute
			continue
		}

		final := failedResult(attempts)
		errOut := execErr
		if errOut == nil {
			if isTimeoutFailure(failure, nil) {
				errOut = review.WrapError(review.ClassTimeout, "engine.attempt", fmt.Errorf("%s: %w", safeText(failure.Reason), context.DeadlineExceeded))
			} else {
				errOut = review.WrapError(review.ClassUnavailable, "engine.attempt", errors.New(safeText(failure.Reason)))
			}
		}
		if blockReason != "" {
			class := review.ErrorClassOf(errOut)
			if class == "" || class == review.ClassInternal {
				class = review.ClassUnavailable
			}
			errOut = review.WrapError(class, "engine.failover", fmt.Errorf("failover blocked: %s: %w", safeText(blockReason), errOut))
		}
		published := false
		if pubErr := e.maybePublish(ctx, request, final, opts, observer); pubErr != nil {
			// Failure publication is secondary to preserving the original failure class.
			_ = pubErr
		} else if opts.AuthorizePublish && e.opts.Publisher != nil && ctx.Err() == nil {
			published = true
		}
		notify("complete", "review failed", attempt, &current)
		return RunOutcome{Result: final, ExitCode: ExitCodeFor(errOut), Published: published}, errOut
	}
}
