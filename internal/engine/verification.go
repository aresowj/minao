package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/prompt"
	"github.com/aresowj/minao/internal/review"
	verifypkg "github.com/aresowj/minao/internal/verify"
)

func verificationLimitations(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		switch trimmed {
		case "Review verdict missing or invalid; submitting as COMMENT.",
			"Conflicting review verdicts; submitting as COMMENT.",
			"Pass verdict downgraded to comment because findings or limitations were reported.":
			continue
		}
		if trimmed != "" {
			out = append(out, value)
		}
	}
	return out
}

func missingStructuredEnvelope(result review.ExecutionResult) bool {
	if result.ResponseFormat != review.ResponseFormatMarkdown {
		return false
	}
	trimmed := strings.TrimSpace(result.Markdown)
	if strings.HasPrefix(trimmed, "{") {
		return false
	}
	lowered := strings.ToLower(result.Markdown)
	return !strings.Contains(lowered, "```minao-review") && !strings.Contains(lowered, "~~~minao-review")
}

// effectiveVerificationMode resolves the trusted run profile mode and an
// explicit run override. Empty means the legacy single review with no extra
// calls.
func effectiveVerificationMode(opts RunOptions, profile *effectiveProfile) (review.VerificationMode, error) {
	raw := strings.TrimSpace(string(opts.VerificationMode))
	if raw == "" && profile != nil {
		raw = strings.TrimSpace(profile.profile.VerificationMode)
	}
	if raw == "" {
		return "", nil
	}
	mode, err := review.ParseVerificationMode(raw)
	if err != nil {
		return "", review.WrapError(review.ClassInvalidRequest, "engine.verify", err)
	}
	return mode, nil
}

func initialVerificationStage(mode review.VerificationMode) (string, string) {
	if mode == review.VerificationModeDeep {
		return prompt.VerificationStageSpecialist, "correctness"
	}
	if mode == "" {
		return "", ""
	}
	return prompt.VerificationStagePrimary, ""
}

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
	mode           review.VerificationMode
	readOnly       *RoutePlan
	callIndex      int
}

func (s *verificationState) readOnlyRoute() (RoutePlan, error) {
	if s.readOnly != nil {
		return *s.readOnly, nil
	}
	if s.engine == nil || s.engine.registry == nil {
		return RoutePlan{}, errors.New("registry is unavailable")
	}
	if s.opts.AutoFix && s.engine.readOnlyResolver == nil {
		return RoutePlan{}, errors.New("a separate read-only backend resolver is required when auto-fix is enabled")
	}
	rp, err := s.engine.registry.ValidateProvider(s.route.Selection.Provider)
	if err != nil {
		return RoutePlan{}, err
	}
	backend, err := s.engine.backendForReadOnly(rp, s.route.Model.ID)
	if err != nil || backend == nil {
		if err == nil {
			err = fmt.Errorf("no read-only backend configured for provider %q", rp.Name)
		}
		return RoutePlan{}, err
	}
	caps := backend.Capabilities()
	if err := caps.Validate(); err != nil {
		return RoutePlan{}, fmt.Errorf("backend %q capabilities: %w", backend.ID(), err)
	}
	providerCaps, err := s.engine.registry.Capabilities(rp.Name)
	if err != nil {
		return RoutePlan{}, err
	}
	effective := reconcileCapabilities(providerCaps, caps, false)
	if !caps.ReadOnly || !effective.ReadOnly {
		return RoutePlan{}, fmt.Errorf("backend %q is not read-only", backend.ID())
	}
	route := s.route
	route.Backend = backend
	route.BackendID = backend.ID()
	route.Capabilities = effective
	s.readOnly = &route
	return route, nil
}

