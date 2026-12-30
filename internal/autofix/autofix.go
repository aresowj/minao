// Package autofix implements the guarded verification and delivery lifecycle
// for candidate fixes produced in an isolated workspace snapshot. It validates
// branch and patch boundaries, runs only static runner-owned checks, requires a
// read-only re-review against the original verified findings, and delegates
// runner-controlled commit and verified push to the workspace package.
package autofix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

// ReReviewFunc runs a read-only review over the committed candidate patch and
// the original verified findings.
type ReReviewFunc func(ctx context.Context, patch workspace.FixPatch, original *OriginalReview) (review.ReviewResult, error)

// CheckRunner executes one static check command.
type CheckRunner func(ctx context.Context, check Check, timeout time.Duration) (runtime.Result, error)

// Options configures one guarded verification and delivery attempt.
type Options struct {
	Snapshot *workspace.Snapshot
	Grant    policy.FixGrant
	// ProtectedPaths overrides the protected patterns captured by the
	// snapshot. Nil uses the snapshot's trusted protected patterns.
	ProtectedPaths []string
	// Checks overrides automatic static check selection when non-nil.
	Checks []Check
	// CheckTimeout bounds one check. Zero uses 10 minutes.
	CheckTimeout time.Duration
	// OriginalReview carries the verified findings from the initial review as
	// untrusted evidence for re-review and patch-scope validation.
	OriginalReview *OriginalReview
	// ReReview is required before any commit is pushed. It receives the
	// committed fix patch, the original findings, and must return a read-only
	// review result.
	ReReview ReReviewFunc
}

// CheckResult describes one static check outcome without embedding raw output.
type CheckResult struct {
	Name     string
	Passed   bool
	ExitCode int
	Reason   string
}

// CheckFailure describes a failed static check without embedding raw output.
type CheckFailure struct {
	Results []CheckResult
	Failed  CheckResult
}

// EvaluateChecks runs runner-owned static checks with bounded time and
// redacted machine results.
func EvaluateChecks(ctx context.Context, checks []Check, timeout time.Duration, run CheckRunner) ([]CheckResult, *CheckFailure, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	results := make([]CheckResult, 0, len(checks))
	for _, check := range checks {
		var (
			commandResult runtime.Result
			runErr        error
		)
		if run == nil {
			runErr = errors.New("check runner is not configured")
		} else {
			commandResult, runErr = run(ctx, check, timeout)
		}
		passed, reason := evaluateCheckResult(check, commandResult, runErr)
		checkResult := CheckResult{
			Name:     check.Name,
			Passed:   passed,
			ExitCode: commandResult.ExitCode,
			Reason:   reason,
		}
		results = append(results, checkResult)
		if !passed {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return results, &CheckFailure{Results: results, Failed: checkResult}, ctxErr
			}
			return results, &CheckFailure{Results: results, Failed: checkResult}, nil
		}
	}
	return results, nil, nil
}

func evaluateCheckResult(check Check, result runtime.Result, err error) (bool, string) {
	if err != nil {
		return false, sanitizeReason(err.Error())
	}
	if result.ExitCode != 0 {
		return false, fmt.Sprintf("exited with code %d", result.ExitCode)
	}
	if check.RejectOutput && len(bytes.TrimSpace(result.Stdout)) > 0 {
		return false, "reported issues"
	}
	return true, ""
}

// ValidatePatchScope validates that a candidate patch stays within protected
// path policy and is tied to the original verified findings.
func ValidatePatchScope(paths []string, protectedPatterns []string, original *OriginalReview) error {
	if protected := policy.ProtectedChanges(paths, protectedPatterns); len(protected) > 0 {
		return errors.New(policy.FormatProtectedPathDenial(protected))
	}
	if rejection := UnrelatedPatchRejection(paths, original); rejection != "" {
		return errors.New(rejection)
	}
	return nil
}

