package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

// captureTrustedGitConfig records the runner-owned local Git configuration
// while the snapshot is still trusted. Later validation compares this exact
// content so model-written executable config cannot survive into Git commands.
func (s *Snapshot) captureTrustedGitConfig() error {
	if s == nil {
		return errors.New("nil snapshot")
	}
	data, err := readScopedGitConfig(s.dir)
	if err != nil {
		return fmt.Errorf("read trusted git config: %w", err)
	}
	s.mu.Lock()
	s.trustedConfig = append([]byte(nil), data...)
	s.mu.Unlock()
	return nil
}

// verifyTrustedGitState validates the local configuration bytes and the
// isolated hooks directory without invoking Git. Any modification is treated
// as untrusted and aborts runner-owned Git execution.
func (s *Snapshot) verifyTrustedGitState() error {
	if s == nil {
		return errors.New("nil snapshot")
	}
	s.mu.Lock()
	trusted := append([]byte(nil), s.trustedConfig...)
	hooks := s.hooks
	dir := s.dir
	s.mu.Unlock()
	if len(trusted) == 0 {
		return errors.New("trusted git configuration is unavailable")
	}
	actual, err := readScopedGitConfig(dir)
	if err != nil {
		return fmt.Errorf("git configuration could not be verified: %w", err)
	}
	if !bytes.Equal(actual, trusted) {
		return errors.New("git configuration was modified; refusing auto-fix delivery")
	}
	s.mu.Lock()
	root := s.root
	s.mu.Unlock()
	if root != nil {
		globalConfig := filepath.Join(root.Path(), "gitconfig")
		if info, err := os.Lstat(globalConfig); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() != 0 {
				return errors.New("global git configuration was modified; refusing auto-fix delivery")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("global git configuration could not be verified: %w", err)
		}
	}
	if hooks == nil {
		return errors.New("git hook isolation is not active")
	}
	if err := hooks.VerifyEmpty(); err != nil {
		return fmt.Errorf("git hook isolation was modified: %w", err)
	}
	return nil
}

// ValidateFixState revalidates the active guarded-fix branch, hook isolation,
// and pinned-commit ancestry before any candidate patch is committed or
// checked. It never mutates the workspace.
func (s *Snapshot) ValidateFixState(ctx context.Context) error {
	const op = "Snapshot.ValidateFixState"
	if s == nil {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return err
	}
	if err := wrapContextError(op, ctx); err != nil {
		return err
	}
	s.mu.Lock()
	enabled := s.fixState.enabled
	grant := s.fixState.grant
	hooks := s.hooks
	s.mu.Unlock()
	if !enabled || !grant.AllowFix || !grant.Allowed() {
		return review.WrapError(review.ClassUnsupported, op, errors.New("snapshot is read-only; auto-fix is not enabled"))
	}
	if err := s.verifyTrustedGitState(); err != nil {
		return review.WrapError(review.ClassUnsupported, op, err)
	}
	if policy.ValidateBranchName(grant.HeadRef) != nil || policy.ValidateBranchName(grant.BaseRef) != nil || grant.HeadRef == grant.BaseRef {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix grant names an unsafe or base branch"))
	}
	branch, err := s.cmd.gitOutput(ctx, s.dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassUnsupported, op, errors.New("current auto-fix branch could not be verified"))
	}
	if branch != grant.HeadRef {
		return review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("current branch %q does not match the fix grant branch %q", branch, grant.HeadRef))
	}
	if hooks == nil {
		return review.WrapError(review.ClassUnsupported, op, errors.New("git hook isolation is not active"))
	}
	if s.originURL != "" {
		for _, args := range [][]string{{"remote", "get-url", "origin"}, {"remote", "get-url", "--push", "origin"}} {
			got, err := s.cmd.gitOutput(ctx, s.dir, args...)
			if err != nil || strings.TrimSpace(got) != s.originURL {
				return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix origin remote was modified; refusing delivery"))
			}
		}
	}
	hooksPath, err := s.cmd.gitOutput(ctx, s.dir, "config", "--local", "--get", "core.hooksPath")
	if err != nil || hooksPath != hooks.HooksPath() {
		return review.WrapError(review.ClassUnsupported, op, errors.New("git hook isolation was modified; refusing auto-fix delivery"))
	}
	head, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !policy.ValidCommitOID(head) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix HEAD commit could not be resolved"))
	}
	if !strings.EqualFold(head, grant.HeadOID) {
		if _, err := s.cmd.git(ctx, s.dir, "merge-base", "--is-ancestor", grant.HeadOID, head); err != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return ctxErr
			}
			return review.WrapError(review.ClassUnsupported, op,
				errors.New("auto-fix HEAD is not descended from the pinned grant commit"))
		}
	}
	return nil
}