func (s *verificationState) nextCallBudget(baseTimeout int) (int, time.Duration, bool, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return 0, 0, false, wrapContextError("engine.verify", err)
		}
	}
	now := s.engine.clock.Now()
	if deadlineExpired(s.hasRunDeadline, s.runDeadline, now) {
		return 0, 0, false, review.WrapError(review.ClassTimeout, "engine.verify", context.DeadlineExceeded)
	}
	if baseTimeout <= 0 {
		baseTimeout = 1
	}
	timeout := baseTimeout
	if s.stepBudget > 0 {
		remaining := s.stepBudget - StepBudgetReserve - now.Sub(s.chainStart)
		if remaining < time.Second {
			return timeout, 0, true, nil
		}
		if capped := durationSeconds(remaining); capped > 0 && capped < timeout {
			timeout = capped
		}
	}
	parent := s.parentCtx
	if parent == nil {
		parent = context.Background()
	}
	if remaining, ok := remainingRunBudget(parent, s.hasRunDeadline, s.runDeadline, now); ok {
		if remaining <= 0 {
			return 0, 0, false, review.WrapError(review.ClassTimeout, "engine.verify", context.DeadlineExceeded)
		}
		timeout, budget := attemptBudget(timeout, remaining, true)
		return timeout, budget, false, nil
	}
	return timeout, time.Duration(timeout) * time.Second, false, nil
}

