package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

type resultPolicy struct {
	blockingSeverity review.Severity
	incompleteReview string
}

func resultPolicyFor(profile *effectiveProfile) resultPolicy {
	policy := resultPolicy{
		blockingSeverity: review.SeverityHigh,
		incompleteReview: provider.IncompleteReviewComment,
	}
	if profile == nil {
		return policy
	}
	switch value := strings.ToLower(strings.TrimSpace(profile.profile.BlockingSeverity)); value {
	case provider.BlockingSeverityNone:
		policy.blockingSeverity = ""
	case "":
		policy.blockingSeverity = review.SeverityHigh
	case string(review.SeverityCritical), string(review.SeverityHigh), string(review.SeverityMedium), string(review.SeverityLow):
		policy.blockingSeverity = review.Severity(value)
	}
	if value := strings.ToLower(strings.TrimSpace(profile.profile.IncompleteReview)); value == provider.IncompleteReviewFail {
		policy.incompleteReview = provider.IncompleteReviewFail
	}
	return policy
}

func (e *Engine) parseResponse(result review.ExecutionResult, material review.ReviewContext) (review.ExecutionResult, error) {
	parseOpts := output.ParseOptions{Diagnostics: e.opts.Diagnostics}
	var parsed review.ExecutionResult
	var err error
	if result.ResponseFormat != review.ResponseFormatMarkdown {
		parsed, err = output.NormalizeExecutionResult(result, parseOpts)
	} else {
		if strings.TrimSpace(result.Markdown) == "" {
			return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "engine.parse",
				errors.New("completed review response is empty"))
		}
		parsed, err = e.parser.Parse(result.Markdown, parseOpts)
		if err == nil {
			if parsed.Status == "" {
				parsed.Status = review.StatusCompleted
			}
			if parsed.Status != review.StatusCompleted {
				return parsed, review.WrapError(review.ClassIncomplete, "engine.parse", errors.New("parser returned an incomplete result"))
			}
			if parsed.Summary == "" {
				parsed.Summary = result.Summary
			}
			if len(parsed.Findings) == 0 && len(result.Findings) > 0 {
				parsed.Findings = append([]review.Finding(nil), result.Findings...)
			}
			if len(parsed.PreviousFindings) == 0 && len(result.PreviousFindings) > 0 {
				parsed.PreviousFindings = append([]review.PreviousFinding(nil), result.PreviousFindings...)
			}
			parsed.Limitations = mergeUniqueStrings(parsed.Limitations, result.Limitations)
			if !parsed.Verdict.Valid() {
				parsed.Verdict = review.VerdictComment
			}
			parsed.ResponseFormat = review.ResponseFormatStructured
			parsed, err = output.NormalizeExecutionResult(parsed, parseOpts)
		}
	}
	if err != nil {
		if review.ErrorClassOf(err) == review.ClassInternal {
			return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "engine.parse", err)
		}
		return review.ExecutionResult{}, err
	}
	if err := output.ValidateLocations(parsed, material); err != nil {
		return review.ExecutionResult{}, err
	}
	if result.Usage != nil {
		usage := *result.Usage
		parsed.Usage = &usage
	}
	return parsed, nil
}

type resultMeta struct {
	coverage    *review.Coverage
	budget      *review.BudgetReport
	limitations []string
}

func (e *Engine) completeResult(parsed review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, profile *effectiveProfile) (review.ReviewResult, error) {
	return e.completeResultWithMeta(parsed, attempts, material, profile, nil)
}