// UnrelatedPatchRejection reports why a patch is not tied to any verified
// finding from the original review.
func UnrelatedPatchRejection(files []string, original *OriginalReview) string {
	allowed := make([]string, 0)
	if original != nil {
		for _, finding := range original.Findings {
			if location := normalizePatchPath(finding.Location.Path); location != "" {
				allowed = append(allowed, location)
			}
		}
		for _, finding := range original.PreviousFindings {
			if finding.Status == review.PreviousFindingAddressed {
				continue
			}
			if location := normalizePatchPath(finding.Location.Path); location != "" {
				allowed = append(allowed, location)
			}
		}
	}
	if len(allowed) == 0 {
		return "auto-fix patch has no verified original findings to justify changes"
	}
	unrelated := make([]string, 0)
	for _, file := range files {
		normalized := normalizePatchPath(file)
		related := false
		for _, findingPath := range allowed {
			if findingAllowsFile(findingPath, normalized) {
				related = true
				break
			}
		}
		if !related {
			unrelated = append(unrelated, file)
		}
	}
	if len(unrelated) == 0 {
		return ""
	}
	listed := make([]string, 0, len(unrelated))
	for i, file := range unrelated {
		if i >= 3 {
			break
		}
		listed = append(listed, policy.SanitizePathForComment(file))
	}
	message := fmt.Sprintf("auto-fix patch changes unrelated file(s) without a verified finding: %s", strings.Join(listed, ", "))
	if len(unrelated) > 3 {
		message += fmt.Sprintf(" (and %d more)", len(unrelated)-3)
	}
	return message
}

