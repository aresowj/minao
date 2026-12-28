package ci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/autofix"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

const (
	maxActionUntrackedFiles   = 1024
	maxActionUntrackedBytes   = int64(8 << 20)
	reasonWorkspaceSyncFailed = "workspace_sync_failed"
)

func (r *Runner) deliverLocalFix(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, snapshot *workspace.Snapshot, fixAuth FixAuthorization, original *autofix.OriginalReview, observer review.Observer) autofix.Result {
	return autofix.Deliver(ctx, autofix.Options{
		Snapshot:       snapshot,
		Grant:          fixAuth.Grant,
		OriginalReview: original,
		ReReview: func(reviewCtx context.Context, patch workspace.FixPatch, original *autofix.OriginalReview) (review.ReviewResult, error) {
			return r.reReviewFixPatch(reviewCtx, state, cfg, reg, profile, profileName, promptOptions, snapshot.Dir(), patch, original, observer)
		},
	})
}

func (r *Runner) reReviewFixPatch(ctx context.Context, state *PhaseState, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, workspaceDir string, patch workspace.FixPatch, original *autofix.OriginalReview, observer review.Observer) (review.ReviewResult, error) {
	readOnlyAuth := FixAuthorization{
		Requested:  state.AutoFixRequested,
		Authorized: false,
		Grant:      state.FixGrant,
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   r.discovery(),
		Source:      autofix.StaticSource{Context: autofix.PatchContext(workspaceDir, patch, original)},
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
		Profile:           profile,
		ProfileName:       profileName,
		Check:             provider.CheckOptions{FreshOpenCode: r.envBool("MINAO_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")},
		RequireStructured: true,
	}
	if !state.ProfileRoute {
		runOpts.ExplicitProvider = state.Provider
		runOpts.ExplicitModel = state.Model
	}
	outcome, runErr := eng.Run(ctx, autofix.ReReviewRequest(state.Request, patch), runOpts, observer)
	return outcome.Result, runErr
}

func actionFixFailure(base review.FixOutcome, code, message string, cause error) (*review.FixOutcome, error) {
	if cause == nil {
		cause = errors.New(message)
	}
	class := review.ErrorClassOf(cause)
	switch class {
	case review.ClassCanceled, review.ClassTimeout, review.ClassPublish:
	default:
		cause = review.WrapError(review.ClassIncomplete, "ci.autofix."+code, cause)
	}
	base.Status = review.FixStatusFailedVerification
	base.ReasonCode = code
	base.Reason = safeMessage(errors.New(message), nil)
	base.RemoteSHA = ""
	out := base
	return &out, cause
}

func (r *Runner) actionFixOutcome(ctx context.Context, stateDir string, state *PhaseState, liveHead string, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, snapshot *workspace.Snapshot, fixAuth FixAuthorization, reviewResult review.ReviewResult, observer review.Observer) (*review.FixOutcome, error) {
	if state == nil {
		return actionFixFailure(review.FixOutcome{}, autofix.ReasonBranchInvalid, "auto-fix phase state is unavailable", nil)
	}
	if err := r.validateActionWorkspace(ctx, stateDir, state); err != nil {
		return actionFixFailure(review.FixOutcome{}, autofix.ReasonBranchInvalid, "auto-fix workspace validation failed: "+err.Error(), err)
	}
	original := autofix.OriginalReviewFromResult(reviewResult)
	if !strings.EqualFold(liveHead, state.HeadSHA) {
		return r.verifyPushedActionFix(ctx, stateDir, state, liveHead, cfg, reg, profile, profileName, promptOptions, original, observer)
	}
	changes, err := workspace.DetectChanges(ctx, state.Workspace, state.HeadSHA)
	if err != nil {
		return actionFixFailure(review.FixOutcome{}, autofix.ReasonChangesFailed, "auto-fix workspace inspection failed: "+err.Error(), err)
	}
	if changes.Empty() {
		return &review.FixOutcome{Status: review.FixStatusNoFixes}, nil
	}
	enabledGrant, err := r.enableActionSnapshotFix(ctx, snapshot, state, fixAuth)
	if err != nil {
		return actionFixFailure(review.FixOutcome{}, autofix.ReasonBranchInvalid, "auto-fix snapshot could not be enabled: "+err.Error(), err)
	}
	if err := r.applyActionPatchToSnapshot(ctx, state.Workspace, snapshot.Dir(), state.HeadSHA); err != nil {
		return actionFixFailure(review.FixOutcome{}, autofix.ReasonPatchInvalid, "auto-fix patch could not be isolated: "+err.Error(), err)
	}
	deliveryAuth := FixAuthorization{Requested: true, Authorized: true, Grant: enabledGrant}
	delivery := r.deliverLocalFix(ctx, state, cfg, reg, profile, profileName, promptOptions, snapshot, deliveryAuth, original, observer)
	out := delivery.Outcome
	if delivery.Err == nil && out.Status == review.FixStatusDelivered {
		if err := r.synchronizeActionWorkspace(ctx, state.Workspace, snapshot.Dir(), state.HeadRef, out.CommitSHA); err != nil {
			out.ReasonCode = reasonWorkspaceSyncFailed
			out.Reason = safeMessage(fmt.Errorf("delivered fix could not synchronize the action workspace: %w", err), r.secretValues())
			return &out, review.WrapError(review.ClassIncomplete, "ci.autofix."+reasonWorkspaceSyncFailed,
				fmt.Errorf("delivered fix could not synchronize the action workspace: %w", err))
		}
	}
	return &out, delivery.Err
}