func (e *Engine) completeResultWithMeta(parsed review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext, profile *effectiveProfile, meta *resultMeta) (review.ReviewResult, error) {
	limitations := mergeUniqueStrings(parsed.Limitations, material.Limitations)
	if meta != nil {
		limitations = mergeUniqueStrings(limitations, meta.limitations)
	}
	if meta != nil && meta.coverage != nil && meta.coverage.HasGaps() {
		limitations = appendUniqueString(limitations, "approval withheld because review coverage is incomplete")
	}
	findings := output.SortFindings(parsed.Findings)
	previous := output.SortPreviousFindings(parsed.PreviousFindings)
	verdict := parsed.Verdict
	if !verdict.Valid() {
		verdict = review.VerdictComment
	}
	policy := resultPolicyFor(profile)
	if incomplete := incompleteLimitationCount(limitations); policy.incompleteReview == provider.IncompleteReviewFail && incomplete > 0 {
		return review.ReviewResult{}, review.WrapError(review.ClassIncomplete, "engine.aggregate",
			fmt.Errorf("incomplete review rejected by trusted policy: %d limitation(s) reported", incomplete))
	}
	if verdict == review.VerdictPass && (len(findings) > 0 || len(limitations) > 0) {
		verdict = review.VerdictComment
		limitations = appendUniqueString(limitations, "approval withheld because findings or limitations were reported")
	}
	unresolvedPrevious, blockingPrevious := previousFindingPolicy(previous, policy.blockingSeverity)
	if verdict == review.VerdictPass && unresolvedPrevious {
		verdict = review.VerdictComment
		limitations = appendUniqueString(limitations, "approval withheld because previous findings remain unresolved")
	}
	if policy.blockingSeverity != "" && hasBlockingFinding(findings, policy.blockingSeverity) && verdict != review.VerdictChangesRequested {
		verdict = review.VerdictChangesRequested
		limitations = appendUniqueString(limitations,
			fmt.Sprintf("trusted severity gate escalated verdict to changes_requested because a finding at or above %s severity was reported", policy.blockingSeverity))
	}
	if blockingPrevious && verdict != review.VerdictChangesRequested {
		verdict = review.VerdictChangesRequested
		limitations = appendUniqueString(limitations,
			fmt.Sprintf("trusted severity gate escalated verdict to changes_requested because an unresolved previous finding at or above %s severity was reported", policy.blockingSeverity))
	}
	final := review.ReviewResult{
		Status:           review.StatusCompleted,
		Verdict:          verdict,
		Summary:          parsed.Summary,
		Findings:         findings,
		PreviousFindings: previous,
		Limitations:      limitations,
		Attempts:         append([]review.Attempt(nil), attempts...),
	}
	if meta != nil {
		if meta.coverage != nil {
			coverage := *meta.coverage
			final.Coverage = &coverage
		}
		if meta.budget != nil {
			budget := *meta.budget
			final.Budget = &budget
		}
	}
	if usage := usageFromResult(parsed); !usage.Empty() {
		final.Usage = &usage
	}
	final = final.Normalize()
	final.Markdown = output.CanonicalReviewMarkdown(final.Verdict, final.Summary, final.Findings, final.PreviousFindings, final.Limitations)
	if err := final.Validate(); err != nil {
		return review.ReviewResult{}, review.WrapError(review.ClassIncomplete, "engine.aggregate", err)
	}
	return final, nil
}

func usageFromResult(result review.ExecutionResult) review.Usage {
	var usage review.Usage
	if result.Usage != nil {
		usage.Add(*result.Usage)
	}
	return usage
}

func attemptsUsage(attempts []review.Attempt) review.Usage {
	var usage review.Usage
	for _, attempt := range attempts {
		if attempt.Usage != nil {
			usage.Add(*attempt.Usage)
		}
	}
	return usage
}

func incompleteLimitationCount(limitations []string) int {
	count := 0
	for _, limitation := range limitations {
		trimmed := strings.TrimSpace(limitation)
		if trimmed == "" || trimmed == output.DowngradeWarning || trimmed == output.PreviousUnresolvedWarning {
			continue
		}
		count++
	}
	return count
}

func previousFindingPolicy(previous []review.PreviousFinding, threshold review.Severity) (unresolved, blocking bool) {
	minimum := output.SeverityRank(threshold)
	for _, finding := range previous {
		if finding.Status == review.PreviousFindingAddressed {
			continue
		}
		unresolved = true
		if minimum > 0 && output.SeverityRank(finding.Severity) >= minimum {
			blocking = true
		}
	}
	return unresolved, blocking
}

