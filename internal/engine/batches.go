package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aresowj/minao/internal/review"
)

func metaForPlan(plan *batchPlan, opts RunOptions, profile *effectiveProfile, attempts []review.Attempt, failedBatches map[int]bool, batchesRun int, inputBytes int64, elapsed time.Duration) *resultMeta {
	if plan == nil {
		return nil
	}
	coverage := plan.finalizeCoverage(failedBatches)
	limitations := append([]string(nil), plan.Limitations...)
	if coverage.Failed > 0 {
		limitations = appendUniqueString(limitations,
			fmt.Sprintf("review coverage is incomplete: %d of %d selected files failed", coverage.Failed, coverage.Selected))
	}
	budget := &review.BudgetReport{
		Batches:             batchesRun,
		Requests:            len(attempts),
		MaxRequests:         plan.MaxRequests,
		InputBytes:          inputBytes,
		MaxRequestBytes:     plan.MaxRequestBytes,
		MaxTotalInputBytes:  plan.MaxTotalInputBytes,
		ElapsedMilliseconds: durationMilliseconds(elapsed),
		StepBudgetSeconds:   durationSeconds(opts.StepBudget),
	}
	if profile != nil {
		budget.TotalBudgetSeconds = profile.profile.TotalBudgetSeconds
	}
	return &resultMeta{coverage: &coverage, budget: budget, limitations: limitations}
}

func previewBudget(plan *batchPlan, opts RunOptions, profile *effectiveProfile) *review.BudgetReport {
	if plan == nil {
		return nil
	}
	budget := &review.BudgetReport{
		Batches:            len(plan.Batches),
		MaxRequests:        plan.MaxRequests,
		InputBytes:         plan.TotalInputBytes,
		MaxRequestBytes:    plan.MaxRequestBytes,
		MaxTotalInputBytes: plan.MaxTotalInputBytes,
		StepBudgetSeconds:  durationSeconds(opts.StepBudget),
	}
	if profile != nil {
		budget.TotalBudgetSeconds = profile.profile.TotalBudgetSeconds
	}
	return budget
}

func previewBatches(plan *batchPlan) []BatchPreview {
	if plan == nil {
		return nil
	}
	out := make([]BatchPreview, 0, len(plan.Batches))
	for _, batch := range plan.Batches {
		out = append(out, BatchPreview{
			Index:          batch.Index,
			Units:          len(batch.Units),
			Files:          len(batch.FileKeys),
			EstimatedBytes: batch.EstimatedBytes,
		})
	}
	return out
}

func (e *Engine) buildStructuredPreview(route RoutePlan, composedFull, instructions string, material review.ReviewContext, plan *batchPlan, request review.ReviewRequest, opts RunOptions, profile *effectiveProfile) (Preview, error) {
	preview := e.buildPreview(route, composedFull, instructions, material, opts, profile)
	if preview.Coverage != nil {
		// overwrite below
	}
	coverage := plan.previewCoverage()
	preview.Coverage = &coverage
	preview.Batches = previewBatches(plan)
	preview.Budget = previewBudget(plan, opts, profile)
	preview.Limits.MaxRequests = plan.MaxRequests
	preview.Limits.MaxRequestBytes = plan.MaxRequestBytes
	preview.Limits.MaxTotalInputBytes = plan.MaxTotalInputBytes
	preview.Limitations = mergeUniqueStrings(preview.Limitations, plan.Limitations)
	preview.Input.Units = len(material.Units)
	if !plan.SingleFull && len(plan.Batches) > 0 {
		digest := sha256.New()
		totalBytes := 0
		for _, batch := range plan.Batches {
			comp, err := e.composePromptFor(request, batch.Context, profile)
			if err != nil {
				return Preview{}, err
			}
			totalBytes += len(comp.Full)
			_, _ = digest.Write([]byte(comp.Full))
		}
		preview.PromptBytes = totalBytes
		preview.PromptSHA256 = hex.EncodeToString(digest.Sum(nil))
	}
	return preview, nil
}