func (r *Runner) validateActionWorkspace(ctx context.Context, stateDir string, state *PhaseState) error {
	expectedHooks := filepath.Join(stateDir, "empty-hooks")
	if err := verifyEmptyHooksDir(expectedHooks); err != nil {
		return fmt.Errorf("action workspace git hook isolation was modified: %w", err)
	}
	if err := r.validateActionWorkspaceConfig(ctx, state.Workspace, expectedHooks, state.OriginURL, state.OriginFetch); err != nil {
		return err
	}
	branch, err := r.gitOutput(ctx, state.Workspace, nil, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != state.HeadRef {
		return fmt.Errorf("action workspace branch %q does not match fix branch %q", branch, state.HeadRef)
	}
	head, err := r.gitOutput(ctx, state.Workspace, nil, "rev-parse", "HEAD")
	if err != nil || validateCommitSHA(head) != nil {
		return errors.New("action workspace HEAD could not be resolved")
	}
	if !strings.EqualFold(head, state.HeadSHA) {
		if _, err := r.gitOutput(ctx, state.Workspace, nil, "merge-base", "--is-ancestor", state.HeadSHA, head); err != nil {
			return errors.New("action workspace HEAD is not descended from the prepared head")
		}
	}
	hooksPath, err := r.gitOutput(ctx, state.Workspace, nil, "config", "--local", "--get", "core.hooksPath")
	if err != nil || hooksPath != expectedHooks {
		return errors.New("action workspace git hook isolation was modified")
	}
	return nil
}

func (r *Runner) enableActionSnapshotFix(ctx context.Context, snapshot *workspace.Snapshot, state *PhaseState, fixAuth FixAuthorization) (policy.FixGrant, error) {
	if snapshot == nil {
		return policy.FixGrant{}, errors.New("fix snapshot is unavailable")
	}
	if snapshot.FixEnabled() {
		return snapshot.Grant(), nil
	}
	grant, err := snapshot.EnableFix(ctx, workspace.FixRequest{
		Requested:  true,
		Authorized: true,
		BackendID:  state.Harness,
		Grant:      fixAuth.Grant,
		SkipSetup:  true,
	})
	if err != nil {
		return policy.FixGrant{}, err
	}
	if !grant.AllowFix || !snapshot.FixEnabled() {
		reason := firstNonEmpty(snapshot.DenyReason(), grant.DenyReason, "auto-fix snapshot was not authorized")
		return policy.FixGrant{}, errors.New(reason)
	}
	return grant, nil
}

func (r *Runner) applyActionPatchToSnapshot(ctx context.Context, workspaceDir, snapshotDir, baseSHA string) error {
	diffResult, err := r.runIsolatedGit(ctx, workspaceDir, "diff", "--binary", "--no-renames", baseSHA)
	if err != nil {
		return err
	}
	if diffResult.StdoutTruncated {
		return errors.New("action workspace diff exceeded the output limit")
	}
	if len(bytes.TrimSpace(diffResult.Stdout)) > 0 {
		gitPath := strings.TrimSpace(r.opts.GitPath)
		if gitPath == "" {
			gitPath = "git"
		}
		runner := rt.Runner{DefaultTimeout: 2 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
		if _, err := runner.Run(ctx, rt.Command{
			Path:  gitPath,
			Args:  []string{"apply", "--binary", "--whitespace=nowarn"},
			Dir:   snapshotDir,
			Env:   isolatedGitEnv(r.opts.Environ),
			Stdin: bytes.NewReader(diffResult.Stdout),
		}); err != nil {
			return fmt.Errorf("apply action workspace patch: %w", err)
		}
	}
	listed, err := r.runIsolatedGit(ctx, workspaceDir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	if listed.StdoutTruncated {
		return errors.New("action workspace untracked file list exceeded the output limit")
	}
	untracked := splitNULStrings(listed.Stdout)
	if len(untracked) > maxActionUntrackedFiles {
		return fmt.Errorf("action workspace has too many untracked files (%d exceeds %d)", len(untracked), maxActionUntrackedFiles)
	}
	remaining := maxActionUntrackedBytes
	for _, rel := range untracked {
		copied, err := copyActionUntrackedFile(workspaceDir, snapshotDir, rel, remaining)
		if err != nil {
			return err
		}
		remaining -= copied
	}
	return nil
}

func splitNULStrings(data []byte) []string {
	parts := bytes.Split(data, []byte{0})
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		out = append(out, string(part))
	}
	return out
}

func copyActionUntrackedFile(workspaceDir, snapshotDir, rel string, remaining int64) (int64, error) {
	normalized := strings.TrimPrefix(strings.ReplaceAll(rel, `\`, "/"), "./")
	if normalized == "" || strings.HasPrefix(normalized, "/") || strings.Contains(normalized, "\x00") {
		return 0, fmt.Errorf("invalid untracked path %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(normalized))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return 0, fmt.Errorf("untracked path escapes workspace: %q", rel)
	}
	src := filepath.Join(workspaceDir, clean)
	dst := filepath.Join(snapshotDir, clean)
	info, err := os.Lstat(src)
	if err != nil {
		return 0, fmt.Errorf("inspect untracked file %q: %w", rel, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, err
	}
	switch {
	case info.Mode().IsRegular():
		if remaining < 0 {
			remaining = 0
		}
		if info.Size() > remaining {
			return 0, fmt.Errorf("untracked file %q exceeds the total size limit", rel)
		}
		in, err := os.Open(src)
		if err != nil {
			return 0, err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return 0, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(in, remaining+1))
		if copyErr != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return 0, copyErr
		}
		if n > remaining {
			_ = out.Close()
			_ = os.Remove(dst)
			return 0, fmt.Errorf("untracked files exceed the total size limit")
		}
		if err := out.Close(); err != nil {
			return 0, err
		}
		return n, nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return 0, err
		}
		return 0, os.Symlink(target, dst)
	default:
		return 0, fmt.Errorf("unsupported untracked file type %q", rel)
	}
}

func (r *Runner) verifyPushedActionFix(ctx context.Context, stateDir string, state *PhaseState, liveHead string, cfg provider.Config, reg *provider.Registry, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, original *autofix.OriginalReview, observer review.Observer) (*review.FixOutcome, error) {
	base := review.FixOutcome{CommitSHA: strings.ToLower(liveHead)}
	paths, err := r.actionChangedPaths(ctx, state.Workspace, state.HeadSHA, liveHead)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonChangesFailed, "auto-fix pushed patch inspection failed: "+err.Error(), err)
	}
	base.ChangedFiles = paths
	if len(paths) == 0 {
		return actionFixFailure(base, autofix.ReasonPatchInvalid, "action auto-fix advanced the PR head with no changed files", nil)
	}
	if code, message := autofix.ValidatePatchScope(paths, policy.DefaultProtectedPaths(), original); code != "" {
		return actionFixFailure(base, code, message, nil)
	}
	checks, err := autofix.ChecksForPatch(state.Workspace, state.HeadSHA, liveHead, paths)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonCheckFailed, "trusted check selection failed: "+err.Error(), err)
	}
	checkResults, checkFailure, checkErr := r.runActionChecks(ctx, state.Workspace, checks)
	base.Checks = checkResults
	if checkErr != nil {
		return actionFixFailure(base, autofix.ReasonCheckFailed, "trusted check execution was interrupted", checkErr)
	}
	if checkFailure != nil {
		return actionFixFailure(base, autofix.ReasonCheckFailed,
			fmt.Sprintf("trusted check %q failed: %s", checkFailure.Failed.Name, checkFailure.Failed.Reason), nil)
	}
	changes, err := workspace.DetectChanges(ctx, state.Workspace, liveHead)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonChangesFailed, "auto-fix workspace verification failed: "+err.Error(), err)
	}
	if !changes.Empty() {
		return actionFixFailure(base, autofix.ReasonReReviewModified, "action auto-fix workspace is not clean after delivery validation", nil)
	}
	patch, err := r.actionPatch(ctx, state.Workspace, state.HeadSHA, liveHead, paths)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonPatchInvalid, "auto-fix patch could not be prepared for re-review: "+err.Error(), err)
	}
	reReview, reReviewErr := r.reReviewFixPatch(ctx, state, cfg, reg, profile, profileName, promptOptions, state.Workspace, patch, original, observer)
	if reReviewErr != nil {
		return actionFixFailure(base, autofix.ReasonReReviewFailed, "auto-fix re-review failed: "+reReviewErr.Error(), reReviewErr)
	}
	base.ReReviewVerdict = reReview.Verdict
	if rejection := autofix.EvaluateReReview(reReview); rejection != "" {
		return actionFixFailure(base, autofix.ReasonReReviewFailed, rejection, nil)
	}
	if err := r.validateActionWorkspace(ctx, stateDir, state); err != nil {
		return actionFixFailure(base, autofix.ReasonReReviewModified, "re-review modified the action auto-fix workspace: "+err.Error(), err)
	}
	changes, err = workspace.DetectChanges(ctx, state.Workspace, liveHead)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonChangesFailed, "auto-fix workspace verification failed after re-review: "+err.Error(), err)
	}
	if !changes.Empty() {
		return actionFixFailure(base, autofix.ReasonReReviewModified, "re-review modified the action auto-fix workspace", nil)
	}
	head, err := r.gitOutput(ctx, state.Workspace, nil, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(strings.TrimSpace(head), liveHead) {
		return actionFixFailure(base, autofix.ReasonRemoteSHAMismatch, "action workspace HEAD changed after re-review", err)
	}
	target := "refs/heads/" + state.HeadRef
	remoteHead, err := r.gitRemoteRef(ctx, state.Workspace, "origin", target)
	if err != nil {
		return actionFixFailure(base, autofix.ReasonRemoteSHAMismatch, "verify remote fix head after re-review: "+err.Error(), err)
	}
	if !strings.EqualFold(remoteHead, liveHead) {
		return actionFixFailure(base, autofix.ReasonStaleBranch,
			fmt.Sprintf("remote branch %s moved after re-review: got %s, expected %s", state.HeadRef, remoteHead, liveHead), nil)
	}
	base.Status = review.FixStatusDelivered
	base.RemoteSHA = base.CommitSHA
	return &base, nil
}

func (r *Runner) synchronizeActionWorkspace(ctx context.Context, workspaceDir, snapshotDir, headRef, commitSHA string) error {
	if validateCommitSHA(commitSHA) != nil {
		return fmt.Errorf("invalid delivered commit %q", commitSHA)
	}
	target := "refs/heads/" + headRef
	if _, err := r.gitOutput(ctx, workspaceDir, nil, "fetch", "--no-tags", "--no-write-fetch-head", snapshotDir, target); err != nil {
		return fmt.Errorf("fetch delivered commit: %w", err)
	}
	if _, err := r.gitOutput(ctx, workspaceDir, nil, "reset", "--hard", commitSHA); err != nil {
		return fmt.Errorf("reset action workspace: %w", err)
	}
	if _, err := r.gitOutput(ctx, workspaceDir, nil, "clean", "-fd"); err != nil {
		return fmt.Errorf("clean action workspace: %w", err)
	}
	branch, err := r.gitOutput(ctx, workspaceDir, nil, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != headRef {
		return fmt.Errorf("action workspace branch %q does not match %q", branch, headRef)
	}
	head, err := r.gitOutput(ctx, workspaceDir, nil, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(strings.TrimSpace(head), commitSHA) {
		return fmt.Errorf("action workspace HEAD %q does not match delivered commit %s", strings.TrimSpace(head), commitSHA)
	}
	changes, err := workspace.DetectChanges(ctx, workspaceDir, commitSHA)
	if err != nil {
		return fmt.Errorf("verify synchronized action workspace: %w", err)
	}
	if !changes.Empty() {
		return errors.New("action workspace is not clean after synchronization")
	}
	return nil
}

func (r *Runner) actionChangedPaths(ctx context.Context, dir, baseSHA, headSHA string) ([]string, error) {
	result, err := r.runIsolatedGit(ctx, dir, "diff", "--name-only", "--no-renames", "-z", baseSHA+".."+headSHA)
	if err != nil {
		return nil, err
	}
	if result.StdoutTruncated {
		return nil, errors.New("changed-file list exceeded the output limit")
	}
	seen := make(map[string]bool)
	paths := make([]string, 0)
	for _, path := range splitNULStrings(result.Stdout) {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return paths, nil
}

func (r *Runner) actionPatch(ctx context.Context, dir, baseSHA, headSHA string, files []string) (workspace.FixPatch, error) {
	stat, err := r.runIsolatedGit(ctx, dir, "diff", "--stat", "--no-color", "--no-ext-diff", "--no-renames", baseSHA+".."+headSHA)
	if err != nil {
		return workspace.FixPatch{}, err
	}
	diff, err := r.runIsolatedGit(ctx, dir, "diff", "--no-color", "--no-ext-diff", "--no-renames", baseSHA+".."+headSHA)
	if err != nil {
		return workspace.FixPatch{}, err
	}
	return workspace.FixPatch{
		BaseSHA:       strings.ToLower(baseSHA),
		HeadSHA:       strings.ToLower(headSHA),
		Files:         files,
		Stat:          strings.TrimRight(string(stat.Stdout), "\r\n"),
		Diff:          string(diff.Stdout),
		DiffTruncated: diff.StdoutTruncated,
	}, nil
}

func (r *Runner) runIsolatedGit(ctx context.Context, dir string, args ...string) (rt.Result, error) {
	gitPath := strings.TrimSpace(r.opts.GitPath)
	if gitPath == "" {
		gitPath = "git"
	}
	runner := rt.Runner{DefaultTimeout: 2 * time.Minute, MaxStdoutBytes: 8 << 20, MaxStderrBytes: 1 << 20}
	return runner.Run(ctx, rt.Command{
		Path:    gitPath,
		Args:    append([]string(nil), args...),
		Dir:     dir,
		Env:     isolatedGitEnv(r.opts.Environ),
		Timeout: 2 * time.Minute,
	})
}

func (r *Runner) runActionChecks(ctx context.Context, dir string, checks []autofix.Check) ([]review.FixCheck, *autofix.CheckFailure, error) {
	env, err := rt.BuildEnvironment(rt.EnvironmentOptions{
		TempParent: r.opts.TempParent,
		Home:       r.opts.Home,
		Source:     r.opts.Environ,
	})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = env.Close() }()
	runner := rt.Runner{DefaultTimeout: 10 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
	return autofix.EvaluateChecks(ctx, checks, 10*time.Minute, func(checkCtx context.Context, check autofix.Check, timeout time.Duration) (rt.Result, error) {
		if len(check.Argv) == 0 {
			return rt.Result{}, errors.New("check command is empty")
		}
		return runner.Run(checkCtx, rt.Command{
			Path:    check.Argv[0],
			Args:    append([]string(nil), check.Argv[1:]...),
			Dir:     dir,
			Env:     env.Env(),
			Timeout: timeout,
		})
	})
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