func (s *verificationState) runStage(stage, role string, material review.ReviewContext) (review.ExecutionResult, *review.Attempt, string, error) {
	composed, err := s.engine.composePromptFor(s.request, material, s.profile, s.mode, stage, role)
	if err != nil {
		return review.ExecutionResult{}, nil, "prompt composition failed: " + safeText(err.Error()), nil
	}
	instructions := composed.Instructions
	if strings.TrimSpace(instructions) == "" {
		return review.ExecutionResult{}, nil, "composed verification prompt has no trusted instructions", nil
	}
	route, err := s.readOnlyRoute()
	if err != nil {
		return review.ExecutionResult{}, nil, "read-only verification unavailable: " + safeText(err.Error()), nil
	}
	timeout, budget, exhausted, fatalErr := s.nextCallBudget(route.TimeoutSeconds)
	if fatalErr != nil {
		return review.ExecutionResult{}, nil, "", fatalErr
	}
	if exhausted {
		return review.ExecutionResult{}, nil, "review budget leaves no room for this verification call", nil
	}
	if route.Capabilities.MaxInputBytes > 0 && estimateInputBytes(instructions, material) > route.Capabilities.MaxInputBytes {
		return review.ExecutionResult{}, nil, "verification input exceeds the selected model input limit", nil
	}
	if s.notify != nil {
		switch stage {
		case prompt.VerificationStageVerify:
			s.notify("verify", "verifying significant candidate findings", 0, &route)
		case prompt.VerificationStageSpecialist:
			s.notify("specialist", fmt.Sprintf("running %s specialist review", safeLabel(role)), 0, &route)
		}
	}
	s.callIndex++
	execRequest := review.ExecutionRequest{
		RequestID:      fmt.Sprintf("%s-%s-%d", s.request.ID, stage, s.callIndex),
		Model:          route.Model,
		Instructions:   instructions,
		Context:        cloneReviewContext(material),
		TimeoutSeconds: timeout,
	}
	if err := execRequest.Validate(); err != nil {
		return review.ExecutionResult{}, nil, "invalid verification request: " + safeText(err.Error()), nil
	}
	started := s.engine.clock.Now()
	attemptCtx, cancel := context.WithTimeout(s.ctx, budget)
	result, execErr := route.Backend.Execute(attemptCtx, execRequest, s.observer)
	parentErr := s.ctx.Err()
	logicalExpired := deadlineExpired(s.hasRunDeadline, s.runDeadline, s.engine.clock.Now())
	timedOut := parentErr == nil && !logicalExpired && attemptCtx.Err() == context.DeadlineExceeded
	cancel()
	durationMS := durationMilliseconds(s.engine.clock.Now().Sub(started))

	if parentErr != nil || logicalExpired {
		var fatalErr error
		reason := "verification canceled"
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
		return review.ExecutionResult{}, &attempt, reason, fatalErr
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
	if execErr == nil && result.Status == review.StatusCompleted {
		parsed, parseErr := s.engine.parseResponse(result)
		if parseErr == nil && parsed.Status == review.StatusCompleted {
			attempt := review.Attempt{
				Backend: route.BackendID, Model: route.Model,
				Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
			}
			return parsed, &attempt, "", nil
		}
		if parseErr == nil {
			parseErr = review.WrapError(review.ClassIncomplete, "engine.verify", errors.New("verification response was incomplete"))
		}
		reason := safeText(failureReason(parseErr, result))
		if reason == "" {
			reason = "verification response was incomplete"
		}
		attempt := review.Attempt{
			Backend: route.BackendID, Model: route.Model,
			Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
		}
		return review.ExecutionResult{}, &attempt, reason, nil
	}
	failure := result
	if failure.Status == review.StatusCompleted {
		failure.Status = review.StatusFailed
	}
	reason := safeText(failureReason(execErr, failure))
	if reason == "" {
		reason = "verification call failed"
	}
	attempt := review.Attempt{
		Backend: route.BackendID, Model: route.Model,
		Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
	}
	return review.ExecutionResult{}, &attempt, reason, nil
}

func verdictRank(verdict review.Verdict) int {
	switch verdict {
	case review.VerdictChangesRequested:
		return 3
	case review.VerdictComment:
		return 2
	case review.VerdictPass:
		return 1
	default:
		return 0
	}
}

func strongerVerdict(a, b review.Verdict) review.Verdict {
	if verdictRank(b) > verdictRank(a) {
		return b
	}
	return a
}

func joinSummaries(parts []string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	joined := strings.Join(out, "\n\n")
	const maxSummaryBytes = 32 << 10
	if len(joined) > maxSummaryBytes {
		joined = strings.TrimSpace(joined[:maxSummaryBytes]) + "\n\n[summary truncated]"
	}
	return joined
}

func decideVerificationVerdict(base review.Verdict, findings []review.Finding, limitations []string, candidates, refuted int) review.Verdict {
	if len(findings) > 0 {
		if base == review.VerdictChangesRequested {
			return review.VerdictChangesRequested
		}
		return review.VerdictComment
	}
	if len(limitations) > 0 {
		if base == review.VerdictChangesRequested {
			return review.VerdictChangesRequested
		}
		return review.VerdictComment
	}
	switch base {
	case review.VerdictPass:
		return review.VerdictPass
	case review.VerdictChangesRequested:
		if candidates > 0 && refuted >= candidates {
			return review.VerdictPass
		}
		return review.VerdictChangesRequested
	default:
		return review.VerdictComment
	}
}

func (e *Engine) verifyCandidates(state *verificationState, parsed review.ExecutionResult) (review.ExecutionResult, []review.Attempt, error) {
	if state == nil || state.mode == "" {
		return parsed, nil, nil
	}
	findings := append([]review.Finding(nil), parsed.Findings...)
	limitations := append([]string(nil), parsed.Limitations...)
	extraAttempts := make([]review.Attempt, 0, 4)
	summaryParts := make([]string, 0, 3)
	summaryParts = append(summaryParts, parsed.Summary)
	baseVerdict := parsed.Verdict
	candidateCount := len(findings)
	// In guarded auto-fix runs the primary backend may mutate the workspace.
	// Verification and deterministic validation must reason from the pinned
	// collected material only, never from post-review working-tree changes.
	pinnedMaterial := state.material
	if state.opts.AutoFix {
		pinnedMaterial.Workspace = ""
	}

	if state.mode == review.VerificationModeDeep {
		for _, role := range []string{"security", "tests-regressions"} {
			sub, attempt, reason, fatalErr := state.runStage(prompt.VerificationStageSpecialist, role, pinnedMaterial)
			if attempt != nil {
				extraAttempts = append(extraAttempts, *attempt)
			}
			if fatalErr != nil {
				return parsed, extraAttempts, fatalErr
			}
			if reason != "" || sub.Status != review.StatusCompleted {
				if reason == "" {
					reason = "specialist review did not complete"
				}
				limitations = append(limitations, fmt.Sprintf("Deep specialist review (%s) did not complete: %s", role, safeText(reason)))
				continue
			}
			findings = append(findings, sub.Findings...)
			limitations = append(limitations, verificationLimitations(sub.Limitations)...)
			summaryParts = append(summaryParts, sub.Summary)
			baseVerdict = strongerVerdict(baseVerdict, sub.Verdict)
		}
		findings = verifypkg.Deduplicate(findings)
	}

	findings, deterministicLimitations := verifypkg.DeterministicValidate(findings, pinnedMaterial)
	limitations = append(limitations, deterministicLimitations...)

	targets, overflow := verifypkg.CandidateIndices(findings)
	for _, idx := range overflow {
		if idx < 0 || idx >= len(findings) {
			continue
		}
		findings[idx].VerificationStatus = review.VerificationStatusUnverified
		limitations = append(limitations, fmt.Sprintf(
			"Finding at %s exceeds the independent verification candidate limit (%d) and remains unverified.",
			findings[idx].Location.String(), verifypkg.MaxVerificationCandidates))
	}

	if state.mode != review.VerificationModeFast && len(targets) > 0 {
		payload, err := verifypkg.CandidatesJSON(findings, targets)
		if err != nil {
			for _, idx := range targets {
				if idx >= 0 && idx < len(findings) {
					findings[idx].VerificationStatus = review.VerificationStatusUnverified
				}
			}
			limitations = append(limitations, "Independent verification did not complete: candidates could not be serialized.")
		} else {
			verifyMaterial := cloneReviewContext(pinnedMaterial)
			verifyMaterial.Text = append(verifyMaterial.Text, review.LabeledText{
				Label: "verification:candidates",
				Text:  payload,
			})
			sub, attempt, reason, fatalErr := state.runStage(prompt.VerificationStageVerify, "", verifyMaterial)
			if attempt != nil {
				extraAttempts = append(extraAttempts, *attempt)
			}
			if fatalErr != nil {
				return parsed, extraAttempts, fatalErr
			}
			if reason != "" || sub.Status != review.StatusCompleted {
				if reason == "" {
					reason = "verification did not complete"
				}
				for _, idx := range targets {
					if idx >= 0 && idx < len(findings) {
						findings[idx].VerificationStatus = review.VerificationStatusUnverified
					}
				}
				limitations = append(limitations, "Independent verification did not complete: "+safeText(reason))
			} else {
				updated, _, unresolved := verifypkg.MergeVerification(findings, targets, sub.Findings)
				findings = updated
				limitations = append(limitations, verificationLimitations(sub.Limitations)...)
				if unresolved > 0 {
					limitations = append(limitations, fmt.Sprintf(
						"Independent verification left %d candidate(s) unresolved; they remain unverified.", unresolved))
				}
			}
		}
	}

	candidateCount = len(findings)
	filtered := make([]review.Finding, 0, len(findings))
	refuted := 0
	for _, finding := range findings {
		if finding.VerificationStatus == review.VerificationStatusRefuted {
			refuted++
			continue
		}
		filtered = append(filtered, finding)
	}
	finalLimitations := mergeUniqueStrings(limitations, nil)
	finalVerdict := decideVerificationVerdict(baseVerdict, filtered, finalLimitations, candidateCount, refuted)

	parsed.Findings = filtered
	parsed.Limitations = finalLimitations
	parsed.Summary = joinSummaries(summaryParts)
	parsed.Verdict = finalVerdict
	parsed.Markdown = ""
	return parsed, extraAttempts, nil
}