// ProtectedPaths returns the trusted protected path patterns captured when
// guarded auto-fix was enabled.
func (s *Snapshot) ProtectedPaths() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.protectedPaths) == 0 {
		return policy.DefaultProtectedPaths()
	}
	return append([]string(nil), s.protectedPaths...)
}

func (s *Snapshot) fixChangedPaths(ctx context.Context, baseOID string) ([]string, error) {
	const op = "Snapshot.FixChangedPaths"
	if !policy.ValidCommitOID(baseOID) {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("base commit must be a full commit ID"))
	}
	diffResult, err := s.cmd.git(ctx, s.dir, "diff", "--name-only", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", baseOID)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git diff", diffResult, err))
	}
	untrackedResult, err := s.cmd.git(ctx, s.dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git ls-files", untrackedResult, err))
	}
	if diffResult.StdoutTruncated || untrackedResult.StdoutTruncated {
		return nil, review.WrapError(review.ClassIncomplete, op, errors.New("candidate fix file list exceeded the output limit"))
	}
	seen := make(map[string]bool)
	paths := make([]string, 0)
	for _, list := range [][]string{splitNUL(string(diffResult.Stdout)), splitNUL(string(untrackedResult.Stdout))} {
		for _, path := range list {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// FixChangedPaths returns every repository-relative path changed by the
// candidate fix compared with baseOID, including committed, staged, unstaged,
// deleted, renamed, and untracked files.
func (s *Snapshot) FixChangedPaths(ctx context.Context, baseOID string) ([]string, error) {
	if s == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "Snapshot.FixChangedPaths", errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	if err := wrapContextError("Snapshot.FixChangedPaths", ctx); err != nil {
		return nil, err
	}
	return s.fixChangedPaths(ctx, baseOID)
}

// CommitFix creates a runner-owned commit for any uncommitted candidate fixes
// and returns the resulting commit ID. A fix commit already created on the
// validated branch is accepted as-is. The caller must validate the branch,
// ancestry, changed paths, and protected paths first.
func (s *Snapshot) CommitFix(ctx context.Context, message string) (string, error) {
	const op = "Snapshot.CommitFix"
	if s == nil {
		return "", review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.ValidateFixState(ctx); err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		message = "minao: apply verified auto-fix"
	}
	files, err := s.UncommittedChanges(ctx)
	if err != nil {
		return "", err
	}
	if len(files) > 0 {
		if err := s.verifyTrustedGitState(); err != nil {
			return "", review.WrapError(review.ClassUnsupported, op, err)
		}
		addResult, addErr := s.cmd.git(ctx, s.dir, "add", "-A", "--", ".")
		if addErr != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return "", ctxErr
			}
			return "", review.WrapError(review.ClassUnavailable, op, commandFailure("git add", addResult, addErr))
		}
		if err := s.verifyTrustedGitState(); err != nil {
			return "", review.WrapError(review.ClassUnsupported, op, err)
		}
		commitResult, commitErr := s.cmd.git(ctx, s.dir, "commit", "--no-verify", "-m", message)
		if commitErr != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return "", ctxErr
			}
			return "", review.WrapError(review.ClassUnavailable, op, commandFailure("git commit", commitResult, commitErr))
		}
	}
	head, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !policy.ValidCommitOID(head) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return "", ctxErr
		}
		return "", review.WrapError(review.ClassUnavailable, op, errors.New("fixed commit could not be resolved"))
	}
	if files, err := s.UncommittedChanges(ctx); err != nil {
		return "", err
	} else if len(files) > 0 {
		return "", review.WrapError(review.ClassUnavailable, op, errors.New("candidate fix left uncommitted changes after commit"))
	}
	return strings.ToLower(head), nil
}

// CurrentHead returns the full commit ID currently checked out in the
// snapshot.
func (s *Snapshot) CurrentHead(ctx context.Context) (string, error) {
	const op = "Snapshot.CurrentHead"
	if s == nil {
		return "", review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return "", err
	}
	if err := wrapContextError(op, ctx); err != nil {
		return "", err
	}
	head, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !policy.ValidCommitOID(head) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return "", ctxErr
		}
		return "", review.WrapError(review.ClassUnavailable, op, errors.New("snapshot HEAD could not be resolved"))
	}
	return strings.ToLower(head), nil
}

