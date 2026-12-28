package ci

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

type actionWorktreeChecker struct {
	primary      string
	extra        string
	extraHeadOID string
}

func (c actionWorktreeChecker) CheckWorktree(ctx context.Context, dir, expectedHeadOID string) (engine.WorktreeState, error) {
	check := func(root, expected string) (engine.WorktreeState, error) {
		if strings.TrimSpace(root) == "" {
			return engine.WorktreeState{Clean: true}, nil
		}
		changes, err := workspace.DetectChanges(ctx, root, expected)
		if err != nil {
			return engine.WorktreeState{}, err
		}
		state := engine.WorktreeState{
			Clean:       changes.Empty(),
			HeadOID:     changes.HeadOID,
			HeadChanged: changes.HeadChanged,
			Dirty:       changes.Dirty,
		}
		if !state.Clean {
			switch {
			case changes.HeadChanged:
				state.Reason = "Claude action workspace HEAD changed during the attempt"
			case changes.Dirty:
				state.Reason = "Claude action workspace was modified during the attempt"
			default:
				state.Reason = "Claude action workspace was not left untouched"
			}
		}
		return state, nil
	}
	state, err := check(c.primary, expectedHeadOID)
	if err != nil || !state.Clean {
		return state, err
	}
	extraExpected := expectedHeadOID
	if strings.TrimSpace(c.extraHeadOID) != "" {
		extraExpected = c.extraHeadOID
	}
	extraState, err := check(c.extra, extraExpected)
	if err != nil {
		return engine.WorktreeState{}, err
	}
	if !extraState.Clean {
		return extraState, nil
	}
	return state, nil
}

func (r *Runner) newSnapshot(ctx context.Context, stateDir, workspaceDir, headSHA, baseSHA string) (*workspace.Snapshot, error) {
	tmpParent := filepath.Join(stateDir, "tmp")
	if err := os.MkdirAll(tmpParent, 0o700); err != nil {
		return nil, review.WrapError(review.ClassInternal, "ci.snapshot", err)
	}
	originURL, _ := r.gitOutput(ctx, workspaceDir, nil, "remote", "get-url", "origin")
	pushToken := strings.TrimSpace(firstNonEmpty(r.env("MINAO_GITHUB_TOKEN"), r.env("GH_TOKEN"), r.env("GITHUB_TOKEN")))
	sourceEnv := r.opts.Environ
	if len(sourceEnv) == 0 {
		sourceEnv = nil
	}
	return workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           workspaceDir,
		HeadOID:             headSHA,
		BaseOID:             baseSHA,
		OriginURL:           sanitizeOriginURL(originURL),
		PushToken:           pushToken,
		TempParent:          tmpParent,
		SourceEnv:           sourceEnv,
		ScrubOpenCodeConfig: true,
		GitPath:             r.opts.GitPath,
	})
}

