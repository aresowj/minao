// Package autofix implements the guarded verification and delivery lifecycle
// for candidate fixes produced in an isolated workspace snapshot. It validates
// branch and patch boundaries, runs only trusted relevant checks, requires a
// read-only re-review, and delegates runner-controlled commit and verified push
// to the workspace package.
package autofix

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

// Stable machine-readable failure reason codes.
const (
	ReasonDisabled               = "disabled"
	ReasonBranchInvalid          = "branch_invalid"
	ReasonChangesFailed          = "changes_failed"
	ReasonPatchInvalid           = "patch_invalid"
	ReasonProtectedPath          = "protected_path"
	ReasonCommitFailed           = "commit_failed"
	ReasonCheckFailed            = "check_failed"
	ReasonCheckModifiedWorkspace = "check_modified_workspace"
	ReasonReReviewFailed         = "re_review_failed"
	ReasonReReviewModified       = "re_review_modified_workspace"
	ReasonStaleBranch            = "stale_branch"
	ReasonPushFailed             = "push_failed"
	ReasonRemoteSHAMismatch      = "remote_sha_mismatch"
)

// Check is one runner-owned trusted check command. Argv is executed directly
// without a shell, in the isolated snapshot environment.
type Check struct {
	Name string
	Argv []string
}

// ReReviewFunc runs a read-only review over the committed candidate patch.
type ReReviewFunc func(ctx context.Context, patch workspace.FixPatch) (review.ReviewResult, error)

// Options configures one guarded verification and delivery attempt.
type Options struct {
	Snapshot *workspace.Snapshot
	Grant    policy.FixGrant
	// ProtectedPaths overrides the protected patterns captured by the
	// snapshot. Nil uses the snapshot's trusted protected patterns.
	ProtectedPaths []string
	// Checks overrides automatic trusted check selection when non-nil.
	Checks []Check
	// CheckTimeout bounds one trusted check. Zero uses 10 minutes.
	CheckTimeout time.Duration
	// ReReview is required before any commit is pushed. It receives the
	// committed fix patch and must return a read-only review result.
	ReReview ReReviewFunc
}

// Result is the machine output of the guarded auto-fix lifecycle plus the
// verification error, when any.
type Result struct {
	Outcome review.FixOutcome
	Err     error
}

