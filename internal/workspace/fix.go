package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

// AutofixOptions configures resolution of a guarded auto-fix grant.
type AutofixOptions struct {
	RepoDir string
	// ChangeID is an opaque, platform-neutral change identity. It is only
	// validated and is never interpreted as a number or passed to git/forge
	// tools.
	ChangeID string
	// PRNumber is a deprecated compatibility input for ChangeID.
	// Deprecated: set ChangeID instead.
	PRNumber string
	// DenyPaths is the protected path gate. Nil selects DefaultProtectedPaths;
	// an explicit empty list is an invalid request.
	DenyPaths []string

	GitPath string
	// FetchMetadata injects verified change metadata resolution. It is
	// required; this shared workspace layer never discovers forge metadata
	// itself or invokes gh.
	FetchMetadata func(ctx context.Context) (policy.ChangeMetadata, error)

	Env     []string
	Timeout time.Duration
	Runner  runtime.Runner
}

// ResolveAutofix ports resolve-autofix: metadata and ref failures downgrade
// auto-fix with a sanitized reason instead of aborting the review. Only invalid
// options or context cancellation return an error.
func ResolveAutofix(ctx context.Context, opts AutofixOptions) (policy.FixGrant, error) {
	const op = "ResolveAutofix"
	if ctx == nil {
		ctx = context.Background()
	}
	if err := wrapContextError(op, ctx); err != nil {
		return policy.FixGrant{}, err
	}
	changeID := strings.TrimSpace(opts.ChangeID)
	if changeID == "" {
		changeID = strings.TrimSpace(opts.PRNumber)
	}
	if changeID == "" || strings.HasPrefix(changeID, "-") || strings.ContainsAny(changeID, "\x00\r\n") {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("resolve-autofix requires a valid change identity"))
	}
	if opts.FetchMetadata == nil {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("resolve-autofix requires injected change metadata"))
	}
	patterns := opts.DenyPaths
	if patterns == nil {
		patterns = policy.DefaultProtectedPaths()
	} else if len(patterns) == 0 {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("--deny-paths requires a non-empty comma-separated path list"))
	}
	normalizedPatterns, err := policy.NormalizeProtectedPaths(patterns)
	if err != nil {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}

	cmd := commandSpec{
		gitPath: opts.GitPath,
		env:     opts.Env,
		timeout: opts.Timeout,
		runner:  opts.Runner,
	}
	meta, fetchErr := opts.FetchMetadata(ctx)
	if fetchErr != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return policy.FixGrant{}, ctxErr
		}
		return (policy.FixGrant{}).Downgrade(policy.DowngradeMetadataUnavailable, policy.ReasonMetadataUnavailable), nil
	}
	preliminary := policy.EvaluateFixRequest(meta, nil)
	if !preliminary.AllowFix {
		return preliminary, nil
	}

	repoDir := opts.RepoDir
	if strings.TrimSpace(repoDir) == "" {
		repoDir = "."
	}
	if _, err := os.Stat(repoDir); err != nil {
		return preliminary.Downgrade(policy.DowngradeRefFetchFailed, policy.ReasonRefFetchFailed), nil
	}
	baseRef := "refs/remotes/origin/" + meta.BaseRefName
	headRef := "refs/remotes/origin/" + meta.HeadRefName
	_, err = cmd.git(ctx, repoDir, "fetch", "--no-tags", "origin",
		"+refs/heads/"+meta.BaseRefName+":"+baseRef,
		"+refs/heads/"+meta.HeadRefName+":"+headRef)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return policy.FixGrant{}, ctxErr
		}
		return preliminary.Downgrade(policy.DowngradeRefFetchFailed, policy.ReasonRefFetchFailed), nil
	}

	diffResult, err := cmd.git(ctx, repoDir, "diff", "--name-only", "-z", baseRef+"..."+headRef)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return policy.FixGrant{}, ctxErr
		}
		return preliminary.Downgrade(policy.DowngradeProtectedPathsUnverified, policy.ReasonProtectedUnverified), nil
	}
	changed := policy.ProtectedChanges(splitNUL(string(diffResult.Stdout)), normalizedPatterns)
	if len(changed) > 0 {
		return policy.EvaluateFixRequest(meta, changed), nil
	}

	fetchedHead, err := cmd.gitOutput(ctx, repoDir, "rev-parse", "--verify", headRef+"^{commit}")
	if err != nil || !policy.ValidCommitOID(fetchedHead) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return policy.FixGrant{}, ctxErr
		}
		return preliminary.Downgrade(policy.DowngradeHeadUnresolved, policy.ReasonHeadCommitUnresolved), nil
	}
	if !strings.EqualFold(fetchedHead, meta.HeadRefOID) {
		return preliminary.Downgrade(policy.DowngradeHeadChanged, policy.ReasonHeadMoved), nil
	}
	pinned := meta
	pinned.HeadRefOID = fetchedHead
	final := policy.EvaluateFixRequest(pinned, nil)
	return final, nil
}