func (r *Runner) prepareActionFixCheckout(ctx context.Context, stateDir, workspaceDir string, grant policy.FixGrant) (policy.FixGrant, error) {
	if !grant.AllowFix || !grant.Allowed() {
		return grant, nil
	}
	if err := ctx.Err(); err != nil {
		return grant, wrapContext("ci.prepare.fix", err)
	}
	env := isolatedGitEnv(r.opts.Environ)
	head, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(head, grant.HeadOID) {
		return grant.Downgrade(policy.DowngradeHeadChanged, policy.ReasonHeadMoved), nil
	}
	if _, err := r.gitOutput(ctx, workspaceDir, env, "checkout", "-B", grant.HeadRef, grant.HeadOID); err != nil {
		return grant.Downgrade(policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	checked, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(checked, grant.HeadOID) {
		_, _ = r.gitOutput(ctx, workspaceDir, env, "checkout", "--detach", grant.HeadOID)
		return grant.Downgrade(policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "push.default", "current")
	if _, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+grant.HeadRef); err == nil {
		_, _ = r.gitOutput(ctx, workspaceDir, env, "branch", "--set-upstream-to=origin/"+grant.HeadRef, grant.HeadRef)
	}
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "user.name", "github-actions[bot]")
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")
	downgrade := func(reason policy.DowngradeReason, message string) (policy.FixGrant, error) {
		_, _ = r.gitOutput(context.Background(), workspaceDir, env, "checkout", "--detach", grant.HeadOID)
		return grant.Downgrade(reason, message), nil
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, "package-lock.json")); err == nil {
		runner := rt.Runner{DefaultTimeout: 10 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
		res, runErr := runner.Run(ctx, rt.Command{
			Path:    "npm",
			Args:    []string{"ci", "--ignore-scripts", "--no-audit", "--no-fund", "--prefer-offline"},
			Dir:     workspaceDir,
			Env:     env,
			Timeout: 10 * time.Minute,
		})
		if runErr != nil {
			_ = res
			return downgrade(policy.DowngradeDependencySetupFailed, policy.ReasonDependencyInstall)
		}
	}
	patchPath := filepath.Join(workspaceDir, "node_modules", ".bin", "patch-package")
	if info, err := os.Lstat(patchPath); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
		resolved, resolveErr := filepath.EvalSymlinks(patchPath)
		rootResolved, rootErr := filepath.EvalSymlinks(workspaceDir)
		if resolveErr != nil || rootErr != nil || !pathWithin(resolved, rootResolved) {
			return downgrade(policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage)
		}
		runner := rt.Runner{DefaultTimeout: 5 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
		if _, runErr := runner.Run(ctx, rt.Command{Path: resolved, Dir: workspaceDir, Env: env, Timeout: 5 * time.Minute}); runErr != nil {
			return downgrade(policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage)
		}
	}
	_ = stateDir
	return grant, nil
}

func verifyEmptyHooksDir(hooksDir string) error {
	info, err := os.Lstat(hooksDir)
	if err != nil {
		return fmt.Errorf("hooks directory is unavailable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("hooks path is not a trusted directory")
	}
	entries, err := os.ReadDir(hooksDir)
	if err != nil {
		return fmt.Errorf("read hooks directory: %w", err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("hooks directory contains %d unexpected entries", len(entries))
	}
	return nil
}

func (r *Runner) neutralizeWorkspaceHooksOnStateFailure(workspaceDir string) {
	if strings.TrimSpace(workspaceDir) == "" {
		return
	}
	_ = sanitizeWorkspaceHooksDir(workspaceDir)
	_, _ = r.gitOutput(context.Background(), workspaceDir, isolatedGitEnv(r.opts.Environ),
		"config", "--local", "--unset", "core.hooksPath")
}

func sanitizeWorkspaceHooksDir(workspaceDir string) error {
	hooksDir := filepath.Join(workspaceDir, ".git", "hooks")
	info, err := os.Lstat(hooksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect workspace hooks directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err := os.RemoveAll(hooksDir); err != nil {
			return fmt.Errorf("remove untrusted workspace hooks path: %w", err)
		}
		if err := os.MkdirAll(hooksDir, 0o700); err != nil {
			return fmt.Errorf("recreate workspace hooks directory: %w", err)
		}
		return nil
	}
	entries, err := os.ReadDir(hooksDir)
	if err != nil {
		return fmt.Errorf("read workspace hooks directory: %w", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(hooksDir, entry.Name())); err != nil {
			return fmt.Errorf("remove workspace hook %q: %w", entry.Name(), err)
		}
	}
	return nil
}

func validateSafeConfigValue(key, value string) error {
	if strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("unexpected local git configuration value for %s", key)
	}
	return nil
}

func (r *Runner) validateActionWorkspaceConfig(ctx context.Context, workspaceDir, expectedHooksPath, expectedOriginURL, expectedOriginFetch string) error {
	if strings.TrimSpace(expectedOriginURL) == "" || strings.TrimSpace(expectedOriginFetch) == "" {
		return errors.New("trusted action workspace origin is unavailable")
	}
	configPath := filepath.Join(workspaceDir, ".git", "config")
	info, err := os.Lstat(configPath)
	if err != nil {
		return fmt.Errorf("inspect action workspace git config: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("action workspace git config is not a regular file")
	}
	if info.Size() > 1<<20 {
		return errors.New("action workspace git config exceeds the size limit")
	}
	out, err := r.gitOutput(ctx, workspaceDir, isolatedGitEnv(r.opts.Environ),
		"config", "--file", configPath, "--no-includes", "--null", "--list")
	if err != nil {
		return fmt.Errorf("read action workspace git config: %w", err)
	}
	hooksPath := ""
	foundHooksPath := false
	originURL := ""
	originURLCount := 0
	originFetch := ""
	originFetchCount := 0
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			value = ""
		}
		if err := validateSafeConfigValue(key, value); err != nil {
			return err
		}
		lowerKey := strings.ToLower(key)
		switch {
		case lowerKey == "core.repositoryformatversion" || lowerKey == "core.filemode" ||
			lowerKey == "core.bare" || lowerKey == "core.logallrefupdates" ||
			lowerKey == "core.ignorecase" || lowerKey == "core.precomposeunicode":
			// Standard repository format keys written by git init/clone.
		case lowerKey == "core.hookspath":
			if value != expectedHooksPath {
				return errors.New("action workspace git hook isolation was modified")
			}
			hooksPath = value
			foundHooksPath = true
		case lowerKey == "user.name" || lowerKey == "user.email":
			if strings.TrimSpace(value) == "" || len(value) > 512 {
				return fmt.Errorf("unexpected local git configuration value for %s", key)
			}
		case lowerKey == "push.default":
			if value != "current" {
				return errors.New("action workspace git config modified push.default")
			}
		case lowerKey == "remote.origin.url":
			originURL = value
			originURLCount++
		case lowerKey == "remote.origin.fetch":
			originFetch = value
			originFetchCount++
		case strings.HasPrefix(lowerKey, "branch.") && strings.HasSuffix(lowerKey, ".remote"):
			if value != "origin" {
				return errors.New("action workspace git config modified branch remote")
			}
		case strings.HasPrefix(lowerKey, "branch.") && strings.HasSuffix(lowerKey, ".merge"):
			if !strings.HasPrefix(value, "refs/heads/") {
				return errors.New("action workspace git config modified branch merge ref")
			}
		default:
			return fmt.Errorf("unexpected local git configuration key %q", key)
		}
	}
	if !foundHooksPath || hooksPath != expectedHooksPath {
		return errors.New("action workspace git hook isolation is not active")
	}
	if originURLCount != 1 || originURL != expectedOriginURL {
		return errors.New("action workspace git config modified remote.origin.url")
	}
	if originFetchCount != 1 || originFetch != expectedOriginFetch {
		return errors.New("action workspace git config modified remote.origin.fetch")
	}
	return nil
}

func (r *Runner) gitRawOutput(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	gitPath := strings.TrimSpace(r.opts.GitPath)
	if gitPath == "" {
		gitPath = "git"
	}
	full := append([]string{"--no-optional-locks", "--no-pager", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, gitPath, full...)
	if env == nil {
		env = isolatedGitEnv(r.opts.Environ)
	}
	cmd.Env = env
	return cmd.Output()
}

func normalizeTrackedHooksPath(priorPath string) (string, error) {
	raw := strings.TrimSpace(priorPath)
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\r\n") {
		return "", errors.New("refusing to restore an invalid hook path")
	}
	slash := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasPrefix(slash, "/") || filepath.IsAbs(raw) {
		return "", errors.New("refusing to restore an absolute hook path")
	}
	clean := path.Clean(slash)
	lower := strings.ToLower(clean)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") ||
		lower == ".git" || strings.HasPrefix(lower, ".git/") {
		return "", errors.New("refusing to restore an unsafe hook path")
	}
	return clean, nil
}

func (r *Runner) restoreTrackedHookPath(ctx context.Context, workspaceDir, headSHA, priorPath string) (string, error) {
	if validateCommitSHA(headSHA) != nil {
		return "", errors.New("prepared head is unavailable for hook restoration")
	}
	clean, err := normalizeTrackedHooksPath(priorPath)
	if err != nil {
		return "", err
	}
	kind, err := r.gitRawOutput(ctx, workspaceDir, nil, "cat-file", "-t", headSHA+":"+clean)
	if err != nil || strings.TrimSpace(string(kind)) != "tree" {
		return "", fmt.Errorf("refusing to restore untrusted hook path %q", priorPath)
	}
	target := filepath.Join(workspaceDir, filepath.FromSlash(clean))
	if err := os.RemoveAll(target); err != nil {
		return "", fmt.Errorf("clear hook directory %q: %w", clean, err)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", fmt.Errorf("recreate hook directory %q: %w", clean, err)
	}
	listed, err := r.gitRawOutput(ctx, workspaceDir, nil, "ls-tree", "-r", "-z", headSHA, "--", clean)
	if err != nil {
		return "", fmt.Errorf("list tracked hook files: %w", err)
	}
	for _, raw := range strings.Split(string(listed), "\x00") {
		if raw == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(raw, "\t")
		if !ok {
			return "", errors.New("malformed tracked hook tree entry")
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		relClean := path.Clean(strings.ReplaceAll(relPath, `\`, "/"))
		if !strings.HasPrefix(relClean, clean+"/") {
			return "", fmt.Errorf("tracked hook path %q escapes hook directory", relPath)
		}
		dst := filepath.Join(workspaceDir, filepath.FromSlash(relClean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return "", err
		}
		data, err := r.gitRawOutput(ctx, workspaceDir, nil, "cat-file", "blob", fields[2])
		if err != nil {
			return "", fmt.Errorf("read tracked hook blob: %w", err)
		}
		switch fields[0] {
		case "120000":
			if err := os.Symlink(string(data), dst); err != nil {
				return "", err
			}
		case "100755":
			if err := os.WriteFile(dst, data, 0o755); err != nil {
				return "", err
			}
		default:
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return "", err
			}
		}
	}
	return clean, nil
}

func (r *Runner) restoreWorkspaceHooks(ctx context.Context, stateDir, workspaceDir, headSHA string, hooks HooksState) error {
	if !hooks.Captured {
		return nil
	}
	env := isolatedGitEnv(r.opts.Environ)
	var restoreErr error
	if hooks.HadPrior && hooks.PriorPath != "" {
		restored, err := r.restoreTrackedHookPath(ctx, workspaceDir, headSHA, hooks.PriorPath)
		if err != nil {
			restoreErr = err
			_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "--unset", "core.hooksPath")
		} else if _, err := r.gitOutput(ctx, workspaceDir, env, "config", "--local", "core.hooksPath", restored); err != nil {
			restoreErr = err
		}
	} else {
		_, err := r.gitOutput(ctx, workspaceDir, env, "config", "--local", "--unset", "core.hooksPath")
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 1 && exitErr.ExitCode() != 5) {
				restoreErr = err
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(stateDir, "empty-hooks")); err != nil && restoreErr == nil {
		restoreErr = err
	}
	return restoreErr
}

func neutralizeWorkspaceConfig(ctx context.Context, r *Runner, workspaceDir string) error {
	env := isolatedGitEnv(r.opts.Environ)
	// Mark tracked config paths assume-unchanged before removing them so a
	// later fix commit cannot stage the removals.
	paths := []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json", "opencode.json", "opencode.jsonc", ".opencode"}
	args := append([]string{"ls-files", "-z", "--"}, paths...)
	listed, err := r.gitOutput(ctx, workspaceDir, env, args...)
	if err == nil {
		for _, token := range strings.Split(listed, "\x00") {
			if token == "" || token == ".opencode/skills" || strings.HasPrefix(token, ".opencode/skills/") {
				continue
			}
			_, _ = r.gitOutput(ctx, workspaceDir, env, "update-index", "--assume-unchanged", "--", token)
		}
	}
	for _, rel := range []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json", "opencode.json", "opencode.jsonc"} {
		target := filepath.Join(workspaceDir, filepath.FromSlash(rel))
		if info, err := os.Lstat(target); err == nil {
			if info.IsDir() {
				if err := os.RemoveAll(target); err != nil {
					return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
				}
			} else if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
		}
	}
	opencodeDir := filepath.Join(workspaceDir, ".opencode")
	if info, err := os.Lstat(opencodeDir); err == nil {
		if !info.IsDir() {
			if err := os.Remove(opencodeDir); err != nil {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
		} else {
			entries, err := os.ReadDir(opencodeDir)
			if err != nil {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
			for _, entry := range entries {
				if entry.Name() == "skills" {
					continue
				}
				if err := os.RemoveAll(filepath.Join(opencodeDir, entry.Name())); err != nil {
					return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
				}
			}
		}
	}
	return nil
}

func (r *Runner) remoteGitEnv() []string {
	env := isolatedGitEnv(r.opts.Environ)
	token := strings.TrimSpace(firstNonEmpty(r.env("MINAO_GITHUB_TOKEN"), r.env("GH_TOKEN"), r.env("GITHUB_TOKEN")))
	if token == "" {
		return env
	}
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	filtered := make([]string, 0, len(env)+3)
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (key == "GIT_CONFIG_COUNT" || key == "GIT_CONFIG_KEY_0" || key == "GIT_CONFIG_VALUE_0") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+auth,
	)
}

func (r *Runner) gitRemoteRef(ctx context.Context, dir, remote, ref string) (string, error) {
	out, err := r.gitOutput(ctx, dir, r.remoteGitEnv(), "ls-remote", remote, ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == ref {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("remote ref %s was not found", ref)
}

func (r *Runner) verifyPushedFixHead(ctx context.Context, workspaceDir, baseSHA, newSHA string) error {
	if err := validateCommitSHA(newSHA); err != nil {
		return fmt.Errorf("invalid pushed PR head: %v", err)
	}
	head, err := r.gitOutput(ctx, workspaceDir, nil, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read workspace HEAD: %v", err)
	}
	if !strings.EqualFold(head, newSHA) {
		return fmt.Errorf("workspace HEAD %s does not match PR head %s", head, newSHA)
	}
	if _, err := r.gitOutput(ctx, workspaceDir, nil, "merge-base", "--is-ancestor", baseSHA, newSHA); err != nil {
		return fmt.Errorf("PR head %s is not descended from prepared head %s", newSHA, baseSHA)
	}
	return nil
}

func (r *Runner) gitOutput(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	gitPath := strings.TrimSpace(r.opts.GitPath)
	if gitPath == "" {
		gitPath = "git"
	}
	full := append([]string{"--no-optional-locks", "--no-pager", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, gitPath, full...)
	if env == nil {
		env = isolatedGitEnv(r.opts.Environ)
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func isolatedGitEnv(source []string) []string {
	env := rt.BaseEnvironment(source)
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"LC_ALL=C",
	)
	return env
}
