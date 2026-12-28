package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
	verifypkg "github.com/aresowj/minao/internal/verify"
)

type verificationState struct {
	engine         *Engine
	ctx            context.Context
	parentCtx      context.Context
	hasRunDeadline bool
	runDeadline    time.Time
	chainStart     time.Time
	stepBudget     time.Duration
	request        review.ReviewRequest
	material       review.ReviewContext
	profile        *effectiveProfile
	opts           RunOptions
	route          RoutePlan
	observer       review.Observer
	notify         func(stage, message string, attempt int, route *RoutePlan)
}

// verifyFindings runs at most one bounded, read-only independent verification
// call for significant findings. Incomplete verification never drops findings;
// it adds an explicit limitation so trusted #60 result policy withholds
// approval or fails the review when incompleteReview is fail.
func (e *Engine) verifyFindings(state verificationState, parsed review.ExecutionResult) (review.ExecutionResult, []review.Attempt, error) {
	if !state.opts.VerifyFindings {
		return parsed, nil, nil
	}
	findings := append([]review.Finding(nil), parsed.Findings...)
	limitations := append([]string(nil), parsed.Limitations...)
	targets, overflow := verifypkg.SelectTargets(findings)
	if len(overflow) > 0 {
		limitations = append(limitations, fmt.Sprintf(
			"Independent verification skipped %d finding(s) beyond the %d-candidate limit; they remain unverified.",
			len(overflow), verifypkg.MaxCandidates))
	}
	if len(targets) == 0 {
		parsed.Findings = findings
		parsed.Limitations = limitations
		return parsed, nil, nil
	}
	incomplete := func(reason string) (review.ExecutionResult, []review.Attempt, error) {
		if strings.TrimSpace(reason) == "" {
			reason = "verification did not complete"
		}
		parsed.Findings = findings
		parsed.Limitations = append(limitations, "Independent verification did not complete: "+reason)
		return parsed, nil, nil
	}
	payload, err := verifypkg.CandidatesJSON(findings, targets)
	if err != nil {
		return incomplete("candidate payload could not be serialized")
	}
	verifyMaterial := cloneReviewContext(state.material)
	if state.opts.AutoFix {
		// The primary backend may have mutated the workspace during a guarded
		// auto-fix run; verification must reason only from pinned material.
		verifyMaterial.Workspace = ""
	}
	verifyMaterial.Text = append(verifyMaterial.Text, review.LabeledText{
		Label: "verification:candidates",
		Text:  payload,
	})
	composed, err := state.engine.composePromptForMode(state.request, verifyMaterial, state.profile, true)
	if err != nil {
		return incomplete("prompt composition failed: " + safeText(err.Error()))
	}
	instructions := composed.Instructions
	if strings.TrimSpace(instructions) == "" {
		return incomplete("composed verification prompt has no trusted instructions")
	}
	route, err := state.engine.verificationRoute(state)
	if err != nil {
		return incomplete("read-only verification unavailable: " + safeText(err.Error()))
	}
	timeout, budget, exhausted, fatalErr := state.engine.verificationBudget(state, route)
	if fatalErr != nil {
		return parsed, nil, fatalErr
	}
	if exhausted {
		return incomplete("review budget leaves no room for a verification call")
	}
	if route.Capabilities.MaxInputBytes > 0 && estimateInputBytes(instructions, verifyMaterial) > route.Capabilities.MaxInputBytes {
		return incomplete("verification input exceeds the selected model input limit")
	}
	if state.notify != nil {
		state.notify("verify", "independently verifying significant findings", 0, &route)
	}
	execRequest := review.ExecutionRequest{
		RequestID:      state.request.ID + "-verify",
		Model:          route.Model,
		Instructions:   instructions,
		Context:        cloneReviewContext(verifyMaterial),
		TimeoutSeconds: timeout,
	}
	if err := execRequest.Validate(); err != nil {
		return incomplete("invalid verification request: " + safeText(err.Error()))
	}
	started := state.engine.clock.Now()
	attemptCtx, cancel := context.WithTimeout(state.ctx, budget)
	result, execErr := route.Backend.Execute(attemptCtx, execRequest, state.observer)
	parentErr := state.ctx.Err()
	logicalExpired := deadlineExpired(state.hasRunDeadline, state.runDeadline, state.engine.clock.Now())
	timedOut := parentErr == nil && !logicalExpired && attemptCtx.Err() == context.DeadlineExceeded
	cancel()
	durationMS := durationMilliseconds(state.engine.clock.Now().Sub(started))

	if parentErr != nil || logicalExpired {
		reason := "verification canceled"
		var fatalErr error
		if (parentErr != nil && errors.Is(parentErr, context.DeadlineExceeded)) ||
			(parentErr == nil && logicalExpired) {
			reason = "review deadline exceeded"
			fatalErr = review.WrapError(review.ClassTimeout, "engine.verify", context.DeadlineExceeded)
		} else {
			fatalErr = review.WrapError(review.ClassCanceled, "engine.verify", context.Canceled)
		}
		attempt := review.Attempt{
			Backend: route.BackendID, Model: route.Model,
			Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
		}
		return parsed, []review.Attempt{attempt}, fatalErr
	}
	failAttempt := func(reason string) (review.ExecutionResult, []review.Attempt, error) {
		reason = safeText(reason)
		if reason == "" {
			reason = "verification did not complete"
		}
		attempt := review.Attempt{
			Backend: route.BackendID, Model: route.Model,
			Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
		}
		parsed.Findings = findings
		parsed.Limitations = append(limitations, "Independent verification did not complete: "+reason)
		return parsed, []review.Attempt{attempt}, nil
	}
	if timedOut {
		if execErr == nil || !isTimeoutError(execErr) {
			execErr = review.WrapError(review.ClassTimeout, "engine.verify",
				fmt.Errorf("verification timed out after %ds: %w", timeout, context.DeadlineExceeded))
		}
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: fmt.Sprintf("verification timed out after %ds", timeout)}
	}
	if execErr == nil && result.Status == "" {
		execErr = review.WrapError(review.ClassIncomplete, "engine.verify", errors.New("backend returned no execution result"))
	}
	if execErr == nil && result.Status == review.StatusSkipped {
		execErr = review.WrapError(review.ClassIncomplete, "engine.verify", errors.New("backend skipped the verification call"))
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: "backend skipped the verification call"}
	}
	if execErr != nil || result.Status != review.StatusCompleted {
		failure := result
		if failure.Status == review.StatusCompleted {
			failure.Status = review.StatusFailed
		}
		reason := failureReason(execErr, failure)
		if strings.TrimSpace(reason) == "" {
			reason = "verification call failed"
		}
		return failAttempt(reason)
	}
	verified, parseErr := state.engine.parseResponse(result, verifyMaterial)
	if parseErr != nil {
		reason := failureReason(parseErr, result)
		if strings.TrimSpace(reason) == "" {
			reason = "verification response was malformed"
		}
		return failAttempt(reason)
	}
	updated, refuted, reconcileErr := verifypkg.Reconcile(findings, targets, verified)
	if reconcileErr != nil {
		return failAttempt(reconcileErr.Error())
	}
	_ = refuted
	attempt := review.Attempt{
		Backend: route.BackendID, Model: route.Model,
		Status: review.StatusCompleted, Verdict: verified.Verdict, DurationMilliseconds: durationMS,
	}
	parsed.Findings = updated
	parsed.Limitations = limitations
	parsed.Verdict = verified.Verdict
	if strings.TrimSpace(verified.Summary) != "" {
		parsed.Summary = verified.Summary
	}
	return parsed, []review.Attempt{attempt}, nil
}