// SetupAction is one trusted declarative dependency setup operation. No
// project-provided shell or arbitrary command is accepted.
type SetupAction string

const (
	SetupNPMCI        SetupAction = "npm-ci"
	SetupPatchPackage SetupAction = "patch-package"
)

// SetupStep runs one fixed trusted action when its relative condition path
// exists in the PR head checkout.
type SetupStep struct {
	Action            SetupAction `json:"action"`
	IfPathExists      string      `json:"if_path_exists,omitempty"`
	RequireExecutable bool        `json:"require_executable,omitempty"`
}

// DependencySetup is the complete declarative setup plan.
type DependencySetup struct {
	Steps []SetupStep `json:"steps"`
}

// DefaultDependencySetup ports the trusted setup selected by the legacy fix
// checkout: npm ci --ignore-scripts when package-lock.json exists, then
// patch-package when its local executable is present.
func DefaultDependencySetup() DependencySetup {
	return DependencySetup{Steps: []SetupStep{
		{Action: SetupNPMCI, IfPathExists: "package-lock.json"},
		{Action: SetupPatchPackage, IfPathExists: "node_modules/.bin/patch-package", RequireExecutable: true},
	}}
}

// Validate rejects unknown actions and unsafe condition paths.
func (d DependencySetup) Validate() error {
	for i, step := range d.Steps {
		switch step.Action {
		case SetupNPMCI, SetupPatchPackage:
		default:
			return fmt.Errorf("setup step %d: unknown action %q", i, step.Action)
		}
		if step.IfPathExists != "" {
			if err := validateRelativeConditionPath(step.IfPathExists); err != nil {
				return fmt.Errorf("setup step %d: %w", i, err)
			}
		}
		if step.Action == SetupPatchPackage && step.IfPathExists == "" {
			return fmt.Errorf("setup step %d: patch-package requires a condition path", i)
		}
	}
	return nil
}