func hasBlockingFinding(findings []review.Finding, threshold review.Severity) bool {
	minimum := output.SeverityRank(threshold)
	if minimum == 0 {
		return false
	}
	for _, finding := range findings {
		if output.SeverityRank(finding.Severity) >= minimum {
			return true
		}
	}
	return false
}

func (e *Engine) failoverEligible(result review.ExecutionResult, err error) bool {
	if e.failover != nil {
		return e.failover(result, err)
	}
	return defaultFailoverEligible(result, err)
}

func (e *Engine) checkUntouched(ctx context.Context, dir, expectedHeadOID string) (bool, string, error) {
	if strings.TrimSpace(dir) == "" || e.worktree == nil {
		return true, "", nil
	}
	state, err := e.worktree.CheckWorktree(ctx, dir, expectedHeadOID)
	if err != nil {
		return false, "workspace could not be verified: " + safeText(err.Error()), err
	}
	if !state.Clean {
		reason := strings.TrimSpace(state.Reason)
		if reason == "" {
			reason = "review checkout was modified during the attempt"
		}
		return false, reason, nil
	}
	return true, "", nil
}

func (e *Engine) maybePublish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult, opts RunOptions, observer review.Observer) error {
	if !opts.AuthorizePublish || e.opts.Publisher == nil {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	review.NotifyObserver(observer, review.Progress{Stage: "publish", Message: "publishing review result"})
	if err := e.opts.Publisher.Publish(ctx, request, result); err != nil {
		return review.WrapError(review.ClassPublish, "engine.publish", err)
	}
	return nil
}

func validateAutoFixTarget(material review.ReviewContext, route RoutePlan, opts RunOptions) error {
	const op = "engine.fix"
	if material.Git == nil {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a validated Git target"))
	}
	if err := material.Git.Validate(); err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if strings.TrimSpace(material.Workspace) == "" {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a review workspace"))
	}
	info, err := os.Stat(material.Workspace)
	if err != nil || !info.IsDir() {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix workspace is not an accessible directory"))
	}
	grant := opts.FixGrant
	if !policy.ValidCommitOID(grant.HeadOID) {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a validated head commit"))
	}
	if grant.HeadOID != material.Git.HeadSHA {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix grant head does not match the review Git target"))
	}
	validated := policy.ValidateFixForBackend(grant, true, true, route.BackendID)
	if !validated.AllowFix {
		reason := validated.DenyReason
		if strings.TrimSpace(reason) == "" {
			reason = string(validated.Reason)
		}
		return review.WrapError(review.ClassUnsupported, op, fmt.Errorf("auto-fix is not authorized for this backend or target: %s", safeText(reason)))
	}
	return nil
}

func deriveSingleCoverage(material review.ReviewContext, completed bool) review.Coverage {
	var coverage review.Coverage
	if material.Coverage != nil {
		coverage = *material.Coverage
	} else if len(material.Units) > 0 {
		files := map[string]bool{}
		for _, unit := range material.Units {
			files[unitFileKey(unit)] = true
		}
		coverage.Selected = len(files) + len(material.Attachments)
	} else {
		coverage.Selected = len(material.Text) + len(material.Attachments)
	}
	if coverage.Selected < 0 {
		coverage.Selected = 0
	}
	if completed {
		coverage.Reviewed = coverage.Selected - coverage.Failed - coverage.Truncated
		if coverage.Reviewed < 0 {
			coverage.Reviewed = 0
		}
	} else {
		coverage.Reviewed = 0
		coverage.Failed = coverage.Selected - coverage.Truncated
		if coverage.Failed < 0 {
			coverage.Failed = 0
		}
	}
	return coverage
}

func metaForSingleMaterial(material review.ReviewContext, opts RunOptions, profile *effectiveProfile, coverage review.Coverage, attempts []review.Attempt, started time.Time) *resultMeta {
	limitations := append([]string(nil), material.Limitations...)
	if coverage.HasGaps() {
		limitations = appendUniqueString(limitations, "approval withheld because review coverage is incomplete")
	}
	inputBytes := estimateInputBytes("", material)
	budget := &review.BudgetReport{
		Batches:             1,
		Requests:            len(attempts),
		MaxRequests:         normalizedMaxRequests(opts),
		InputBytes:          inputBytes,
		MaxRequestBytes:     opts.MaxRequestBytes,
		MaxTotalInputBytes:  normalizedMaxTotalBytes(opts),
		ElapsedMilliseconds: durationMilliseconds(time.Since(started)),
		StepBudgetSeconds:   durationSeconds(opts.StepBudget),
	}
	if profile != nil {
		budget.TotalBudgetSeconds = profile.profile.TotalBudgetSeconds
	}
	return &resultMeta{coverage: &coverage, budget: budget, limitations: limitations}
}

func failedReviewResult(attempts []review.Attempt, material *review.ReviewContext) review.ReviewResult {
	return failedReviewResultWithMeta(attempts, material, nil)
}

func failedReviewResultWithMeta(attempts []review.Attempt, material *review.ReviewContext, meta *resultMeta) review.ReviewResult {
	result := review.ReviewResult{
		Status:   review.StatusFailed,
		Attempts: append([]review.Attempt(nil), attempts...),
	}
	if material != nil && len(material.Limitations) > 0 {
		result.Limitations = append([]string(nil), material.Limitations...)
	}
	if material != nil && material.Coverage != nil {
		coverage := *material.Coverage
		result.Coverage = &coverage
	}
	if meta != nil {
		result.Limitations = mergeUniqueStrings(result.Limitations, meta.limitations)
		if meta.coverage != nil {
			coverage := *meta.coverage
			result.Coverage = &coverage
		}
		if meta.budget != nil {
			budget := *meta.budget
			result.Budget = &budget
		}
	}
	if usage := attemptsUsage(attempts); !usage.Empty() {
		result.Usage = &usage
	}
	return result.Normalize()
}

// ExitCodeFor maps an engine outcome error to the stable process exit code.
func ExitCodeFor(err error) int {
	if err == nil {
		return ExitSuccess
	}
	if errors.Is(err, ErrHandoff) {
		return ExitHandoff
	}
	switch review.ErrorClassOf(err) {
	case review.ClassInvalidRequest, review.ClassUnsupported:
		return ExitUsage
	case review.ClassTimeout:
		return ExitTimeout
	case review.ClassCanceled:
		return ExitCanceled
	default:
		return ExitFailure
	}
}

func safeReason(err error, result review.ExecutionResult) string {
	reason := strings.TrimSpace(result.Reason)
	if reason == "" && err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = "review attempt failed"
	}
	return safeText(reason)
}

func failureReason(err error, result review.ExecutionResult) string {
	return safeReason(err, result)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var tokenRedactor = rt.NewRedactor()

func safeText(value string) string {
	if value == "" {
		return ""
	}
	value = tokenRedactor.Redact(value)
	var b strings.Builder
	lastSpace := false
	for _, r := range value {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || unicode.IsSpace(r):
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		case r < 0x20 || r == 0x7f:
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
		if b.Len() >= 512 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func safeLabel(value string) string {
	cleaned := safeText(value)
	if len(cleaned) > 200 {
		cleaned = cleaned[:197] + "..."
	}
	return cleaned
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrTimeout) || review.ErrorClassOf(err) == review.ClassTimeout
}

func durationSeconds(value time.Duration) int {
	if value <= 0 {
		return 0
	}
	return int(value / time.Second)
}

func durationSecondsClamped(value time.Duration) int {
	if value <= 0 {
		return 0
	}
	return durationSeconds(value)
}

func durationMilliseconds(value time.Duration) int64 {
	if value <= 0 {
		return 0
	}
	ms := value.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	return ms
}
