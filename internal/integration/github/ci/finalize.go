package ci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/review"
)

// Finalize writes a terminal status when needed, restores workspace hooks,
// and removes the temporary state/snapshot roots. It never approves.
func (r *Runner) Finalize(ctx context.Context, req FinalizeRequest) (FinalizeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	jobStatusInput := strings.ToLower(strings.TrimSpace(firstNonEmpty(req.JobStatus, r.env("MINAO_CI_JOB_STATUS"), "failure")))
	switch jobStatusInput {
	case "success", "failure", "failed", "cancelled", "canceled", "timeout", "timed_out", "skipped":
	default:
		return FinalizeResult{}, invalid("ci.finalize", "unsupported job status %q", req.JobStatus)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return FinalizeResult{}, err
	}
	workspaceDir := strings.TrimSpace(req.Workspace)
	if workspaceDir != "" {
		if abs, absErr := cleanAbsPath(workspaceDir, "workspace"); absErr == nil {
			workspaceDir = abs
		} else {
			return FinalizeResult{}, absErr
		}
	}
	statePath := StateFilePath(stateDir)
	_, stateErr := os.Lstat(statePath)
	if errors.Is(stateErr, os.ErrNotExist) {
		r.neutralizeWorkspaceHooksOnStateFailure(stateDir, workspaceDir)
		// A status handle without state is only possible after an interrupted
		// prepare; update it as failed rather than leaving it in progress.
		if handle, loadErr := LoadStatusHandle(stateDir); loadErr == nil && handle.CommentID > 0 {
			repo, prNumber := r.eventIdentity()
			if repo != "" && prNumber > 0 {
				if client, clientErr := r.githubClient(); clientErr == nil {
					writer, writerErr := publish.NewStatusWriter(publish.StatusWriterOptions{
						Client:     client,
						Repository: repo,
						PRNumber:   prNumber,
						Handle:     handle,
					})
					if writerErr == nil {
						_ = writer.Finalize(ctx, publish.StatusReport{
							Kind:     publish.StatusFailed,
							Reason:   "review state was unavailable",
							ExitCode: r.intEnv("MINAO_CI_EXIT_CODE", 3),
						}, "")
					}
				}
			}
		}
		cleaned := r.cleanupStateDir(stateDir, workspaceDir)
		return FinalizeResult{Finalized: false, Cleaned: cleaned}, nil
	}
	if stateErr != nil {
		r.neutralizeWorkspaceHooksOnStateFailure(stateDir, workspaceDir)
		return FinalizeResult{}, stateErr
	}
	state, err := r.loadRunnerState(stateDir)
	if err != nil {
		r.neutralizeWorkspaceHooksOnStateFailure(stateDir, workspaceDir)
		return FinalizeResult{}, err
	}
	if workspaceDir != "" && state.Workspace != "" && workspaceDir != state.Workspace {
		return FinalizeResult{}, invalid("ci.finalize", "workspace does not match prepared state")
	}
	if workspaceDir == "" {
		workspaceDir = state.Workspace
	}
	result := FinalizeResult{}
	jobStatus := jobStatusInput
	finalizeCtx := ctx
	var cancel context.CancelFunc
	if finalizeCtx == nil || finalizeCtx.Err() != nil {
		finalizeCtx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	} else {
		finalizeCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	defer cancel()

	switch {
	case state.AuthMode == AuthModeSkip || state.SkipReason != "":
		kind := publish.StatusSkipped
		reason := firstNonEmpty(state.SkipReason, state.Scope.Reason, "review skipped")
		result.StatusKind = string(kind)
		if state.TrustedHead && state.Trigger != intake.TriggerSynchronize {
			if client, clientErr := r.githubClient(); clientErr == nil {
				writer, writerErr := publish.NewStatusWriter(publish.StatusWriterOptions{
					Client:     client,
					Repository: state.Repository,
					PRNumber:   state.PRNumber,
				})
				if writerErr == nil {
					if err := writer.Finalize(finalizeCtx, publish.StatusReport{Kind: kind, Reason: reason}, ""); err != nil {
						result.Cleaned = r.cleanupStateDir(stateDir, workspaceDir)
						return result, err
					}
					result.CommentID = writer.Handle().CommentID
				}
			}
		}
		result.Finalized = true
	case state.Finalized:
		result.Finalized = true
		if state.Result != nil {
			result.StatusKind = state.Result.Status
		}
	default:
		kind := publish.StatusFailed
		reason := strings.TrimSpace(req.Reason)
		exitCode := req.ExitCode
		switch jobStatus {
		case "cancelled", "canceled":
			kind = publish.StatusCancelled
			if reason == "" {
				reason = "review canceled"
			}
		case "timeout", "timed_out":
			kind = publish.StatusTimedOut
			if reason == "" {
				reason = "review timed out"
			}
			if exitCode == 0 {
				exitCode = 124
			}
		case "success", "skipped":
			kind = publish.StatusFailed
			if reason == "" {
				reason = "review did not complete"
			}
		default:
			kind = publish.StatusFailed
			if reason == "" {
				reason = "review failed"
			}
		}
		if state.StatusHandleWritten {
			if err := r.updateStatusTerminal(finalizeCtx, stateDir, &state, kind, reason, exitCode); err != nil {
				result.Cleaned = r.cleanupStateDir(stateDir, workspaceDir)
				return result, err
			}
		}
		result.Finalized = true
		result.StatusKind = string(kind)
	}

	var restoreErr error
	if workspaceDir != "" && (state.AuthMode == AuthModeOAuth || state.AuthMode == AuthModeWIF) {
		if err := r.validateActionWorkspaceConfig(finalizeCtx, workspaceDir,
			filepath.Join(stateDir, "empty-hooks"), state.OriginURL, state.OriginFetch); err != nil && restoreErr == nil {
			restoreErr = err
		}
	}
	hookRestoreFailed := false
	if workspaceDir != "" && state.Hooks.Isolated && (state.AuthMode == AuthModeOAuth || state.AuthMode == AuthModeWIF) {
		if err := restoreWorkspaceGitHooks(workspaceDir, stateDir, state.Hooks); err != nil {
			hookRestoreFailed = true
			if restoreErr == nil {
				restoreErr = err
			}
		}
	}
	if state.Hooks.Captured && workspaceDir != "" {
		if err := r.restoreWorkspaceHooks(finalizeCtx, stateDir, workspaceDir, state.HeadSHA, state.Hooks); err != nil && restoreErr == nil {
			restoreErr = err
		}
	} else if workspaceDir != "" && (state.AuthMode == AuthModeOAuth || state.AuthMode == AuthModeWIF) {
		if current, err := r.gitOutput(finalizeCtx, workspaceDir, nil, "config", "--local", "--get", "core.hooksPath"); err == nil &&
			current == filepath.Join(stateDir, "empty-hooks") {
			_, _ = r.gitOutput(finalizeCtx, workspaceDir, nil, "config", "--local", "--unset", "core.hooksPath")
		}
	}
	cleaned := false
	if !hookRestoreFailed {
		cleaned = r.cleanupStateDir(stateDir, workspaceDir)
	}
	result.Cleaned = cleaned
	if restoreErr != nil {
		return result, restoreErr
	}
	if !cleaned {
		return result, review.WrapError(review.ClassInternal, "ci.finalize", errors.New("failed to remove temporary state directory"))
	}
	return result, nil
}

func (r *Runner) cleanupStateDir(stateDir, workspaceDir string) bool {
	if stateDir == "" {
		return true
	}
	if workspaceDir != "" && pathWithin(stateDir, workspaceDir) {
		return false
	}
	if err := os.RemoveAll(stateDir); err != nil {
		return false
	}
	return true
}

func (r *Runner) markFailure(ctx context.Context, stateDir string, state *PhaseState, kind publish.StatusKind, reason string, exitCode int) {
	if state == nil {
		return
	}
	finalized := false
	if state.StatusHandleWritten {
		updateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := r.updateStatusTerminal(updateCtx, stateDir, state, kind, reason, exitCode); err == nil {
			finalized = true
		}
		cancel()
	}
	state.Phase = PhaseFailed
	state.Finalized = finalized
	state.Result = &ResultState{
		Status:   string(review.StatusFailed),
		ExitCode: exitCode,
		Reason:   reason,
	}
	state.UpdatedAt = r.nowString()
	path := StateFilePath(stateDir)
	_ = saveAuthenticatedState(path, state, r.storedStateKey())
}

func (r *Runner) markFinish(stateDir string, state *PhaseState, phase StatePhase, resultState *ResultState, finalized bool) {
	if state == nil {
		return
	}
	state.Phase = phase
	state.Finalized = finalized
	state.Result = resultState
	state.UpdatedAt = r.nowString()
	_ = r.saveRunnerState(stateDir, state)
}

func (r *Runner) updateStatusTerminal(ctx context.Context, stateDir string, state *PhaseState, kind publish.StatusKind, reason string, exitCode int) error {
	handle, err := publish.LoadStatusHandle(StatusHandlePath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	client, err := r.githubClient()
	if err != nil {
		return wrapClass(err, review.ClassInvalidRequest, "ci.status")
	}
	writer, err := publish.NewStatusWriter(publish.StatusWriterOptions{
		Client:     client,
		Repository: state.Repository,
		PRNumber:   state.PRNumber,
		Handle:     handle,
		Metadata: publish.RunMetadata{
			Provider:       state.Provider,
			Harness:        state.Harness,
			Model:          state.Model,
			Effort:         state.Effort,
			WorkflowRunURL: r.workflowRunURL(state.Repository, state.RunID),
		},
	})
	if err != nil {
		return err
	}
	return writer.Finalize(ctx, publish.StatusReport{
		Kind:     kind,
		ExitCode: exitCode,
		Reason:   safeMessage(errors.New(reason), r.secretValues()),
		Notes:    r.statusNotes(state),
	}, "")
}

func (r *Runner) updateCompletedStatus(ctx context.Context, stateDir string, state *PhaseState, runResult RunResult) error {
	handle, err := publish.LoadStatusHandle(StatusHandlePath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	client, err := r.githubClient()
	if err != nil {
		return wrapClass(err, review.ClassInvalidRequest, "ci.status")
	}
	writer, err := publish.NewStatusWriter(publish.StatusWriterOptions{
		Client:     client,
		Repository: state.Repository,
		PRNumber:   state.PRNumber,
		Handle:     handle,
		Metadata: publish.RunMetadata{
			Provider:       state.Provider,
			Harness:        state.Harness,
			Model:          state.Model,
			Effort:         state.Effort,
			WorkflowRunURL: r.workflowRunURL(state.Repository, state.RunID),
		},
	})
	if err != nil {
		return err
	}
	return writer.Finalize(ctx, publish.StatusReport{
		Kind:           publish.StatusCompleted,
		Verdict:        runResult.RequestedEvent,
		SubmittedEvent: runResult.SubmittedEvent,
		Dismissed:      runResult.Dismissed,
		Notes:          r.statusNotes(state),
	}, state.HeadSHA)
}

func (r *Runner) statusNotes(state *PhaseState) []string {
	if state == nil {
		return nil
	}
	var notes []string
	if state.AutoFixRequested && !state.AutoFix {
		reason := strings.TrimSpace(state.AutoFixDeniedReason)
		if reason == "" {
			reason = "auto-fix was not authorized for this target"
		}
		reason = safeMessage(errors.New(reason), r.secretValues())
		notes = append(notes, fmt.Sprintf("- **Auto-Fix:** skipped (`--fix` is unavailable: %s). This was a read-only review.", reason))
	}
	if state.Result != nil && state.Result.AutoFix != nil {
		notes = append(notes, publish.AutoFixNotes(state.Result.AutoFix)...)
	}
	return notes
}

func (r *Runner) saveCheckedState(stateDir string, state *PhaseState, _ *intake.Client) error {
	state.UpdatedAt = r.nowString()
	if err := validateStateHasNoSecrets(state, r.secretValues()); err != nil {
		return err
	}
	return r.saveRunnerState(stateDir, state)
}