func validateRelativeConditionPath(path string) error {
	if strings.ContainsRune(path, 0) || strings.Contains(path, `\`) {
		return fmt.Errorf("invalid condition path %q", path)
	}
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return fmt.Errorf("condition path %q must be relative", path)
	}
	clean := filepath.Clean(path)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("condition path %q escapes the workspace", path)
	}
	return nil
}

// FixRequest asks to enable guarded auto-fix on a snapshot. Requested and
// Authorized are separate gates; the grant must come from ResolveAutofix.
type FixRequest struct {
	Requested      bool
	Authorized     bool
	BackendID      string
	Grant          policy.FixGrant
	ProtectedPaths []string
	Setup          *DependencySetup
	SkipSetup      bool
}

// EnableFix revalidates the grant against the live snapshot and remote refs,
// isolates hooks, checks out the pinned branch, and runs trusted dependency
// setup. All denials downgrade the snapshot to read-only with a stable reason.
func (s *Snapshot) EnableFix(ctx context.Context, req FixRequest) (policy.FixGrant, error) {
	const op = "Snapshot.EnableFix"
	if s == nil {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return policy.FixGrant{}, err
	}
	defer s.recordChanges()

	s.mu.Lock()
	if s.fixState.enabled {
		grant := s.fixState.grant
		s.mu.Unlock()
		return grant, nil
	}
	s.mu.Unlock()

	if err := wrapContextError(op, ctx); err != nil {
		return s.failContext(ctx, req.Grant, err)
	}

	validated := policy.ValidateFixForBackend(req.Grant, req.Requested, req.Authorized, req.BackendID)
	if !validated.AllowFix {
		reason := validated.Reason
		if reason == "" {
			reason = policy.DowngradeFixDenied
		}
		downgraded := req.Grant.Downgrade(reason, validated.DenyReason)
		s.setFixState(false, downgraded, reason, validated.DenyReason)
		return downgraded, nil
	}
	grant := validated
	if !strings.EqualFold(grant.HeadOID, s.HeadOID()) {
		return s.downgrade(grant, policy.DowngradeHeadChanged, policy.ReasonHeadMoved), nil
	}

	patterns := req.ProtectedPaths
	if patterns == nil {
		patterns = policy.DefaultProtectedPaths()
	}
	normalizedPatterns, err := policy.NormalizeProtectedPaths(patterns)
	if err != nil {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	setup := DefaultDependencySetup()
	if req.Setup != nil {
		setup = *req.Setup
	}
	if err := setup.Validate(); err != nil {
		return policy.FixGrant{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}

	if err := s.cleanWorkspace(ctx); err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradeWorkspaceCleanFailed, policy.ReasonWorkspaceClean), nil
	}
	baseRef := "refs/remotes/origin/" + grant.BaseRef
	headRef := "refs/remotes/origin/" + grant.HeadRef
	if _, err := s.cmd.git(ctx, s.dir, "fetch", "--no-tags", "origin",
		"+refs/heads/"+grant.BaseRef+":"+baseRef,
		"+refs/heads/"+grant.HeadRef+":"+headRef); err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradeRefFetchFailed, policy.ReasonRefFetchFailed), nil
	}
	remoteHead, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "--verify", headRef+"^{commit}")
	if err != nil || !policy.ValidCommitOID(remoteHead) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradeHeadUnresolved, policy.ReasonHeadCommitUnresolved), nil
	}
	if !strings.EqualFold(remoteHead, grant.HeadOID) {
		return s.downgrade(grant, policy.DowngradeHeadChanged, policy.ReasonHeadMoved), nil
	}
	diffResult, err := s.cmd.git(ctx, s.dir, "diff", "--name-only", "-z", baseRef+"..."+headRef)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradeProtectedPathsUnverified, policy.ReasonProtectedUnverified), nil
	}
	changed := policy.ProtectedChanges(splitNUL(string(diffResult.Stdout)), normalizedPatterns)
	if len(changed) > 0 {
		return s.downgrade(grant, policy.DowngradeProtectedPath, policy.FormatProtectedPathDenial(changed)), nil
	}

	if _, err := s.cmd.git(ctx, s.dir, "checkout", "-B", grant.HeadRef, grant.HeadOID); err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			s.detachReadOnly()
			return s.failContext(ctx, grant, ctxErr)
		}
		s.detachReadOnly()
		return s.downgrade(grant, policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	checkedHead, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(checkedHead, grant.HeadOID) {
		s.detachReadOnly()
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	if _, err := s.cmd.git(ctx, s.dir, "config", "--local", "push.default", "current"); err != nil {
		s.detachReadOnly()
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return s.failContext(ctx, grant, ctxErr)
		}
		return s.downgrade(grant, policy.DowngradePushConfigFailed, "the fix push target could not be configured"), nil
	}
	if _, err := s.cmd.git(ctx, s.dir, "rev-parse", "--verify", "--quiet", headRef); err == nil {
		_, _ = s.cmd.git(ctx, s.dir, "branch", "--set-upstream-to=origin/"+grant.HeadRef, grant.HeadRef)
	}
	if name, err := s.cmd.gitOutput(ctx, s.dir, "config", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		_, _ = s.cmd.git(ctx, s.dir, "config", "--local", "user.name", "github-actions[bot]")
	}
	if email, err := s.cmd.gitOutput(ctx, s.dir, "config", "user.email"); err != nil || strings.TrimSpace(email) == "" {
		_, _ = s.cmd.git(ctx, s.dir, "config", "--local", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")
	}

	if err := s.captureTrustedGitConfig(); err != nil {
		s.detachReadOnly()
		return s.downgrade(grant, policy.DowngradeHookIsolationFailed, "trusted git configuration could not be captured"), nil
	}

	if !req.SkipSetup {
		reason, message, setupErr := s.runDependencySetup(ctx, setup)
		if setupErr != nil {
			s.detachReadOnly()
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return s.failContext(ctx, grant, ctxErr)
			}
			return s.downgrade(grant, policy.DowngradeDependencySetupFailed, policy.ReasonDependencyInstall), nil
		}
		if reason != policy.DowngradeNone {
			s.detachReadOnly()
			return s.downgrade(grant, reason, message), nil
		}
	}
	if err := s.verifyTrustedGitState(); err != nil {
		s.detachReadOnly()
		return s.downgrade(grant, policy.DowngradeHookIsolationFailed, "git hook isolation could not be verified"), nil
	}

	s.mu.Lock()
	s.fixState = fixState{enabled: true, grant: grant}
	s.protectedPaths = append([]string(nil), normalizedPatterns...)
	s.headRef = grant.HeadRef
	s.baseRef = grant.BaseRef
	s.mu.Unlock()
	return grant, nil
}

func (s *Snapshot) cleanWorkspace(ctx context.Context) error {
	_, err := s.cmd.git(ctx, s.dir, "clean", "-ffdx")
	return err
}

func (s *Snapshot) downgrade(grant policy.FixGrant, reason policy.DowngradeReason, message string) policy.FixGrant {
	downgraded := grant.Downgrade(reason, message)
	s.setFixState(false, downgraded, reason, message)
	return downgraded
}

func (s *Snapshot) setFixState(enabled bool, grant policy.FixGrant, reason policy.DowngradeReason, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fixState = fixState{enabled: enabled, grant: grant, reason: reason, deny: message}
	if !enabled {
		s.headRef = grant.HeadRef
		s.baseRef = grant.BaseRef
	}
}

func (s *Snapshot) failContext(ctx context.Context, grant policy.FixGrant, err error) (policy.FixGrant, error) {
	s.detachReadOnly()
	_ = s.RestoreHooks(ctx)
	downgraded := grant.Downgrade(policy.DowngradeNone, "")
	s.setFixState(false, downgraded, policy.DowngradeNone, "")
	return downgraded, err
}

func (s *Snapshot) detachReadOnly() {
	if s == nil || s.dir == "" {
		return
	}
	runCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_, _ = s.cmd.git(runCtx, s.dir, "checkout", "--detach", s.HeadOID())
}

func (s *Snapshot) runDependencySetup(ctx context.Context, setup DependencySetup) (policy.DowngradeReason, string, error) {
	const op = "Snapshot.EnableFix"
	for _, step := range setup.Steps {
		if step.IfPathExists != "" {
			conditionPath := filepath.Join(s.dir, filepath.FromSlash(step.IfPathExists))
			info, err := os.Lstat(conditionPath)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return policy.DowngradeNone, "", review.WrapError(review.ClassUnavailable, op, err)
			}
			if step.RequireExecutable {
				if !info.Mode().IsRegular() || (goruntime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
					continue
				}
			}
		}
		switch step.Action {
		case SetupNPMCI:
			result, err := s.cmd.run(ctx, s.dir, "npm", "ci", "--ignore-scripts", "--no-audit", "--no-fund", "--prefer-offline")
			if err != nil {
				if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
					return policy.DowngradeNone, "", ctxErr
				}
				return policy.DowngradeDependencySetupFailed, policy.ReasonDependencyInstall, nil
			}
			_ = result
		case SetupPatchPackage:
			execPath := filepath.Join(s.dir, "node_modules", ".bin", "patch-package")
			if err := verifyLocalExecutable(s.dir, execPath); err != nil {
				return policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage, nil
			}
			result, err := s.cmd.run(ctx, s.dir, execPath)
			if err != nil {
				if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
					return policy.DowngradeNone, "", ctxErr
				}
				return policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage, nil
			}
			_ = result
		}
	}
	return policy.DowngradeNone, "", nil
}

func verifyLocalExecutable(root, execPath string) error {
	info, err := os.Lstat(execPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if goruntime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return errors.New("not executable")
	}
	resolved, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		return err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("resolves outside the workspace")
	}
	return nil
}

// PushVerificationError reports that git push was acknowledged but the
// post-push remote branch verification could not confirm the pushed commit.
// Callers must treat delivery as failed-closed while retaining CommitSHA as
// the pushed commit for accurate reporting.
type PushVerificationError struct {
	CommitSHA         string
	ObservedRemoteSHA string
	Err               error
}

func (e *PushVerificationError) Error() string {
	if e == nil {
		return "remote verification failed after push"
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "remote verification failed after push"
}

func (e *PushVerificationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Push publishes the guarded fix branch. It refuses read-only snapshots,
// unsafe or base targets, a moved remote head, or a modified hooks path.
func (s *Snapshot) Push(ctx context.Context) error {
	const op = "Snapshot.Push"
	if s == nil {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return err
	}
	defer s.recordChanges()

	s.mu.Lock()
	enabled := s.fixState.enabled
	grant := s.fixState.grant
	hooks := s.hooks
	s.mu.Unlock()
	if !enabled || !grant.AllowFix {
		return review.WrapError(review.ClassUnsupported, op, errors.New("snapshot is read-only; auto-fix is not enabled"))
	}
	if err := s.verifyTrustedGitState(); err != nil {
		return review.WrapError(review.ClassUnsupported, op, err)
	}
	if err := wrapContextError(op, ctx); err != nil {
		return err
	}
	if policy.ValidateBranchName(grant.HeadRef) != nil || policy.ValidateBranchName(grant.BaseRef) != nil || grant.HeadRef == grant.BaseRef {
		return review.WrapError(review.ClassUnsupported, op, errors.New("refusing to push to an unsafe or base branch target"))
	}
	branch, err := s.cmd.gitOutput(ctx, s.dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassUnavailable, op, errors.New("current branch could not be verified"))
	}
	if branch != grant.HeadRef {
		return review.WrapError(review.ClassUnsupported, op, fmt.Errorf("current branch %q does not match the fix grant branch %q", branch, grant.HeadRef))
	}
	if hooks == nil {
		return review.WrapError(review.ClassUnsupported, op, errors.New("git hook isolation is not active"))
	}
	hooksPath, err := s.cmd.gitOutput(ctx, s.dir, "config", "--local", "--get", "core.hooksPath")
	if err != nil || hooksPath != hooks.HooksPath() {
		return review.WrapError(review.ClassUnsupported, op, errors.New("git hook isolation was modified; refusing to push"))
	}
	if s.originURL != "" {
		for _, args := range [][]string{{"remote", "get-url", "origin"}, {"remote", "get-url", "--push", "origin"}} {
			got, err := s.cmd.gitOutput(ctx, s.dir, args...)
			if err != nil || strings.TrimSpace(got) != s.originURL {
				return review.WrapError(review.ClassUnsupported, op, errors.New("git origin remote was modified; refusing to push"))
			}
		}
	}
	authCmd := s.cmd
	if s.pushToken != "" {
		authCmd.env = gitAuthEnvironment(authCmd.env, s.pushToken)
	}
	headRef := "refs/remotes/origin/" + grant.HeadRef
	if err := s.verifyTrustedGitState(); err != nil {
		return review.WrapError(review.ClassUnsupported, op, err)
	}
	fetchResult, err := authCmd.git(ctx, s.dir, "fetch", "--no-tags", "origin", "+refs/heads/"+grant.HeadRef+":"+headRef)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassPublish, op, commandFailure("git fetch", fetchResult, err))
	}
	remoteHead, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "--verify", headRef+"^{commit}")
	if err != nil || !policy.ValidCommitOID(remoteHead) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassPublish, op, errors.New("remote head could not be resolved"))
	}
	if !strings.EqualFold(remoteHead, grant.HeadOID) {
		return review.WrapError(review.ClassPublish, op, errors.New("the PR head moved; refusing to push"))
	}
	target := "refs/heads/" + grant.HeadRef
	baseTarget := "refs/heads/" + grant.BaseRef
	if target == baseTarget {
		return review.WrapError(review.ClassUnsupported, op, errors.New("refusing to push to the base branch"))
	}
	localHead, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !policy.ValidCommitOID(localHead) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassPublish, op, errors.New("local fix commit could not be resolved before push"))
	}
	if err := s.verifyTrustedGitState(); err != nil {
		return review.WrapError(review.ClassUnsupported, op, err)
	}
	pushResult, err := authCmd.git(ctx, s.dir, "push", "--no-verify", "origin", target+":"+target)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassPublish, op, commandFailure("git push", pushResult, err))
	}
	var (
		observedRemote string
		verifyErr      error
	)
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			var waitErr error
			select {
			case <-ctx.Done():
				waitErr = wrapContextError(op, ctx)
			case <-time.After(25 * time.Millisecond):
			}
			if waitErr != nil {
				verifyErr = waitErr
				break
			}
		}
		remoteRefs, err := authCmd.git(ctx, s.dir, "ls-remote", "origin", target)
		if err != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				verifyErr = ctxErr
				break
			}
			verifyErr = commandFailure("git ls-remote", remoteRefs, err)
			continue
		}
		observed := ""
		for _, line := range strings.Split(strings.ReplaceAll(string(remoteRefs.Stdout), "\r\n", "\n"), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == target {
				observed = fields[0]
				break
			}
		}
		observedRemote = observed
		if policy.ValidCommitOID(observed) && strings.EqualFold(observed, localHead) {
			return nil
		}
		verifyErr = fmt.Errorf("remote branch %s does not match pushed commit %s", grant.HeadRef, localHead)
	}
	class := review.ClassPublish
	switch review.ErrorClassOf(verifyErr) {
	case review.ClassCanceled:
		class = review.ClassCanceled
	case review.ClassTimeout:
		class = review.ClassTimeout
	}
	return review.WrapError(class, op, &PushVerificationError{
		CommitSHA:         strings.ToLower(localHead),
		ObservedRemoteSHA: strings.ToLower(observedRemote),
		Err:               verifyErr,
	})
}