// UncommittedChanges returns status entries not yet committed. It is used to
// verify that checks and commits leave the candidate patch clean.
func (s *Snapshot) UncommittedChanges(ctx context.Context) ([]FileChange, error) {
	const op = "Snapshot.UncommittedChanges"
	if s == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	if err := wrapContextError(op, ctx); err != nil {
		return nil, err
	}
	result, err := s.cmd.git(ctx, s.dir, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git status", result, err))
	}
	return parsePorcelainZ(result.Stdout), nil
}

// FixPatch is the bounded diff material for re-reviewing a candidate fix.
type FixPatch struct {
	BaseSHA       string
	HeadSHA       string
	Files         []string
	Stat          string
	Diff          string
	DiffTruncated bool
}

// FixPatch builds the patch summary and diff from baseOID to the current HEAD.
func (s *Snapshot) FixPatch(ctx context.Context, baseOID string) (FixPatch, error) {
	const op = "Snapshot.FixPatch"
	if s == nil {
		return FixPatch{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return FixPatch{}, err
	}
	if err := wrapContextError(op, ctx); err != nil {
		return FixPatch{}, err
	}
	head, err := s.cmd.gitOutput(ctx, s.dir, "rev-parse", "HEAD")
	if err != nil || !policy.ValidCommitOID(head) {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return FixPatch{}, ctxErr
		}
		return FixPatch{}, review.WrapError(review.ClassUnavailable, op, errors.New("fixed HEAD could not be resolved"))
	}
	files, err := s.fixChangedPaths(ctx, baseOID)
	if err != nil {
		return FixPatch{}, err
	}
	statResult, err := s.cmd.git(ctx, s.dir, "diff", "--stat", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", baseOID+"..HEAD")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return FixPatch{}, ctxErr
		}
		return FixPatch{}, review.WrapError(review.ClassUnavailable, op, commandFailure("git diff --stat", statResult, err))
	}
	diffResult, err := s.cmd.git(ctx, s.dir, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", baseOID+"..HEAD")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return FixPatch{}, ctxErr
		}
		return FixPatch{}, review.WrapError(review.ClassUnavailable, op, commandFailure("git diff", diffResult, err))
	}
	return FixPatch{
		BaseSHA:       strings.ToLower(baseOID),
		HeadSHA:       strings.ToLower(head),
		Files:         files,
		Stat:          strings.TrimRight(string(statResult.Stdout), "\r\n"),
		Diff:          string(diffResult.Stdout),
		DiffTruncated: diffResult.StdoutTruncated,
	}, nil
}

// RunTrustedCheck runs one runner-owned check command in the isolated snapshot
// environment with bounded output and timeout. It never forwards credentials
// or pushes, and it never uses a shell.
func (s *Snapshot) RunTrustedCheck(ctx context.Context, name string, argv []string, timeout time.Duration) (runtime.Result, error) {
	const op = "Snapshot.RunTrustedCheck"
	if s == nil {
		return runtime.Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.checkOpen(); err != nil {
		return runtime.Result{}, err
	}
	if strings.TrimSpace(name) == "" {
		return runtime.Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("check name is required"))
	}
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return runtime.Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("check command is required"))
	}
	if err := wrapContextError(op, ctx); err != nil {
		return runtime.Result{}, err
	}
	s.mu.Lock()
	fixEnabled := s.fixState.enabled && s.fixState.grant.AllowFix
	s.mu.Unlock()
	if !fixEnabled {
		return runtime.Result{}, review.WrapError(review.ClassUnsupported, op, errors.New("snapshot is read-only; trusted checks require an active auto-fix grant"))
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runner := runtime.Runner{
		DefaultTimeout: timeout,
		MaxStdoutBytes: 1 << 20,
		MaxStderrBytes: 1 << 20,
	}
	s.mu.Lock()
	dir := s.dir
	env := append([]string(nil), s.env...)
	s.mu.Unlock()
	return runner.Run(ctx, runtime.Command{
		Path:    argv[0],
		Args:    append([]string(nil), argv[1:]...),
		Dir:     dir,
		Env:     env,
		Timeout: timeout,
	})
}