// Deliver validates and delivers a candidate fix. A clean no-op returns
// FixStatusNoFixes with no error. Any uncommitted, committed, or reverted
// change is evaluated on the fix grant's branch before delivery.
func Deliver(ctx context.Context, opts Options) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	failDetailed := func(base review.FixOutcome, code, message string, cause error) Result {
		if cause == nil {
			cause = errors.New(message)
		}
		class := review.ErrorClassOf(cause)
		switch class {
		case review.ClassCanceled, review.ClassTimeout, review.ClassPublish:
			// Preserve cancellation/timeout and publication classifications.
		default:
			cause = review.WrapError(review.ClassIncomplete, "autofix."+code, cause)
		}
		base.Status = review.FixStatusFailedVerification
		base.ReasonCode = code
		base.Reason = sanitizeReason(message)
		base.RemoteSHA = ""
		return Result{Outcome: base, Err: cause}
	}
	fail := func(code, message string, cause error) Result {
		return failDetailed(review.FixOutcome{}, code, message, cause)
	}
	if opts.Snapshot == nil {
		return fail(ReasonBranchInvalid, "auto-fix snapshot is not available", nil)
	}
	if !opts.Snapshot.FixEnabled() || !opts.Grant.AllowFix || !opts.Grant.Allowed() {
		reason := strings.TrimSpace(opts.Snapshot.DenyReason())
		if reason == "" {
			reason = "auto-fix is not enabled for this snapshot"
		}
		return Result{Outcome: review.FixOutcome{
			Status:     review.FixStatusDisabled,
			ReasonCode: ReasonDisabled,
			Reason:     sanitizeReason(reason),
		}}
	}
	if err := opts.Snapshot.ValidateFixState(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fail(ReasonBranchInvalid, "auto-fix validation was interrupted", ctxErr)
		}
		return fail(ReasonBranchInvalid, "auto-fix branch validation failed: "+err.Error(), err)
	}
	if err := ctx.Err(); err != nil {
		return fail(ReasonBranchInvalid, "auto-fix verification was interrupted", err)
	}

	changes, err := opts.Snapshot.Changes(ctx)
	if err != nil {
		return fail(ReasonChangesFailed, "auto-fix change inspection failed: "+err.Error(), err)
	}
	if changes.Empty() {
		return Result{Outcome: review.FixOutcome{Status: review.FixStatusNoFixes}}
	}

	paths, err := opts.Snapshot.FixChangedPaths(ctx, opts.Grant.HeadOID)
	if err != nil {
		return fail(ReasonPatchInvalid, "auto-fix patch inspection failed: "+err.Error(), err)
	}
	if len(paths) == 0 {
		return fail(ReasonPatchInvalid, "auto-fix reported changes but produced no changed files", nil)
	}

	patterns := opts.ProtectedPaths
	if patterns == nil {
		patterns = opts.Snapshot.ProtectedPaths()
	}
	if protected := policy.ProtectedChanges(paths, patterns); len(protected) > 0 {
		return fail(ReasonProtectedPath, policy.FormatProtectedPathDenial(protected), nil)
	}

	commitSHA, err := opts.Snapshot.CommitFix(ctx, "minao: apply verified auto-fix")
	if err != nil {
		code := ReasonCommitFailed
		if strings.Contains(err.Error(), "branch") || strings.Contains(err.Error(), "hook") {
			code = ReasonBranchInvalid
		}
		return fail(code, "auto-fix commit failed: "+err.Error(), err)
	}
	if err := ctx.Err(); err != nil {
		return fail(ReasonCommitFailed, "auto-fix verification was interrupted", err)
	}

	selectedChecks := opts.Checks
	if selectedChecks == nil {
		selectedChecks, err = SelectChecks(opts.Snapshot.Dir(), paths)
		if err != nil {
			return fail(ReasonCheckFailed, "trusted check selection failed: "+err.Error(), err)
		}
	}
	checkResults := make([]review.FixCheck, 0, len(selectedChecks))
	for _, check := range selectedChecks {
		commandResult, runErr := opts.Snapshot.RunTrustedCheck(ctx, check.Name, check.Argv, opts.CheckTimeout)
		passed := runErr == nil && commandResult.ExitCode == 0
		checkResult := review.FixCheck{
			Name:     check.Name,
			Passed:   passed,
			ExitCode: commandResult.ExitCode,
		}
		if !passed {
			checkResult.Reason = checkFailureReason(commandResult, runErr)
		}
		checkResults = append(checkResults, checkResult)
		if !passed {
			out := Result{
				Outcome: review.FixOutcome{
					Status:       review.FixStatusFailedVerification,
					ReasonCode:   ReasonCheckFailed,
					Reason:       sanitizeReason(fmt.Sprintf("trusted check %q failed: %s", check.Name, checkResult.Reason)),
					ChangedFiles: append([]string(nil), paths...),
					Checks:       checkResults,
					CommitSHA:    commitSHA,
				},
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				class := review.ClassCanceled
				if errors.Is(ctxErr, context.DeadlineExceeded) {
					class = review.ClassTimeout
				}
				out.Err = review.WrapError(class, "autofix."+ReasonCheckFailed, ctxErr)
				return out
			}
			cause := errors.New(checkResult.Reason)
			out.Err = review.WrapError(review.ClassIncomplete, "autofix."+ReasonCheckFailed, cause)
			return out
		}
	}
	if dirty, err := opts.Snapshot.UncommittedChanges(ctx); err != nil {
		return failDetailed(review.FixOutcome{
			ChangedFiles: append([]string(nil), paths...),
			Checks:       checkResults,
			CommitSHA:    commitSHA,
		}, ReasonChangesFailed, "auto-fix workspace verification failed after checks: "+err.Error(), err)
	} else if len(dirty) > 0 {
		return failDetailed(review.FixOutcome{
			ChangedFiles: append([]string(nil), paths...),
			Checks:       checkResults,
			CommitSHA:    commitSHA,
		}, ReasonCheckModifiedWorkspace, "trusted check modified the candidate fix workspace; refusing delivery", nil)
	}

	patch, err := opts.Snapshot.FixPatch(ctx, opts.Grant.HeadOID)
	if err != nil {
		return fail(ReasonPatchInvalid, "auto-fix patch could not be prepared for re-review: "+err.Error(), err)
	}
	if opts.ReReview == nil {
		return fail(ReasonReReviewFailed, "auto-fix re-review is not configured; refusing delivery", nil)
	}
	reReview, reReviewErr := opts.ReReview(ctx, patch)
	if reReviewErr != nil {
		base := review.FixOutcome{
			ChangedFiles: append([]string(nil), paths...),
			Checks:       checkResults,
			CommitSHA:    commitSHA,
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return failDetailed(base, ReasonReReviewFailed, "auto-fix re-review was interrupted", ctxErr)
		}
		return failDetailed(base, ReasonReReviewFailed, "auto-fix re-review failed: "+reReviewErr.Error(), reReviewErr)
	}
	baseOutcome := review.FixOutcome{
		ChangedFiles:    append([]string(nil), paths...),
		Checks:          checkResults,
		ReReviewVerdict: reReview.Verdict,
		CommitSHA:       commitSHA,
	}
	if rejection := reReviewRejection(reReview); rejection != "" {
		return failDetailed(baseOutcome, ReasonReReviewFailed, rejection, nil)
	}
	if err := opts.Snapshot.ValidateFixState(ctx); err != nil {
		return failDetailed(baseOutcome, ReasonReReviewModified, "auto-fix workspace changed during re-review: "+err.Error(), err)
	}
	if dirty, err := opts.Snapshot.UncommittedChanges(ctx); err != nil {
		return failDetailed(baseOutcome, ReasonChangesFailed, "auto-fix workspace verification failed after re-review: "+err.Error(), err)
	} else if len(dirty) > 0 {
		return failDetailed(baseOutcome, ReasonReReviewModified, "re-review modified the candidate fix workspace; refusing delivery", nil)
	}
	currentHead, err := opts.Snapshot.CurrentHead(ctx)
	if err != nil || currentHead != commitSHA {
		if err == nil {
			err = errors.New("candidate fix HEAD changed during re-review")
		}
		return failDetailed(baseOutcome, ReasonReReviewModified, "candidate fix HEAD changed during re-review", err)
	}

	if err := opts.Snapshot.Push(ctx); err != nil {
		code := ReasonPushFailed
		if strings.Contains(err.Error(), "PR head moved") {
			code = ReasonStaleBranch
		} else if strings.Contains(err.Error(), "does not match pushed commit") {
			code = ReasonRemoteSHAMismatch
		}
		return failDetailed(baseOutcome, code, err.Error(), err)
	}
	if verifiedHead, err := opts.Snapshot.CurrentHead(ctx); err != nil || verifiedHead != commitSHA {
		if err == nil {
			err = errors.New("local fix head changed after push")
		}
		return failDetailed(baseOutcome, ReasonRemoteSHAMismatch, "remote verification failed after push", err)
	}
	return Result{Outcome: review.FixOutcome{
		Status:          review.FixStatusDelivered,
		ChangedFiles:    append([]string(nil), paths...),
		Checks:          checkResults,
		ReReviewVerdict: reReview.Verdict,
		CommitSHA:       commitSHA,
		RemoteSHA:       commitSHA,
	}}
}

func reReviewRejection(result review.ReviewResult) string {
	if result.Status != review.StatusCompleted {
		return "re-review did not complete"
	}
	if result.Verdict == review.VerdictChangesRequested {
		return "re-review requested changes on the candidate fix"
	}
	for _, finding := range result.Findings {
		switch finding.Severity {
		case review.SeverityCritical, review.SeverityHigh, review.SeverityMedium:
			return fmt.Sprintf("re-review reported a %s finding at %s", finding.Severity, finding.Location.String())
		}
	}
	if len(result.Limitations) > 0 {
		return "re-review reported limitations that prevent verification"
	}
	return ""
}

func checkFailureReason(result runtime.Result, err error) string {
	if err != nil {
		return sanitizeReason(err.Error())
	}
	return fmt.Sprintf("exited with code %d", result.ExitCode)
}

func sanitizeReason(value string) string {
	value = runtime.NewRedactor().Redact(value)
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.TrimSpace(value)
	if len(value) > 512 {
		value = value[:509] + "..."
	}
	return value
}