func normalizePatchPath(value string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(value, `\`, "/"))
	trimmed = strings.TrimPrefix(trimmed, "./")
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "\x00") {
		return ""
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	if strings.HasSuffix(trimmed, "/") {
		clean += "/"
	}
	return clean
}

func findingAllowsFile(findingPath, file string) bool {
	if findingPath == "" || file == "" {
		return false
	}
	if findingPath == file {
		return true
	}
	if strings.HasSuffix(findingPath, "/") {
		return strings.HasPrefix(file, findingPath)
	}
	findingDir, findingBase := path.Split(findingPath)
	fileDir, fileBase := path.Split(file)
	if findingDir != fileDir {
		return false
	}
	findingExt := path.Ext(findingBase)
	fileExt := path.Ext(fileBase)
	if findingExt != fileExt {
		return false
	}
	findingStem := strings.TrimSuffix(findingBase, findingExt)
	fileStem := strings.TrimSuffix(fileBase, fileExt)
	if fileStem == findingStem+"_test" || fileStem == findingStem+".test" || fileStem == findingStem+".spec" {
		return true
	}
	return false
}

// Deliver validates and delivers a candidate fix. A clean no-op returns nil.
// Any uncommitted, committed, or reverted change is evaluated on the fix
// grant's branch before delivery; failures stop before mutating the remote.
func Deliver(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	fail := func(code, message string, cause error) error {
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
		return fmt.Errorf("%s: %w", sanitizeReason(message), cause)
	}
	if opts.Snapshot == nil {
		return fail("branch_invalid", "auto-fix snapshot is not available", nil)
	}
	if !opts.Snapshot.FixEnabled() || !opts.Grant.AllowFix || !opts.Grant.Allowed() {
		reason := strings.TrimSpace(opts.Snapshot.DenyReason())
		if reason == "" {
			reason = "auto-fix is not enabled for this snapshot"
		}
		return fail("disabled", reason, nil)
	}
	if err := opts.Snapshot.ValidateFixState(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fail("branch_invalid", "auto-fix validation was interrupted", ctxErr)
		}
		return fail("branch_invalid", "auto-fix branch validation failed: "+err.Error(), err)
	}
	if err := ctx.Err(); err != nil {
		return fail("branch_invalid", "auto-fix verification was interrupted", err)
	}

	changes, err := opts.Snapshot.Changes(ctx)
	if err != nil {
		return fail("changes_failed", "auto-fix change inspection failed: "+err.Error(), err)
	}
	if changes.Empty() {
		return nil
	}

	paths, err := opts.Snapshot.FixChangedPaths(ctx, opts.Grant.HeadOID)
	if err != nil {
		return fail("patch_invalid", "auto-fix patch inspection failed: "+err.Error(), err)
	}
	if len(paths) == 0 {
		return fail("patch_invalid", "auto-fix reported changes but produced no changed files", nil)
	}

	patterns := opts.ProtectedPaths
	if patterns == nil {
		patterns = opts.Snapshot.ProtectedPaths()
	}
	if err := ValidatePatchScope(paths, patterns, opts.OriginalReview); err != nil {
		code := "unrelated_patch"
		if protected := policy.ProtectedChanges(paths, patterns); len(protected) > 0 {
			code = "protected_path"
		}
		return fail(code, err.Error(), nil)
	}

	commitSHA, err := opts.Snapshot.CommitFix(ctx, "minao: apply verified auto-fix")
	if err != nil {
		code := "commit_failed"
		if strings.Contains(err.Error(), "branch") || strings.Contains(err.Error(), "hook") {
			code = "branch_invalid"
		}
		return fail(code, "auto-fix commit failed: "+err.Error(), err)
	}
	if err := ctx.Err(); err != nil {
		return fail("commit_failed", "auto-fix verification was interrupted", err)
	}

	selectedChecks := opts.Checks
	if selectedChecks == nil {
		selectedChecks, err = ChecksForPatch(opts.Snapshot.Dir(), opts.Grant.HeadOID, commitSHA, paths)
		if err != nil {
			return fail("check_failed", "trusted check selection failed: "+err.Error(), err)
		}
	}
	_, checkFailure, checkErr := EvaluateChecks(ctx, selectedChecks, opts.CheckTimeout, func(checkCtx context.Context, check Check, timeout time.Duration) (runtime.Result, error) {
		return opts.Snapshot.RunTrustedCheck(checkCtx, check.Name, check.Argv, timeout)
	})
	if checkErr != nil {
		return fail("check_failed", "trusted check execution was interrupted", checkErr)
	}
	if checkFailure != nil {
		return fail("check_failed",
			fmt.Sprintf("trusted check %q failed: %s", checkFailure.Failed.Name, checkFailure.Failed.Reason), nil)
	}
	if dirty, err := opts.Snapshot.UncommittedChanges(ctx); err != nil {
		return fail("changes_failed", "auto-fix workspace verification failed after checks: "+err.Error(), err)
	} else if len(dirty) > 0 {
		return fail("check_modified_workspace", "trusted check modified the candidate fix workspace; refusing delivery", nil)
	}

	patch, err := opts.Snapshot.FixPatch(ctx, opts.Grant.HeadOID)
	if err != nil {
		return fail("patch_invalid", "auto-fix patch could not be prepared for re-review: "+err.Error(), err)
	}
	if opts.ReReview == nil {
		return fail("re_review_failed", "auto-fix re-review is not configured; refusing delivery", nil)
	}
	reReview, reReviewErr := opts.ReReview(ctx, patch, opts.OriginalReview)
	if reReviewErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fail("re_review_failed", "auto-fix re-review was interrupted", ctxErr)
		}
		return fail("re_review_failed", "auto-fix re-review failed: "+reReviewErr.Error(), reReviewErr)
	}
	if rejection := EvaluateReReview(reReview); rejection != "" {
		return fail("re_review_failed", rejection, nil)
	}
	if err := opts.Snapshot.ValidateFixState(ctx); err != nil {
		return fail("re_review_modified", "auto-fix workspace changed during re-review: "+err.Error(), err)
	}
	if dirty, err := opts.Snapshot.UncommittedChanges(ctx); err != nil {
		return fail("changes_failed", "auto-fix workspace verification failed after re-review: "+err.Error(), err)
	} else if len(dirty) > 0 {
		return fail("re_review_modified", "re-review modified the candidate fix workspace; refusing delivery", nil)
	}
	currentHead, err := opts.Snapshot.CurrentHead(ctx)
	if err != nil || currentHead != commitSHA {
		if err == nil {
			err = errors.New("candidate fix HEAD changed during re-review")
		}
		return fail("re_review_modified", "candidate fix HEAD changed during re-review", err)
	}

	if err := opts.Snapshot.Push(ctx); err != nil {
		code := "push_failed"
		var verification *workspace.PushVerificationError
		if errors.As(err, &verification) {
			code = "remote_sha_mismatch"
		} else if strings.Contains(err.Error(), "PR head moved") {
			code = "stale_branch"
		} else if strings.Contains(err.Error(), "does not match pushed commit") {
			code = "remote_sha_mismatch"
		}
		return fail(code, err.Error(), err)
	}
	if verifiedHead, err := opts.Snapshot.CurrentHead(ctx); err != nil || verifiedHead != commitSHA {
		if err == nil {
			err = errors.New("local fix head changed after push")
		}
		return fail("remote_sha_mismatch", "remote verification failed after push", err)
	}
	return nil
}

// EvaluateReReview returns a rejection reason when a read-only re-review does
// not approve the candidate patch without blocking findings or limitations.
func EvaluateReReview(result review.ReviewResult) string {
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
	if result.Verdict != review.VerdictPass && len(result.Findings) == 0 {
		return "re-review returned a non-pass verdict without validated structured findings"
	}
	return ""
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