func (e *Engine) verificationRoute(state verificationState) (RoutePlan, error) {
	if e == nil || e.registry == nil {
		return RoutePlan{}, errors.New("registry is unavailable")
	}
	if state.opts.AutoFix && e.readOnlyResolver == nil {
		return RoutePlan{}, errors.New("a separate read-only backend resolver is required when auto-fix is enabled")
	}
	rp, err := e.registry.ValidateProvider(state.route.Selection.Provider)
	if err != nil {
		return RoutePlan{}, err
	}
	backend, err := e.backendForReadOnly(rp, state.route.Model.ID)
	if err != nil {
		return RoutePlan{}, err
	}
	caps := backend.Capabilities()
	if err := caps.Validate(); err != nil {
		return RoutePlan{}, fmt.Errorf("backend %q capabilities: %w", backend.ID(), err)
	}
	if !caps.ReadOnly {
		return RoutePlan{}, fmt.Errorf("backend %q is not read-only", backend.ID())
	}
	providerCaps, err := e.registry.Capabilities(rp.Name)
	if err != nil {
		return RoutePlan{}, err
	}
	effective := reconcileCapabilities(providerCaps, caps, false)
	if !effective.ReadOnly {
		return RoutePlan{}, fmt.Errorf("effective capabilities for %q are not read-only", rp.Name)
	}
	route := state.route
	route.Backend = backend
	route.BackendID = backend.ID()
	route.Capabilities = effective
	return route, nil
}

func (e *Engine) verificationBudget(state verificationState, route RoutePlan) (int, time.Duration, bool, error) {
	if state.ctx != nil {
		if err := state.ctx.Err(); err != nil {
			return 0, 0, false, wrapContextError("engine.verify", err)
		}
	}
	now := e.clock.Now()
	if deadlineExpired(state.hasRunDeadline, state.runDeadline, now) {
		return 0, 0, false, review.WrapError(review.ClassTimeout, "engine.verify", context.DeadlineExceeded)
	}
	timeout := route.TimeoutSeconds
	if timeout <= 0 {
		timeout = 1
	}
	if state.stepBudget > 0 {
		remaining := state.stepBudget - StepBudgetReserve - now.Sub(state.chainStart)
		if remaining < time.Second {
			return timeout, 0, true, nil
		}
		if capped := durationSeconds(remaining); capped > 0 && capped < timeout {
			timeout = capped
		}
	}
	parent := state.parentCtx
	if parent == nil {
		parent = context.Background()
	}
	if remaining, ok := remainingRunBudget(parent, state.hasRunDeadline, state.runDeadline, now); ok {
		if remaining <= 0 {
			return 0, 0, false, review.WrapError(review.ClassTimeout, "engine.verify", context.DeadlineExceeded)
		}
		timeout, budget := attemptBudget(timeout, remaining, true)
		return timeout, budget, false, nil
	}
	return timeout, time.Duration(timeout) * time.Second, false, nil
}