func (e *Engine) runBatches(ctx context.Context, request review.ReviewRequest, instructions string, material review.ReviewContext, plan *batchPlan, opts RunOptions, profile *effectiveProfile, baseRouteInput RouteInput, observer review.Observer, notify func(stage, message string, attempt int, route *RoutePlan), parentCtx context.Context, hasRunDeadline bool, runDeadline time.Time, maxAttempts int) (RunOutcome, error) {
	started := e.clock.Now()
	var (
		attempts      []review.Attempt
		parsedResults []review.ExecutionResult
		failedBatches = map[int]bool{}
		requestsUsed  int
		totalInput    int64
		batchesRun    int
		firstFailure  error
		failureResult review.ExecutionResult
	)
	failNow := func(batchIdx int, err error, result review.ExecutionResult, publish bool) (RunOutcome, error) {
		for i := batchIdx - 1; i < len(plan.Batches); i++ {
			failedBatches[i+1] = true
		}
		meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
		final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
		final.Status = review.StatusFailed
		final.Verdict = ""
		if err != nil {
			final.Limitations = mergeUniqueStrings(final.Limitations, []string{"review failed: " + safeText(err.Error())})
		}
		final = final.Normalize()
		outcome := RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}
		if publish && opts.AuthorizePublish && e.opts.Publisher != nil && ctx.Err() == nil {
			if pubErr := e.maybePublish(ctx, request, final, opts, observer); pubErr == nil {
				outcome.Published = true
			}
		}
		return outcome, err
	}

	chainStart := time.Time{}
	if opts.StepBudget > 0 {
		chainStart = e.clock.Now()
	}

	for batchPos := range plan.Batches {
		batch := plan.Batches[batchPos]
		batchIndex := batch.Index
		if err := ctx.Err(); err != nil {
			wrapped := wrapContextError("engine.Run", err)
			for i := batchPos; i < len(plan.Batches); i++ {
				failedBatches[i+1] = true
			}
			meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
			final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
			final.Status = review.StatusFailed
			final.Verdict = ""
			message := "review canceled"
			if errors.Is(err, context.DeadlineExceeded) || review.ErrorClassOf(wrapped) == review.ClassTimeout {
				message = "review deadline exceeded"
			}
			notify("complete", message, len(attempts)+1, nil)
			return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		if deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now()) {
			err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
			for i := batchPos; i < len(plan.Batches); i++ {
				failedBatches[i+1] = true
			}
			meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
			final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
			final.Status = review.StatusFailed
			final.Verdict = ""
			notify("complete", "review deadline exceeded", len(attempts)+1, nil)
			return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(err)}, err
		}
		if requestsUsed >= plan.MaxRequests {
			err := review.WrapError(review.ClassUnavailable, "engine.budget",
				fmt.Errorf("request budget of %d attempts was exhausted before batch %d of %d", plan.MaxRequests, batchIndex, len(plan.Batches)))
			return failNow(batchIndex, err, failureResult, true)
		}

		batchInput := baseRouteInput
		batchInput.EstimatedInputBytes = batch.EstimatedBytes
		batchInput.RequiredMedia = requiredMediaTypes(batch.Context)
		route, err := e.PlanRoute(ctx, batchInput)
		if err != nil {
			return failNow(batchIndex, err, failureResult, batchesRun > 0)
		}
		notify("batch", fmt.Sprintf("starting review batch %d of %d", batchIndex, len(plan.Batches)), len(attempts)+1, &route)

		baseTimeout := route.TimeoutSeconds
		if opts.TimeoutOverride > 0 {
			if override := int(opts.TimeoutOverride / time.Second); override > 0 && override < baseTimeout {
				baseTimeout = override
			}
		}
		route.TimeoutSeconds = baseTimeout

		current := route
		seen := map[string]bool{}
		excludeList := normalizeExcludes(opts.Excludes)
		batchCompleted := false
		for attempt := 1; ; attempt++ {
			if err := ctx.Err(); err != nil {
				wrapped := wrapContextError("engine.Run", err)
				for i := batchPos; i < len(plan.Batches); i++ {
					failedBatches[i+1] = true
				}
				meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
				final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
				final.Status = review.StatusFailed
				final.Verdict = ""
				return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
			if deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now()) {
				err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
				for i := batchPos; i < len(plan.Batches); i++ {
					failedBatches[i+1] = true
				}
				meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
				final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
				final.Status = review.StatusFailed
				final.Verdict = ""
				return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(err)}, err
			}
			if requestsUsed >= plan.MaxRequests {
				err := review.WrapError(review.ClassUnavailable, "engine.budget",
					fmt.Errorf("request budget of %d attempts was exhausted during batch %d of %d", plan.MaxRequests, batchIndex, len(plan.Batches)))
				return failNow(batchIndex, err, failureResult, true)
			}
			key := routeKey(current.Selection.Provider, current.Selection.Model)
			if seen[key] {
				err := review.WrapError(review.ClassInternal, "engine.route", fmt.Errorf("candidate %s repeated", key))
				return failNow(batchIndex, err, failureResult, true)
			}
			seen[key] = true
			excludeList = appendUniqueString(excludeList, key)

			hasNext := false
			var nextRoute RoutePlan
			if attempt < maxAttempts && requestsUsed+1 < plan.MaxRequests &&
				totalInput+2*batch.EstimatedBytes <= plan.MaxTotalInputBytes {
				nextInput := batchInput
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
					return failNow(batchIndex, wrapped, failureResult, false)
				}
			}

			timeout := baseTimeout
			if opts.StepBudget > 0 {
				remaining := opts.StepBudget - StepBudgetReserve - e.clock.Now().Sub(chainStart)
				if remaining < MinimumAttemptBudget {
					if len(attempts) == 0 {
						err := review.WrapError(review.ClassUnavailable, "engine.budget",
							fmt.Errorf("the %ds step budget leaves no room for a review attempt", durationSeconds(opts.StepBudget)))
						return failNow(batchIndex, err, failureResult, false)
					}
					notify("budget", fmt.Sprintf("only %ds of the %ds step budget remains; this is the last attempt",
						durationSecondsClamped(remaining), durationSeconds(opts.StepBudget)), len(attempts)+1, &current)
					remaining = MinimumAttemptBudget
					hasNext = false
				}
				if narrowed := durationSeconds(remaining); narrowed > 0 && narrowed < timeout {
					timeout = narrowed
					notify("route", fmt.Sprintf("narrowing '%s' to %ds to stay inside the %ds step budget",
						key, timeout, durationSeconds(opts.StepBudget)), len(attempts)+1, &current)
				}
			}
			attemptTimeout := time.Duration(timeout) * time.Second
			if remaining, ok := remainingRunBudget(parentCtx, hasRunDeadline, runDeadline, e.clock.Now()); ok {
				if remaining <= 0 {
					err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
					return failNow(batchIndex, err, failureResult, false)
				}
				previous := timeout
				timeout, attemptTimeout = attemptBudget(timeout, remaining, true)
				if timeout < previous && hasRunDeadline {
					notify("route", fmt.Sprintf("narrowing '%s' to %ds to stay inside the run deadline", key, timeout), len(attempts)+1, &current)
				}
			}
			if attempt >= maxAttempts {
				hasNext = false
			}

			execRequest := review.ExecutionRequest{
				RequestID:      request.ID,
				Model:          current.Model,
				Instructions:   instructions,
				Context:        cloneReviewContext(batch.Context),
				TimeoutSeconds: timeout,
			}
			if err := execRequest.Validate(); err != nil {
				wrapped := review.WrapError(review.ClassInvalidRequest, "engine.attempt", err)
				return failNow(batchIndex, wrapped, failureResult, true)
			}
			if totalInput+batch.EstimatedBytes > plan.MaxTotalInputBytes {
				err := review.WrapError(review.ClassUnavailable, "engine.budget",
					fmt.Errorf("total input budget of %d bytes would be exceeded by batch %d of %d", plan.MaxTotalInputBytes, batchIndex, len(plan.Batches)))
				return failNow(batchIndex, err, failureResult, true)
			}
			totalInput += batch.EstimatedBytes
			notify("attempt", fmt.Sprintf("starting review attempt for batch %d/%d", batchIndex, len(plan.Batches)), len(attempts)+1, &current)
			attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
			startedAttempt := e.clock.Now()
			requestsUsed++
			result, execErr := current.Backend.Execute(attemptCtx, execRequest, observer)
			parentErr := ctx.Err()
			parentCanceled := parentErr != nil
			logicalDeadlineExceeded := deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now())
			deadlineFailure := parentCanceled || logicalDeadlineExceeded
			attemptTimedOut := !deadlineFailure && attemptCtx.Err() == context.DeadlineExceeded
			cancel()
			durationMS := durationMilliseconds(e.clock.Now().Sub(startedAttempt))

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
					Batch: batchIndex, BatchCount: len(plan.Batches),
				})
				for i := batchPos; i < len(plan.Batches); i++ {
					failedBatches[i+1] = true
				}
				meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
				final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
				final.Status = review.StatusFailed
				final.Verdict = ""
				notify("complete", reason, len(attempts), &current)
				return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(wrapped)}, wrapped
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
				parsed, execErr = e.parseResponse(result, batch.Context)
				if execErr != nil {
					result = review.ExecutionResult{Status: review.StatusFailed, Reason: failureReason(execErr, review.ExecutionResult{})}
				}
			}
			if execErr == nil && result.Status == review.StatusCompleted && parsed.Status == review.StatusCompleted {
				attempt := review.Attempt{
					Backend: current.BackendID, Model: current.Model,
					Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
					Batch: batchIndex, BatchCount: len(plan.Batches),
				}
				if parsed.Usage != nil {
					usage := *parsed.Usage
					attempt.Usage = &usage
				}
				attempts = append(attempts, attempt)
				parsedResults = append(parsedResults, parsed)
				batchesRun++
				batchCompleted = true
				break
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
				Batch: batchIndex, BatchCount: len(plan.Batches),
			})
			notify("attempt", "attempt failed: "+safeText(failure.Reason), len(attempts), &current)

			eligible := e.failoverEligible(failure, execErr)
			blockReason := ""
			if eligible && hasNext {
				if ctx.Err() != nil {
					wrapped := wrapContextError("engine.Run", ctx.Err())
					for i := batchPos; i < len(plan.Batches); i++ {
						failedBatches[i+1] = true
					}
					meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
					final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
					final.Status = review.StatusFailed
					final.Verdict = ""
					return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(wrapped)}, wrapped
				}
				if deadlineExpired(hasRunDeadline, runDeadline, e.clock.Now()) {
					err := review.WrapError(review.ClassTimeout, "engine.Run", context.DeadlineExceeded)
					for i := batchPos; i < len(plan.Batches); i++ {
						failedBatches[i+1] = true
					}
					meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
					final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
					final.Status = review.StatusFailed
					final.Verdict = ""
					return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(err)}, err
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
					for i := batchPos; i < len(plan.Batches); i++ {
						failedBatches[i+1] = true
					}
					meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
					final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
					final.Status = review.StatusFailed
					final.Verdict = ""
					return RunOutcome{Result: final.Normalize(), ExitCode: ExitCodeFor(wrapped)}, wrapped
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
					for i := batchPos; i < len(plan.Batches); i++ {
						failedBatches[i+1] = true
					}
					meta := metaForPlan(plan, opts, profile, attempts, failedBatches, batchesRun, totalInput, e.clock.Now().Sub(started))
					final := e.aggregateReviewResult(parsedResults, attempts, material, profile, meta, false)
					final.Status = review.StatusFailed
					final.Verdict = ""
					handoffErr := review.WrapError(review.ClassUnavailable, "engine.failover",
						fmt.Errorf("%w: %s did not finish; next candidate is available", ErrHandoff, key))
					notify("failover", "eligible failure with another candidate available", len(attempts), &current)
					return RunOutcome{Result: final.Normalize(), Handoff: true, ExitCode: ExitHandoff}, handoffErr
				}
				notify("failover", fmt.Sprintf("'%s' did not finish (quota, rate-limit, auth error, or timeout); handing off", key), len(attempts), &current)
				current = nextRoute
				continue
			}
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
			firstFailure = fmt.Errorf("batch %d of %d failed: %w", batchIndex, len(plan.Batches), errOut)
			failureResult = failure
			notify("attempt", "batch failed: "+safeText(errOut.Error()), len(attempts), &current)
			break
		}
		if !batchCompleted {
			return failNow(batchIndex, firstFailure, failureResult, true)
		}
	}
	if firstFailure != nil {
		return failNow(len(plan.Batches), firstFailure, failureResult, true)
	}
	meta := metaForPlan(plan, opts, profile, attempts, nil, batchesRun, totalInput, e.clock.Now().Sub(started))
	final, err := e.buildCompletedReview(parsedResults, attempts, material, profile, meta)
	if err != nil {
		finalWithMeta := failedReviewResultWithMeta(attempts, &material, meta)
		return RunOutcome{Result: finalWithMeta, ExitCode: ExitCodeFor(err)}, err
	}
	notify("complete", "review completed", len(attempts), nil)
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
